"""Configuration for FDBase ext-local-asr plugin (Apache-2.0)."""

from __future__ import annotations

import os
from dataclasses import dataclass

from .security import derive_origin_from_endpoint

DEFAULT_PLUGIN_SLUG = "ext-local-asr"
DEFAULT_PLUGIN_VERSION = "0.9.0"
DEFAULT_WIRE_ENDPOINT = "ws://127.0.0.1:8080/api/v1/ext/wire/ws"
DEFAULT_MAX_AUDIO_BYTES = 512 * 1024 * 1024  # 512 MiB
DEFAULT_MAX_FRAME_BYTES = 16 * 1024 * 1024   # 16 MiB (matches wire.DefaultMaxFrameBytes)
DEFAULT_MAX_CONCURRENT_RPCS = 4
DEFAULT_MAX_CONCURRENT_DOWNLOADS = 2


@dataclass
class PluginConfig:
    """Runtime configuration for ext-local-asr."""

    slug: str = DEFAULT_PLUGIN_SLUG
    version: str = DEFAULT_PLUGIN_VERSION
    transport: str = "reverse_ws"  # "reverse_ws" | "unix_socket" | "streamable_http"
    endpoint: str = DEFAULT_WIRE_ENDPOINT
    socket_path: str = ""
    internal_url: str = ""
    plugin_token: str = ""
    allowed_host_origins: tuple[str, ...] = ()

    deployment_mode: str = "auto"  # "auto" | "mac_sidecar" | "linux_gpu_oci"
    asr_model: str = "Qwen3-ASR-1.7B-8bit"
    linux_gpu_engine: str = "firered_asr2s"  # "firered_asr2s" | "qwen3_asr_vllm" | "qwen3_asr_pytorch"
    diarizer_engine: str = "auto"  # "auto" | "senko_coreml" | "speaker3d_campp"
    idle_unload_sec: float = 0.0
    batch_size: int = 8

    max_audio_bytes: int = DEFAULT_MAX_AUDIO_BYTES
    max_frame_bytes: int = DEFAULT_MAX_FRAME_BYTES
    max_concurrent_rpcs: int = DEFAULT_MAX_CONCURRENT_RPCS
    max_concurrent_downloads: int = DEFAULT_MAX_CONCURRENT_DOWNLOADS
    temp_base_dir: str | None = None

    heartbeat_interval_sec: float = 15.0
    handshake_timeout_sec: float = 10.0
    ticket_timeout_sec: float = 120.0
    reconnect: bool = True
    reconnect_initial_sec: float = 0.5
    reconnect_max_sec: float = 15.0

    enable_http_compat: bool = False
    http_listen_addr: str = "127.0.0.1:18095"
    http_compat_api_token: str = ""

    def effective_allowed_origins(self) -> tuple[str, ...]:
        """Return explicit authorized origins, or derive from FDBASE_INTERNAL_URL / wire endpoint."""
        cleaned = tuple(o.strip().rstrip("/") for o in self.allowed_host_origins if o and o.strip())
        if cleaned:
            return cleaned
        internal = (self.internal_url or os.environ.get("FDBASE_INTERNAL_URL") or "").strip()
        if internal:
            return (derive_origin_from_endpoint(internal),)
        ep = (self.endpoint or "").strip()
        if ep and ep.lower().startswith(("http://", "https://", "ws://", "wss://")):
            return (derive_origin_from_endpoint(ep),)
        return ()

    @classmethod
    def from_env(cls) -> PluginConfig:
        """Load plugin configuration from standard FDBASE_* environment variables."""
        raw_origins = os.environ.get("FDBASE_ALLOWED_HOST_ORIGINS", "")
        origins = tuple(item.strip() for item in raw_origins.split(",") if item.strip())

        def _env_bool(name: str, default: bool = False) -> bool:
            val = os.environ.get(name)
            if val is None:
                return default
            return val.strip().lower() in ("1", "true", "yes", "on")

        return cls(
            slug=os.environ.get("FDBASE_PLUGIN_SLUG", DEFAULT_PLUGIN_SLUG).strip() or DEFAULT_PLUGIN_SLUG,
            transport=os.environ.get("FDBASE_WIRE_TRANSPORT", "reverse_ws").strip() or "reverse_ws",
            endpoint=os.environ.get("FDBASE_WIRE_ENDPOINT", DEFAULT_WIRE_ENDPOINT).strip() or DEFAULT_WIRE_ENDPOINT,
            socket_path=os.environ.get("FDBASE_WIRE_SOCKET", "").strip(),
            internal_url=os.environ.get("FDBASE_INTERNAL_URL", "").strip(),
            plugin_token=os.environ.get("FDBASE_PLUGIN_TOKEN", "").strip(),
            allowed_host_origins=origins,
            deployment_mode=os.environ.get("FDBASE_ASR_MODE", "auto").strip() or "auto",
            asr_model=os.environ.get("FDBASE_ASR_MODEL", "Qwen3-ASR-1.7B-8bit").strip() or "Qwen3-ASR-1.7B-8bit",
            linux_gpu_engine=os.environ.get("FDBASE_ASR_LINUX_ENGINE", "firered_asr2s").strip() or "firered_asr2s",
            diarizer_engine=os.environ.get("FDBASE_ASR_DIARIZER", "auto").strip() or "auto",
            idle_unload_sec=max(0.0, float(os.environ.get("FDBASE_ASR_IDLE_UNLOAD_SEC", "0"))),
            batch_size=max(1, min(32, int(os.environ.get("FDBASE_ASR_BATCH_SIZE", "8")))),
            max_audio_bytes=max(1024 * 1024, int(os.environ.get("FDBASE_ASR_MAX_AUDIO_BYTES", str(DEFAULT_MAX_AUDIO_BYTES)))),
            max_concurrent_rpcs=max(1, int(os.environ.get("FDBASE_ASR_MAX_CONCURRENT_RPCS", str(DEFAULT_MAX_CONCURRENT_RPCS)))),
            max_concurrent_downloads=max(
                1, int(os.environ.get("FDBASE_ASR_MAX_CONCURRENT_DOWNLOADS", str(DEFAULT_MAX_CONCURRENT_DOWNLOADS)))
            ),
            temp_base_dir=os.environ.get("FDBASE_ASR_TMP_DIR") or None,
            heartbeat_interval_sec=max(1.0, float(os.environ.get("FDBASE_WIRE_HEARTBEAT_SEC", "15"))),
            enable_http_compat=_env_bool("FDBASE_ASR_ENABLE_HTTP_COMPAT", False),
            http_listen_addr=os.environ.get("FDBASE_ASR_HTTP_LISTEN", "127.0.0.1:18095").strip() or "127.0.0.1:18095",
            http_compat_api_token=os.environ.get("FDBASE_ASR_HTTP_API_TOKEN", "").strip(),
        )
