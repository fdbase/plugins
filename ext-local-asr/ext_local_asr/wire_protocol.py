"""FDBase ext/wire v2 JSON-RPC 2.0 protocol definitions and ASR tool dispatcher.

Matches `server/internal/ext/wire/protocol.go` and `server/pkg/extsdk/v2.go`.
Apache-2.0 License.
"""

from __future__ import annotations

import datetime as _dt
import json
import pathlib
import threading
from typing import Any

from .backends import resolve_deployment_mode
from .config import PluginConfig
from .security import (
    RequestCanceledError,
    SSRFBlockedError,
    TicketFetchError,
    scrub_secrets,
    stream_ticket_to_temp_file,
)

JSONRPC_VERSION = "2.0"
WIRE_PROTOCOL_VERSION = "fdbase.wire/v2"
HEADER_PLUGIN_TOKEN = "X-FDBase-Plugin-Token"
HEADER_WIRE_SESSION = "X-FDBase-Wire-Session"

METHOD_PLUGIN_REGISTER = "plugin.register"
METHOD_PLUGIN_HEALTH = "plugin.health"
METHOD_TOOL_LIST = "tool.list"
METHOD_TOOL_INVOKE = "tool.invoke"
METHOD_TOOL_CALL = "tool.call"
METHOD_RPC_CANCEL = "rpc.cancel"

CODE_PARSE_ERROR = -32700
CODE_INVALID_REQUEST = -32600
CODE_METHOD_NOT_FOUND = -32601
CODE_INVALID_PARAMS = -32602
CODE_INTERNAL_ERROR = -32603
CODE_CANCELED = -32800

TOOL_ASR_TRANSCRIBE = "asr.transcribe"
TOOL_ASR_REPROCESS = "asr.reprocess"
TOOL_ASR_EXTRACT_VOICEPRINT = "asr.extract_voiceprint"
TOOL_ASR_EVOLVE_DIFF = "asr.evolve_diff"


def load_manifest_v2() -> dict[str, Any]:
    """Load the co-located `fdbase-extension.json` ManifestV2."""
    here = pathlib.Path(__file__).resolve()
    candidates = [
        here.parent.parent / "fdbase-extension.json",
        pathlib.Path.cwd() / "fdbase-extension.json",
    ]
    if len(here.parents) > 3:
        # Tier 2 .fdbpkg layout: <pkg>/sidecar/python/ext_local_asr/wire_protocol.py
        candidates.insert(1, here.parents[3] / "fdbase-extension.json")
    for path in candidates:
        if path.is_file():
            return json.loads(path.read_text(encoding="utf-8"))
    return {
        "schemaVersion": "fdbase.ext/v2",
        "id": "fdbase.ext-local-asr",
        "slug": "ext-local-asr",
        "version": "0.9.0",
        "name": {"en": "Local ASR & Speaker Diarization", "zh-CN": "本地语音转写与声纹引擎"},
        "license": "Apache-2.0",
        "runtime": {"tier": "sidecar", "transport": "reverse_ws"},
        "provides": ["fdb.tool.provider", "cap.asr.provider/v1", "fdbase.asr/v1"],
        "permissions": {"requiredRole": "member", "scopes": ["space:read"], "egressDomains": []},
    }


def build_tool_specs(plugin_slug: str = "ext-local-asr") -> list[dict[str, Any]]:
    """Return the 4 canonical extsdk.ToolSpec dictionaries registered by ext-local-asr."""
    slug = (plugin_slug or "ext-local-asr").strip()
    return [
        {
            "name": TOOL_ASR_TRANSCRIBE,
            "title": "Transcribe Audio with Diarization & Voiceprints",
            "description": (
                "Stream authorized scoped-ticket audio to a 0700 temp file, run local ASR + 192d CAM++ "
                "diarization + multi-prototype voiceprint matching + hotword/pinyin correction, and delete "
                "temporary audio immediately in finally."
            ),
            "plugin_slug": slug,
            "risk_level": "L0",
            "read_only": True,
            "required_scopes": ["space:read"],
            "input_schema": {
                "type": "object",
                "required": ["audio_ticket_url"],
                "properties": {
                    "audio_ticket_url": {"type": "string", "description": "FDBase scoped VFS stream ticket URL."},
                    "filename": {"type": "string"},
                    "mime_type": {"type": "string"},
                    "language": {"type": "string"},
                    "channel_layout": {"type": "string", "enum": ["mono", "dual_track_lr"], "default": "mono"},
                    "local_user_name": {"type": "string"},
                    "hotwords": {"type": "array", "items": {"type": "string"}},
                    "voiceprints": {"type": "array", "items": {"type": "object"}},
                    "voiceprint_candidates": {"type": "array", "items": {"type": "object"}},
                    "corrections": {"type": "array", "items": {"type": "object"}},
                    "correction_rules": {"type": "array", "items": {"type": "object"}},
                    "chinese_entities": {"type": "array", "items": {"type": "string"}},
                    "speakers_hint": {"type": "integer", "minimum": 1},
                    "plugin_token": {"type": "string"},
                },
            },
        },
        {
            "name": TOOL_ASR_REPROCESS,
            "title": "Zero-GPU Reprocess Transcript",
            "description": (
                "Re-match speaker centroids against updated multi-prototype voiceprints, apply speaker_overrides, "
                "and re-apply glossary/pinyin corrections on CPU in ~0.06s with zero GPU or model loading."
            ),
            "plugin_slug": slug,
            "risk_level": "L0",
            "read_only": True,
            "required_scopes": ["space:read"],
            "input_schema": {
                "type": "object",
                "required": ["raw_segments"],
                "properties": {
                    "raw_segments": {"type": "array", "items": {"type": "object"}},
                    "speaker_centroids": {"type": "object"},
                    "voiceprints": {"type": "array", "items": {"type": "object"}},
                    "voiceprint_candidates": {"type": "array", "items": {"type": "object"}},
                    "speaker_overrides": {"type": "object"},
                    "corrections": {"type": "array", "items": {"type": "object"}},
                    "correction_rules": {"type": "array", "items": {"type": "object"}},
                    "chinese_entities": {"type": "array", "items": {"type": "string"}},
                },
            },
        },
        {
            "name": TOOL_ASR_EXTRACT_VOICEPRINT,
            "title": "Extract 192d CAM++ Voiceprint",
            "description": (
                "Stream an authorized audio clip via scoped-ticket URL and extract an L2-normalized "
                "192-dimensional CAM++ speaker embedding (campp-192-v1) with quality score."
            ),
            "plugin_slug": slug,
            "risk_level": "L0",
            "read_only": True,
            "required_scopes": ["space:read"],
            "input_schema": {
                "type": "object",
                "required": ["audio_ticket_url"],
                "properties": {
                    "audio_ticket_url": {"type": "string"},
                    "filename": {"type": "string"},
                    "mime_type": {"type": "string"},
                    "start_sec": {"type": "number"},
                    "end_sec": {"type": "number"},
                    "plugin_token": {"type": "string"},
                },
            },
        },
        {
            "name": TOOL_ASR_EVOLVE_DIFF,
            "title": "Extract Vocabulary Evolution Candidates",
            "description": (
                "Diff raw ASR transcript text against human-edited text on CPU to mine homophone "
                "and near-homophone correction candidates for tenant glossary review."
            ),
            "plugin_slug": slug,
            "risk_level": "L0",
            "read_only": True,
            "required_scopes": ["space:read"],
            "input_schema": {
                "type": "object",
                "required": ["raw_text", "edited_text"],
                "properties": {
                    "raw_text": {"type": "string"},
                    "edited_text": {"type": "string"},
                },
            },
        },
    ]


def build_register_params(cfg: PluginConfig) -> dict[str, Any]:
    """Construct `plugin.register` params matching `wire.RegisterParams`."""
    manifest = load_manifest_v2()
    manifest["slug"] = cfg.slug
    manifest["version"] = cfg.version
    manifest.setdefault("runtime", {})
    manifest["runtime"]["tier"] = "sidecar"
    manifest["runtime"]["transport"] = cfg.transport
    if cfg.endpoint:
        manifest["runtime"]["endpoint"] = cfg.endpoint

    eff_mode = resolve_deployment_mode(cfg.deployment_mode)
    return {
        "plugin_slug": cfg.slug,
        "version": cfg.version,
        "transport": cfg.transport,
        "capabilities": [
            "fdb.tool.provider",
            "cap.asr.provider/v1",
            "fdbase.asr/v1",
            METHOD_TOOL_LIST,
            METHOD_TOOL_INVOKE,
            METHOD_PLUGIN_HEALTH,
        ],
        "tools": build_tool_specs(cfg.slug),
        "manifest": manifest,
        "metadata": {
            "deployment_mode": eff_mode,
            "embedding_model_id": "campp-192-v1",
            "resident_vram": "false" if cfg.idle_unload_sec <= 0 else "idle_managed",
        },
    }


def _rpc_error(code: int, message: str) -> dict[str, Any]:
    return {"code": code, "message": message}


def _tool_error_result(message: str, *secrets: str) -> dict[str, Any]:
    return {"content": scrub_secrets(message, *secrets), "is_error": True}


def _rfc3339_now() -> str:
    return _dt.datetime.now(_dt.timezone.utc).isoformat().replace("+00:00", "Z")


class ExtLocalASRDispatcher:
    """Dispatches inbound FDBase ext/wire v2 RPC requests to the ASR runtime."""

    def __init__(self, cfg: PluginConfig, service: Any) -> None:
        self.cfg = cfg
        self.service = service
        self._tool_specs = build_tool_specs(cfg.slug)
        self._canceled_ids: set[int] = set()
        self._cancel_lock = threading.Lock()
        self._download_sem = threading.Semaphore(max(1, int(getattr(cfg, "max_concurrent_downloads", 2))))

    def build_health_report(self) -> dict[str, Any]:
        details = self.service.health_details() if hasattr(self.service, "health_details") else {}
        eff_mode = details.get("deployment_mode", resolve_deployment_mode(self.cfg.deployment_mode))
        return {
            "plugin_slug": self.cfg.slug,
            "healthy": True,
            "state": "ready",
            "message": f"ext-local-asr ready ({eff_mode})",
            "checked_at": _rfc3339_now(),
            "details": details,
        }

    def mark_canceled(self, req_id: int) -> None:
        with self._cancel_lock:
            self._canceled_ids.add(int(req_id))

    def clear_canceled(self, req_id: int | None) -> None:
        if req_id is None:
            return
        with self._cancel_lock:
            self._canceled_ids.discard(int(req_id))

    def is_canceled(self, req_id: int | None, cancel_event: threading.Event | None = None) -> bool:
        if cancel_event is not None and cancel_event.is_set():
            return True
        if req_id is None:
            return False
        with self._cancel_lock:
            return int(req_id) in self._canceled_ids

    def dispatch(
        self,
        method: str,
        params: Any,
        *,
        request_id: int | None = None,
        cancel_event: threading.Event | None = None,
    ) -> tuple[Any, dict[str, Any] | None]:
        """Dispatch a single wire v2 RPC method. Returns `(result, rpc_error)`."""
        if method == METHOD_RPC_CANCEL:
            if isinstance(params, dict):
                raw_target = params.get("id", params.get("request_id"))
                if raw_target is not None:
                    self.mark_canceled(int(raw_target))
            return {"canceled": True}, None

        if method == METHOD_PLUGIN_HEALTH:
            return self.build_health_report(), None

        if method == METHOD_TOOL_LIST:
            return self._tool_specs, None

        if method in (METHOD_TOOL_INVOKE, METHOD_TOOL_CALL):
            return self._dispatch_tool_invoke(params, request_id=request_id, cancel_event=cancel_event)

        return None, _rpc_error(CODE_METHOD_NOT_FOUND, f"unhandled wire method {method!r}")

    def _dispatch_tool_invoke(
        self,
        params: Any,
        *,
        request_id: int | None = None,
        cancel_event: threading.Event | None = None,
    ) -> tuple[Any, dict[str, Any] | None]:
        if not isinstance(params, dict):
            return None, _rpc_error(CODE_INVALID_PARAMS, "tool.invoke params must be a JSON object")

        tool_name = str(params.get("tool_name") or "").strip()
        if not tool_name:
            return None, _rpc_error(CODE_INVALID_PARAMS, "tool_name is required")

        raw_args = params.get("arguments")
        if raw_args is None:
            args: dict[str, Any] = {}
        elif isinstance(raw_args, dict):
            args = raw_args
        else:
            return None, _rpc_error(CODE_INVALID_PARAMS, "arguments must be a JSON object")

        if self.is_canceled(request_id, cancel_event):
            return None, _rpc_error(CODE_CANCELED, "request canceled")

        try:
            if tool_name == TOOL_ASR_TRANSCRIBE:
                return self._handle_transcribe(args, request_id=request_id, cancel_event=cancel_event), None
            if tool_name == TOOL_ASR_REPROCESS:
                return self._handle_reprocess(args), None
            if tool_name == TOOL_ASR_EXTRACT_VOICEPRINT:
                return self._handle_extract_voiceprint(args, request_id=request_id, cancel_event=cancel_event), None
            if tool_name == TOOL_ASR_EVOLVE_DIFF:
                return self._handle_evolve_diff(args), None
        except RequestCanceledError:
            return None, _rpc_error(CODE_CANCELED, "request canceled")

        return None, _rpc_error(CODE_METHOD_NOT_FOUND, f"unknown ASR tool {tool_name!r}")

    def _resolve_token(self, override: Any) -> str:
        tok = str(override or "").strip()
        return tok if tok else self.cfg.plugin_token

    def _handle_transcribe(
        self,
        args: dict[str, Any],
        *,
        request_id: int | None = None,
        cancel_event: threading.Event | None = None,
    ) -> dict[str, Any]:
        ticket_url = str(args.get("audio_ticket_url") or args.get("vfs_stream_url") or "").strip()
        token = self._resolve_token(args.get("plugin_token"))
        if not ticket_url:
            return _tool_error_result("audio_ticket_url is required", token)

        voiceprints = args.get("voiceprints")
        if voiceprints is None:
            voiceprints = args.get("voiceprint_candidates")
        corrections = args.get("corrections")
        if corrections is None:
            corrections = args.get("correction_rules")

        try:
            with stream_ticket_to_temp_file(
                ticket_url,
                allowed_origins=self.cfg.effective_allowed_origins(),
                plugin_token=token,
                max_bytes=self.cfg.max_audio_bytes,
                timeout_sec=self.cfg.ticket_timeout_sec,
                filename_hint=args.get("filename"),
                mime_type=args.get("mime_type"),
                temp_base_dir=self.cfg.temp_base_dir,
                download_semaphore=self._download_sem,
                cancel_event=cancel_event,
            ) as audio_path:
                if self.is_canceled(request_id, cancel_event):
                    raise RequestCanceledError("request canceled before transcription")
                data = self.service.transcribe(
                    audio_path,
                    hotwords=list(args.get("hotwords") or []),
                    voiceprints=list(voiceprints or []),
                    corrections=list(corrections or []),
                    chinese_entities=list(args.get("chinese_entities") or []),
                    speakers_hint=args.get("speakers_hint"),
                    channel_layout=str(args.get("channel_layout") or "mono"),
                    language=args.get("language"),
                    local_user_name=args.get("local_user_name"),
                )
        except RequestCanceledError:
            raise
        except (SSRFBlockedError, TicketFetchError, Exception) as exc:
            return _tool_error_result(str(exc), token)

        seg_count = len(data.get("segments") or [])
        summary = f"Transcribed {seg_count} segment(s) ({data.get('duration_sec', 0)}s)."
        return {"content": summary, "data": data, "is_error": False}

    def _handle_reprocess(self, args: dict[str, Any]) -> dict[str, Any]:
        raw_segments = args.get("raw_segments")
        if not isinstance(raw_segments, list):
            return _tool_error_result("raw_segments must be a JSON array")
        speaker_centroids = args.get("speaker_centroids") or {}
        if not isinstance(speaker_centroids, dict):
            return _tool_error_result("speaker_centroids must be a JSON object")

        voiceprints = args.get("voiceprints")
        if voiceprints is None:
            voiceprints = args.get("voiceprint_candidates")
        corrections = args.get("corrections")
        if corrections is None:
            corrections = args.get("correction_rules")

        try:
            data = self.service.reprocess(
                raw_segments,
                speaker_centroids,
                voiceprints=list(voiceprints or []),
                speaker_overrides=dict(args.get("speaker_overrides") or {}),
                corrections=list(corrections or []),
                chinese_entities=list(args.get("chinese_entities") or []),
            )
        except Exception as exc:
            return _tool_error_result(str(exc), self.cfg.plugin_token)

        seg_count = len(data.get("segments") or [])
        return {
            "content": f"Reprocessed {seg_count} segment(s) on CPU (0 GPU).",
            "data": data,
            "is_error": False,
        }

    def _handle_extract_voiceprint(
        self,
        args: dict[str, Any],
        *,
        request_id: int | None = None,
        cancel_event: threading.Event | None = None,
    ) -> dict[str, Any]:
        ticket_url = str(args.get("audio_ticket_url") or args.get("vfs_stream_url") or "").strip()
        token = self._resolve_token(args.get("plugin_token"))
        if not ticket_url:
            return _tool_error_result("audio_ticket_url is required", token)

        try:
            with stream_ticket_to_temp_file(
                ticket_url,
                allowed_origins=self.cfg.effective_allowed_origins(),
                plugin_token=token,
                max_bytes=self.cfg.max_audio_bytes,
                timeout_sec=self.cfg.ticket_timeout_sec,
                filename_hint=args.get("filename"),
                mime_type=args.get("mime_type"),
                temp_base_dir=self.cfg.temp_base_dir,
                download_semaphore=self._download_sem,
                cancel_event=cancel_event,
            ) as audio_path:
                if self.is_canceled(request_id, cancel_event):
                    raise RequestCanceledError("request canceled before voiceprint extraction")
                data = self.service.extract_voiceprint(
                    audio_path,
                    start_sec=args.get("start_sec"),
                    end_sec=args.get("end_sec"),
                )
        except RequestCanceledError:
            raise
        except (SSRFBlockedError, TicketFetchError, Exception) as exc:
            return _tool_error_result(str(exc), token)

        emb_len = len(data.get("embedding_192d") or [])
        return {
            "content": f"Extracted {emb_len}d CAM++ voiceprint (quality={data.get('quality_score', 0):.2f}).",
            "data": data,
            "is_error": False,
        }

    def _handle_evolve_diff(self, args: dict[str, Any]) -> dict[str, Any]:
        raw_text = args.get("raw_text")
        edited_text = args.get("edited_text")
        if not isinstance(raw_text, str) or not isinstance(edited_text, str):
            return _tool_error_result("raw_text and edited_text must be strings")

        try:
            data = self.service.evolve_diff(raw_text, edited_text)
        except Exception as exc:
            return _tool_error_result(str(exc), self.cfg.plugin_token)

        count = int(data.get("count", len(data.get("diff_candidates") or [])))
        return {
            "content": f"Extracted {count} vocabulary evolution candidate(s).",
            "data": data,
            "is_error": False,
        }
