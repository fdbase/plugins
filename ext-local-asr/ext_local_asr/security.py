"""SSRF-safe scoped-ticket audio streaming and ephemeral 0700 cleanup (Apache-2.0)."""

from __future__ import annotations

import contextlib
import ipaddress
import os
import pathlib
import re
import shutil
import socket
import tempfile
import threading
import urllib.error
import urllib.parse
import urllib.request
from typing import Iterator, Sequence

VFS_STREAM_PREFIX = "/api/v1/ext/vfs-stream/"
_CHUNK_SIZE = 64 * 1024  # 64 KiB streaming copy chunks
DEFAULT_MAX_CONCURRENT_DOWNLOADS = 2
_DEFAULT_DOWNLOAD_SEMAPHORE = threading.Semaphore(DEFAULT_MAX_CONCURRENT_DOWNLOADS)
_AWS_METADATA_V6 = ipaddress.IPv6Address("fd00:ec2::254")
_ALIBABA_METADATA_V4 = ipaddress.IPv4Address("100.100.100.200")
_FORBIDDEN_META_HOSTS = frozenset(
    {
        "metadata.google.internal",
        "metadata.goog",
        "instance-data",
    }
)
_ALLOWED_AUDIO_EXTENSIONS = frozenset(
    {".ogg", ".opus", ".wav", ".mp3", ".m4a", ".flac", ".webm", ".mp4", ".aac", ".pcm", ".caf"}
)
_MIME_TO_EXT = {
    "audio/ogg": ".ogg",
    "audio/opus": ".opus",
    "audio/wav": ".wav",
    "audio/x-wav": ".wav",
    "audio/wave": ".wav",
    "audio/mpeg": ".mp3",
    "audio/mp3": ".mp3",
    "audio/mp4": ".m4a",
    "audio/m4a": ".m4a",
    "audio/x-m4a": ".m4a",
    "audio/flac": ".flac",
    "audio/webm": ".webm",
    "video/mp4": ".mp4",
    "video/webm": ".webm",
}

_RE_AUTH_SECRET = re.compile(r"(?i)(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]+")
_RE_QUERY_SECRET = re.compile(r"(?i)([?&](?:token|access_token|secret|key|sig|signature|ticket)=)[^&\s\"'<>]+")
_RE_URL_USERINFO = re.compile(r"(?i)(https?://)([^/\s@]+)@")


class SSRFBlockedError(ValueError):
    """Raised when a ticket URL fails host-origin, path, metadata, or redirect validation."""


class TicketFetchError(RuntimeError):
    """Raised when streaming an authorized audio ticket fails or exceeds size caps."""


class RequestCanceledError(RuntimeError):
    """Raised when an in-flight audio ticket download or RPC is canceled via rpc.cancel."""


def scrub_secrets(msg: str, *secrets: str) -> str:
    """Redact bearer tokens, explicit secrets, query tickets, and URL credentials."""
    out = str(msg).strip()
    for secret in secrets:
        s = (secret or "").strip()
        if len(s) >= 4:
            out = out.replace(s, "[REDACTED]")
    out = _RE_AUTH_SECRET.sub("[REDACTED]", out)
    out = _RE_QUERY_SECRET.sub(r"\1[REDACTED]", out)
    out = _RE_URL_USERINFO.sub(r"\1[REDACTED]@", out)
    if len(out) > 512:
        out = out[:512] + "..."
    return out


def _normalize_origin_tuple(raw_url: str) -> tuple[str, str, int]:
    parsed = urllib.parse.urlsplit(raw_url.strip())
    scheme = parsed.scheme.lower()
    if scheme == "ws":
        scheme = "http"
    elif scheme == "wss":
        scheme = "https"
    if scheme not in ("http", "https"):
        raise SSRFBlockedError(f"unsupported URL scheme {parsed.scheme!r}")
    if parsed.username is not None or parsed.password is not None:
        raise SSRFBlockedError("URL must not contain embedded credentials")
    host = (parsed.hostname or "").lower().rstrip(".")
    if not host:
        raise SSRFBlockedError("URL missing hostname")
    try:
        port = parsed.port
    except ValueError as exc:
        raise SSRFBlockedError(f"invalid port in URL: {exc}") from exc
    if port is None:
        port = 443 if scheme == "https" else 80
    return scheme, host, port


def derive_origin_from_endpoint(endpoint_url: str) -> str:
    """Derive canonical http(s) origin from an FDBase wire endpoint (ws/wss/http/https)."""
    scheme, host, port = _normalize_origin_tuple(endpoint_url)
    host_fmt = f"[{host}]" if ":" in host else host
    default_port = 443 if scheme == "https" else 80
    if port == default_port:
        return f"{scheme}://{host_fmt}"
    return f"{scheme}://{host_fmt}:{port}"


def _check_not_forbidden_ip(ip: ipaddress.IPv4Address | ipaddress.IPv6Address) -> None:
    if isinstance(ip, ipaddress.IPv6Address) and ip.ipv4_mapped is not None:
        ip = ip.ipv4_mapped
    if (
        ip.is_link_local
        or ip.is_multicast
        or ip.is_unspecified
        or ip == _AWS_METADATA_V6
        or ip == _ALIBABA_METADATA_V4
    ):
        raise SSRFBlockedError(f"SSRF blocked: forbidden target IP {ip}")


def _check_not_forbidden_host_or_ip(
    host: str,
    *,
    port: int = 80,
    resolve_dns: bool = False,
    strict_dns: bool = False,
) -> None:
    if host in _FORBIDDEN_META_HOSTS:
        raise SSRFBlockedError(f"SSRF blocked: forbidden metadata host {host!r}")
    try:
        ip = ipaddress.ip_address(host)
    except ValueError:
        if not resolve_dns:
            return
        try:
            infos = socket.getaddrinfo(host, port, type=socket.SOCK_STREAM)
        except OSError as exc:
            if strict_dns:
                raise TicketFetchError(f"DNS resolution failed for host {host!r}: {exc}") from exc
            return
        if not infos and strict_dns:
            raise SSRFBlockedError(f"SSRF blocked: host {host!r} resolved to no IP addresses")
        for _fam, _stype, _proto, _canon, sockaddr in infos:
            raw_ip = str(sockaddr[0]).split("%", 1)[0]
            try:
                resolved_ip = ipaddress.ip_address(raw_ip)
            except ValueError:
                continue
            _check_not_forbidden_ip(resolved_ip)
        return
    _check_not_forbidden_ip(ip)


def _validate_vfs_stream_path(raw_path: str) -> None:
    if not raw_path or "\\" in raw_path or any(ord(c) <= 0x20 or ord(c) >= 0x7F for c in raw_path):
        raise SSRFBlockedError("SSRF blocked: invalid characters in ticket path")
    lowered = raw_path.lower()
    if "%2e" in lowered or "%5c" in lowered or "%00" in lowered:
        raise SSRFBlockedError("SSRF blocked: encoded path traversal forbidden")
    if not raw_path.startswith(VFS_STREAM_PREFIX):
        raise SSRFBlockedError(f"SSRF blocked: ticket path must start with {VFS_STREAM_PREFIX}")
    tail = raw_path[len(VFS_STREAM_PREFIX) :]
    if not tail or tail.startswith("/") or ".." in raw_path.split("/"):
        raise SSRFBlockedError("SSRF blocked: invalid or traversed vfs-stream ticket path")


def validate_ticket_url(raw_url: str, allowed_origins: Sequence[str]) -> str:
    """Validate audio_ticket_url strictly against authorized FDBase host origins (anti-SSRF).

    Supports both absolute URLs (whose origin must exactly match one of allowed_origins)
    and relative `/api/v1/ext/vfs-stream/{ticket}` paths (resolved against allowed_origins[0]).
    """
    text = (raw_url or "").strip()
    if not text:
        raise SSRFBlockedError("audio_ticket_url is required")
    if not allowed_origins:
        raise SSRFBlockedError("SSRF blocked: no authorized FDBase host origins configured")

    normalized_allowed: list[tuple[str, str, int]] = []
    primary_origin_str = ""
    for idx, origin in enumerate(allowed_origins):
        tup = _normalize_origin_tuple(origin)
        _check_not_forbidden_host_or_ip(tup[1], port=tup[2], resolve_dns=True, strict_dns=False)
        normalized_allowed.append(tup)
        if idx == 0:
            primary_origin_str = derive_origin_from_endpoint(origin)

    # Allow clean same-origin relative path `/api/v1/ext/vfs-stream/{ticket}`
    if text.startswith("/"):
        if text.startswith("//"):
            raise SSRFBlockedError("SSRF blocked: protocol-relative ticket URL is forbidden")
        parsed_rel = urllib.parse.urlsplit(text)
        _validate_vfs_stream_path(parsed_rel.path)
        resolved = primary_origin_str + parsed_rel.path
        if parsed_rel.query:
            resolved += "?" + parsed_rel.query
        return resolved

    parsed = urllib.parse.urlsplit(text)
    origin_tuple = _normalize_origin_tuple(text)
    _check_not_forbidden_host_or_ip(origin_tuple[1], port=origin_tuple[2], resolve_dns=True, strict_dns=False)

    if origin_tuple not in normalized_allowed:
        raise SSRFBlockedError(
            f"SSRF blocked: ticket origin {origin_tuple[0]}://{origin_tuple[1]}:{origin_tuple[2]} "
            "is not in authorized FDBase host origins"
        )

    _validate_vfs_stream_path(parsed.path)
    return text


def _pick_safe_extension(filename_hint: str | None, mime_type: str | None) -> str:
    if filename_hint:
        suffix = pathlib.Path(filename_hint.strip()).suffix.lower()
        if suffix in _ALLOWED_AUDIO_EXTENSIONS:
            return suffix
    if mime_type:
        base_mime = mime_type.split(";", 1)[0].strip().lower()
        if base_mime in _MIME_TO_EXT:
            return _MIME_TO_EXT[base_mime]
    return ".bin"


class _NoRedirectHandler(urllib.request.HTTPRedirectHandler):
    """Unconditionally reject HTTP 3xx redirects to prevent redirect-based SSRF."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise SSRFBlockedError(f"SSRF blocked: HTTP redirect ({code}) is forbidden for audio ticket fetches")


@contextlib.contextmanager
def stream_ticket_to_temp_file(
    ticket_url: str,
    *,
    allowed_origins: Sequence[str],
    plugin_token: str = "",
    max_bytes: int = 512 * 1024 * 1024,
    timeout_sec: float = 120.0,
    filename_hint: str | None = None,
    mime_type: str | None = None,
    temp_base_dir: str | None = None,
    download_semaphore: threading.Semaphore | None = None,
    cancel_event: threading.Event | None = None,
) -> Iterator[pathlib.Path]:
    """Stream an authorized scoped-ticket audio file into an ephemeral 0700 temp dir.

    - Strictly enforces origin pinning, DNS-rebinding/metadata IP checks, and no-proxy
      (`ProxyHandler({})`) so `X-FDBase-Plugin-Token` never leaks to ambient proxies.
    - Bounds concurrent `/tmp` downloads with a `threading.Semaphore`.
    - Always deletes the temporary audio file and parent 0700 directory in `finally`,
      including on HTTP errors, cancellation, size cap violations, or downstream ASR exceptions.
    """
    if cancel_event is not None and cancel_event.is_set():
        raise RequestCanceledError("request canceled before audio download")

    effective_origins = tuple(allowed_origins)
    if not effective_origins:
        env_internal = (os.environ.get("FDBASE_INTERNAL_URL") or "").strip()
        if env_internal:
            effective_origins = (derive_origin_from_endpoint(env_internal),)

    validated_url = validate_ticket_url(ticket_url, effective_origins)
    _scheme, target_host, target_port = _normalize_origin_tuple(validated_url)
    # Re-verify resolved target IPs right before dialing (DNS rebinding & metadata guard).
    _check_not_forbidden_host_or_ip(target_host, port=target_port, resolve_dns=True, strict_dns=True)

    ext = _pick_safe_extension(filename_hint, mime_type)

    sem = download_semaphore if download_semaphore is not None else _DEFAULT_DOWNLOAD_SEMAPHORE
    acquired = False
    while not acquired:
        if cancel_event is not None and cancel_event.is_set():
            raise RequestCanceledError("request canceled while waiting for download slot")
        if cancel_event is not None:
            acquired = sem.acquire(timeout=0.05)
        else:
            acquired = sem.acquire()

    tmp_dir: pathlib.Path | None = None
    try:
        if cancel_event is not None and cancel_event.is_set():
            raise RequestCanceledError("request canceled before audio download")

        if temp_base_dir:
            os.makedirs(temp_base_dir, mode=0o700, exist_ok=True)
        tmp_dir = pathlib.Path(tempfile.mkdtemp(prefix="fdbase-asr-", dir=temp_base_dir))
        os.chmod(tmp_dir, 0o700)
        tmp_file = tmp_dir / f"audio{ext}"

        headers = {"Accept": "application/octet-stream, audio/*;q=0.9"}
        tok = (plugin_token or "").strip()
        if tok:
            headers["X-FDBase-Plugin-Token"] = tok
            headers["Authorization"] = f"Bearer {tok}"

        req = urllib.request.Request(validated_url, headers=headers, method="GET")
        # ProxyHandler({}) unconditionally disables ambient HTTP_PROXY/HTTPS_PROXY
        # so X-FDBase-Plugin-Token cannot be exfiltrated via proxy env vars.
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirectHandler())
        try:
            resp = opener.open(req, timeout=timeout_sec)
        except SSRFBlockedError:
            raise
        except urllib.error.HTTPError as exc:
            raise TicketFetchError(f"audio ticket GET failed with HTTP {exc.code}") from exc
        except urllib.error.URLError as exc:
            raise TicketFetchError(
                f"audio ticket GET failed: {scrub_secrets(str(exc.reason), tok)}"
            ) from exc

        with resp:
            status = getattr(resp, "status", 200)
            if status < 200 or status >= 300:
                raise TicketFetchError(f"audio ticket GET returned HTTP {status}")

            written = 0
            fd = os.open(str(tmp_file), os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            try:
                with os.fdopen(fd, "wb") as fh:
                    while True:
                        if cancel_event is not None and cancel_event.is_set():
                            raise RequestCanceledError("request canceled during audio download")
                        chunk = resp.read(_CHUNK_SIZE)
                        if not chunk:
                            break
                        written += len(chunk)
                        if written > max_bytes:
                            raise TicketFetchError(
                                f"audio ticket stream exceeds max allowed size ({max_bytes} bytes)"
                            )
                        fh.write(chunk)
            except BaseException:
                with contextlib.suppress(OSError):
                    tmp_file.unlink(missing_ok=True)
                raise

        yield tmp_file
    finally:
        if tmp_dir is not None:
            shutil.rmtree(tmp_dir, ignore_errors=True)
        sem.release()
