# ==============================================================================
# FDBase JS Connectors Runtime (Tier D Container OCI Image)
#   - Base: Debian bookworm glibc node:22-slim (NEVER Alpine musl!)
#   - Pre-installs pnpm/npm for optional package hydration
#   - Strictly runs as non-root UID/GID 10002 (fdbase-agent)
#   - Supports read-only root filesystem (--read-only) with writable volume mounts
#   - ZERO proprietary or SUL-licensed dependencies in image or lockfile
# ==============================================================================

FROM node:22-slim AS runtime

LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.title="fdbase-js-connectors" \
      org.opencontainers.image.description="FDBase Tier D Node 22 runtime for MIT Activepieces pieces and clean-room MIT community connector shim (UID 10002, Debian glibc)"

# Ensure CA certificates are present and activate pnpm in a shared read-only COREPACK_HOME
# accessible to non-root UID 10002 (prevents runtime network fetches and EACCES on --read-only).
ENV COREPACK_HOME=/usr/local/share/corepack \
    COREPACK_ENABLE_DOWNLOAD_PROMPT=0

RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates && \
    rm -rf /var/lib/apt/lists/* && \
    mkdir -p "${COREPACK_HOME}" && \
    corepack enable && \
    corepack prepare pnpm@10.6.5 --activate && \
    chmod -R a+rX "${COREPACK_HOME}"

# Create non-root UID/GID 10002 user (fdbase-agent) and runtime/offline cache paths.
RUN groupadd --gid 10002 fdbase-agent && \
    useradd --uid 10002 --gid 10002 --home-dir /var/lib/fdbase-js-connectors --shell /usr/sbin/nologin --no-create-home fdbase-agent && \
    mkdir -p /opt/fdbase-js-connectors \
             /var/lib/fdbase-js-connectors/packages \
             /var/lib/fdbase-js-connectors/tmp \
             /var/cache/fdbase-js-connectors/npm \
             /var/cache/fdbase-js-connectors/pnpm && \
    chown -R 10002:10002 /var/lib/fdbase-js-connectors /var/cache/fdbase-js-connectors && \
    chmod 0750 /var/lib/fdbase-js-connectors \
               /var/lib/fdbase-js-connectors/packages \
               /var/lib/fdbase-js-connectors/tmp \
               /var/cache/fdbase-js-connectors \
               /var/cache/fdbase-js-connectors/npm \
               /var/cache/fdbase-js-connectors/pnpm

WORKDIR /opt/fdbase-js-connectors

COPY package.json tsconfig.json ./
COPY src ./src
COPY fdbase-extension.json /etc/fdbase/fdbase-extension.json
COPY LICENSE /usr/share/doc/fdbase-js-connectors/LICENSE
COPY THIRD_PARTY_NOTICES.md /usr/share/doc/fdbase-js-connectors/THIRD_PARTY_NOTICES.md

RUN chmod -R a+rX /opt/fdbase-js-connectors /etc/fdbase /usr/share/doc/fdbase-js-connectors

ENV NODE_ENV=production \
    HOME=/var/lib/fdbase-js-connectors \
    TMPDIR=/var/lib/fdbase-js-connectors/tmp \
    NPM_CONFIG_CACHE=/var/cache/fdbase-js-connectors/npm \
    PNPM_HOME=/var/cache/fdbase-js-connectors/pnpm \
    FDBASE_JS_DATA_DIR=/var/lib/fdbase-js-connectors \
    FDBASE_JS_OFFLINE_CACHE_DIR=/var/cache/fdbase-js-connectors \
    FDBASE_JS_HTTP_LISTEN=0.0.0.0:8092 \
    FDBASE_WIRE_TRANSPORT=reverse_ws \
    FDBASE_WIRE_ENDPOINT=ws://127.0.0.1:8080/api/v1/ext/wire/ws \
    HTTP_PROXY="" \
    HTTPS_PROXY="" \
    NO_PROXY=""

USER 10002:10002
WORKDIR /var/lib/fdbase-js-connectors

EXPOSE 8092
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["node", "-e", "fetch('http://127.0.0.1:8092/healthz').then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))"]

ENTRYPOINT ["node", "/opt/fdbase-js-connectors/src/index.ts"]
