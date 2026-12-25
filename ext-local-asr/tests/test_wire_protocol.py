from __future__ import annotations

import http.server
import pathlib
import threading

import pytest

from ext_local_asr.config import PluginConfig
from ext_local_asr.wire_protocol import (
    CODE_INVALID_PARAMS,
    CODE_METHOD_NOT_FOUND,
    ExtLocalASRDispatcher,
    build_register_params,
    build_tool_specs,
)


class _StubService:
    def __init__(self):
        self.calls: list[tuple[str, dict]] = []
        self.seen_audio_paths: list[pathlib.Path] = []
        self.fail_next_transcribe = False

    def transcribe(self, audio_path: pathlib.Path, **kwargs) -> dict:
        assert audio_path.exists(), "temp audio file must exist during transcription"
        self.seen_audio_paths.append(audio_path)
        self.calls.append(("transcribe", kwargs))
        if self.fail_next_transcribe:
            self.fail_next_transcribe = False
            raise RuntimeError("boom with secret tok_secret_12345")
        return {
            "segments": [
                {
                    "speaker_id": "SPEAKER_00",
                    "speaker": "宇通",
                    "start": 0.0,
                    "end": 2.5,
                    "start_ms": 0,
                    "end_ms": 2500,
                    "text": "我们今天评审 FDBase 声纹方案。",
                    "channel": "left" if kwargs.get("channel_layout") == "dual_track_lr" else "mono",
                }
            ],
            "raw_segments": [
                {
                    "speaker_id": "SPEAKER_00",
                    "speaker": None,
                    "start": 0.0,
                    "end": 2.5,
                    "start_ms": 0,
                    "end_ms": 2500,
                    "text": "我们今天评审 飞地贝斯 声纹方案。",
                    "channel": "mono",
                }
            ],
            "text": "我们今天评审 FDBase 声纹方案。",
            "speaker_centroids": {"SPEAKER_00": [0.1] * 192},
            "speaker_matches": {
                "SPEAKER_00": {
                    "status": "confirmed",
                    "matched": True,
                    "voiceprint_id": "vp-1",
                    "name": "宇通",
                    "similarity": 0.93,
                    "candidate_voiceprint_id": None,
                    "candidate_name": None,
                    "candidate_similarity": None,
                    "role": "contact",
                    "speaking_sec": 2.5,
                    "source": "voiceprint",
                }
            },
            "corrections_applied": [
                {"type": "rule", "wrong": "飞地贝斯", "right": "FDBase", "count": 1}
            ],
            "embedding_model_id": "campp-192-v1",
            "language": kwargs.get("language") or "zh",
            "duration_sec": 2.5,
            "channel_layout": kwargs.get("channel_layout", "mono"),
            "hotwords_used": list(kwargs.get("hotwords") or []),
            "elapsed_sec": 0.8,
            "backend_mode": "mac_sidecar",
        }

    def reprocess(self, raw_segments, speaker_centroids, **kwargs) -> dict:
        self.calls.append(("reprocess", {"raw_segments": raw_segments, "speaker_centroids": speaker_centroids, **kwargs}))
        return {
            "segments": [
                {
                    "speaker_id": "SPEAKER_00",
                    "speaker": (kwargs.get("speaker_overrides") or {}).get("SPEAKER_00", "张总"),
                    "start": 0.0,
                    "end": 2.5,
                    "start_ms": 0,
                    "end_ms": 2500,
                    "text": "我们今天评审 FDBase 声纹方案。",
                    "channel": "mono",
                }
            ],
            "speaker_centroids": speaker_centroids,
            "speaker_matches": {
                "SPEAKER_00": {
                    "status": "confirmed",
                    "matched": True,
                    "voiceprint_id": "vp-2",
                    "name": (kwargs.get("speaker_overrides") or {}).get("SPEAKER_00", "张总"),
                    "similarity": 1.0,
                    "candidate_voiceprint_id": None,
                    "candidate_name": None,
                    "candidate_similarity": None,
                    "role": "contact",
                    "speaking_sec": 2.5,
                    "source": "override",
                }
            },
            "corrections_applied": [],
            "text": "我们今天评审 FDBase 声纹方案。",
            "embedding_model_id": "campp-192-v1",
            "elapsed_sec": 0.005,
        }

    def extract_voiceprint(self, audio_path: pathlib.Path, **kwargs) -> dict:
        assert audio_path.exists()
        self.seen_audio_paths.append(audio_path)
        self.calls.append(("extract_voiceprint", kwargs))
        return {
            "embedding_192d": [0.07216878] * 192,
            "embedding_model_id": "campp-192-v1",
            "quality_score": 0.91,
            "speech_duration_sec": 4.2,
            "detected_speakers": 1,
            "selected_speaker_id": "SPEAKER_00",
        }

    def evolve_diff(self, raw_text: str, edited_text: str) -> dict:
        self.calls.append(("evolve_diff", {"raw_text": raw_text, "edited_text": edited_text}))
        return {
            "diff_candidates": [
                {
                    "wrong": "飞地贝斯",
                    "right": "FDBase",
                    "occurrences": 1,
                    "pinyin_match": False,
                    "pinyin_near": True,
                }
            ],
            "count": 1,
        }

    def health_details(self) -> dict[str, str]:
        return {
            "deployment_mode": "mac_sidecar",
            "embedding_model_id": "campp-192-v1",
            "model_loaded": "false",
        }


class _AudioServer:
    def __init__(self):
        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                if self.path.startswith("/api/v1/ext/vfs-stream/"):
                    data = b"OggS" + b"\x11" * 1024
                    self.send_response(200)
                    self.send_header("Content-Type", "audio/ogg")
                    self.send_header("Content-Length", str(len(data)))
                    self.end_headers()
                    self.wfile.write(data)
                else:
                    self.send_response(404)
                    self.end_headers()

            def log_message(self, *_args):
                return

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.origin = f"http://127.0.0.1:{self.server.server_address[1]}"
        self._thread = threading.Thread(target=self.server.serve_forever, daemon=True)

    def __enter__(self):
        self._thread.start()
        return self

    def __exit__(self, *_exc):
        self.server.shutdown()
        self.server.server_close()
        self._thread.join(timeout=2)


def test_register_params_and_tool_specs():
    cfg = PluginConfig(
        endpoint="ws://127.0.0.1:8080/api/v1/ext/wire/ws",
        plugin_token="tok_test",
        deployment_mode="mac_sidecar",
    )
    specs = build_tool_specs("ext-local-asr")
    assert [s["name"] for s in specs] == [
        "asr.transcribe",
        "asr.reprocess",
        "asr.extract_voiceprint",
        "asr.evolve_diff",
    ]
    reg = build_register_params(cfg)
    assert reg["plugin_slug"] == "ext-local-asr"
    assert reg["manifest"]["schemaVersion"] == "fdbase.ext/v2"
    assert reg["manifest"]["slug"] == "ext-local-asr"
    assert "fdbase.asr/v1" in reg["capabilities"]
    assert len(reg["tools"]) == 4


def test_dispatch_four_asr_tools_and_temp_cleanup():
    with _AudioServer() as srv:
        cfg = PluginConfig(
            endpoint=f"ws://127.0.0.1:{srv.server.server_address[1]}/api/v1/ext/wire/ws",
            plugin_token="tok_secret_12345",
            deployment_mode="mac_sidecar",
        )
        svc = _StubService()
        disp = ExtLocalASRDispatcher(cfg, svc)

        # 1. tool.list & plugin.health
        listed, err = disp.dispatch("tool.list", None)
        assert err is None and len(listed) == 4
        health, err = disp.dispatch("plugin.health", None)
        assert err is None and health["healthy"] is True and health["details"]["model_loaded"] == "false"

        # 2. asr.transcribe via tool.invoke (accepting voiceprint_candidates & correction_rules aliases)
        res, err = disp.dispatch(
            "tool.invoke",
            {
                "tool_name": "asr.transcribe",
                "arguments": {
                    "audio_ticket_url": f"{srv.origin}/api/v1/ext/vfs-stream/tkt_meet_1",
                    "filename": "standup.ogg",
                    "channel_layout": "dual_track_lr",
                    "local_user_name": "大黄",
                    "hotwords": ["FDBase", "宇通"],
                    "voiceprint_candidates": [{"id": "vp-1", "name": "宇通", "centroid": [0.1] * 192}],
                    "correction_rules": [{"wrong": "飞地贝斯", "right": "FDBase", "mode": "literal"}],
                    "chinese_entities": ["宇通"],
                    "speakers_hint": 2,
                    "language": "zh",
                },
            },
        )
        assert err is None
        assert res["is_error"] is False
        assert res["data"]["embedding_model_id"] == "campp-192-v1"
        assert len(res["data"]["speaker_centroids"]["SPEAKER_00"]) == 192
        assert svc.calls[-1][0] == "transcribe"
        assert svc.calls[-1][1]["voiceprints"][0]["name"] == "宇通"
        assert svc.calls[-1][1]["corrections"][0]["right"] == "FDBase"
        # Temp audio file MUST be gone after completion
        assert not svc.seen_audio_paths[-1].exists()
        assert not svc.seen_audio_paths[-1].parent.exists()

        # 3. asr.transcribe on backend error still deletes temp file and scrubs secret
        svc.fail_next_transcribe = True
        res_err, rpc_err = disp.dispatch(
            "tool.invoke",
            {
                "tool_name": "asr.transcribe",
                "arguments": {"audio_ticket_url": "/api/v1/ext/vfs-stream/tkt_fail"},
            },
        )
        assert rpc_err is None
        assert res_err["is_error"] is True
        assert "tok_secret_12345" not in res_err["content"]
        assert not svc.seen_audio_paths[-1].exists()

        # 4. asr.transcribe SSRF blocked
        res_ssrf, rpc_err = disp.dispatch(
            "tool.invoke",
            {
                "tool_name": "asr.transcribe",
                "arguments": {"audio_ticket_url": "https://attacker.invalid/api/v1/ext/vfs-stream/tkt_evil"},
            },
        )
        assert rpc_err is None
        assert res_ssrf["is_error"] is True
        assert "origin" in res_ssrf["content"].lower() or "ssrf" in res_ssrf["content"].lower()

        # 5. asr.reprocess via legacy alias tool.call (0 GPU)
        res_re, err = disp.dispatch(
            "tool.call",
            {
                "tool_name": "asr.reprocess",
                "arguments": {
                    "raw_segments": [{"speaker_id": "SPEAKER_00", "start": 0.0, "end": 2.5, "text": "你好"}],
                    "speaker_centroids": {"SPEAKER_00": [0.1] * 192},
                    "speaker_overrides": {"SPEAKER_00": "张总"},
                    "voiceprints": [],
                    "corrections": [],
                    "chinese_entities": ["张总"],
                },
            },
        )
        assert err is None and res_re["is_error"] is False
        assert res_re["data"]["segments"][0]["speaker"] == "张总"

        # 6. asr.extract_voiceprint
        res_vp, err = disp.dispatch(
            "tool.invoke",
            {
                "tool_name": "asr.extract_voiceprint",
                "arguments": {
                    "audio_ticket_url": f"{srv.origin}/api/v1/ext/vfs-stream/tkt_vp_1",
                    "start_sec": 1.0,
                    "end_sec": 5.2,
                },
            },
        )
        assert err is None and res_vp["is_error"] is False
        assert len(res_vp["data"]["embedding_192d"]) == 192
        assert res_vp["data"]["quality_score"] == pytest.approx(0.91)
        assert not svc.seen_audio_paths[-1].exists()

        # 7. asr.evolve_diff
        res_ev, err = disp.dispatch(
            "tool.invoke",
            {
                "tool_name": "asr.evolve_diff",
                "arguments": {"raw_text": "飞地贝斯", "edited_text": "FDBase"},
            },
        )
        assert err is None and res_ev["is_error"] is False
        assert res_ev["data"]["count"] == 1
        assert res_ev["data"]["diff_candidates"][0]["right"] == "FDBase"

        # 8. Unknown tool / method / invalid params
        _, err_u = disp.dispatch("tool.invoke", {"tool_name": "asr.nonexistent", "arguments": {}})
        assert err_u is not None and err_u["code"] == CODE_METHOD_NOT_FOUND
        _, err_m = disp.dispatch("unknown.method", {})
        assert err_m is not None and err_m["code"] == CODE_METHOD_NOT_FOUND
        _, err_p = disp.dispatch("tool.invoke", "not-an-object")
        assert err_p is not None and err_p["code"] == CODE_INVALID_PARAMS
