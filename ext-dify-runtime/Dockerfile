# ==============================================================================
# FDBase Dify Plugin Runtime (Tier D Container OCI Image)
#   - Stage 1: Static CGO_ENABLED=0 Go binary on golang:1.26-bookworm
#   - Stage 2: Debian glibc python:3.12-slim (NEVER Alpine musl!) with uv
#   - Strictly runs as non-root UID/GID 10002 (fdbase-agent)
# ==============================================================================

FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS builder
WORKDIR /src
ENV GOPROXY=https://proxy.golang.org,direct

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.1.0

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-dify-runtime ./cmd/fdbase-dify-runtime && \
    chmod 0755 /out/fdbase-dify-runtime

# Stage 2: glibc python:3.12-slim runtime (ensures manylinux binary wheels work cleanly)
FROM python:3.12-slim-bookworm AS runtime

LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.title="fdbase-dify-runtime" \
      org.opencontainers.image.description="FDBase Tier D Python 3.12 runtime for .difypkg packages (UID 10002, glibc)"

# Install CA certificates and uv without leaving package manager caches behind.
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates curl && \
    pip install --no-cache-dir --upgrade "uv>=0.6,<1.0" && \
    apt-get purge -y --auto-remove curl && \
    rm -rf /var/lib/apt/lists/*

# Create non-root UID/GID 10002 user (fdbase-agent) and writable runtime/cache paths.
RUN groupadd --gid 10002 fdbase-agent && \
    useradd --uid 10002 --gid 10002 --home-dir /var/lib/fdbase-dify --shell /usr/sbin/nologin --no-create-home fdbase-agent && \
    mkdir -p /var/lib/fdbase-dify/plugins /var/lib/fdbase-dify/uv-cache /var/cache/fdbase-wheels && \
    chown -R 10002:10002 /var/lib/fdbase-dify /var/cache/fdbase-wheels && \
    chmod 0750 /var/lib/fdbase-dify /var/lib/fdbase-dify/plugins /var/lib/fdbase-dify/uv-cache /var/cache/fdbase-wheels

COPY --from=builder /out/fdbase-dify-runtime /usr/local/bin/fdbase-dify-runtime
COPY fdbase-extension.json /etc/fdbase/fdbase-extension.json
COPY LICENSE /usr/share/doc/fdbase-dify-runtime/LICENSE
COPY THIRD_PARTY_NOTICES.md /usr/share/doc/fdbase-dify-runtime/THIRD_PARTY_NOTICES.md

# Optional air-gapped offline wheelhouse directory (e.g. /var/cache/fdbase-wheels).
# Leave empty at build time for online mode, or pass --build-arg FDBASE_DIFY_WHEELHOUSE_DIR=/var/cache/fdbase-wheels
# (or override at runtime via -e FDBASE_DIFY_WHEELHOUSE_DIR=/var/cache/fdbase-wheels).
ARG FDBASE_DIFY_WHEELHOUSE_DIR=""

ENV HOME=/var/lib/fdbase-dify \
    UV_CACHE_DIR=/var/lib/fdbase-dify/uv-cache \
    FDBASE_DIFY_DATA_DIR=/var/lib/fdbase-dify \
    FDBASE_DIFY_WHEELHOUSE_DIR="${FDBASE_DIFY_WHEELHOUSE_DIR}" \
    FDBASE_DIFY_HTTP_PROXY="" \
    FDBASE_DIFY_HTTPS_PROXY="" \
    FDBASE_DIFY_NO_PROXY="localhost,127.0.0.1" \
    PYTHONUNBUFFERED=1 \
    PYTHONDONTWRITEBYTECODE=1

USER 10002:10002
WORKDIR /var/lib/fdbase-dify

EXPOSE 8091
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["python3", "-c", "import urllib.request; urllib.request.urlopen('http://127.0.0.1:8091/healthz', timeout=3)"]

ENTRYPOINT ["/usr/local/bin/fdbase-dify-runtime"]
