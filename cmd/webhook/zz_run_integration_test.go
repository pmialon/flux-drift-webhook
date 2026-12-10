//go:build integration

/*
Copyright 2026 Qube Research & Technologies

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// TestIntegration_RunServesUntilCancelled starts the program the way the
// container does — same flags as the shipped Deployment where they matter —
// against a real apiserver: it must become ready, apply its
// ValidatingWebhookConfiguration, report unready as soon as it is told to stop
// and return without an error. Nothing else starts the production wiring of
// main() short of the kind suite.
//
// The file name sorts last on purpose: run installs the process-wide logger,
// and the goroutines this test leaves behind have read it without
// synchronisation — a later test installing another one is a data race for
// the race detector, though nothing a single run of the program can meet.
func TestIntegration_RunServesUntilCancelled(t *testing.T) {
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start the test apiserver: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })

	const webhookName = "run-it.fluxcd.io"
	health := freeAddr(t)
	args := []string{
		"--cert-dir=" + servingCertDir(t),
		"--webhook-port=" + portOf(t, freeAddr(t)),
		"--metrics-bind-addr=" + freeAddr(t),
		"--health-probe-bind-addr=" + health,
		"--webhook-name=" + webhookName,
		"--cert-manager-inject-ca-from=flux-system/flux-drift-webhook",
		"--enable-pprof",
		"--shutdown-delay=2s",
		"--log-level=error",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan error, 1)
	go func() {
		stopped <- run(ctx, args, io.Discard, io.Discard, func() (*rest.Config, error) { return rest.CopyConfig(cfg), nil })
	}()

	readyz := func() int {
		resp, err := http.Get("http://" + health + "/readyz")
		if err != nil {
			return 0
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode
	}
	eventually(t, "the program to report ready", stopped, func() bool { return readyz() == http.StatusOK })

	c, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var vwc admissionregistrationv1.ValidatingWebhookConfiguration
	eventually(t, "the ValidatingWebhookConfiguration to be applied", stopped, func() bool {
		return c.Get(ctx, client.ObjectKey{Name: webhookName}, &vwc) == nil
	})
	if len(vwc.Webhooks) != 2 {
		t.Errorf("applied configuration holds %d webhooks, want 2", len(vwc.Webhooks))
	}
	for _, w := range vwc.Webhooks {
		if w.FailurePolicy == nil || *w.FailurePolicy != admissionregistrationv1.Ignore {
			t.Errorf("webhook %s: failurePolicy = %v, want Ignore", w.Name, w.FailurePolicy)
		}
	}

	cancel()
	eventually(t, "readiness to drop while requests drain", nil, func() bool { return readyz() == http.StatusInternalServerError })
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("run() returned %v after a clean stop", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("run() did not return after its context was cancelled")
	}
}

// eventually polls check; it fails at once when the program stops meanwhile.
func eventually(t *testing.T, what string, stopped <-chan error, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !check() {
		select {
		case err := <-stopped:
			t.Fatalf("waiting for %s: the program stopped: %v", what, err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

func portOf(t *testing.T, addr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// servingCertDir writes a self-signed serving certificate where the webhook
// server looks for it.
func servingCertDir(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "flux-drift-webhook"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, block := range map[string]*pem.Block{
		"tls.crt": {Type: "CERTIFICATE", Bytes: der},
		"tls.key": {Type: "EC PRIVATE KEY", Bytes: keyDER},
	} {
		if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(fmt.Errorf("write %s: %w", name, err))
		}
	}
	return dir
}
