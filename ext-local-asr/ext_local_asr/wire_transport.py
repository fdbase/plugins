"""Stdlib-only FDBase ext/wire v2 transports (Reverse WS + UDS + Streamable HTTP) & Client.

Implements RFC 6455 client framing, 4-byte big-endian Unix Domain Socket framing,
and SSE/POST/DELETE Streamable HTTP matching `server/internal/ext/wire/{ws,uds,http_stream,hub}.go`
with zero external runtime dependencies.

Apache-2.0 License.
"""

from __future__ import annotations

import base64
import concurrent.futures
import contextlib
import hashlib
import http.client
import json
import logging
import os
import queue
import socket
import ssl
import struct
import threading
import time
import urllib.parse
from typing import Any, Protocol

from .config import DEFAULT_MAX_FRAME_BYTES, PluginConfig
from .wire_protocol import (
    CODE_PARSE_ERROR,
    HEADER_PLUGIN_TOKEN,
    HEADER_WIRE_SESSION,
    JSONRPC_VERSION,
    METHOD_PLUGIN_HEALTH,
    METHOD_PLUGIN_REGISTER,
    METHOD_RPC_CANCEL,
    ExtLocalASRDispatcher,
    build_register_params,
)

logger = logging.getLogger("ext_local_asr.wire")

_WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"


def _xor_ws_mask(payload: bytes, mask: bytes) -> bytes:
    """Fast stdlib XOR masking for RFC 6455 frames without per-byte Python loops."""
    n = len(payload)
    if n == 0:
        return b""
    repeated = (mask * ((n + 3) // 4))[:n]
    return (int.from_bytes(payload, "big") ^ int.from_bytes(repeated, "big")).to_bytes(n, "big")


class WireTransportError(RuntimeError):
    """Raised on wire v2 transport handshake or framing errors."""


class WireTransport(Protocol):
    def read_frame(self) -> bytes | None: ...
    def write_frame(self, payload: bytes) -> None: ...
    def close(self) -> None: ...


class ReverseWSTransport:
    """Minimal, spec-compliant RFC 6455 Reverse WebSocket client using Python stdlib."""

    def __init__(
        self,
        endpoint_url: str,
        plugin_token: str = "",
        *,
        max_frame_bytes: int = DEFAULT_MAX_FRAME_BYTES,
        connect_timeout: float = 10.0,
    ) -> None:
        self.endpoint_url = endpoint_url
        self.plugin_token = (plugin_token or "").strip()
        self.max_frame_bytes = max_frame_bytes
        self._sock: socket.socket | ssl.SSLSocket | None = None
        self._buf = bytearray()
        self._write_lock = threading.Lock()
        self._closed = threading.Event()
        self._connect(connect_timeout)

    def _connect(self, timeout: float) -> None:
        parsed = urllib.parse.urlsplit(self.endpoint_url)
        scheme = parsed.scheme.lower()
        if scheme not in ("ws", "wss"):
            raise WireTransportError(f"reverse_ws requires ws:// or wss:// endpoint, got {self.endpoint_url!r}")
        host = parsed.hostname
        if not host:
            raise WireTransportError("reverse_ws endpoint missing hostname")
        port = parsed.port or (443 if scheme == "wss" else 80)
        path = parsed.path or "/"
        if parsed.query:
            path = f"{path}?{parsed.query}"

        raw_sock = socket.create_connection((host, port), timeout=timeout)
        if scheme == "wss":
            ctx = ssl.create_default_context()
            sock: socket.socket | ssl.SSLSocket = ctx.wrap_socket(raw_sock, server_hostname=host)
        else:
            sock = raw_sock
        sock.settimeout(timeout)

        ws_key = base64.b64encode(os.urandom(16)).decode("ascii")
        host_header = f"[{host}]" if ":" in host else host
        if (scheme == "ws" and port != 80) or (scheme == "wss" and port != 443):
            host_header = f"{host_header}:{port}"

        # Non-browser plugin clients omit Origin (matching wire/ws.go CSWSH policy).
        lines = [
            f"GET {path} HTTP/1.1",
            f"Host: {host_header}",
            "Upgrade: websocket",
            "Connection: Upgrade",
            f"Sec-WebSocket-Key: {ws_key}",
            "Sec-WebSocket-Version: 13",
        ]
        if self.plugin_token:
            lines.append(f"{HEADER_PLUGIN_TOKEN}: {self.plugin_token}")
            lines.append(f"Authorization: Bearer {self.plugin_token}")
        req_bytes = ("\r\n".join(lines) + "\r\n\r\n").encode("ascii")
        sock.sendall(req_bytes)

        header_buf = bytearray()
        while b"\r\n\r\n" not in header_buf:
            chunk = sock.recv(4096)
            if not chunk:
                sock.close()
                raise WireTransportError("unexpected EOF during WebSocket upgrade")
            header_buf.extend(chunk)
            if len(header_buf) > 65536:
                sock.close()
                raise WireTransportError("WebSocket upgrade response headers too large")

        head_end = header_buf.index(b"\r\n\r\n")
        head_raw = bytes(header_buf[:head_end]).decode("iso-8859-1")
        self._buf = bytearray(header_buf[head_end + 4 :])

        head_lines = head_raw.split("\r\n")
        if not head_lines or " 101 " not in head_lines[0]:
            sock.close()
            raise WireTransportError(f"WebSocket upgrade rejected: {head_lines[0] if head_lines else 'empty'}")

        resp_headers: dict[str, str] = {}
        for line in head_lines[1:]:
            if ":" in line:
                k, v = line.split(":", 1)
                resp_headers[k.strip().lower()] = v.strip()

        expected_accept = base64.b64encode(hashlib.sha1((ws_key + _WS_GUID).encode("ascii")).digest()).decode("ascii")
        if resp_headers.get("sec-websocket-accept") != expected_accept:
            sock.close()
            raise WireTransportError("WebSocket upgrade Sec-WebSocket-Accept mismatch")

        sock.settimeout(0.5)
        self._sock = sock

    def _recv_exact(self, n: int) -> bytes:
        assert self._sock is not None
        while len(self._buf) < n:
            if self._closed.is_set():
                raise EOFError("transport closed")
            try:
                chunk = self._sock.recv(max(4096, n - len(self._buf)))
            except socket.timeout:
                continue
            if not chunk:
                raise EOFError("websocket peer closed connection")
            self._buf.extend(chunk)
        out = bytes(self._buf[:n])
        del self._buf[:n]
        return out

    def _send_ws_frame(self, opcode: int, payload: bytes) -> None:
        if self._closed.is_set() or self._sock is None:
            raise WireTransportError("websocket transport is closed")
        n = len(payload)
        if n > self.max_frame_bytes:
            raise WireTransportError(f"frame exceeds max_frame_bytes ({n} > {self.max_frame_bytes})")

        mask = os.urandom(4)
        hdr = bytearray([0x80 | (opcode & 0x0F)])
        if n < 126:
            hdr.append(0x80 | n)
        elif n < 65536:
            hdr.append(0x80 | 126)
            hdr.extend(struct.pack("!H", n))
        else:
            hdr.append(0x80 | 127)
            hdr.extend(struct.pack("!Q", n))
        hdr.extend(mask)

        masked = _xor_ws_mask(payload, mask)
        with self._write_lock:
            if self._sock is None:
                raise WireTransportError("websocket transport is closed")
            self._sock.sendall(bytes(hdr) + masked)

    def write_frame(self, payload: bytes) -> None:
        self._send_ws_frame(0x1, payload)

    def read_frame(self) -> bytes | None:
        fragments: list[bytes] = []
        total_len = 0
        while not self._closed.is_set():
            try:
                b1, b2 = self._recv_exact(2)
            except (EOFError, OSError):
                return None

            fin = (b1 & 0x80) != 0
            opcode = b1 & 0x0F
            masked = (b2 & 0x80) != 0
            length = b2 & 0x7F
            if length == 126:
                (length,) = struct.unpack("!H", self._recv_exact(2))
            elif length == 127:
                (length,) = struct.unpack("!Q", self._recv_exact(8))

            if length > self.max_frame_bytes:
                self.close()
                raise WireTransportError(f"inbound frame exceeds max_frame_bytes ({length} > {self.max_frame_bytes})")

            mask = self._recv_exact(4) if masked else b""
            raw_payload = self._recv_exact(length) if length else b""
            if masked:
                payload = _xor_ws_mask(raw_payload, mask)
            else:
                payload = raw_payload

            if opcode == 0x9:  # Ping -> reply Pong
                with contextlib.suppress(Exception):
                    self._send_ws_frame(0xA, payload)
                continue
            if opcode == 0xA:  # Pong
                continue
            if opcode == 0x8:  # Close
                with contextlib.suppress(Exception):
                    self._send_ws_frame(0x8, b"")
                self.close()
                return None

            if opcode in (0x0, 0x1, 0x2):
                total_len += len(payload)
                if total_len > self.max_frame_bytes:
                    self.close()
                    raise WireTransportError("fragmented WebSocket frame exceeds max_frame_bytes")
                fragments.append(payload)
                if fin:
                    return b"".join(fragments)
        return None

    def close(self) -> None:
        if self._closed.is_set():
            return
        with contextlib.suppress(Exception):
            if self._sock is not None:
                self._send_ws_frame(0x8, b"")
        self._closed.set()
        with self._write_lock:
            sock = self._sock
            self._sock = None
        if sock is not None:
            with contextlib.suppress(OSError):
                sock.shutdown(socket.SHUT_RDWR)
            with contextlib.suppress(OSError):
                sock.close()


class StreamableHTTPTransport:
    """Full-duplex FDBase ext/wire v2 Streamable HTTP transport (SSE GET + POST + DELETE)."""

    def __init__(
        self,
        endpoint_url: str,
        plugin_token: str = "",
        *,
        max_frame_bytes: int = DEFAULT_MAX_FRAME_BYTES,
        connect_timeout: float = 10.0,
    ) -> None:
        self.endpoint_url = endpoint_url
        self.plugin_token = (plugin_token or "").strip()
        self.max_frame_bytes = max_frame_bytes
        self._parsed = urllib.parse.urlsplit(endpoint_url)
        if self._parsed.scheme.lower() not in ("http", "https"):
            raise WireTransportError(f"streamable_http requires http(s):// endpoint, got {endpoint_url!r}")
        self._host = self._parsed.hostname or ""
        self._port = self._parsed.port or (443 if self._parsed.scheme.lower() == "https" else 80)
        self._path = self._parsed.path or "/"
        if self._parsed.query:
            self._path = f"{self._path}?{self._parsed.query}"

        self._closed = threading.Event()
        self._write_lock = threading.Lock()
        self._sse_conn: http.client.HTTPConnection | None = None
        self._sse_resp: http.client.HTTPResponse | None = None
        self.session_id = ""
        self._connect(connect_timeout)

    def _new_conn(self, timeout: float) -> http.client.HTTPConnection:
        if self._parsed.scheme.lower() == "https":
            return http.client.HTTPSConnection(self._host, self._port, timeout=timeout)
        return http.client.HTTPConnection(self._host, self._port, timeout=timeout)

    def _auth_headers(self) -> dict[str, str]:
        hdrs: dict[str, str] = {}
        if self.plugin_token:
            hdrs[HEADER_PLUGIN_TOKEN] = self.plugin_token
            hdrs["Authorization"] = f"Bearer {self.plugin_token}"
        return hdrs

    def _connect(self, timeout: float) -> None:
        conn = self._new_conn(timeout)
        hdrs = {"Accept": "text/event-stream", **self._auth_headers()}
        conn.request("GET", self._path, headers=hdrs)
        resp = conn.getresponse()
        if resp.status != 200:
            body = resp.read(2048).decode("utf-8", errors="replace")
            conn.close()
            raise WireTransportError(f"streamable_http GET returned HTTP {resp.status}: {body.strip()}")
        sess = (resp.getheader(HEADER_WIRE_SESSION) or "").strip()
        if not sess:
            conn.close()
            raise WireTransportError(f"streamable_http response missing {HEADER_WIRE_SESSION} header")
        self.session_id = sess
        self._sse_conn = conn
        self._sse_resp = resp
        if conn.sock is not None:
            conn.sock.settimeout(None)

    def read_frame(self) -> bytes | None:
        resp = self._sse_resp
        if resp is None:
            return None
        event_name = ""
        data_lines: list[bytes] = []
        while not self._closed.is_set():
            try:
                raw_line = resp.fp.readline(self.max_frame_bytes + 64)
            except (OSError, ValueError):
                return None
            if not raw_line:
                return None
            line = raw_line.rstrip(b"\r\n")
            if not line:
                if data_lines:
                    payload = b"\n".join(data_lines)
                    ev = event_name
                    event_name = ""
                    data_lines = []
                    if ev == "ping" or not payload:
                        continue
                    return payload
                event_name = ""
                continue
            if line.startswith(b":"):
                continue
            if line.startswith(b"event:"):
                event_name = line[6:].decode("utf-8", errors="replace").strip()
            elif line.startswith(b"data:"):
                chunk = line[5:]
                if chunk.startswith(b" "):
                    chunk = chunk[1:]
                data_lines.append(chunk)
        return None

    def write_frame(self, payload: bytes) -> None:
        if self._closed.is_set():
            raise WireTransportError("streamable_http transport is closed")
        if len(payload) > self.max_frame_bytes:
            raise WireTransportError(f"frame exceeds max_frame_bytes ({len(payload)} > {self.max_frame_bytes})")
        hdrs = {
            "Content-Type": "application/json",
            HEADER_WIRE_SESSION: self.session_id,
            **self._auth_headers(),
        }
        with self._write_lock:
            conn = self._new_conn(15.0)
            try:
                conn.request("POST", self._path, body=payload, headers=hdrs)
                resp = conn.getresponse()
                resp.read(4096)
                if resp.status < 200 or resp.status >= 300:
                    raise WireTransportError(f"streamable_http POST returned HTTP {resp.status}")
            finally:
                conn.close()

    def close(self) -> None:
        if self._closed.is_set():
            return
        self._closed.set()
        if self.session_id:
            with contextlib.suppress(Exception):
                conn = self._new_conn(1.0)
                try:
                    hdrs = {HEADER_WIRE_SESSION: self.session_id, **self._auth_headers()}
                    conn.request("DELETE", self._path, headers=hdrs)
                    resp = conn.getresponse()
                    resp.read(1024)
                finally:
                    conn.close()
        if self._sse_conn is not None:
            with contextlib.suppress(OSError):
                if self._sse_conn.sock is not None:
                    self._sse_conn.sock.shutdown(socket.SHUT_RDWR)
            with contextlib.suppress(OSError):
                self._sse_conn.close()
            self._sse_conn = None
            self._sse_resp = None


class UnixSocketTransport:
    """Full-duplex FDBase ext/wire v2 Unix Domain Socket transport (4-byte big-endian framing)."""

    def __init__(
        self,
        socket_path: str,
        *,
        max_frame_bytes: int = DEFAULT_MAX_FRAME_BYTES,
        connect_timeout: float = 10.0,
    ) -> None:
        raw_path = (socket_path or "").strip()
        if raw_path.lower().startswith("unix://"):
            raw_path = raw_path[7:]
        if not raw_path:
            raise WireTransportError("unix_socket transport requires a non-empty socket path")
        if not hasattr(socket, "AF_UNIX"):
            raise WireTransportError("unix_socket transport is not supported on this platform")
        self.socket_path = raw_path
        self.max_frame_bytes = max_frame_bytes
        self._sock: socket.socket | None = None
        self._buf = bytearray()
        self._write_lock = threading.Lock()
        self._closed = threading.Event()
        self._connect(connect_timeout)

    def _connect(self, timeout: float) -> None:
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        sock.settimeout(timeout)
        try:
            sock.connect(self.socket_path)
        except OSError as exc:
            sock.close()
            raise WireTransportError(f"failed to connect unix_socket {self.socket_path!r}: {exc}") from exc
        sock.settimeout(0.5)
        self._sock = sock

    def _recv_exact(self, n: int) -> bytes:
        assert self._sock is not None
        while len(self._buf) < n:
            if self._closed.is_set():
                raise EOFError("unix_socket transport closed")
            try:
                chunk = self._sock.recv(max(4096, n - len(self._buf)))
            except socket.timeout:
                continue
            if not chunk:
                raise EOFError("unix_socket peer closed connection")
            self._buf.extend(chunk)
        out = bytes(self._buf[:n])
        del self._buf[:n]
        return out

    def read_frame(self) -> bytes | None:
        if self._closed.is_set() or self._sock is None:
            return None
        try:
            hdr = self._recv_exact(4)
        except (EOFError, OSError):
            return None
        (length,) = struct.unpack("!I", hdr)
        if length == 0 or length > self.max_frame_bytes:
            self.close()
            raise WireTransportError(f"invalid uds frame length {length} (max {self.max_frame_bytes})")
        try:
            return self._recv_exact(length)
        except (EOFError, OSError):
            return None

    def write_frame(self, payload: bytes) -> None:
        if self._closed.is_set() or self._sock is None:
            raise WireTransportError("unix_socket transport is closed")
        n = len(payload)
        if n == 0 or n > self.max_frame_bytes:
            raise WireTransportError(f"uds frame size {n} out of range (1..{self.max_frame_bytes})")
        framed = struct.pack("!I", n) + payload
        with self._write_lock:
            if self._sock is None or self._closed.is_set():
                raise WireTransportError("unix_socket transport is closed")
            self._sock.sendall(framed)

    def close(self) -> None:
        if self._closed.is_set():
            return
        self._closed.set()
        with self._write_lock:
            sock = self._sock
            self._sock = None
        if sock is not None:
            with contextlib.suppress(OSError):
                sock.shutdown(socket.SHUT_RDWR)
            with contextlib.suppress(OSError):
                sock.close()


class WireV2Client:
    """Full-duplex ext/wire v2 plugin client with registration, heartbeat, bounded RPC workers, and rpc.cancel."""

    def __init__(self, cfg: PluginConfig, dispatcher: ExtLocalASRDispatcher) -> None:
        self.cfg = cfg
        self.dispatcher = dispatcher
        self._stop_event = threading.Event()
        self._ready_event = threading.Event()
        self._id_lock = threading.Lock()
        self._next_id = 0
        self._pending_lock = threading.Lock()
        self._pending: dict[int, queue.Queue[dict[str, Any]]] = {}
        self._active_lock = threading.Lock()
        self._active_events: dict[int, threading.Event] = {}
        self._rpc_sem = threading.Semaphore(max(1, int(getattr(cfg, "max_concurrent_rpcs", 4))))
        self._executor = concurrent.futures.ThreadPoolExecutor(
            max_workers=max(1, int(getattr(cfg, "max_concurrent_rpcs", 4))),
            thread_name_prefix="ext-local-asr-rpc",
        )
        self._transport: WireTransport | None = None
        self._transport_lock = threading.Lock()

    def _alloc_id(self) -> int:
        with self._id_lock:
            self._next_id += 1
            return self._next_id

    def _dial(self) -> WireTransport:
        tr_kind = (self.cfg.transport or "reverse_ws").strip().lower()
        if tr_kind in ("unix_socket", "uds"):
            sock_path = (self.cfg.socket_path or self.cfg.endpoint or "").strip()
            return UnixSocketTransport(
                sock_path,
                max_frame_bytes=self.cfg.max_frame_bytes,
                connect_timeout=self.cfg.handshake_timeout_sec,
            )
        if tr_kind == "streamable_http":
            return StreamableHTTPTransport(
                self.cfg.endpoint,
                self.cfg.plugin_token,
                max_frame_bytes=self.cfg.max_frame_bytes,
                connect_timeout=self.cfg.handshake_timeout_sec,
            )
        return ReverseWSTransport(
            self.cfg.endpoint,
            self.cfg.plugin_token,
            max_frame_bytes=self.cfg.max_frame_bytes,
            connect_timeout=self.cfg.handshake_timeout_sec,
        )

    def run(self) -> None:
        """Connect and serve wire v2 sessions until `stop()` is called."""
        delay = self.cfg.reconnect_initial_sec
        while not self._stop_event.is_set():
            try:
                self._run_session()
                delay = self.cfg.reconnect_initial_sec
            except Exception as exc:
                logger.warning("wire v2 session error: %s", exc)
            if self._stop_event.is_set() or not self.cfg.reconnect:
                break
            self._stop_event.wait(delay)
            delay = min(self.cfg.reconnect_max_sec, delay * 2.0)

    def _run_session(self) -> None:
        tr = self._dial()
        with self._transport_lock:
            self._transport = tr
        session_stop = threading.Event()

        reader_thread = threading.Thread(
            target=self._reader_loop,
            args=(tr, session_stop),
            name="ext-local-asr-wire-reader",
            daemon=True,
        )
        reader_thread.start()

        hb_thread: threading.Thread | None = None
        try:
            reg_resp = self._call(
                tr,
                METHOD_PLUGIN_REGISTER,
                build_register_params(self.cfg),
                timeout=self.cfg.handshake_timeout_sec,
            )
            if not isinstance(reg_resp, dict) or not reg_resp.get("accepted"):
                raise WireTransportError(f"plugin.register rejected: {reg_resp!r}")
            self._ready_event.set()

            if self.cfg.heartbeat_interval_sec > 0:
                hb_thread = threading.Thread(
                    target=self._heartbeat_loop,
                    args=(tr, session_stop),
                    name="ext-local-asr-wire-hb",
                    daemon=True,
                )
                hb_thread.start()

            while not self._stop_event.is_set() and not session_stop.is_set():
                session_stop.wait(0.1)
        finally:
            session_stop.set()
            tr.close()
            with self._transport_lock:
                if self._transport is tr:
                    self._transport = None
            reader_thread.join(timeout=2.0)
            if hb_thread is not None:
                hb_thread.join(timeout=2.0)
            self._fail_all_pending()

    def _call(self, tr: WireTransport, method: str, params: Any, *, timeout: float = 10.0) -> Any:
        req_id = self._alloc_id()
        q: queue.Queue[dict[str, Any]] = queue.Queue(maxsize=1)
        with self._pending_lock:
            self._pending[req_id] = q
        frame = {"jsonrpc": JSONRPC_VERSION, "id": req_id, "method": method, "params": params}
        try:
            tr.write_frame(json.dumps(frame, separators=(",", ":")).encode("utf-8"))
            resp = q.get(timeout=timeout)
        finally:
            with self._pending_lock:
                self._pending.pop(req_id, None)
        if "error" in resp and resp["error"] is not None:
            raise WireTransportError(f"RPC {method} error: {resp['error']}")
        return resp.get("result")

    def _fail_all_pending(self) -> None:
        with self._pending_lock:
            pending = list(self._pending.values())
            self._pending.clear()
        for q in pending:
            with contextlib.suppress(queue.Full):
                q.put_nowait({"error": {"code": -32000, "message": "wire session closed"}})

    def _heartbeat_loop(self, tr: WireTransport, session_stop: threading.Event) -> None:
        while not self._stop_event.is_set() and not session_stop.is_set():
            if session_stop.wait(self.cfg.heartbeat_interval_sec):
                break
            if self._stop_event.is_set():
                break
            try:
                self._call(tr, METHOD_PLUGIN_HEALTH, self.dispatcher.build_health_report(), timeout=5.0)
            except Exception as exc:
                logger.warning("plugin.health heartbeat failed: %s", exc)
                session_stop.set()
                break

    def _reader_loop(self, tr: WireTransport, session_stop: threading.Event) -> None:
        try:
            while not self._stop_event.is_set() and not session_stop.is_set():
                raw = tr.read_frame()
                if raw is None:
                    break
                try:
                    frame = json.loads(raw.decode("utf-8"))
                except Exception as exc:
                    err_frame = {
                        "jsonrpc": JSONRPC_VERSION,
                        "error": {"code": CODE_PARSE_ERROR, "message": f"invalid json: {exc}"},
                    }
                    with contextlib.suppress(Exception):
                        tr.write_frame(json.dumps(err_frame, separators=(",", ":")).encode("utf-8"))
                    continue

                if not isinstance(frame, dict):
                    continue

                # Response to an outbound plugin -> host RPC call
                if "method" not in frame and "id" in frame:
                    req_id = int(frame["id"])
                    with self._pending_lock:
                        q = self._pending.get(req_id)
                    if q is not None:
                        with contextlib.suppress(queue.Full):
                            q.put_nowait(frame)
                    continue

                # Inbound host -> plugin RPC request or notification
                method = str(frame.get("method") or "")
                req_id = frame.get("id")
                params = frame.get("params")

                # Handle rpc.cancel immediately on the reader thread so it is never
                # queued behind busy RPC workers.
                if method == METHOD_RPC_CANCEL:
                    self._handle_cancel_frame(tr, params, req_id)
                    continue

                cancel_ev = threading.Event()
                if req_id is not None:
                    try:
                        req_int = int(req_id)
                    except (TypeError, ValueError):
                        req_int = None
                    if req_int is not None:
                        with self._active_lock:
                            self._active_events[req_int] = cancel_ev
                        if self.dispatcher.is_canceled(req_int):
                            cancel_ev.set()

                self._executor.submit(self._handle_inbound, tr, method, params, req_id, cancel_ev)
        finally:
            self._cancel_all_active()
            session_stop.set()

    def _handle_cancel_frame(self, tr: WireTransport, params: Any, req_id: Any) -> None:
        canceled = False
        if isinstance(params, dict):
            raw_target = params.get("id", params.get("request_id"))
            if raw_target is not None:
                try:
                    target_id = int(raw_target)
                except (TypeError, ValueError):
                    target_id = None
                if target_id is not None:
                    self.dispatcher.mark_canceled(target_id)
                    with self._active_lock:
                        ev = self._active_events.get(target_id)
                    if ev is not None:
                        ev.set()
                        canceled = True
        if req_id is not None:
            resp = {"jsonrpc": JSONRPC_VERSION, "id": req_id, "result": {"canceled": canceled}}
            with contextlib.suppress(Exception):
                tr.write_frame(json.dumps(resp, separators=(",", ":")).encode("utf-8"))

    def _cancel_all_active(self) -> None:
        with self._active_lock:
            events = list(self._active_events.values())
            self._active_events.clear()
        for ev in events:
            ev.set()

    def _handle_inbound(
        self,
        tr: WireTransport,
        method: str,
        params: Any,
        req_id: Any,
        cancel_event: threading.Event,
    ) -> None:
        req_int: int | None = None
        if req_id is not None:
            with contextlib.suppress(TypeError, ValueError):
                req_int = int(req_id)
        try:
            with self._rpc_sem:
                result, rpc_err = self.dispatcher.dispatch(
                    method,
                    params,
                    request_id=req_int,
                    cancel_event=cancel_event,
                )
            if req_id is None:
                return
            resp: dict[str, Any] = {"jsonrpc": JSONRPC_VERSION, "id": req_id}
            if rpc_err is not None:
                resp["error"] = rpc_err
            else:
                resp["result"] = result
            with contextlib.suppress(Exception):
                tr.write_frame(json.dumps(resp, separators=(",", ":")).encode("utf-8"))
        finally:
            if req_int is not None:
                with self._active_lock:
                    self._active_events.pop(req_int, None)
                self.dispatcher.clear_canceled(req_int)

    def wait_ready(self, timeout: float = 5.0) -> bool:
        return self._ready_event.wait(timeout)

    def stop(self) -> None:
        """Gracefully close active transport and stop reconnect/heartbeat loops."""
        self._stop_event.set()
        self._cancel_all_active()
        with self._transport_lock:
            tr = self._transport
        if tr is not None:
            tr.close()
        with contextlib.suppress(Exception):
            self._executor.shutdown(wait=False, cancel_futures=True)
        if hasattr(self.dispatcher.service, "close"):
            with contextlib.suppress(Exception):
                self.dispatcher.service.close()
