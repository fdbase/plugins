# ==============================================================================
# FDBase Official Channel Plugin Bundle (Tier 3 OCI Image)
#   - Builds static CGO_ENABLED=0 fdbase-channel-plugin against formal extsdk
#   - Minimal scratch runtime with CA certificates, running strictly as UID 10002
# ==============================================================================

FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.8.0
ARG PLUGIN_PKG=./cmd/fdbase-channel-plugin
ARG PLUGIN_BIN=fdbase-channel-plugin

WORKDIR /src
ENV GOPROXY=https://proxy.golang.org,direct

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o "/out/${PLUGIN_BIN}" "${PLUGIN_PKG}" && \
    chmod 0755 "/out/${PLUGIN_BIN}"

FROM scratch AS runtime
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official Tier C channel sidecar plugin (UID 10002)"

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/fdbase-channel-plugin /usr/local/bin/fdbase-channel-plugin

USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-channel-plugin"]
