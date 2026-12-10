.PHONY: build test test-race test-unit test-integration test-e2e e2e-vendor test-webhook test-enforce fuzz-smoketest lint lint-workflows lint-actionlint lint-zizmor lint-shell lint-docker fmt vet tidy vulncheck coverage coverage-check docker-build docker-push deploy-dev deploy-prod undeploy generate verify verify-structure verify-deps verify-build verify-manifests verify-docker verify-dirty clean envtest ci

IMG ?= flux-drift-webhook:latest
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)

# Per-target duration for the native Go fuzz smoke test.
FUZZ_TIME ?= 20s

## envtest tooling for the integration suite.
# The setup-envtest TOOL is fetched via GOPROXY; the kube-apiserver/etcd ASSET
# archives are NOT served by GOPROXY — setup-envtest downloads them from an
# external GitHub index (raw.githubusercontent.com), which works over the
# network on both CI runners and workstations.
# Pinned (not @latest): test-integration is a CI gate and must not depend on a
# moving tool version. Fall back to 1.36.0 if 1.37.0 assets are unavailable;
# in restricted networks, pre-seed $(LOCALBIN) and run with
# ENVTEST_INSTALLED_ONLY=1, or point --index at a mirror.
# Third-party manifests vendored under e2e/ so `make test-e2e` runs offline
# straight after a clone. Refresh them with `make e2e-vendor`.
CERT_MANAGER_VERSION ?= v1.21.3
PROMETHEUS_OPERATOR_VERSION ?= v0.95.2
# Flux itself, so the e2e suite exercises the owner-inventory paths against real
# Kustomization/HelmRelease CRDs rather than a cluster where they do not exist.
FLUX_VERSION ?= v2.10.1
# podinfo, used as a realistic workload in the enforce tests: its Deployment
# declares no .spec.replicas and it ships an HPA, so the Flux-owns-template /
# autoscaler-owns-replicas case is testable without inventing a workload.
PODINFO_VERSION ?= 6.17.0

LOCALBIN ?= $(CURDIR)/bin
ENVTEST ?= go run sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.25.3
ENVTEST_K8S_VERSION ?= 1.37.0

## Lint and security tooling. CI calls the targets below instead of the tools,
## so that each version is pinned in one place.
GOVULNCHECK_VERSION ?= v1.10.0
ACTIONLINT_VERSION ?= v1.7.12
# zizmor is not a Go program: use the one on the PATH, or e.g. ZIZMOR="uvx zizmor".
# CI runs it through zizmor-action, which pins the version it installs.
ZIZMOR ?= zizmor
SHELL_SCRIPTS := $(wildcard e2e/*.sh hack/*.sh)

# Floor, in percent, for the total statement coverage of the unit-test profile
# (`make coverage-check`). It stops a regression; it is not a target to reach.
COVERAGE_MIN ?= 89

# $(call require-tool,<tool>) guards a lint recipe whose tool may be absent: on
# a workstation the target is skipped with a message, so `make verify` does not
# require every linter; under CI (runners set CI=true) it fails, because a
# skipped gate reads as a passed one. The recipe must be a single shell command
# line for the `exit 0` to skip the rest of it.
require-tool = command -v $(1) >/dev/null 2>&1 || { if [ -n "$$CI" ]; then echo "ERROR: $(1) not found, and $@ must not be skipped in CI"; exit 1; fi; echo "SKIP $@: $(1) not found"; exit 0; }

## Build
build:
	go build -trimpath -ldflags="-w -s -X main.version=$(VERSION) -X main.commit=$(COMMIT)" -o bin/webhook ./cmd/webhook

## Test
test:
	CGO_ENABLED=0 go test -v -coverprofile=coverage.out ./...

test-race:
	CGO_ENABLED=1 go test -v -race -coverprofile=coverage.out ./...

test-unit:
	CGO_ENABLED=0 go test -v -short ./...

## Smoke-test every native Go fuzz target (discovered across ./internal) by
## running each for FUZZ_TIME; ensures the fuzzers build and find no shallow
## crash. Seed corpora also run as part of `make test`.
fuzz-smoketest:
	@set -e; for file in $$(grep -rl --include='*_test.go' 'func Fuzz' internal/); do \
		dir=$$(dirname "$$file"); \
		for target in $$(grep -oE 'func (Fuzz[A-Za-z0-9_]+)' "$$file" | sed 's/func //'); do \
			echo "==> fuzzing $$target in ./$$dir for $(FUZZ_TIME)"; \
			go test -run='^$$' -fuzz="^$$target$$" -fuzztime=$(FUZZ_TIME) "./$$dir"; \
		done; \
	done

## Install the envtest binaries into $(LOCALBIN) and print the asset directory.
envtest:
	$(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path

test-integration:
	@assets="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)"; \
	echo "Using KUBEBUILDER_ASSETS=$$assets"; \
	KUBEBUILDER_ASSETS="$$assets" CGO_ENABLED=1 go test -v -race -tags=integration ./...

test-e2e:
	./e2e/run-e2e.sh

## Re-download the vendored e2e manifests at the pinned versions above.
## They are committed, so this is only needed when bumping a version.
e2e-vendor:
	curl -sSLf -o e2e/cert-manager.yaml \
		"https://github.com/cert-manager/cert-manager/releases/download/$(CERT_MANAGER_VERSION)/cert-manager.yaml"
	curl -sSLf -o e2e/podmonitor-crd.yaml \
		"https://raw.githubusercontent.com/prometheus-operator/prometheus-operator/$(PROMETHEUS_OPERATOR_VERSION)/example/prometheus-operator-crd/monitoring.coreos.com_podmonitors.yaml"
	curl -sSLf -o e2e/prometheusrule-crd.yaml \
		"https://raw.githubusercontent.com/prometheus-operator/prometheus-operator/$(PROMETHEUS_OPERATOR_VERSION)/example/prometheus-operator-crd/monitoring.coreos.com_prometheusrules.yaml"
	curl -sSLf -o e2e/flux-install.yaml \
		"https://github.com/fluxcd/flux2/releases/download/$(FLUX_VERSION)/install.yaml"
	for f in kustomization.yaml deployment.yaml service.yaml hpa.yaml; do \
		curl -sSLf -o "e2e/podinfo/$$f" \
			"https://raw.githubusercontent.com/stefanprodan/podinfo/$(PODINFO_VERSION)/kustomize/$$f"; \
	done
	@echo "Vendored cert-manager $(CERT_MANAGER_VERSION), prometheus-operator $(PROMETHEUS_OPERATOR_VERSION), flux $(FLUX_VERSION), podinfo $(PODINFO_VERSION)"

test-webhook:
	./e2e/test-webhook.sh

## Enforce-mode assertions; needs a webhook with --audit-only=false and Flux CRDs.
test-enforce:
	./e2e/test-enforce.sh

## Coverage
coverage: test
	go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report generated: coverage.html"

## Fail when the total statement coverage of coverage.out is below COVERAGE_MIN.
## No prerequisite: it gates the profile already there, whether `make test` or
## `make test-race` wrote it. The END check also catches a `go tool cover` that
## printed no total (make's shell has no pipefail).
coverage-check:
	@test -f coverage.out || { echo "ERROR: coverage.out not found; run 'make test' or 'make test-race' first"; exit 1; }
	@go tool cover -func=coverage.out | awk -v min="$(COVERAGE_MIN)" ' \
		$$1 == "total:" { seen = 1; pct = $$NF; sub(/%/, "", pct); \
			if (pct + 0 < min + 0) { printf "ERROR: total statement coverage %s%% is below COVERAGE_MIN=%s%%\n", pct, min; exit 1 } \
			printf "Total statement coverage %s%% (COVERAGE_MIN=%s%%)\n", pct, min } \
		END { if (!seen) { print "ERROR: go tool cover reported no total"; exit 1 } }'

## Known vulnerabilities in the dependency graph, symbol-level (needs network).
vulncheck:
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

## Lint & format
lint:
	golangci-lint run ./...

## GitHub Actions workflows: syntax, expressions and (through shellcheck, when it
## is on the PATH) the run: scripts with actionlint; security audit with zizmor.
lint-workflows: lint-actionlint lint-zizmor

lint-actionlint:
	go run github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION)

lint-zizmor:
	@$(call require-tool,$(firstword $(ZIZMOR))); \
	set -x; $(ZIZMOR) .

lint-shell:
	@$(call require-tool,shellcheck); \
	set -x; shellcheck $(SHELL_SCRIPTS)

lint-docker:
	@$(call require-tool,hadolint); \
	set -x; hadolint Dockerfile

fmt:
	go fmt ./...

vet:
	go vet ./...

tidy:
	go mod tidy -compat=1.27

## Docker
docker-build:
	docker build -t $(IMG) .

docker-push:
	docker push $(IMG)

## Deploy
# The overlays pin the published image. An IMG given on the command line or in
# the environment replaces it, so that `make docker-build IMG=x` followed by
# `make deploy-dev IMG=x` runs the image just built. The default above is not
# deployed: it only names the local docker-build tag.
DEPLOY_IMG := $(if $(filter-out file,$(origin IMG)),$(IMG))

# Rendered first, applied second: kubectl never sees the output of a failed render.
deploy-dev:
	manifests="$$(./hack/ci-render-overlay.sh dev $(DEPLOY_IMG))" && printf '%s\n' "$$manifests" | kubectl apply -f -

deploy-prod:
	manifests="$$(./hack/ci-render-overlay.sh prod $(DEPLOY_IMG))" && printf '%s\n' "$$manifests" | kubectl apply -f -

undeploy:
	kustomize build deploy/base | kubectl delete -f -

## Clean
clean:
	chmod -R u+w $(LOCALBIN) 2>/dev/null || true
	rm -rf bin/ $(LOCALBIN) coverage.out coverage.html coverage.xml

## Generate
generate:
	go generate ./...

## Verification targets

verify-structure:
	@echo "Verifying project structure..."
	@test -f go.mod || (echo "ERROR: go.mod not found" && exit 1)
	@test -f go.sum || (echo "ERROR: go.sum not found" && exit 1)
	@test -d cmd/webhook || (echo "ERROR: cmd/webhook not found" && exit 1)
	@test -d internal/config || (echo "ERROR: internal/config not found" && exit 1)
	@test -d internal/webhook || (echo "ERROR: internal/webhook not found" && exit 1)
	@test -d internal/metrics || (echo "ERROR: internal/metrics not found" && exit 1)
	@test -d internal/controller || (echo "ERROR: internal/controller not found" && exit 1)
	@test -d deploy/base || (echo "ERROR: deploy/base not found" && exit 1)
	@test -d deploy/overlays/dev || (echo "ERROR: deploy/overlays/dev not found" && exit 1)
	@test -d deploy/overlays/prod || (echo "ERROR: deploy/overlays/prod not found" && exit 1)
	@echo "Project structure OK"

## The binary must stay free of kubectl and kustomize: fluxcd/pkg/runtime/client,
## whose impersonator pulls them in, is deliberately not imported (AGENTS.md,
## "Manager Bootstrap"). Checked on the full dependency graph of cmd/webhook, so
## a transitive import is caught too.
verify-deps:
	@deps="$$(go list -deps ./cmd/webhook)" || exit 1; \
	bad="$$(printf '%s\n' "$$deps" | grep -E '^(k8s\.io/kubectl|k8s\.io/cli-runtime|sigs\.k8s\.io/kustomize|github\.com/fluxcd/pkg/runtime/client)(/|$$)' || true)"; \
	if [ -n "$$bad" ]; then echo "ERROR: cmd/webhook must not depend on:"; echo "$$bad"; exit 1; fi; \
	echo "Dependency graph OK"

verify-build:
	@echo "Verifying Go compilation..."
	go build -o /dev/null ./...
	@echo "Go compilation OK"

verify-manifests:
	@echo "Verifying Kustomize manifests..."
	kustomize build deploy/base > /dev/null
	kustomize build deploy/overlays/dev > /dev/null
	kustomize build deploy/overlays/prod > /dev/null
	@if command -v kubeconform >/dev/null 2>&1; then \
		echo "Validating Kustomize manifests offline with kubeconform..."; \
		kustomize build deploy/base | kubeconform -strict -ignore-missing-schemas -summary; \
		kustomize build deploy/overlays/dev | kubeconform -strict -ignore-missing-schemas -summary; \
		kustomize build deploy/overlays/prod | kubeconform -strict -ignore-missing-schemas -summary; \
	else \
		echo "Validating Kustomize manifests with kubectl client dry-run..."; \
		kustomize build deploy/base | kubectl apply --dry-run=client --validate=false -f - > /dev/null; \
		kustomize build deploy/overlays/dev | kubectl apply --dry-run=client --validate=false -f - > /dev/null; \
		kustomize build deploy/overlays/prod | kubectl apply --dry-run=client --validate=false -f - > /dev/null; \
	fi
	@if command -v helm >/dev/null 2>&1; then \
		echo "Verifying Helm chart (lint + positive/negative render suite)..."; \
		./hack/test-helm-chart.sh; \
	fi
	@echo "Manifests OK"

verify-docker:
	@echo "Verifying Docker build..."
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t $(IMG)-test .
	@out="$$(docker run --rm $(IMG)-test --help 2>&1)"; \
	ver="$$(docker run --rm $(IMG)-test --version 2>&1)"; \
	docker rmi $(IMG)-test > /dev/null 2>&1 || true; \
	echo "$$out" | grep -q -- '--webhook-port' || (echo "ERROR: --help output missing --webhook-port" && exit 1); \
	echo "$$ver" | grep -q 'flux-drift-webhook' || (echo "ERROR: --version output unexpected: $$ver" && exit 1)
	@echo "Docker build OK"

verify-dirty:
	@echo "Checking the working tree is clean after fmt/vet/tidy/generate..."
	@if ! git diff --quiet || ! git diff --cached --quiet; then \
		echo "ERROR: working tree is dirty; run 'make fmt vet tidy generate' and commit the result:"; \
		git --no-pager diff --stat; \
		exit 1; \
	fi
	@echo "Working tree clean"

verify: fmt vet tidy generate lint lint-workflows lint-shell lint-docker verify-structure verify-deps verify-build test coverage-check verify-manifests verify-dirty
	@echo "All verifications passed!"

ci: verify vulncheck verify-docker test-integration fuzz-smoketest test-e2e
	@echo "CI pipeline completed successfully!"
