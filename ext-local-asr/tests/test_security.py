from __future__ import annotations

import http.server
import os
import stat
import threading

import pytest

from ext_local_asr.security import (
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
