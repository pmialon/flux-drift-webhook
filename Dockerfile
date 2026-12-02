# Base images are pinned by digest so builds are reproducible and the SLSA
# provenance attests inputs that cannot drift; the tag comments keep them
# human-readable and give Dependabot's docker ecosystem something to bump.

# Cross-compilation helpers (https://github.com/tonistiigi/xx)
# tonistiigi/xx:1.10.0
FROM --platform=$BUILDPLATFORM tonistiigi/xx:1.10.0@sha256:40fe21f44bb8cddf1eb1226db190d0a984118f62ee02a91b77d99448d28264a6 AS xx

# Build stage
# golang:1.27.4-alpine
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS builder

# Copy the build utilities
COPY --from=xx / /

WORKDIR /workspace

# Cache modules first
COPY go.mod go.mod
COPY go.sum go.sum
RUN go mod download

# Copy source
COPY cmd/ cmd/
COPY internal/ internal/

ARG TARGETPLATFORM
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown

# Build the webhook for the target platform (static, no CGO)
ENV CGO_ENABLED=0
RUN xx-go build -trimpath -ldflags="-w -s -X main.version=${VERSION} -X main.commit=${COMMIT}" -o webhook ./cmd/webhook

# Runtime stage — distroless static, non-root. The `nonroot` tag carries no
# version at all: without the digest every build silently pulls whatever
# Google pushed last.
# gcr.io/distroless/static:nonroot
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

WORKDIR /

COPY --from=builder /workspace/webhook /webhook

USER 65532:65532

ENTRYPOINT ["/webhook"]
