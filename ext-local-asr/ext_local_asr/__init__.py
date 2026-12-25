"""FDBase official ext-local-asr sidecar/container plugin (Apache-2.0)."""

from __future__ import annotations

__version__ = "0.9.0"

from .backends import (
    BackendUnavailableError,
    DualFormASRRuntime,
    LinuxGPUASRBackend,
    Speaker3DCAMPPDiarizerBackend,
    resolve_deployment_mode,
)
from .config import PluginConfig
from .http_compat import LocalHTTPCompatServer
from .security import SSRFBlockedError, TicketFetchError, derive_origin_from_endpoint, validate_ticket_url
from .wire_protocol import ExtLocalASRDispatcher
from .wire_transport import WireV2Client

__all__ = [
    "__version__",
    "BackendUnavailableError",
    "DualFormASRRuntime",
    "ExtLocalASRDispatcher",
    "LinuxGPUASRBackend",
    "LocalHTTPCompatServer",
    "PluginConfig",
    "SSRFBlockedError",
    "Speaker3DCAMPPDiarizerBackend",
    "TicketFetchError",
    "WireV2Client",
    "derive_origin_from_endpoint",
    "resolve_deployment_mode",
    "validate_ticket_url",
]
