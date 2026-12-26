from __future__ import annotations

import json
import os
import pathlib
import socket
import stat
import time
import urllib.error
import urllib.request
import wave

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
                    "speaker": "林晨",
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


def test_mac_tier_c_queue_depth_hysteresis_avoids_unload_while_queued(tmp_path: pathlib.Path):
    """When idle_unload_sec == 0 (Mac Tier C), queued requests reuse warm weights and unload only when drained."""
    import threading

    audio = tmp_path / "queued.wav"
    audio.write_bytes(b"RIFF0000")

    first_started = threading.Event()
    allow_first_finish = threading.Event()
    second_started = threading.Event()
    unload_count_when_second_started: list[int] = []
    call_idx = {"n": 0}

    asr = _TrackingASRBackend()
    diar = _TrackingDiarizerBackend()

    class _BarrierCoreService(_FakeCoreService):
        def transcribe_stateless(self, audio_path, *, asr_backend=None, diarizer_backend=None, **kwargs):
            call_idx["n"] += 1
            idx = call_idx["n"]
            if idx == 1:
                if asr_backend is not None and not asr_backend.loaded:
                    asr_backend.load()
                if diarizer_backend is not None:
                    diarizer_backend.diarize(audio_path)
                first_started.set()
                assert allow_first_finish.wait(timeout=3.0)
            else:
                unload_count_when_second_started.append(asr.unload_calls)
                second_started.set()
                if asr_backend is not None and not asr_backend.loaded:
                    asr_backend.load()
                if diarizer_backend is not None:
                    diarizer_backend.diarize(audio_path)
            return {
                "segments": [],
                "raw_segments": [],
                "text": f"call-{idx}",
                "speaker_centroids": {},
                "speaker_matches": {},
                "corrections_applied": [],
                "embedding_model_id": "campp-192-v1",
                "duration_sec": 1.0,
            }

    cfg = PluginConfig(deployment_mode="mac_sidecar", idle_unload_sec=0)
    rt = DualFormASRRuntime(
        cfg,
        core_service=_BarrierCoreService(),
        asr_backend_factory=lambda: asr,
        diarizer_backend_factory=lambda: diar,
    )

    results: list[dict] = []
    errors: list[BaseException] = []

    def run_job():
        try:
            results.append(rt.transcribe(audio))
        except BaseException as exc:
            errors.append(exc)

    t1 = threading.Thread(target=run_job)
    t1.start()
    assert first_started.wait(timeout=3.0)

    # Start second job while job 1 holds rt._lock; wait until job 2 registers in _pending_jobs.
    t2 = threading.Thread(target=run_job)
    t2.start()
    deadline = time.monotonic() + 2.0
    while time.monotonic() < deadline and int(rt.health_details()["queued_jobs"]) < 2:
        time.sleep(0.01)
    assert int(rt.health_details()["queued_jobs"]) == 2

    # Let job 1 finish: because job 2 is queued, weights MUST NOT unload between jobs!
    allow_first_finish.set()
    t1.join(timeout=3.0)
    t2.join(timeout=3.0)

    assert errors == []
    assert len(results) == 2
    assert second_started.is_set()
    assert unload_count_when_second_started == [0]
    assert asr.load_calls == 1
    # Once queue drains to 0, Mac Tier C unloads immediately to keep 0 resident VRAM.
    assert asr.unload_calls == 1
    assert diar.unload_calls == 1
    assert rt.is_model_loaded is False
    assert rt.health_details()["queued_jobs"] == "0"


def test_real_local_asr_service_contract_if_available(tmp_path: pathlib.Path):
    """Cross-repo contract test against real `local_asr.service` when available on PYTHONPATH."""
    try:
        import local_asr.backends as real_backends  # type: ignore[import-not-found]
        import local_asr.service as real_service  # type: ignore[import-not-found]
    except ImportError:
        pytest.skip("local_asr.service not on PYTHONPATH")

    # Verify LinuxGPUASRBackend & Speaker3DCAMPPDiarizerBackend satisfy runtime-checkable protocols
    gpu_asr = LinuxGPUASRBackend(engine="firered_asr2s", model_id="FireRedASR2S")
    gpu_diar = Speaker3DCAMPPDiarizerBackend()
    assert isinstance(gpu_asr, real_backends.ASRBackend)
    assert isinstance(gpu_diar, real_backends.DiarizerBackend)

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
            voiceprints=[{"id": "vp-cm", "name": "陈明", "role": "contact", "centroid": vec}],
            corrections=[{"wrong": "飞地贝斯", "right": "FDBase", "mode": "literal"}],
        )
        assert re["segments"][0]["speaker"] == "陈明"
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


def test_linux_gpu_asr_backend_waveform_batch_and_temp_cleanup(tmp_path: pathlib.Path):
    """Verify ASRBackend protocol compatibility with 16kHz float waveform batches (np.ndarray or sequences)."""
    try:
        import numpy as np  # type: ignore[import-not-found]

        clip_a: object = np.linspace(-0.5, 0.5, 1600, dtype=np.float32)
        clip_b: object = np.zeros(800, dtype=np.float32)
        clip_c: object = np.ones(400, dtype=np.float32) * 0.25
    except ImportError:
        clip_a = [-0.5, 0.0, 0.5] * 200
        clip_b = [0.0] * 400
        clip_c = [0.25] * 200

    seen_batches: list[list[str]] = []
    seen_dirs: list[pathlib.Path] = []
    seen_wav_meta: list[tuple[int, int, int, int]] = []

    class _PathOnlyGPUModel:
        def transcribe(self, wav_paths, **kwargs):
            assert kwargs.get("language") == "zh"
            assert kwargs.get("hotwords") == ["FDBase"]
            seen_batches.append(list(wav_paths))
            results = []
            for p_str in wav_paths:
                p = pathlib.Path(p_str)
                assert p.is_file()
                dir_mode = stat.S_IMODE(os.stat(p.parent).st_mode)
                file_mode = stat.S_IMODE(os.stat(p).st_mode)
                assert dir_mode == 0o700
                assert file_mode == 0o600
                seen_dirs.append(p.parent)
                with wave.open(str(p), "rb") as wf:
                    seen_wav_meta.append((wf.getnchannels(), wf.getsampwidth(), wf.getframerate(), wf.getnframes()))
                results.append({"text": f"ok:{p.name}", "language": "zh"})
            return results

    nested_tmp = tmp_path / "ephemeral_clips"
    gpu_asr = LinuxGPUASRBackend(
        engine="firered_asr2s",
        model_id="FireRedASR2S",
        batch_size=2,
        temp_base_dir=str(nested_tmp),
    )
    gpu_asr._model = _PathOnlyGPUModel()

    # Empty batch returns [] without touching disk
    assert gpu_asr.transcribe_batch([]) == []

    # 3 waveform clips with batch_size=2 -> 2 batches (2 + 1), exact ordering, temp dirs cleaned in finally
    outs = gpu_asr.transcribe_batch(
        [clip_a, clip_b, clip_c],
        language="zh",
        hotwords=["FDBase"],
        batch_size=2,
    )
    assert len(outs) == 3
    assert [len(b) for b in seen_batches] == [2, 1]
    assert [o["text"] for o in outs] == ["ok:clip_0000.wav", "ok:clip_0001.wav", "ok:clip_0000.wav"]
    assert all(ch == 1 and sw == 2 and sr == 16000 and frames > 0 for ch, sw, sr, frames in seen_wav_meta)
    assert all(not d.exists() for d in seen_dirs)

    # Single transcribe_audio accepts waveform clip as well as Path
    single_out = gpu_asr.transcribe_audio(clip_a, language="zh", hotwords=["FDBase"])
    assert single_out["text"] == "ok:clip_0000.wav"
    assert all(not d.exists() for d in seen_dirs)

    # Error during inference MUST still delete ephemeral 0700 temp clip dir
    failing_dirs: list[pathlib.Path] = []

    class _FailingGPUModel:
        def transcribe(self, wav_paths, **_kwargs):
            failing_dirs.append(pathlib.Path(wav_paths[0]).parent)
            raise RuntimeError("cuda oom")

    gpu_asr._model = _FailingGPUModel()
    with pytest.raises(RuntimeError, match="cuda oom"):
        gpu_asr.transcribe_batch([clip_a], language="zh")
    assert len(failing_dirs) == 1 and not failing_dirs[0].exists()

    # Model declaring accepts_waveform=True receives raw arrays directly without disk writes
    received_raw: list[object] = []

    class _WaveformNativeModel:
        accepts_waveform = True

        def transcribe(self, clips, **_kwargs):
            received_raw.extend(clips)
            return [{"text": f"native-{i}", "language": "zh"} for i in range(len(clips))]

    gpu_asr._model = _WaveformNativeModel()
    native_outs = gpu_asr.transcribe_batch([clip_a, clip_b], language="zh")
    assert [o["text"] for o in native_outs] == ["native-0", "native-1"]
    assert received_raw[0] is clip_a and received_raw[1] is clip_b


def test_local_http_compat_healthz_and_transcriptions(tmp_path: pathlib.Path):
    asr = _TrackingASRBackend()
    diar = _TrackingDiarizerBackend()
    uncreated_tmp_dir = tmp_path / "nested" / "asr-http-tmp"
    cfg = PluginConfig(
        deployment_mode="mac_sidecar",
        asr_model="Qwen3-ASR-1.7B-8bit",
        enable_http_compat=True,
        http_listen_addr="127.0.0.1:0",
        http_compat_api_token="http_tok_999",
        temp_base_dir=str(uncreated_tmp_dir),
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

        # 1. Both GET /healthz and GET /health return unified probe contract
        for path in ("/healthz", "/health"):
            with urllib.request.urlopen(f"{base}{path}", timeout=3) as resp:
                assert resp.status == 200
                h = json.loads(resp.read().decode("utf-8"))
                assert h["ok"] is True
                assert h["status"] == "ok"
                assert h["healthy"] is True
                assert h["state"] == "ready"
                assert h["engine"] == "ext-local-asr"
                assert h["models"] == ["Qwen3-ASR-1.7B-8bit"]
                assert h["plugin_slug"] == "ext-local-asr"
                assert h["embedding_model_id"] == "campp-192-v1"

        # 2. POST /v1/audio/transcriptions without auth -> 401
        req_unauth = urllib.request.Request(f"{base}/v1/audio/transcriptions", data=b"", method="POST")
        with pytest.raises(urllib.error.HTTPError) as exc_info:
            urllib.request.urlopen(req_unauth, timeout=3)
        assert exc_info.value.code == 401

        # 3. Malformed non-integer Content-Length -> clean 400 (no ValueError 500)
        with socket.create_connection(("127.0.0.1", srv.port), timeout=3) as raw_sock:
            raw_req = (
                "POST /v1/audio/transcriptions HTTP/1.1\r\n"
                f"Host: 127.0.0.1:{srv.port}\r\n"
                "Authorization: Bearer http_tok_999\r\n"
                "Content-Length: not-an-int\r\n"
                "Connection: close\r\n\r\n"
            ).encode("ascii")
            raw_sock.sendall(raw_req)
            raw_resp = b""
            while True:
                chunk = raw_sock.recv(4096)
                if not chunk:
                    break
                raw_resp += chunk
        assert raw_resp.startswith(b"HTTP/1.0 400 ") or raw_resp.startswith(b"HTTP/1.1 400 ")
        assert b"invalid Content-Length" in raw_resp

        # 4. POST /v1/audio/transcriptions with multipart audio + Bearer token + auto-created 0700 temp_base_dir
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
            assert data["segments"][0]["speaker"] == "林晨"
            assert data["embedding_model_id"] == "campp-192-v1"

        assert uncreated_tmp_dir.is_dir()
        assert stat.S_IMODE(os.stat(uncreated_tmp_dir).st_mode) == 0o700
        assert list(uncreated_tmp_dir.iterdir()) == []
    finally:
        srv.stop()
        rt.close()


def test_local_http_compat_v1_asr_routes_and_ssrf_guard(tmp_path: pathlib.Path):
    """End-to-end tests for desktop compute_node.rs /v1/asr/* JSON routes, payload flattening & SSRF."""
    import http.server
    import threading

    from ext_local_asr.wire_protocol import ExtLocalASRDispatcher

    class _TicketHandler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path.startswith("/api/v1/ext/vfs-stream/"):
                payload = b"OggS" + (b"\x22" * 512)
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

    ticket_srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _TicketHandler)
    ticket_origin = f"http://127.0.0.1:{ticket_srv.server_address[1]}"
    ticket_thread = threading.Thread(target=ticket_srv.serve_forever, daemon=True)
    ticket_thread.start()

    seen_kwargs: dict[str, dict] = {}

    class _RecordingCoreService(_FakeCoreService):
        def transcribe_stateless(self, audio_path, **kwargs):
            seen_kwargs["transcribe"] = dict(kwargs)
            assert pathlib.Path(audio_path).is_file()
            return super().transcribe_stateless(audio_path, **kwargs)

        def reprocess_stateless(self, raw_segments, speaker_centroids, **kwargs):
            seen_kwargs["reprocess"] = {
                "raw_segments": raw_segments,
                "speaker_centroids": speaker_centroids,
                **kwargs,
            }
            return super().reprocess_stateless(raw_segments, speaker_centroids, **kwargs)

        def extract_voiceprint_stateless(self, audio_path, **kwargs):
            seen_kwargs["extract_voiceprint"] = dict(kwargs)
            assert pathlib.Path(audio_path).is_file()
            return super().extract_voiceprint_stateless(audio_path, **kwargs)

        def evolve_diff_stateless(self, raw_text, edited_text):
            seen_kwargs["evolve_diff"] = {"raw_text": raw_text, "edited_text": edited_text}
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

    asr = _TrackingASRBackend()
    diar = _TrackingDiarizerBackend()
    tmp_dir = tmp_path / "asr-v1-tmp"
    cfg = PluginConfig(
        deployment_mode="mac_sidecar",
        asr_model="Qwen3-ASR-1.7B-8bit",
        endpoint=f"ws://127.0.0.1:{ticket_srv.server_address[1]}/api/v1/ext/wire/ws",
        plugin_token="plug_tok_secret_777",
        allowed_host_origins=(ticket_origin,),
        enable_http_compat=True,
        http_listen_addr="127.0.0.1:0",
        http_compat_api_token="http_tok_v1_888",
        max_frame_bytes=64 * 1024,
        temp_base_dir=str(tmp_dir),
    )
    core = _RecordingCoreService()
    rt = DualFormASRRuntime(
        cfg,
        core_service=core,
        asr_backend_factory=lambda: asr,
        diarizer_backend_factory=lambda: diar,
    )
    dispatcher = ExtLocalASRDispatcher(cfg, rt)
    srv = LocalHTTPCompatServer(cfg, rt, dispatcher=dispatcher)
    srv.start()

    def _post_json(path: str, body_obj: object, token: str | None = "http_tok_v1_888"):
        raw = json.dumps(body_obj).encode("utf-8") if not isinstance(body_obj, bytes) else body_obj
        headers = {"Content-Type": "application/json"}
        if token is not None:
            headers["Authorization"] = f"Bearer {token}"
        req = urllib.request.Request(f"http://127.0.0.1:{srv.port}{path}", data=raw, method="POST", headers=headers)
        return urllib.request.urlopen(req, timeout=3)

    try:
        # 1. GET /v1/models
        with urllib.request.urlopen(f"http://127.0.0.1:{srv.port}/v1/models", timeout=3) as resp:
            assert resp.status == 200
            models_resp = json.loads(resp.read().decode("utf-8"))
            assert models_resp["object"] == "list"
            assert models_resp["data"][0]["id"] == "Qwen3-ASR-1.7B-8bit"

        # 2. Unauthorized /v1/asr/transcribe -> 401
        with pytest.raises(urllib.error.HTTPError) as exc_401:
            _post_json("/v1/asr/transcribe", {"audio_ticket_url": "/api/v1/ext/vfs-stream/tkt_1"}, token=None)
        assert exc_401.value.code == 401

        # 3. Oversized body (> max_frame_bytes) -> 413
        with pytest.raises(urllib.error.HTTPError) as exc_413:
            _post_json("/v1/asr/evolve_diff", b"{" + (b" " * (70 * 1024)) + b"}")
        assert exc_413.value.code == 413

        # 4. Invalid JSON -> 400
        with pytest.raises(urllib.error.HTTPError) as exc_400:
            _post_json("/v1/asr/evolve_diff", b"not-json")
        assert exc_400.value.code == 400

        # 5. POST /v1/asr/reprocess (0 GPU; nested payload flattened cleanly)
        with _post_json(
            "/v1/asr/reprocess",
            {
                "request_id": "req-re-1",
                "engine": "ext-local-asr",
                "action": "reprocess",
                "payload": {
                    "raw_segments": [{"speaker_id": "SPEAKER_00", "start": 0.0, "end": 1.0, "text": "hello"}],
                    "speaker_centroids": {"SPEAKER_00": [0.1] * 192},
                    "speaker_overrides": {"SPEAKER_00": "陈明"},
                    "chinese_entities": ["陈明"],
                },
            },
        ) as resp:
            assert resp.status == 200
            re_data = json.loads(resp.read().decode("utf-8"))
            assert re_data["text"] == "reprocessed"
            assert re_data["embedding_model_id"] == "campp-192-v1"
        assert seen_kwargs["reprocess"]["speaker_overrides"] == {"SPEAKER_00": "陈明"}
        assert asr.load_calls == 0  # strictly 0 GPU

        # 6. POST /v1/asr/evolve_diff (top-level or nested payload)
        with _post_json(
            "/v1/asr/evolve_diff",
            {
                "engine": "ext-local-asr",
                "action": "evolve_diff",
                "payload": {"raw_text": "飞地贝斯", "edited_text": "FDBase"},
            },
        ) as resp:
            assert resp.status == 200
            ev_data = json.loads(resp.read().decode("utf-8"))
            assert ev_data["count"] == 1
            assert ev_data["diff_candidates"][0]["right"] == "FDBase"

        # 7. POST /v1/asr/transcribe (LocalAsrTranscribeRequest with nested payload + ticket streaming)
        with _post_json(
            "/v1/asr/transcribe",
            {
                "request_id": "req-tr-1",
                "engine": "ext-local-asr",
                "action": "transcribe",
                "audio_ticket_url": f"{ticket_origin}/api/v1/ext/vfs-stream/tkt_desktop_1",
                "channel_layout": "dual_track_lr",
                "hotwords": ["FDBase", "声纹"],
                "speakers_hint": 2,
                "language": "zh",
                "payload": {
                    "filename": "desk.ogg",
                    "voiceprints": [{"id": "vp-1", "name": "林晨", "centroid": [0.1] * 192}],
                    "corrections": [{"wrong": "飞地贝斯", "right": "FDBase", "mode": "literal"}],
                    "chinese_entities": ["林晨"],
                },
            },
        ) as resp:
            assert resp.status == 200
            tr_data = json.loads(resp.read().decode("utf-8"))
            assert tr_data["text"] == "零常驻显存测试"
            assert tr_data["channel_layout"] == "dual_track_lr"
            assert tr_data["backend_mode"] == "mac_sidecar"
        assert seen_kwargs["transcribe"]["hotwords"] == ["FDBase", "声纹"]
        assert seen_kwargs["transcribe"]["voiceprints"][0]["name"] == "林晨"
        assert seen_kwargs["transcribe"]["corrections"][0]["right"] == "FDBase"
        assert tmp_dir.is_dir() and list(tmp_dir.iterdir()) == []  # temp file cleaned in finally

        # 8. POST /v1/asr/extract_voiceprint
        with _post_json(
            "/v1/asr/extract_voiceprint",
            {
                "engine": "ext-local-asr",
                "action": "extract_voiceprint",
                "audio_ticket_url": "/api/v1/ext/vfs-stream/tkt_vp_2",
                "payload": {"start_sec": 0.5, "end_sec": 3.5},
            },
        ) as resp:
            assert resp.status == 200
            vp_data = json.loads(resp.read().decode("utf-8"))
            assert len(vp_data["embedding_192d"]) == 192
            assert vp_data["quality_score"] == pytest.approx(0.88)
        assert seen_kwargs["extract_voiceprint"]["start_sec"] == pytest.approx(0.5)
        assert seen_kwargs["extract_voiceprint"]["end_sec"] == pytest.approx(3.5)
        assert list(tmp_dir.iterdir()) == []

        # 9. SSRF rejection on /v1/asr/transcribe and /v1/asr/extract_voiceprint -> 400
        for route, bad_url in (
            ("/v1/asr/transcribe", "https://evil.example.com/api/v1/ext/vfs-stream/tkt_evil"),
            ("/v1/asr/extract_voiceprint", "http://169.254.169.254/api/v1/ext/vfs-stream/tkt_meta"),
        ):
            with pytest.raises(urllib.error.HTTPError) as exc_ssrf:
                _post_json(route, {"audio_ticket_url": bad_url})
            assert exc_ssrf.value.code == 400
            err_body = json.loads(exc_ssrf.value.read().decode("utf-8"))
            assert "ssrf" in err_body["error"]["message"].lower() or "origin" in err_body["error"]["message"].lower()

        # 10. Upstream backend failure -> 502 with secret scrubbed and temp dir clean
        core.fail_transcribe = True
        with pytest.raises(urllib.error.HTTPError) as exc_502:
            _post_json(
                "/v1/asr/transcribe",
                {"audio_ticket_url": "/api/v1/ext/vfs-stream/tkt_boom"},
            )
        assert exc_502.value.code == 502
        err_502 = json.loads(exc_502.value.read().decode("utf-8"))
        assert "plug_tok_secret_777" not in err_502["error"]["message"]
        assert "http_tok_v1_888" not in err_502["error"]["message"]
        assert list(tmp_dir.iterdir()) == []
    finally:
        srv.stop()
        rt.close()
        ticket_srv.shutdown()
        ticket_srv.server_close()
        ticket_thread.join(timeout=2)
