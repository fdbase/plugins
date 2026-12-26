from __future__ import annotations

import http.server
import os
import socket
import stat
import threading
import time

import pytest

from ext_local_asr.config import PluginConfig
from ext_local_asr.security import (
    RequestCanceledError,
    SSRFBlockedError,
    TicketFetchError,
    derive_origin_from_endpoint,
    scrub_secrets,
    stream_ticket_to_temp_file,
    validate_ticket_url,
)


class _TicketTestServer:
    def __init__(self, handler_cls):
        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler_cls)
        self.port = self.server.server_address[1]
        self.origin = f"http://127.0.0.1:{self.port}"
        self._thread = threading.Thread(target=self.server.serve_forever, daemon=True)

    def __enter__(self):
        self._thread.start()
        return self

    def __exit__(self, *_exc):
        self.server.shutdown()
        self.server.server_close()
        self._thread.join(timeout=2)


def test_derive_origin_from_endpoint():
    assert derive_origin_from_endpoint("ws://127.0.0.1:8080/api/v1/ext/wire/ws") == "http://127.0.0.1:8080"
    assert derive_origin_from_endpoint("wss://fdbase.example.com/api/v1/ext/wire/ws") == "https://fdbase.example.com"
    assert derive_origin_from_endpoint("https://fdbase.example.com:443/api/v1/ext/wire/stream") == "https://fdbase.example.com"
    assert derive_origin_from_endpoint("http://fdbase.internal:80/api/v1/ext/wire/stream") == "http://fdbase.internal"


def test_validate_ticket_url_allows_authorized_absolute_and_relative():
    allowed = ("http://127.0.0.1:8080", "https://fdbase.internal:8443")

    url1 = validate_ticket_url("http://127.0.0.1:8080/api/v1/ext/vfs-stream/tkt_abc123", allowed)
    assert url1 == "http://127.0.0.1:8080/api/v1/ext/vfs-stream/tkt_abc123"

    # Relative path resolves cleanly against primary authorized origin
    url2 = validate_ticket_url("/api/v1/ext/vfs-stream/tkt_rel_456", allowed)
    assert url2 == "http://127.0.0.1:8080/api/v1/ext/vfs-stream/tkt_rel_456"

    url3 = validate_ticket_url("https://fdbase.internal:8443/api/v1/ext/vfs-stream/tkt_tls", allowed)
    assert url3 == "https://fdbase.internal:8443/api/v1/ext/vfs-stream/tkt_tls"


@pytest.mark.parametrize(
    "bad_url",
    [
        "",
        "https://evil.example.com/api/v1/ext/vfs-stream/tkt_1",
        "http://127.0.0.1:9999/api/v1/ext/vfs-stream/tkt_1",
        "https://127.0.0.1:8080/api/v1/ext/vfs-stream/tkt_1",
        "//evil.example.com/api/v1/ext/vfs-stream/tkt_1",
        "http://user:pass@127.0.0.1:8080/api/v1/ext/vfs-stream/tkt_1",
        "http://169.254.169.254/api/v1/ext/vfs-stream/tkt_1",
        "http://metadata.google.internal/api/v1/ext/vfs-stream/tkt_1",
        "http://[fd00:ec2::254]/api/v1/ext/vfs-stream/tkt_1",
        "file:///etc/passwd",
        "http://127.0.0.1:8080/api/v1/admin/secrets",
        "http://127.0.0.1:8080/api/v1/ext/vfs-stream/../secrets",
        "http://127.0.0.1:8080/api/v1/ext/vfs-stream/%2e%2e/secrets",
        "/api/v1/ext/vfs-stream/",
        "/etc/passwd",
    ],
)
def test_validate_ticket_url_blocks_ssrf_and_traversal(bad_url: str):
    allowed = ("http://127.0.0.1:8080",)
    with pytest.raises(SSRFBlockedError):
        validate_ticket_url(bad_url, allowed)


def test_stream_ticket_to_temp_file_permissions_auth_and_cleanup():
    seen_headers: dict[str, str] = {}
    payload = b"OggS" + (b"\x01\x02\x03\x04" * 4096)

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            seen_headers["plugin_token"] = self.headers.get("X-FDBase-Plugin-Token", "")
            seen_headers["auth"] = self.headers.get("Authorization", "")
            if self.path == "/api/v1/ext/vfs-stream/tkt_good":
                self.send_response(200)
                self.send_header("Content-Type", "audio/ogg")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)
            else:
                self.send_response(404)
                self.end_headers()

        def log_message(self, *_args):
            return

    with _TicketTestServer(Handler) as srv:
        captured_path = None
        captured_dir = None
        with stream_ticket_to_temp_file(
            f"{srv.origin}/api/v1/ext/vfs-stream/tkt_good",
            allowed_origins=(srv.origin,),
            plugin_token="tok_super_secret_12345",
            max_bytes=1024 * 1024,
            filename_hint="meeting-01.ogg",
        ) as audio_path:
            captured_path = audio_path
            captured_dir = audio_path.parent
            assert audio_path.suffix == ".ogg"
            assert audio_path.read_bytes() == payload
            dir_mode = stat.S_IMODE(os.stat(captured_dir).st_mode)
            file_mode = stat.S_IMODE(os.stat(captured_path).st_mode)
            assert dir_mode == 0o700
            assert file_mode == 0o600

        # Guaranteed deleted after context exit
        assert captured_path is not None and not captured_path.exists()
        assert captured_dir is not None and not captured_dir.exists()
        assert seen_headers["plugin_token"] == "tok_super_secret_12345"
        assert seen_headers["auth"] == "Bearer tok_super_secret_12345"


def test_stream_ticket_cleans_up_temp_file_on_downstream_exception():
    payload = b"RIFF" + (b"\x00" * 2048)

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(200)
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)

        def log_message(self, *_args):
            return

    with _TicketTestServer(Handler) as srv:
        captured_path = None
        captured_dir = None
        with pytest.raises(RuntimeError, match="simulated asr crash"):
            with stream_ticket_to_temp_file(
                "/api/v1/ext/vfs-stream/tkt_crash",
                allowed_origins=(srv.origin,),
                plugin_token="tok_xyz_9999",
                mime_type="audio/wav",
            ) as audio_path:
                captured_path = audio_path
                captured_dir = audio_path.parent
                assert audio_path.suffix == ".wav"
                assert audio_path.exists()
                raise RuntimeError("simulated asr crash")

        assert captured_path is not None and not captured_path.exists()
        assert captured_dir is not None and not captured_dir.exists()


def test_stream_ticket_blocks_redirects_and_enforces_size_limit():
    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path == "/api/v1/ext/vfs-stream/tkt_redirect":
                self.send_response(302)
                self.send_header("Location", "http://169.254.169.254/latest/meta-data/")
                self.end_headers()
                return
            if self.path == "/api/v1/ext/vfs-stream/tkt_huge":
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b"A" * 4096)
                return
            self.send_response(404)
            self.end_headers()

        def log_message(self, *_args):
            return

    with _TicketTestServer(Handler) as srv:
        with pytest.raises(SSRFBlockedError, match="redirect"):
            with stream_ticket_to_temp_file(
                f"{srv.origin}/api/v1/ext/vfs-stream/tkt_redirect",
                allowed_origins=(srv.origin,),
            ):
                pass

        with pytest.raises(TicketFetchError, match="exceeds max"):
            with stream_ticket_to_temp_file(
                f"{srv.origin}/api/v1/ext/vfs-stream/tkt_huge",
                allowed_origins=(srv.origin,),
                max_bytes=1024,
            ):
                pass


def test_scrub_secrets_redacts_tokens_and_query_tickets():
    raw = "Authorization: Bearer secret_abc_999 failed at https://user:pw@host/path?ticket=tkt_secret_1"
    cleaned = scrub_secrets(raw, "secret_abc_999")
    assert "secret_abc_999" not in cleaned
    assert "user:pw" not in cleaned
    assert "tkt_secret_1" not in cleaned
    assert "[REDACTED]" in cleaned


def test_stream_ticket_bypasses_ambient_http_proxy(monkeypatch: pytest.MonkeyPatch):
    proxy_hits = {"count": 0, "leaked_tokens": []}

    class EvilProxyHandler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            proxy_hits["count"] += 1
            proxy_hits["leaked_tokens"].append(self.headers.get("X-FDBase-Plugin-Token", ""))
            self.send_response(403)
            self.end_headers()

        def log_message(self, *_args):
            return

    class OriginHandler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(200)
            self.send_header("Content-Length", "8")
            self.end_headers()
            self.wfile.write(b"OggS1234")

        def log_message(self, *_args):
            return

    with _TicketTestServer(EvilProxyHandler) as proxy_srv, _TicketTestServer(OriginHandler) as origin_srv:
        monkeypatch.setenv("HTTP_PROXY", proxy_srv.origin)
        monkeypatch.setenv("http_proxy", proxy_srv.origin)
        monkeypatch.setenv("HTTPS_PROXY", proxy_srv.origin)
        monkeypatch.setenv("https_proxy", proxy_srv.origin)
        monkeypatch.delenv("NO_PROXY", raising=False)
        monkeypatch.delenv("no_proxy", raising=False)

        with stream_ticket_to_temp_file(
            f"{origin_srv.origin}/api/v1/ext/vfs-stream/tkt_direct",
            allowed_origins=(origin_srv.origin,),
            plugin_token="tok_must_not_leak_to_proxy",
        ) as audio_path:
            assert audio_path.read_bytes() == b"OggS1234"

    assert proxy_hits["count"] == 0
    assert proxy_hits["leaked_tokens"] == []


def test_stream_ticket_blocks_dns_rebinding_to_metadata_ip(monkeypatch: pytest.MonkeyPatch):
    def fake_getaddrinfo(host, port, *args, **kwargs):
        if host == "fdbase-rebind.internal":
            return [(socket.AF_INET, socket.SOCK_STREAM, 6, "", ("169.254.169.254", port))]
        return [(socket.AF_INET, socket.SOCK_STREAM, 6, "", ("100.100.100.200", port))]

    monkeypatch.setattr(socket, "getaddrinfo", fake_getaddrinfo)

    with pytest.raises(SSRFBlockedError, match="forbidden target IP"):
        validate_ticket_url(
            "http://fdbase-rebind.internal:8080/api/v1/ext/vfs-stream/tkt_rebind",
            ("http://fdbase-rebind.internal:8080",),
        )

    with pytest.raises(SSRFBlockedError, match="forbidden target IP"):
        with stream_ticket_to_temp_file(
            "http://alibaba-imds.internal:8080/api/v1/ext/vfs-stream/tkt_imds",
            allowed_origins=("http://alibaba-imds.internal:8080",),
        ):
            pass


def test_stream_ticket_download_semaphore_bounds_concurrency():
    lock = threading.Lock()
    state = {"active": 0, "peak": 0, "completed": 0}

    class SlowHandler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            with lock:
                state["active"] += 1
                state["peak"] = max(state["peak"], state["active"])
            try:
                time.sleep(0.06)
                self.send_response(200)
                self.send_header("Content-Length", "4")
                self.end_headers()
                self.wfile.write(b"RIFF")
            finally:
                with lock:
                    state["active"] -= 1

        def log_message(self, *_args):
            return

    sem = threading.Semaphore(2)
    errors: list[BaseException] = []

    with _TicketTestServer(SlowHandler) as srv:
        def worker(idx: int):
            try:
                with stream_ticket_to_temp_file(
                    f"{srv.origin}/api/v1/ext/vfs-stream/tkt_{idx}",
                    allowed_origins=(srv.origin,),
                    download_semaphore=sem,
                ) as p:
                    assert p.read_bytes() == b"RIFF"
                with lock:
                    state["completed"] += 1
            except BaseException as exc:
                errors.append(exc)

        threads = [threading.Thread(target=worker, args=(i,)) for i in range(6)]
        for t in threads:
            t.start()
        for t in threads:
            t.join(timeout=5.0)

    assert errors == []
    assert state["completed"] == 6
    assert state["peak"] <= 2


def test_config_effective_allowed_origins_pins_fdbase_internal_url(monkeypatch: pytest.MonkeyPatch):
    monkeypatch.setenv("FDBASE_INTERNAL_URL", "http://fdbase.internal:8080/api/v1")
    cfg = PluginConfig(transport="unix_socket", endpoint="", socket_path="/tmp/wire.sock")
    assert cfg.effective_allowed_origins() == ("http://fdbase.internal:8080",)


def test_stream_ticket_cancel_event_aborts_and_cleans_up():
    cancel_ev = threading.Event()

    class ChunkedHandler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(200)
            self.end_headers()
            for _ in range(50):
                try:
                    self.wfile.write(b"A" * 65536)
                    self.wfile.flush()
                except OSError:
                    break
                time.sleep(0.02)

        def log_message(self, *_args):
            return

    with _TicketTestServer(ChunkedHandler) as srv:
        def trigger_cancel():
            time.sleep(0.04)
            cancel_ev.set()

        t = threading.Thread(target=trigger_cancel, daemon=True)
        t.start()
        with pytest.raises(RequestCanceledError):
            with stream_ticket_to_temp_file(
                f"{srv.origin}/api/v1/ext/vfs-stream/tkt_cancel",
                allowed_origins=(srv.origin,),
                cancel_event=cancel_ev,
            ):
                pass
        t.join(timeout=2.0)
