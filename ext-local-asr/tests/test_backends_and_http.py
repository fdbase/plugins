from __future__ import annotations

import json
import pathlib
import time
import urllib.error
import urllib.request

import pytest

from ext_local_asr.backends import (
    BackendUnavailableError,
    DualFormASRRuntime,
    LinuxGPUASRBackend,
    Speaker3DCAMPPDiarizerBackend,
    resolve_deployment_mode,
)
from ext_local_asr.config import PluginConfig
from ext_local_asr.http_compat import LocalHTTPCompatServer


class _TrackingASRBackend:
    def __init__(self, model_id: str = "mock-asr"):
        self.model_id = model_id
        self.loaded = False
        self.load_calls = 0
        self.unload_calls = 0

    def load(self):
        self.loaded = True
        self.load_calls += 1

    def preload_async(self):
        self.load()

    def wait_ready(self):
        return self

    def unload(self):
        self.loaded = False
        self.unload_calls += 1

    def transcribe_audio(self, audio_path, **kwargs):
        if not self.loaded:
            self.load()
        return {"text": "测试转写", "language": "zh", "segments": []}

    def transcribe_batch(self, audio_paths, **kwargs):
        return [self.transcribe_audio(p, **kwargs) for p in audio_paths]


class _TrackingDiarizerBackend:
    embedding_model_id = "campp-192-v1"

    def __init__(self):
        self.loaded = False
        self.unload_calls = 0

    def diarize(self, wav16k_path, **kwargs):
        self.loaded = True
        return {
            "segments": [{"speaker": "SPEAKER_00", "start": 0.0, "end": 2.0}],
            "embeddings": {"SPEAKER_00": [0.07216878] * 192},
        }

    def unload(self):
        self.loaded = False
        self.unload_calls += 1


class _FakeCoreService:
    def __init__(self, fail_transcribe: bool = False):
        self.fail_transcribe = fail_transcribe

    def transcribe_stateless(self, audio_path, *, asr_backend=None, diarizer_backend=None, **kwargs):
        if asr_backend is not None:
            asr_backend.load()
        if diarizer_backend is not None:
            diarizer_backend.diarize(audio_path)
        if self.fail_transcribe:
            raise RuntimeError("inference failed")
        return {
            "segments": [
                {
                    "speaker_id": "SPEAKER_00",
                    "speaker": "大黄",
                    "start": 0.0,
                    "end": 1.5,
                    "start_ms": 0,
                    "end_ms": 1500,
                    "text": "零常驻显存测试",
                    "channel": "mono",
                }
            ],
            "raw_segments": [
                {
                    "speaker_id": "SPEAKER_00",
                    "speaker": None,
                    "start": 0.0,
                    "end": 1.5,
                    "start_ms": 0,
                    "end_ms": 1500,
                    "text": "零常驻显存测试",
                    "channel": "mono",
                }
            ],
            "text": "零常驻显存测试",
            "speaker_centroids": {"SPEAKER_00": [0.07216878] * 192},
            "speaker_matches": {},
            "corrections_applied": [],
            "embedding_model_id": "campp-192-v1",
            "language": "zh",
            "duration_sec": 1.5,
            "channel_layout": kwargs.get("channel_layout", "mono"),
            "hotwords_used": list(kwargs.get("hotwords") or []),
            "elapsed_sec": 0.05,
        }

    def reprocess_stateless(self, raw_segments, speaker_centroids, **kwargs):
        return {
            "segments": raw_segments,
            "speaker_centroids": speaker_centroids,
            "speaker_matches": {},
            "corrections_applied": [],
            "text": "reprocessed",
            "embedding_model_id": "campp-192-v1",
            "elapsed_sec": 0.002,
        }

    def extract_voiceprint_stateless(self, audio_path, *, diarizer_backend=None, **kwargs):
        if diarizer_backend is not None:
            diarizer_backend.diarize(audio_path)
        return {
            "embedding_192d": [0.07216878] * 192,
            "embedding_model_id": "campp-192-v1",
            "quality_score": 0.88,
            "speech_duration_sec": 2.0,
            "detected_speakers": 1,
            "selected_speaker_id": "SPEAKER_00",
        }

    def evolve_diff_stateless(self, raw_text, edited_text):
        return {"diff_candidates": [], "count": 0}


def test_resolve_deployment_mode():
    assert resolve_deployment_mode("mac_sidecar") == "mac_sidecar"
    assert resolve_deployment_mode("linux_gpu_oci") == "linux_gpu_oci"
    assert resolve_deployment_mode("auto", system="Darwin", machine="arm64") == "mac_sidecar"
    assert resolve_deployment_mode("auto", system="Linux", machine="x86_64") == "linux_gpu_oci"


def test_form_a_mac_sidecar_zero_resident_vram_and_unload_on_error(tmp_path: pathlib.Path):
    audio = tmp_path / "sample.wav"
    audio.write_bytes(b"RIFF0000")

    asr = _TrackingASRBackend()
    diar = _TrackingDiarizerBackend()
    cfg = PluginConfig(deployment_mode="mac_sidecar", idle_unload_sec=0)
    rt = DualFormASRRuntime(
        cfg,
        core_service=_FakeCoreService(),
        asr_backend_factory=lambda: asr,
        diarizer_backend_factory=lambda: diar,
    )

    # Zero preloaded models at startup
    assert rt.is_model_loaded is False
    assert asr.load_calls == 0

    # reprocess & evolve_diff must never load models (0 GPU)
    rt.reprocess([], {})
    rt.evolve_diff("a", "b")
    assert asr.load_calls == 0 and diar.unload_calls == 0

    # transcribe loads on demand and unloads immediately
    out = rt.transcribe(audio)
    assert out["backend_mode"] == "mac_sidecar"
    assert asr.load_calls == 1
    assert asr.unload_calls == 1
    assert diar.unload_calls == 1
    assert rt.is_model_loaded is False

    # Even when inference fails, models MUST be unloaded
    rt_fail = DualFormASRRuntime(
        cfg,
        core_service=_FakeCoreService(fail_transcribe=True),
        asr_backend_factory=lambda: asr,
        diarizer_backend_factory=lambda: diar,
    )
    with pytest.raises(RuntimeError, match="inference failed"):
        rt_fail.transcribe(audio)
    assert asr.unload_calls == 2
    assert diar.unload_calls == 2
    assert rt_fail.is_model_loaded is False


def test_real_local_asr_service_contract_if_available(tmp_path: pathlib.Path):
    """Cross-repo contract test against real `local_asr.service` when available on PYTHONPATH."""
    try:
        import local_asr.service as real_service  # type: ignore[import-not-found]
    except ImportError:
        pytest.skip("local_asr.service not on PYTHONPATH")

    cfg = PluginConfig(deployment_mode="mac_sidecar", idle_unload_sec=0)
    rt = DualFormASRRuntime(cfg, core_service=real_service)
    try:
        # 1. Zero-GPU evolve_diff
        ev = rt.evolve_diff("今天讨论飞地贝斯的声纹方案", "今天讨论FDBase的声纹方案")
        assert ev["count"] >= 1
        assert any(c["right"] == "FDBase" for c in ev["diff_candidates"])

        # 2. Zero-GPU reprocess
        vec = [0.0] * 192
        vec[0] = 1.0
        re = rt.reprocess(
            [{"speaker_id": "SPEAKER_01", "start": 0.0, "end": 2.0, "text": "飞地贝斯很好用"}],
            {"SPEAKER_01": vec},
            voiceprints=[{"id": "vp-yt", "name": "宇通", "role": "contact", "centroid": vec}],
            corrections=[{"wrong": "飞地贝斯", "right": "FDBase", "mode": "literal"}],
        )
        assert re["segments"][0]["speaker"] == "宇通"
        assert re["segments"][0]["text"] == "FDBase很好用"
        assert re["embedding_model_id"] == "campp-192-v1"
        assert rt.is_model_loaded is False
    finally:
        rt.close()


def test_form_b_linux_gpu_idle_unload_and_skeleton_errors(tmp_path: pathlib.Path):
    audio = tmp_path / "clip.ogg"
    audio.write_bytes(b"OggS0000")

    asr = _TrackingASRBackend(model_id="FireRedASR2S")
    diar = _TrackingDiarizerBackend()
    cfg = PluginConfig(
        deployment_mode="linux_gpu_oci",
        linux_gpu_engine="firered_asr2s",
        diarizer_engine="speaker3d_campp",
        idle_unload_sec=0.12,
    )
    rt = DualFormASRRuntime(
        cfg,
        core_service=_FakeCoreService(),
        asr_backend_factory=lambda: asr,
        diarizer_backend_factory=lambda: diar,
    )
    try:
        out1 = rt.transcribe(audio)
        assert out1["backend_mode"] == "linux_gpu_oci"
        # Kept warm during idle window
        assert rt.is_model_loaded is True
        assert asr.unload_calls == 0

        # Second call reuses warm backend without reloading
        rt.transcribe(audio)
        assert asr.load_calls >= 1 and asr.unload_calls == 0

        # After idle_unload_sec expires, models unload automatically
        deadline = time.monotonic() + 1.5
        while time.monotonic() < deadline and rt.is_model_loaded:
            time.sleep(0.03)
        assert rt.is_model_loaded is False
        assert asr.unload_calls == 1
        assert diar.unload_calls == 1
    finally:
        rt.close()

    # Verify Linux GPU skeletons declare isomorphic CAM++ 192d space and fail cleanly without GPU libs
    gpu_asr = LinuxGPUASRBackend(engine="firered_asr2s", model_id="FireRedASR2S")
    assert gpu_asr.engine == "firered_asr2s"
    with pytest.raises(BackendUnavailableError):
        gpu_asr.load()

    gpu_diar = Speaker3DCAMPPDiarizerBackend()
    assert gpu_diar.embedding_model_id == "campp-192-v1"
    with pytest.raises(BackendUnavailableError):
        gpu_diar.diarize(audio)


def test_local_http_compat_healthz_and_transcriptions():
    asr = _TrackingASRBackend()
    diar = _TrackingDiarizerBackend()
    cfg = PluginConfig(
        deployment_mode="mac_sidecar",
        enable_http_compat=True,
        http_listen_addr="127.0.0.1:0",
        http_compat_api_token="http_tok_999",
    )
    rt = DualFormASRRuntime(
        cfg,
        core_service=_FakeCoreService(),
        asr_backend_factory=lambda: asr,
        diarizer_backend_factory=lambda: diar,
    )
    srv = LocalHTTPCompatServer(cfg, rt)
    srv.start()
    try:
        base = f"http://127.0.0.1:{srv.port}"

        # 1. GET /healthz
        with urllib.request.urlopen(f"{base}/healthz", timeout=3) as resp:
            assert resp.status == 200
            h = json.loads(resp.read().decode("utf-8"))
            assert h["healthy"] is True
            assert h["plugin_slug"] == "ext-local-asr"
            assert h["embedding_model_id"] == "campp-192-v1"

        # 2. POST /v1/audio/transcriptions without auth -> 401
        req_unauth = urllib.request.Request(f"{base}/v1/audio/transcriptions", data=b"", method="POST")
        with pytest.raises(urllib.error.HTTPError) as exc_info:
            urllib.request.urlopen(req_unauth, timeout=3)
        assert exc_info.value.code == 401

        # 3. POST /v1/audio/transcriptions with multipart audio + Bearer token
        boundary = "----FDBaseTestBoundary"
        body = (
            f"--{boundary}\r\n"
            f'Content-Disposition: form-data; name="model"\r\n\r\n'
            f"Qwen3-ASR-1.7B-8bit\r\n"
            f"--{boundary}\r\n"
            f'Content-Disposition: form-data; name="language"\r\n\r\n'
            f"zh\r\n"
            f"--{boundary}\r\n"
            f'Content-Disposition: form-data; name="file"; filename="clip.wav"\r\n'
            f"Content-Type: audio/wav\r\n\r\n"
            f"RIFF1234WAVE\r\n"
            f"--{boundary}--\r\n"
        ).encode("utf-8")
        req_ok = urllib.request.Request(
            f"{base}/v1/audio/transcriptions",
            data=body,
            method="POST",
            headers={
                "Authorization": "Bearer http_tok_999",
                "Content-Type": f"multipart/form-data; boundary={boundary}",
            },
        )
        with urllib.request.urlopen(req_ok, timeout=3) as resp:
            assert resp.status == 200
            data = json.loads(resp.read().decode("utf-8"))
            assert data["task"] == "transcribe"
            assert data["text"] == "零常驻显存测试"
            assert data["segments"][0]["speaker"] == "大黄"
            assert data["embedding_model_id"] == "campp-192-v1"
    finally:
        srv.stop()
        rt.close()
