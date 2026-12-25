# ==============================================================================
# FDBase Official ext-local-asr — Enterprise Linux GPU Container (Tier D OCI)
#   - Pure Apache-2.0 thin wire v2 adapter over local_asr_core + pluggable GPU ASR
#   - Strictly non-root USER 10002:10002, zero host privilege escalation
#   - Works with read_only rootfs + 0700 tmpfs mounted at /tmp/fdbase-asr
# ==============================================================================

FROM python:3.12-slim-bookworm AS runtime

LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-local-asr Tier D Linux GPU container (UID 10002)"

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    HF_HUB_OFFLINE=1 \
    FDBASE_ASR_MODE=linux_gpu_oci \
    FDBASE_ASR_TMP_DIR=/tmp/fdbase-asr \
    FDBASE_ASR_IDLE_UNLOAD_SEC=300 \
    FDBASE_WIRE_TRANSPORT=reverse_ws \
    FDBASE_WIRE_ENDPOINT=ws://fdbase:8080/api/v1/ext/wire/ws

# Create unprivileged UID/GID 10002 and restricted 0700 scratch/cache directories.
RUN groupadd --gid 10002 fdbase && \
    useradd --uid 10002 --gid 10002 --no-create-home --shell /usr/sbin/nologin fdbase && \
    mkdir -p /app /tmp/fdbase-asr /var/cache/fdbase-local-asr && \
    chown -R 10002:10002 /app /tmp/fdbase-asr /var/cache/fdbase-local-asr && \
    chmod 0700 /tmp/fdbase-asr

WORKDIR /app

COPY pyproject.toml README.md LICENSE fdbase-extension.json ./
COPY ext_local_asr ./ext_local_asr

# Base Tier D runtime installs the pure-stdlib wire adapter with zero private PyPI deps.
# For full Linux GPU inference, layer `local-asr` (wheel/source) plus `pip install '.[gpu]'`
# and your selected GPU engine (FireRedASR2S / vLLM / PyTorch + 3D-Speaker CAM++).
RUN pip install --no-cache-dir --no-deps . && \
    chown -R 10002:10002 /app

USER 10002:10002

EXPOSE 18095

ENTRYPOINT ["fdbase-ext-local-asr"]
CMD ["--mode", "linux_gpu_oci", "--transport", "reverse_ws"]
