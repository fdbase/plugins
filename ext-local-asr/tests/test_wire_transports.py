from __future__ import annotations

import base64
import hashlib
import http.server
import json
import queue
import socket
import struct
import threading
import time

from ext_local_asr.config import PluginConfig
from ext_local_asr.wire_protocol import ExtLocalASRDispatcher
from ext_local_asr.wire_transport import WireV2Client

WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"


class _TinyService:
    def transcribe(self, audio_path, **kwargs):
        return {"text": "ok", "segments": [], "raw_segments": [], "speaker_centroids": {}, "speaker_matches": {}, "corrections_applied": [], "embedding_model_id": "campp-192-v1", "duration_sec": 1.0, "channel_layout": "mono", "hotwords_used": [], "elapsed_sec": 0.01}

    def reprocess(self, raw_segments, speaker_centroids, **kwargs):
        return {"segments": raw_segments, "speaker_centroids": speaker_centroids, "speaker_matches": {}, "corrections_applied": [], "text": "ok", "embedding_model_id": "campp-192-v1", "elapsed_sec": 0.001}

    def extract_voiceprint(self, audio_path, **kwargs):
        return {"embedding_192d": [0.0] * 192, "embedding_model_id": "campp-192-v1", "quality_score": 0.9, "speech_duration_sec": 2.0, "detected_speakers": 1, "selected_speaker_id": "SPEAKER_00"}

    def evolve_diff(self, raw_text, edited_text):
        return {"diff_candidates": [{"wrong": raw_text, "right": edited_text, "occurrences": 1, "pinyin_match": False, "pinyin_near": False}], "count": 1}

    def health_details(self):
        return {"deployment_mode": "mac_sidecar", "embedding_model_id": "campp-192-v1", "model_loaded": "false"}


def _recv_exact(sock: socket.socket, n: int) -> bytes:
    buf = bytearray()
    while len(buf) < n:
        chunk = sock.recv(n - len(buf))
        if not chunk:
            raise EOFError("socket closed")
        buf.extend(chunk)
    return bytes(buf)


def _ws_read_client_frame(sock: socket.socket) -> tuple[int, bytes]:
    b1, b2 = _recv_exact(sock, 2)
    opcode = b1 & 0x0F
    masked = (b2 & 0x80) != 0
    length = b2 & 0x7F
    if length == 126:
        (length,) = struct.unpack("!H", _recv_exact(sock, 2))
    elif length == 127:
        (length,) = struct.unpack("!Q", _recv_exact(sock, 8))
    mask = _recv_exact(sock, 4) if masked else b""
    payload = bytearray(_recv_exact(sock, length))
    if masked:
        for i in range(length):
            payload[i] ^= mask[i % 4]
    return opcode, bytes(payload)


def _ws_send_server_frame(sock: socket.socket, opcode: int, payload: bytes) -> None:
    hdr = bytearray([0x80 | (opcode & 0x0F)])
    n = len(payload)
    if n < 126:
        hdr.append(n)
    elif n < 65536:
        hdr.append(126)
        hdr.extend(struct.pack("!H", n))
    else:
        hdr.append(127)
        hdr.extend(struct.pack("!Q", n))
    sock.sendall(bytes(hdr) + payload)


def test_reverse_ws_handshake_ping_heartbeat_tool_and_shutdown():
    srv_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv_sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv_sock.bind(("127.0.0.1", 0))
    srv_sock.listen(1)
    port = srv_sock.getsockname()[1]

    state: dict = {
        "headers": {},
        "registered": None,
        "got_pong": False,
        "health_count": 0,
        "tool_result": None,
        "got_close": False,
        "error": None,
    }

    def run_ws_server():
        try:
            conn, _ = srv_sock.accept()
            conn.settimeout(5.0)
            with conn:
                req_raw = b""
                while b"\r\n\r\n" not in req_raw:
                    req_raw += conn.recv(4096)
                lines = req_raw.decode("utf-8").split("\r\n")
                hdrs = {}
                for line in lines[1:]:
                    if ":" in line:
                        k, v = line.split(":", 1)
                        hdrs[k.strip().lower()] = v.strip()
                state["headers"] = hdrs
                key = hdrs["sec-websocket-key"]
                accept = base64.b64encode(hashlib.sha1((key + WS_GUID).encode("ascii")).digest()).decode("ascii")
                resp = (
                    "HTTP/1.1 101 Switching Protocols\r\n"
                    "Upgrade: websocket\r\n"
                    "Connection: Upgrade\r\n"
                    f"Sec-WebSocket-Accept: {accept}\r\n\r\n"
                )
                conn.sendall(resp.encode("ascii"))

                # 1. Read plugin.register
                op, data = _ws_read_client_frame(conn)
                assert op == 0x1
                reg_frame = json.loads(data.decode("utf-8"))
                state["registered"] = reg_frame
                _ws_send_server_frame(
                    conn,
                    0x1,
                    json.dumps(
                        {
                            "jsonrpc": "2.0",
                            "id": reg_frame["id"],
                            "result": {
                                "accepted": True,
                                "plugin_slug": "ext-local-asr",
                                "protocol_version": "fdbase.wire/v2",
                            },
                        }
                    ).encode("utf-8"),
                )

                # 2. Send WS Ping and expect Pong
                _ws_send_server_frame(conn, 0x9, b"hb-ping")

                # 3. Invoke tool.invoke (asr.evolve_diff)
                _ws_send_server_frame(
                    conn,
                    0x1,
                    json.dumps(
                        {
                            "jsonrpc": "2.0",
                            "id": 9001,
                            "method": "tool.invoke",
                            "params": {
                                "tool_name": "asr.evolve_diff",
                                "arguments": {"raw_text": "foo", "edited_text": "bar"},
                            },
                        }
                    ).encode("utf-8"),
                )

                deadline = time.monotonic() + 4.0
                while time.monotonic() < deadline:
                    try:
                        op, payload = _ws_read_client_frame(conn)
                    except (EOFError, TimeoutError, OSError):
                        break
                    if op == 0xA and payload == b"hb-ping":
                        state["got_pong"] = True
                    elif op == 0x8:
                        state["got_close"] = True
                        break
                    elif op == 0x1:
                        msg = json.loads(payload.decode("utf-8"))
                        if msg.get("id") == 9001 and "result" in msg:
                            state["tool_result"] = msg["result"]
                        elif msg.get("method") == "plugin.health":
                            state["health_count"] += 1
                            _ws_send_server_frame(
                                conn,
                                0x1,
                                json.dumps(
                                    {
                                        "jsonrpc": "2.0",
                                        "id": msg["id"],
                                        "result": {"ok": True, "plugin_slug": "ext-local-asr"},
                                    }
                                ).encode("utf-8"),
                            )
                            if state["got_pong"] and state["tool_result"] is not None:
                                # Keep loop running until client initiates shutdown close
                                pass
        except Exception as exc:
            state["error"] = exc
        finally:
            srv_sock.close()

    t_srv = threading.Thread(target=run_ws_server, daemon=True)
    t_srv.start()

    cfg = PluginConfig(
        transport="reverse_ws",
        endpoint=f"ws://127.0.0.1:{port}/api/v1/ext/wire/ws",
        plugin_token="tok_ws_123",
        heartbeat_interval_sec=0.05,
        reconnect=False,
    )
    client = WireV2Client(cfg, ExtLocalASRDispatcher(cfg, _TinyService()))
    t_cli = threading.Thread(target=client.run, daemon=True)
    t_cli.start()

    # Wait for registration, pong, tool result, and at least one heartbeat
    deadline = time.monotonic() + 4.0
    while time.monotonic() < deadline:
        if state["got_pong"] and state["tool_result"] is not None and state["health_count"] >= 1:
            break
        time.sleep(0.02)

    client.stop()
    t_cli.join(timeout=3.0)
    t_srv.join(timeout=3.0)

    assert state["error"] is None, f"ws server error: {state['error']}"
    assert state["headers"].get("x-fdbase-plugin-token") == "tok_ws_123"
    assert state["headers"].get("authorization") == "Bearer tok_ws_123"
    assert "origin" not in state["headers"]
    assert state["registered"]["method"] == "plugin.register"
    assert state["registered"]["params"]["plugin_slug"] == "ext-local-asr"
    assert state["got_pong"] is True
    assert state["health_count"] >= 1
    assert state["tool_result"]["data"]["count"] == 1
    assert state["got_close"] is True


def test_streamable_http_sse_post_delete_roundtrip():
    session_id = "sess-local-asr-001"
    outbound_q: queue.Queue[tuple[str, bytes] | None] = queue.Queue()
    state: dict = {
        "registered": None,
        "tool_result": None,
        "deleted": False,
        "auth_tokens": [],
    }

    class Handler(http.server.BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def do_GET(self):
            state["auth_tokens"].append(self.headers.get("X-FDBase-Plugin-Token", ""))
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-cache")
            self.send_header("X-FDBase-Wire-Session", session_id)
            self.send_header("Connection", "close")
            self.end_headers()
            self.wfile.write(b"event: ping\ndata: {}\n\n")
            self.wfile.flush()

            while True:
                item = outbound_q.get()
                if item is None:
                    break
                ev, payload = item
                try:
                    self.wfile.write(f"event: {ev}\ndata: ".encode("utf-8") + payload + b"\n\n")
                    self.wfile.flush()
                except OSError:
                    break

        def do_POST(self):
            assert self.headers.get("X-FDBase-Wire-Session") == session_id
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length)
            msg = json.loads(raw.decode("utf-8"))
            self.send_response(202)
            body = b'{"ok":true}'
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

            if msg.get("method") == "plugin.register":
                state["registered"] = msg
                outbound_q.put(
                    (
                        "frame",
                        json.dumps(
                            {
                                "jsonrpc": "2.0",
                                "id": msg["id"],
                                "result": {
                                    "accepted": True,
                                    "plugin_slug": "ext-local-asr",
                                    "protocol_version": "fdbase.wire/v2",
                                },
                            }
                        ).encode("utf-8"),
                    )
                )
                # Send a tool.invoke over SSE
                outbound_q.put(
                    (
                        "frame",
                        json.dumps(
                            {
                                "jsonrpc": "2.0",
                                "id": 777,
                                "method": "tool.invoke",
                                "params": {
                                    "tool_name": "asr.reprocess",
                                    "arguments": {"raw_segments": [], "speaker_centroids": {}},
                                },
                            }
                        ).encode("utf-8"),
                    )
                )
            elif msg.get("id") == 777 and "result" in msg:
                state["tool_result"] = msg["result"]
            elif msg.get("method") == "plugin.health":
                outbound_q.put(
                    (
                        "frame",
                        json.dumps(
                            {
                                "jsonrpc": "2.0",
                                "id": msg["id"],
                                "result": {"ok": True, "plugin_slug": "ext-local-asr"},
                            }
                        ).encode("utf-8"),
                    )
                )

        def do_DELETE(self):
            assert self.headers.get("X-FDBase-Wire-Session") == session_id
            state["deleted"] = True
            outbound_q.put(None)
            self.send_response(204)
            self.send_header("Content-Length", "0")
            self.end_headers()

        def log_message(self, *_args):
            return

    srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    port = srv.server_address[1]
    t_srv = threading.Thread(target=srv.serve_forever, daemon=True)
    t_srv.start()

    try:
        cfg = PluginConfig(
            transport="streamable_http",
            endpoint=f"http://127.0.0.1:{port}/api/v1/ext/wire/stream",
            plugin_token="tok_http_456",
            heartbeat_interval_sec=0.2,
            reconnect=False,
        )
        client = WireV2Client(cfg, ExtLocalASRDispatcher(cfg, _TinyService()))
        t_cli = threading.Thread(target=client.run, daemon=True)
        t_cli.start()

        deadline = time.monotonic() + 4.0
        while time.monotonic() < deadline:
            if state["tool_result"] is not None:
                break
            time.sleep(0.02)

        client.stop()
        t_cli.join(timeout=3.0)
    finally:
        outbound_q.put(None)
        srv.shutdown()
        srv.server_close()
        t_srv.join(timeout=2.0)

    assert state["auth_tokens"] and state["auth_tokens"][0] == "tok_http_456"
    assert state["registered"]["params"]["plugin_slug"] == "ext-local-asr"
    assert state["tool_result"]["data"]["embedding_model_id"] == "campp-192-v1"
    assert state["deleted"] is True
