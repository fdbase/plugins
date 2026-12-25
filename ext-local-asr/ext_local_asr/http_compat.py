"""Optional loopback HTTP health & OpenAI-compatible transcription probe (Apache-2.0)."""

from __future__ import annotations

import contextlib
import email.parser
import email.policy
import hmac
import http.server
import json
import os
import pathlib
import shutil
import tempfile
import threading
from typing import Any

from .config import PluginConfig
from .security import _pick_safe_extension, scrub_secrets


def _parse_listen_addr(addr: str) -> tuple[str, int]:
    text = (addr or "127.0.0.1:18095").strip()
    if ":" not in text:
        return text, 18095
    host, port_str = text.rsplit(":", 1)
    return host or "127.0.0.1", int(port_str)


def _parse_multipart(content_type: str, body: bytes) -> tuple[dict[str, str], tuple[str, str, bytes] | None]:
    header = f"Content-Type: {content_type}\r\nMIME-Version: 1.0\r\n\r\n".encode("iso-8859-1")
    msg = email.parser.BytesParser(policy=email.policy.default).parsebytes(header + body)
    fields: dict[str, str] = {}
    file_part: tuple[str, str, bytes] | None = None
    if not msg.is_multipart():
        return fields, None
    for part in msg.iter_parts():
        name = part.get_param("name", header="content-disposition")
        if not name:
            continue
        filename = part.get_filename()
        payload = part.get_payload(decode=True) or b""
        if filename is not None or name == "file":
            file_part = (filename or "audio.wav", part.get_content_type() or "", payload)
        else:
            fields[name] = payload.decode("utf-8", errors="replace").strip()
    return fields, file_part


class LocalHTTPCompatServer:
    """Optional loopback HTTP server serving `/healthz` and `/v1/audio/transcriptions`."""

    def __init__(self, cfg: PluginConfig, runtime: Any) -> None:
        self.cfg = cfg
        self.runtime = runtime
        host, port = _parse_listen_addr(cfg.http_listen_addr)
        self._server = http.server.ThreadingHTTPServer((host, port), self._make_handler())
        self.port: int = self._server.server_address[1]
        self._thread: threading.Thread | None = None

    def _make_handler(self) -> type[http.server.BaseHTTPRequestHandler]:
        cfg = self.cfg
        runtime = self.runtime

        class Handler(http.server.BaseHTTPRequestHandler):
            def _write_json(self, status: int, payload: dict[str, Any]) -> None:
                raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
                self.send_response(status)
                self.send_header("Content-Type", "application/json; charset=utf-8")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def _check_auth(self) -> bool:
                expected = (cfg.http_compat_api_token or "").strip()
                if not expected:
                    return True
                auth = (self.headers.get("Authorization") or "").strip()
                if not auth.lower().startswith("bearer "):
                    return False
                got = auth[7:].strip()
                return hmac.compare_digest(got, expected)

            def do_GET(self) -> None:
                if self.path.split("?", 1)[0] in ("/healthz", "/health"):
                    details = runtime.health_details() if hasattr(runtime, "health_details") else {}
                    models = [cfg.asr_model] if cfg.asr_model else []
                    self._write_json(
                        200,
                        {
                            "ok": True,
                            "status": "ok",
                            "healthy": True,
                            "state": "ready",
                            "engine": cfg.slug,
                            "models": models,
                            "plugin_slug": cfg.slug,
                            "version": cfg.version,
                            "deployment_mode": details.get("deployment_mode", cfg.deployment_mode),
                            "embedding_model_id": details.get("embedding_model_id", "campp-192-v1"),
                            "model_loaded": details.get("model_loaded") == "true",
                            "capabilities": [
                                "asr.transcribe",
                                "asr.reprocess",
                                "asr.extract_voiceprint",
                                "asr.evolve_diff",
                            ],
                        },
                    )
                    return
                self._write_json(404, {"error": {"message": "not found"}})

            def do_POST(self) -> None:
                if self.path.split("?", 1)[0] != "/v1/audio/transcriptions":
                    self._write_json(404, {"error": {"message": "not found"}})
                    return
                if not self._check_auth():
                    self._write_json(401, {"error": {"message": "unauthorized"}})
                    return

                raw_cl = (self.headers.get("Content-Length") or "").strip()
                try:
                    content_length = int(raw_cl) if raw_cl else 0
                except ValueError:
                    self._write_json(400, {"error": {"message": "invalid Content-Length header"}})
                    return
                if content_length <= 0 or content_length > cfg.max_audio_bytes:
                    self._write_json(400, {"error": {"message": "invalid or oversized multipart audio payload"}})
                    return

                body = self.rfile.read(content_length)
                fields, file_part = _parse_multipart(self.headers.get("Content-Type") or "", body)
                if file_part is None or not file_part[2]:
                    self._write_json(400, {"error": {"message": "missing multipart audio file field"}})
                    return

                filename, mime_type, file_bytes = file_part
                ext = _pick_safe_extension(filename, mime_type)
                if cfg.temp_base_dir:
                    os.makedirs(cfg.temp_base_dir, mode=0o700, exist_ok=True)
                    os.chmod(cfg.temp_base_dir, 0o700)
                tmp_dir = pathlib.Path(tempfile.mkdtemp(prefix="fdbase-asr-http-", dir=cfg.temp_base_dir))
                os.chmod(tmp_dir, 0o700)
                tmp_file = tmp_dir / f"upload{ext}"
                try:
                    fd = os.open(str(tmp_file), os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
                    with os.fdopen(fd, "wb") as fh:
                        fh.write(file_bytes)
                    prompt = fields.get("prompt", "")
                    hotwords = [w.strip() for w in prompt.split(",") if w.strip()] if prompt else []
                    res = runtime.transcribe(
                        tmp_file,
                        hotwords=hotwords,
                        language=fields.get("language") or None,
                        channel_layout=fields.get("channel_layout") or "mono",
                    )
                except Exception as exc:
                    self._write_json(
                        500,
                        {"error": {"message": scrub_secrets(str(exc), cfg.http_compat_api_token, cfg.plugin_token)}},
                    )
                    return
                finally:
                    shutil.rmtree(tmp_dir, ignore_errors=True)

                resp_fmt = (fields.get("response_format") or "verbose_json").strip().lower()
                if resp_fmt == "text":
                    raw = (res.get("text") or "").encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "text/plain; charset=utf-8")
                    self.send_header("Content-Length", str(len(raw)))
                    self.end_headers()
                    self.wfile.write(raw)
                    return

                out = {
                    "task": "transcribe",
                    "language": res.get("language") or fields.get("language") or "zh",
                    "duration": res.get("duration_sec", 0.0),
                    "text": res.get("text", ""),
                    "segments": res.get("segments", []),
                    "embedding_model_id": res.get("embedding_model_id", "campp-192-v1"),
                }
                self._write_json(200, out)

            def log_message(self, *_args: Any) -> None:
                return

        return Handler

    def start(self) -> None:
        self._thread = threading.Thread(
            target=self._server.serve_forever,
            name="ext-local-asr-http-compat",
            daemon=True,
        )
        self._thread.start()

    def stop(self) -> None:
        with contextlib.suppress(Exception):
            self._server.shutdown()
        with contextlib.suppress(Exception):
            self._server.server_close()
        if self._thread is not None:
            self._thread.join(timeout=2.0)
            self._thread = None
