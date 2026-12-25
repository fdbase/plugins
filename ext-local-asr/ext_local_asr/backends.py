"""Dual-form ASR & diarization runtime (Mac Tier C Sidecar + Linux GPU Tier D OCI).

Apache-2.0 License.
"""

from __future__ import annotations

import importlib
import pathlib
import platform
import threading
from typing import Any, Callable, Protocol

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
    def transcribe_audio(self, audio_path: pathlib.Path, **kwargs: Any) -> dict[str, Any]: ...
    def transcribe_batch(self, audio_paths: list[pathlib.Path], **kwargs: Any) -> list[dict[str, Any]]: ...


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


class LinuxGPUASRBackend:
    """Pluggable Linux GPU Tier D OCI ASR backend skeleton.

    Supports FireRedASR2S, vLLM Qwen3-ASR, and PyTorch Qwen3-ASR under the exact
    `ASRBackend` protocol consumed by `local_asr.service.transcribe_stateless`.
    """

    def __init__(
        self,
        *,
        engine: str = "firered_asr2s",
        model_id: str = "FireRedASR2S",
        device: str = "cuda",
        batch_size: int = 8,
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

    def transcribe_audio(self, audio_path: pathlib.Path, **kwargs: Any) -> dict[str, Any]:
        model = self.load()
        if hasattr(model, "transcribe"):
            res = model.transcribe([str(audio_path)], **kwargs)
            if isinstance(res, list) and res:
                first = res[0]
                text = first.get("text", "") if isinstance(first, dict) else str(first)
                return {"text": text, "language": kwargs.get("language"), "segments": []}
            if isinstance(res, dict):
                return res
        raise BackendUnavailableError(
            f"Loaded Linux GPU engine {self.engine!r} does not expose a compatible transcribe() method"
        )

    def transcribe_batch(self, audio_paths: list[pathlib.Path], **kwargs: Any) -> list[dict[str, Any]]:
        return [self.transcribe_audio(p, **kwargs) for p in audio_paths]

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
        self._active_asr: Any = None
        self._active_diar: Any = None
        self._idle_timer: threading.Timer | None = None
        self._closed = False

    @property
    def is_model_loaded(self) -> bool:
        with self._lock:
            return self._active_asr is not None or self._active_diar is not None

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
            self._unload_locked()

    def _unload_locked(self) -> None:
        asr = self._active_asr
        diar = self._active_diar
        self._active_asr = None
        self._active_diar = None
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
        return self._active_asr

    def _acquire_diar_locked(self) -> Any:
        self._cancel_idle_timer_locked()
        if self._active_diar is None:
            self._active_diar = self._diar_factory()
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
                self._schedule_or_unload_locked()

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
                self._schedule_or_unload_locked()

    def evolve_diff(self, raw_text: str, edited_text: str) -> dict[str, Any]:
        # Strictly 0 GPU CPU diff.
        return dict(self._core.evolve_diff_stateless(raw_text, edited_text))

    def health_details(self) -> dict[str, str]:
        return {
            "deployment_mode": self.deployment_mode,
            "embedding_model_id": EMBEDDING_MODEL_ID,
            "model_loaded": "true" if self.is_model_loaded else "false",
            "idle_unload_sec": str(self.cfg.idle_unload_sec),
        }

    def close(self) -> None:
        with self._lock:
            self._closed = True
            self._cancel_idle_timer_locked()
            self._unload_locked()
