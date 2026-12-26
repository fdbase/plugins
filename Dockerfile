# ==============================================================================
# FDBase Official Plugin Sidecar Images (Tier 3 OCI)
#   - Single parameterized multi-arch Dockerfile for all 45 Go sidecar plugins
#   - Zero drifting per-plugin stage copies or hardcoded old VERSION defaults
#   - Supports both:
#       1. `runtime-plugin`   — native BUILDPLATFORM Go cross-compilation (no QEMU)
#       2. `runtime-prebuilt` — zero-QEMU binary-to-OCI assembly from prebuilt
#                               CGO_ENABLED=0 linux/{amd64,arm64} binaries
#   - Minimal scratch runtime with CA certificates, running strictly as UID 10002
# ==============================================================================

FROM --platform=$BUILDPLATFORM alpine:3.21 AS ca-certs
RUN apk add --no-cache ca-certificates

FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS builder-base
WORKDIR /src
ENV GOPROXY=https://proxy.golang.org,direct

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# Parameterized cross-compiling Go builder (runs natively on $BUILDPLATFORM without QEMU).
FROM builder-base AS builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
ARG PLUGIN_PKG=./channel-slack
ARG PLUGIN_BIN=fdbase-plugin

RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o "/out/${PLUGIN_BIN}" "${PLUGIN_PKG}" && \
    chmod 0755 "/out/${PLUGIN_BIN}" && \
    cp "/out/${PLUGIN_BIN}" /out/fdbase-plugin

FROM scratch AS runtime-plugin
ARG PLUGIN_BIN=fdbase-plugin
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.title="${PLUGIN_BIN}" \
      org.opencontainers.image.description="FDBase official Tier C/3 out-of-process sidecar plugin (UID 10002)"

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/fdbase-plugin /usr/local/bin/fdbase-plugin

USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

# Zero-QEMU binary-to-OCI assembly target: packages pre-compiled CGO_ENABLED=0
# static binaries produced by `scripts/package-tier2.sh --emit-binaries <dir>`
# directly into scratch without re-downloading Go modules or recompiling.
FROM scratch AS runtime-prebuilt
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG PREBUILT_DIR=.prebuilt-oci
ARG PLUGIN_BIN=fdbase-plugin
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.title="${PLUGIN_BIN}" \
      org.opencontainers.image.description="FDBase official Tier C/3 out-of-process sidecar plugin (UID 10002, prebuilt)"

COPY --from=ca-certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --chmod=0755 ${PREBUILT_DIR}/${PLUGIN_BIN}/${TARGETOS}-${TARGETARCH}/fdbase-plugin /usr/local/bin/fdbase-plugin

USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]
