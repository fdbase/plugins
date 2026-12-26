# ==============================================================================
# FDBase Official ext-local-asr — Enterprise Linux GPU Container (Tier D OCI)
#   - Multi-stage build installing pinned runtime audio/pinyin dependencies
#   - Strictly non-root USER 10002:10002, zero host privilege escalation
#   - Works with read_only rootfs + 0700 tmpfs mounted at /tmp/fdbase-asr
# ==============================================================================

FROM python:3.12-slim-bookworm AS builder

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PIP_DISABLE_PIP_VERSION_CHECK=1

WORKDIR /build

COPY pyproject.toml README.md LICENSE fdbase-extension.json ./
COPY ext_local_asr ./ext_local_asr

# Optional build arg for layering enterprise `local-asr` / GPU engine wheels
# (e.g. `--build-arg EXTRA_PIP_SPEC="local-asr"` or internal wheelhouse URL).
ARG EXTRA_PIP_SPEC=""

RUN python -m venv /opt/venv && \
    /opt/venv/bin/pip install --no-cache-dir --upgrade pip && \
    /opt/venv/bin/pip install --no-cache-dir ".[gpu]" && \
    if [ -n "${EXTRA_PIP_SPEC}" ]; then \
        /opt/venv/bin/pip install --no-cache-dir ${EXTRA_PIP_SPEC}; \
    fi

FROM python:3.12-slim-bookworm AS runtime

LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-local-asr Tier D Linux GPU container (UID 10002)"

ENV PATH="/opt/venv/bin:${PATH}" \
    PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    HF_HUB_OFFLINE=1 \
    FDBASE_ASR_MODE=linux_gpu_oci \
    FDBASE_ASR_TMP_DIR=/tmp/fdbase-asr \
    FDBASE_ASR_IDLE_UNLOAD_SEC=300 \
    FDBASE_WIRE_TRANSPORT=reverse_ws \
    FDBASE_WIRE_ENDPOINT=ws://fdbase:8080/api/v1/ext/wire/ws

# Install required native audio runtime libraries (libsndfile1, ffmpeg) and
# create unprivileged UID/GID 10002 with restricted 0700 scratch/cache dirs.
RUN apt-get update && \
    apt-get install -y --no-install-recommends libsndfile1 ffmpeg && \
    rm -rf /var/lib/apt/lists/* && \
    groupadd --gid 10002 fdbase && \
    useradd --uid 10002 --gid 10002 --no-create-home --shell /usr/sbin/nologin fdbase && \
    mkdir -p /app /tmp/fdbase-asr /var/cache/fdbase-local-asr && \
    chown -R 10002:10002 /app /tmp/fdbase-asr /var/cache/fdbase-local-asr && \
    chmod 0700 /tmp/fdbase-asr

WORKDIR /app

COPY --from=builder /opt/venv /opt/venv
COPY pyproject.toml README.md LICENSE fdbase-extension.json ./
COPY ext_local_asr ./ext_local_asr

RUN chown -R 10002:10002 /app /opt/venv

USER 10002:10002

EXPOSE 18095

ENTRYPOINT ["fdbase-ext-local-asr"]
CMD ["--mode", "linux_gpu_oci", "--transport", "reverse_ws"]
