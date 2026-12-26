"""Dual-form ASR & diarization runtime (Mac Tier C Sidecar + Linux GPU Tier D OCI).

Apache-2.0 License.
"""

from __future__ import annotations

import array
import contextlib
import importlib
import math
import os
import pathlib
import platform
import shutil
import sys
import tempfile
import threading
import wave
from typing import Any, Callable, Iterator, Protocol, Sequence

from .config import PluginConfig

EMBEDDING_MODEL_ID = "campp-192-v1"
SUPPORTED_LINUX_GPU_ENGINES = frozenset({"firered_asr2s", "qwen3_asr_vllm", "qwen3_asr_pytorch"})


class BackendUnavailableError(RuntimeError):
    """Raised when an optional platform inference runtime (MLX/CoreML or PyTorch/vLLM) is missing."""


class ASRBackendProtocol(Protocol):
    model_id: str

    def load(self) -> Any: ...
    def preload_async(self) -> Any: ...
    def wait_ready(self) -> Any: ...
    def unload(self) -> None: ...
    def transcribe_audio(
        self,
        audio: str | pathlib.Path | Any,
        *,
        language: str | None = None,
        hotwords: list[str] | None = None,
        system_prompt: str | None = None,
        chunk_duration: float = 300.0,
        max_tokens: int = 4096,
    ) -> dict[str, Any]: ...
    def transcribe_batch(
        self,
        clips: Sequence[str | pathlib.Path | Any],
        *,
        language: str | None = None,
        hotwords: list[str] | None = None,
        system_prompt: str | None = None,
        batch_size: int = 8,
        max_tokens: int = 2048,
    ) -> list[dict[str, Any]]: ...


class DiarizerBackendProtocol(Protocol):
    embedding_model_id: str

    def diarize(self, wav16k_path: pathlib.Path, **kwargs: Any) -> dict[str, Any]: ...
    def unload(self) -> None: ...


def resolve_deployment_mode(
    configured_mode: str,
    *,
    system: str | None = None,
    machine: str | None = None,
) -> str:
    """Resolve effective deployment form: `mac_sidecar` (Tier C) or `linux_gpu_oci` (Tier D)."""
    mode = (configured_mode or "auto").strip().lower()
    if mode in ("mac_sidecar", "linux_gpu_oci"):
        return mode
    sys_name = (system or platform.system()).lower()
    arch = (machine or platform.machine()).lower()
    if sys_name == "darwin" and arch in ("arm64", "aarch64"):
        return "mac_sidecar"
    return "linux_gpu_oci"


def _is_path_like(item: Any) -> bool:
    return isinstance(item, (str, os.PathLike))


def _waveform_to_pcm16_bytes(waveform: Any) -> bytes:
    """Convert a 1D float/int audio waveform (`np.ndarray` or sequence) to PCM16 LE bytes."""
    if hasattr(waveform, "ndim") and hasattr(waveform, "dtype"):
        # Fast path for numpy.ndarray without making numpy a hard runtime dependency.
        import numpy as np  # type: ignore[import-not-found]

        arr = np.asarray(waveform)
        if arr.ndim > 1:
            arr = arr.mean(axis=-1)
        if np.issubdtype(arr.dtype, np.integer):
            pcm = np.clip(arr, -32768, 32767).astype("<i2", copy=False)
        else:
            clipped = np.clip(np.nan_to_num(arr.astype(np.float32, copy=False)), -1.0, 1.0)
            pcm = np.round(clipped * 32767.0).astype("<i2")
        return pcm.tobytes()

    if isinstance(waveform, (bytes, bytearray)):
        return bytes(waveform)

    samples = array.array("h")
    for raw in waveform:
        val = float(raw)
        if not math.isfinite(val):
            val = 0.0
        clamped = max(-1.0, min(1.0, val))
        samples.append(int(round(clamped * 32767.0)))
    if sys.byteorder != "little":
        samples.byteswap()
    return samples.tobytes()


def _write_wav16k_file(waveform: Any, out_path: pathlib.Path, sample_rate: int = 16000) -> None:
    pcm_bytes = _waveform_to_pcm16_bytes(waveform)
    fd = os.open(str(out_path), os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "wb") as raw_fh:
        with wave.open(raw_fh, "wb") as wf:
            wf.setnchannels(1)
            wf.setsampwidth(2)
            wf.setframerate(sample_rate)
            wf.writeframes(pcm_bytes)


class LinuxGPUASRBackend:
    """Pluggable Linux GPU Tier D OCI ASR backend skeleton.

    Supports FireRedASR2S, vLLM Qwen3-ASR, and PyTorch Qwen3-ASR under the exact
    `ASRBackend` protocol consumed by `local_asr.service.transcribe_stateless`
    (accepting both `str | Path` and 16kHz `np.ndarray` waveform clips).
    """

    def __init__(
        self,
        *,
        engine: str = "firered_asr2s",
        model_id: str = "FireRedASR2S",
        device: str = "cuda",
        batch_size: int = 8,
        temp_base_dir: str | None = None,
    ) -> None:
        eng = (engine or "firered_asr2s").strip().lower()
        if eng not in SUPPORTED_LINUX_GPU_ENGINES:
            raise ValueError(
                f"unsupported linux_gpu_engine {engine!r}; expected one of {sorted(SUPPORTED_LINUX_GPU_ENGINES)}"
            )
        self.engine = eng
        self.model_id = model_id
        self.device = device
        self.batch_size = max(1, int(batch_size))
        self.temp_base_dir = temp_base_dir
        self._model: Any = None
        self._lock = threading.Lock()

    @property
    def is_loaded(self) -> bool:
        return self._model is not None

    def load(self) -> Any:
        with self._lock:
            if self._model is not None:
                return self._model
            if self.engine == "firered_asr2s":
                self._model = self._load_firered()
            elif self.engine == "qwen3_asr_vllm":
                self._model = self._load_qwen3_vllm()
            else:
                self._model = self._load_qwen3_pytorch()
            return self._model

    def preload_async(self) -> None:
        # Linux GPU containers load synchronously on first job or via warm-up thread.
        self.load()

    def wait_ready(self) -> Any:
        return self.load()

    def _load_firered(self) -> Any:
        try:
            mod = importlib.import_module("fireredasr.models.fireredasr")
        except ImportError as exc:
            raise BackendUnavailableError(
                "FireRedASR2S runtime is not installed in this environment. "
                "Install PyTorch + fireredasr inside the Linux GPU Tier D OCI image."
            ) from exc
        return mod.FireRedAsr.from_pretrained("aed", self.model_id)

    def _load_qwen3_vllm(self) -> Any:
        try:
            vllm = importlib.import_module("vllm")
        except ImportError as exc:
            raise BackendUnavailableError(
                "vLLM runtime is not installed in this environment. "
                "Install vllm inside the Linux GPU Tier D OCI image."
            ) from exc
        return vllm.LLM(model=self.model_id)

    def _load_qwen3_pytorch(self) -> Any:
        try:
            transformers = importlib.import_module("transformers")
        except ImportError as exc:
            raise BackendUnavailableError(
                "PyTorch transformers runtime is not installed in this environment. "
                "Install torch + transformers inside the Linux GPU Tier D OCI image."
            ) from exc
        return transformers.AutoModelForSpeechSeq2Seq.from_pretrained(self.model_id)

    @contextlib.contextmanager
    def _materialize_wav_paths(
        self,
        items: Sequence[str | pathlib.Path | Any],
        *,
        sample_rate: int = 16000,
    ) -> Iterator[list[str]]:
        if all(_is_path_like(item) for item in items):
            yield [os.fspath(item) for item in items]
            return

        if self.temp_base_dir:
            os.makedirs(self.temp_base_dir, mode=0o700, exist_ok=True)
            os.chmod(self.temp_base_dir, 0o700)
        tmp_dir = pathlib.Path(tempfile.mkdtemp(prefix="fdbase-asr-clip-", dir=self.temp_base_dir))
        os.chmod(tmp_dir, 0o700)
        try:
            resolved: list[str] = []
            for idx, item in enumerate(items):
                if _is_path_like(item):
                    resolved.append(os.fspath(item))
                else:
                    wav_path = tmp_dir / f"clip_{idx:04d}.wav"
                    _write_wav16k_file(item, wav_path, sample_rate=sample_rate)
                    resolved.append(str(wav_path))
            yield resolved
        finally:
            shutil.rmtree(tmp_dir, ignore_errors=True)

    @staticmethod
    def _normalize_item_result(raw: Any, language: str | None) -> dict[str, Any]:
        if isinstance(raw, dict):
            return {
                "text": str(raw.get("text", "")),
                "language": raw.get("language") or language,
                "segments": list(raw.get("segments") or []),
            }
        return {"text": str(raw), "language": language, "segments": []}

    def _invoke_model_batch(
        self,
        model: Any,
        chunk: Sequence[str | pathlib.Path | Any],
        *,
        language: str | None = None,
        call_kwargs: dict[str, Any],
    ) -> list[dict[str, Any]]:
        if hasattr(model, "transcribe_arrays") and not all(_is_path_like(item) for item in chunk):
            res = model.transcribe_arrays(list(chunk), **call_kwargs)
        elif getattr(model, "accepts_waveform", False) and hasattr(model, "transcribe"):
            res = model.transcribe(list(chunk), **call_kwargs)
        elif hasattr(model, "transcribe"):
            with self._materialize_wav_paths(chunk) as wav_paths:
                res = model.transcribe(wav_paths, **call_kwargs)
        else:
            raise BackendUnavailableError(
                f"Loaded Linux GPU engine {self.engine!r} does not expose a compatible transcribe() method"
            )

        if isinstance(res, list):
            if len(res) != len(chunk):
                raise BackendUnavailableError(
                    f"Loaded Linux GPU engine {self.engine!r} returned {len(res)} result(s) for {len(chunk)} clip(s)"
                )
            return [self._normalize_item_result(item, language) for item in res]
        if isinstance(res, dict) and len(chunk) == 1:
            return [self._normalize_item_result(res, language)]
        raise BackendUnavailableError(
            f"Loaded Linux GPU engine {self.engine!r} returned unexpected transcribe() result type {type(res).__name__}"
        )

    def transcribe_audio(
        self,
        audio: str | pathlib.Path | Any,
        *,
        language: str | None = None,
        hotwords: list[str] | None = None,
        system_prompt: str | None = None,
        chunk_duration: float = 300.0,
        max_tokens: int = 4096,
        **extra_kwargs: Any,
    ) -> dict[str, Any]:
        results = self.transcribe_batch(
            [audio],
            language=language,
            hotwords=hotwords,
            system_prompt=system_prompt,
            batch_size=1,
            max_tokens=max_tokens,
            chunk_duration=chunk_duration,
            **extra_kwargs,
        )
        return results[0]

    def transcribe_batch(
        self,
        clips: Sequence[str | pathlib.Path | Any],
        *,
        language: str | None = None,
        hotwords: list[str] | None = None,
        system_prompt: str | None = None,
        batch_size: int | None = None,
        max_tokens: int = 2048,
        **extra_kwargs: Any,
    ) -> list[dict[str, Any]]:
        if not clips:
            return []
        model = self.load()
        eff_batch = max(1, int(batch_size if batch_size is not None else self.batch_size))
        call_kwargs: dict[str, Any] = dict(extra_kwargs)
        if language is not None:
            call_kwargs["language"] = language
        if hotwords:
            call_kwargs["hotwords"] = list(hotwords)
        if system_prompt:
            call_kwargs["system_prompt"] = system_prompt
        if max_tokens is not None:
            call_kwargs["max_tokens"] = max_tokens

        outputs: list[dict[str, Any]] = []
        items = list(clips)
        for start in range(0, len(items), eff_batch):
            chunk = items[start : start + eff_batch]
            outputs.extend(
                self._invoke_model_batch(
                    model,
                    chunk,
                    language=language,
                    call_kwargs=call_kwargs,
                )
            )
        return outputs

    def unload(self) -> None:
        with self._lock:
            self._model = None
        try:
            torch = importlib.import_module("torch")
            if getattr(torch, "cuda", None) is not None and torch.cuda.is_available():
                torch.cuda.empty_cache()
        except ImportError:
            pass


class Speaker3DCAMPPDiarizerBackend:
    """Linux GPU 3D-Speaker CAM++ diarizer backend outputting isomorphic 192d vectors.

    Uses `embedding_model_id = "campp-192-v1"` so enterprise voiceprints remain
    mathematically compatible across Mac Tier C (`senko` CoreML CAM++) and Linux GPU Tier D.
    """

    embedding_model_id: str = EMBEDDING_MODEL_ID

    def __init__(self, *, model_id: str = "iic/speech_campplus_sv_zh-cn_16k-common", device: str = "cuda") -> None:
        self.model_id = model_id
        self.device = device
        self._pipeline: Any = None
        self._lock = threading.Lock()

    @property
    def is_loaded(self) -> bool:
        return self._pipeline is not None

    def _load(self) -> Any:
        with self._lock:
            if self._pipeline is not None:
                return self._pipeline
            try:
                ms_pipelines = importlib.import_module("modelscope.pipelines")
            except ImportError as exc:
                raise BackendUnavailableError(
                    "3D-Speaker CAM++ runtime (modelscope / speakerlab) is not installed. "
                    "Install 3D-Speaker dependencies inside the Linux GPU Tier D OCI image."
                ) from exc
            self._pipeline = ms_pipelines.pipeline(
                task="speaker-diarization",
                model=self.model_id,
                device=self.device,
            )
            return self._pipeline

    def diarize(self, wav16k_path: pathlib.Path, *, accurate: bool = False, mer_cos: float | None = None) -> dict[str, Any]:
        pipe = self._load()
        raw = pipe(str(wav16k_path))
        if isinstance(raw, dict):
            if "speaker_centroids" in raw and "merged_segments" in raw:
                return raw
            if "segments" in raw and "embeddings" in raw:
                segs = raw["segments"]
                return {
                    "speaker_centroids": raw["embeddings"],
                    "merged_segments": segs,
                    "raw_segments": segs,
                }
        raise BackendUnavailableError("3D-Speaker pipeline returned unexpected output format")

    def unload(self) -> None:
        with self._lock:
            self._pipeline = None
        try:
            torch = importlib.import_module("torch")
            if getattr(torch, "cuda", None) is not None and torch.cuda.is_available():
                torch.cuda.empty_cache()
        except ImportError:
            pass


class _LocalASRCoreLoader:
    """Lazy loader for `local_asr.service` to keep startup memory < 25 MB."""

    def __init__(self) -> None:
        self._mod: Any = None

    def _service(self) -> Any:
        if self._mod is None:
            try:
                self._mod = importlib.import_module("local_asr.service")
            except ImportError as exc:
                raise BackendUnavailableError(
                    "Core package `local-asr` (`local_asr.service`) is not installed. "
                    "Install `local-asr` alongside `ext-local-asr`."
                ) from exc
        return self._mod

    def transcribe_stateless(self, *args: Any, **kwargs: Any) -> dict[str, Any]:
        return self._service().transcribe_stateless(*args, **kwargs)

    def reprocess_stateless(self, *args: Any, **kwargs: Any) -> dict[str, Any]:
        return self._service().reprocess_stateless(*args, **kwargs)

    def extract_voiceprint_stateless(self, *args: Any, **kwargs: Any) -> dict[str, Any]:
        return self._service().extract_voiceprint_stateless(*args, **kwargs)

    def evolve_diff_stateless(self, *args: Any, **kwargs: Any) -> dict[str, Any]:
        return self._service().evolve_diff_stateless(*args, **kwargs)


def _default_mac_asr_factory(cfg: PluginConfig) -> Callable[[], Any]:
    def _build() -> Any:
        try:
            backends_mod = importlib.import_module("local_asr.backends")
        except ImportError as exc:
            raise BackendUnavailableError(
                "Mac Tier C MLXQwen3Backend requires `local-asr` (`local_asr.backends`)."
            ) from exc
        return backends_mod.MLXQwen3Backend(model=cfg.asr_model, batch_size=cfg.batch_size)

    return _build


def _default_mac_diarizer_factory(_cfg: PluginConfig) -> Callable[[], Any]:
    def _build() -> Any:
        try:
            backends_mod = importlib.import_module("local_asr.backends")
        except ImportError as exc:
            raise BackendUnavailableError(
                "Mac Tier C SenkoCoreMLBackend requires `local-asr` (`local_asr.backends`)."
            ) from exc
        return backends_mod.SenkoCoreMLBackend()

    return _build


def _default_linux_asr_factory(cfg: PluginConfig) -> Callable[[], Any]:
    return lambda: LinuxGPUASRBackend(
        engine=cfg.linux_gpu_engine,
        model_id=cfg.asr_model,
        batch_size=cfg.batch_size,
        temp_base_dir=cfg.temp_base_dir,
    )


def _default_linux_diarizer_factory(_cfg: PluginConfig) -> Callable[[], Any]:
    return lambda: Speaker3DCAMPPDiarizerBackend()


class DualFormASRRuntime:
    """Stateless dual-form runtime delegating algorithms to `local_asr.service`.

    - Form A (`mac_sidecar`, `idle_unload_sec == 0`): zero preloaded models; loads on demand
      and immediately calls `unload()` in `finally` to guarantee 0 resident Metal VRAM.
    - Form B (`linux_gpu_oci`, `idle_unload_sec > 0`): keeps pluggable GPU backends warm
      for `idle_unload_sec` and automatically unloads them when idle or on `close()`.
    """

    def __init__(
        self,
        cfg: PluginConfig,
        *,
        core_service: Any | None = None,
        asr_backend_factory: Callable[[], Any] | None = None,
        diarizer_backend_factory: Callable[[], Any] | None = None,
    ) -> None:
        self.cfg = cfg
        self.deployment_mode = resolve_deployment_mode(cfg.deployment_mode)
        self._core = core_service if core_service is not None else _LocalASRCoreLoader()

        if asr_backend_factory is not None:
            self._asr_factory = asr_backend_factory
        elif self.deployment_mode == "mac_sidecar":
            self._asr_factory = _default_mac_asr_factory(cfg)
        else:
            self._asr_factory = _default_linux_asr_factory(cfg)

        if diarizer_backend_factory is not None:
            self._diar_factory = diarizer_backend_factory
        elif self.deployment_mode == "mac_sidecar" and cfg.diarizer_engine != "speaker3d_campp":
            self._diar_factory = _default_mac_diarizer_factory(cfg)
        else:
            self._diar_factory = _default_linux_diarizer_factory(cfg)

        self._lock = threading.RLock()
        self._queue_lock = threading.Lock()
        self._pending_jobs: int = 0
        self._model_loaded: bool = False
        self._active_asr: Any = None
        self._active_diar: Any = None
        self._idle_timer: threading.Timer | None = None
        self._closed = False

    @property
    def is_model_loaded(self) -> bool:
        with self._queue_lock:
            return self._model_loaded

    def _cancel_idle_timer_locked(self) -> None:
        if self._idle_timer is not None:
            self._idle_timer.cancel()
            self._idle_timer = None

    def _schedule_or_unload_locked(self) -> None:
        self._cancel_idle_timer_locked()
        if self._closed or self.cfg.idle_unload_sec <= 0:
            self._unload_locked()
            return
        timer = threading.Timer(self.cfg.idle_unload_sec, self._on_idle_timeout)
        timer.daemon = True
        self._idle_timer = timer
        timer.start()

    def _on_idle_timeout(self) -> None:
        with self._lock:
            self._idle_timer = None
            with self._queue_lock:
                if self._pending_jobs > 0 and not self._closed:
                    return
            self._unload_locked()

    def _unload_locked(self) -> None:
        asr = self._active_asr
        diar = self._active_diar
        self._active_asr = None
        self._active_diar = None
        with self._queue_lock:
            self._model_loaded = False
        if asr is not None and hasattr(asr, "unload"):
            try:
                asr.unload()
            except Exception:
                pass
        if diar is not None and hasattr(diar, "unload"):
            try:
                diar.unload()
            except Exception:
                pass

    def _acquire_asr_locked(self) -> Any:
        self._cancel_idle_timer_locked()
        if self._active_asr is None:
            self._active_asr = self._asr_factory()
            with self._queue_lock:
                self._model_loaded = True
        return self._active_asr

    def _acquire_diar_locked(self) -> Any:
        self._cancel_idle_timer_locked()
        if self._active_diar is None:
            self._active_diar = self._diar_factory()
            with self._queue_lock:
                self._model_loaded = True
        return self._active_diar

    def transcribe(
        self,
        audio_path: pathlib.Path,
        *,
        hotwords: list[str] | None = None,
        voiceprints: list[dict[str, Any]] | None = None,
        corrections: list[dict[str, Any]] | None = None,
        chinese_entities: list[str] | None = None,
        speakers_hint: int | None = None,
        channel_layout: str = "mono",
        language: str | None = None,
        local_user_name: str | None = None,
    ) -> dict[str, Any]:
        with self._queue_lock:
            self._pending_jobs += 1
        decremented = False
        try:
            with self._lock:
                asr = self._acquire_asr_locked()
                diar = self._acquire_diar_locked()
                try:
                    kwargs: dict[str, Any] = {
                        "hotwords": hotwords or [],
                        "voiceprints": voiceprints or [],
                        "corrections": corrections or [],
                        "chinese_entities": chinese_entities or [],
                        "speakers_hint": speakers_hint,
                        "channel_layout": channel_layout or "mono",
                        "asr_backend": asr,
                        "diarizer_backend": diar,
                        "batch_size": self.cfg.batch_size,
                        "unload_after": False,
                    }
                    if language:
                        kwargs["language"] = language
                    if local_user_name:
                        kwargs["local_user_name"] = local_user_name
                    result = dict(self._core.transcribe_stateless(audio_path, **kwargs))
                    result.setdefault("embedding_model_id", getattr(diar, "embedding_model_id", EMBEDDING_MODEL_ID))
                    result["backend_mode"] = self.deployment_mode
                    return result
                finally:
                    with self._queue_lock:
                        self._pending_jobs -= 1
                        remaining = self._pending_jobs
                        decremented = True
                    # Queue-depth hysteresis: keep weights warm while another job is
                    # already waiting on self._lock; unload immediately once queue drains.
                    if remaining == 0 or self._closed:
                        self._schedule_or_unload_locked()
        finally:
            if not decremented:
                with self._queue_lock:
                    self._pending_jobs = max(0, self._pending_jobs - 1)

    def reprocess(
        self,
        raw_segments: list[dict[str, Any]],
        speaker_centroids: dict[str, list[float]],
        *,
        voiceprints: list[dict[str, Any]] | None = None,
        speaker_overrides: dict[str, str] | None = None,
        corrections: list[dict[str, Any]] | None = None,
        chinese_entities: list[str] | None = None,
    ) -> dict[str, Any]:
        # Strictly 0 GPU: never loads ASR or diarizer weights.
        result = dict(
            self._core.reprocess_stateless(
                raw_segments,
                speaker_centroids,
                voiceprints=voiceprints or [],
                speaker_overrides=speaker_overrides or {},
                corrections=corrections or [],
                chinese_entities=chinese_entities or [],
            )
        )
        result.setdefault("embedding_model_id", EMBEDDING_MODEL_ID)
        return result

    def extract_voiceprint(
        self,
        audio_path: pathlib.Path,
        *,
        start_sec: float | None = None,
        end_sec: float | None = None,
    ) -> dict[str, Any]:
        with self._queue_lock:
            self._pending_jobs += 1
        decremented = False
        try:
            with self._lock:
                diar = self._acquire_diar_locked()
                try:
                    result = dict(
                        self._core.extract_voiceprint_stateless(
                            audio_path,
                            start_sec=start_sec,
                            end_sec=end_sec,
                            diarizer_backend=diar,
                            unload_after=False,
                        )
                    )
                    result.setdefault("embedding_model_id", getattr(diar, "embedding_model_id", EMBEDDING_MODEL_ID))
                    return result
                finally:
                    with self._queue_lock:
                        self._pending_jobs -= 1
                        remaining = self._pending_jobs
                        decremented = True
                    if remaining == 0 or self._closed:
                        self._schedule_or_unload_locked()
        finally:
            if not decremented:
                with self._queue_lock:
                    self._pending_jobs = max(0, self._pending_jobs - 1)

    def evolve_diff(self, raw_text: str, edited_text: str) -> dict[str, Any]:
        # Strictly 0 GPU CPU diff.
        return dict(self._core.evolve_diff_stateless(raw_text, edited_text))

    def health_details(self) -> dict[str, str]:
        with self._queue_lock:
            pending = self._pending_jobs
        return {
            "deployment_mode": self.deployment_mode,
            "embedding_model_id": EMBEDDING_MODEL_ID,
            "model_loaded": "true" if self.is_model_loaded else "false",
            "idle_unload_sec": str(self.cfg.idle_unload_sec),
            "queued_jobs": str(pending),
        }

    def close(self) -> None:
        with self._lock:
            self._closed = True
            self._cancel_idle_timer_locked()
            self._unload_locked()
