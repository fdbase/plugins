"""CLI entrypoint for FDBase ext-local-asr plugin (Apache-2.0)."""

from __future__ import annotations

import argparse
import logging
import signal
import sys
from typing import Sequence

from .backends import DualFormASRRuntime
from .config import PluginConfig
from .http_compat import LocalHTTPCompatServer
from .wire_protocol import ExtLocalASRDispatcher
from .wire_transport import WireV2Client


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        prog="fdbase-ext-local-asr",
        description="FDBase ext/wire v2 local ASR & 192d CAM++ voiceprint sidecar/container plugin.",
    )
    p.add_argument("--transport", choices=["reverse_ws", "unix_socket", "streamable_http"], help="Wire v2 transport.")
    p.add_argument("--endpoint", help="FDBase wire v2 endpoint URL.")
    p.add_argument("--socket", help="FDBase wire v2 Unix Domain Socket path (for unix_socket transport).")
    p.add_argument("--token", help="FDBase plugin token (defaults to FDBASE_PLUGIN_TOKEN).")
    p.add_argument("--allowed-origins", help="Comma-separated authorized FDBase host origins for ticket streaming.")
    p.add_argument("--mode", choices=["auto", "mac_sidecar", "linux_gpu_oci"], help="Deployment profile.")
    p.add_argument("--model", help="ASR model identifier.")
    p.add_argument(
        "--linux-engine",
        choices=["firered_asr2s", "qwen3_asr_vllm", "qwen3_asr_pytorch"],
        help="Linux GPU ASR backend engine.",
    )
    p.add_argument("--diarizer", choices=["auto", "senko_coreml", "speaker3d_campp"], help="Diarization backend.")
    p.add_argument("--idle-unload-sec", type=float, help="0 = immediate unload (Mac Tier C); >0 = GPU idle timer.")
    p.add_argument("--batch-size", type=int, help="Length-bucketed decode batch size.")
    p.add_argument("--heartbeat-sec", type=float, help="plugin.health heartbeat interval in seconds.")
    p.add_argument("--enable-http-compat", action="store_true", help="Enable loopback /healthz & /v1/audio/transcriptions.")
    p.add_argument("--http-listen", help="Loopback bind address for HTTP compat probe (default 127.0.0.1:18095).")
    p.add_argument("--no-reconnect", action="store_true", help="Exit after first session disconnect.")
    p.add_argument("--log-level", default="INFO", help="Logging level (INFO, DEBUG, WARNING).")
    return p


def main(argv: Sequence[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    logging.basicConfig(
        level=getattr(logging, str(args.log_level).upper(), logging.INFO),
        format="%(asctime)s %(levelname)s %(name)s: %(message)s",
    )

    cfg = PluginConfig.from_env()
    if args.transport:
        cfg.transport = args.transport
    if args.endpoint:
        cfg.endpoint = args.endpoint
    if args.socket:
        cfg.socket_path = args.socket.strip()
    if args.token is not None:
        cfg.plugin_token = args.token.strip()
    if args.allowed_origins:
        cfg.allowed_host_origins = tuple(o.strip() for o in args.allowed_origins.split(",") if o.strip())
    if args.mode:
        cfg.deployment_mode = args.mode
    if args.model:
        cfg.asr_model = args.model
    if args.linux_engine:
        cfg.linux_gpu_engine = args.linux_engine
    if args.diarizer:
        cfg.diarizer_engine = args.diarizer
    if args.idle_unload_sec is not None:
        cfg.idle_unload_sec = max(0.0, args.idle_unload_sec)
    if args.batch_size is not None:
        cfg.batch_size = max(1, min(32, args.batch_size))
    if args.heartbeat_sec is not None:
        cfg.heartbeat_interval_sec = max(1.0, args.heartbeat_sec)
    if args.enable_http_compat:
        cfg.enable_http_compat = True
    if args.http_listen:
        cfg.http_listen_addr = args.http_listen
    if args.no_reconnect:
        cfg.reconnect = False

    runtime = DualFormASRRuntime(cfg)
    dispatcher = ExtLocalASRDispatcher(cfg, runtime)
    client = WireV2Client(cfg, dispatcher)

    http_server: LocalHTTPCompatServer | None = None
    if cfg.enable_http_compat:
        http_server = LocalHTTPCompatServer(cfg, runtime, dispatcher=dispatcher)
        http_server.start()

    def _handle_signal(_signum: int, _frame: object) -> None:
        client.stop()

    signal.signal(signal.SIGINT, _handle_signal)
    signal.signal(signal.SIGTERM, _handle_signal)

    try:
        client.run()
    finally:
        if http_server is not None:
            http_server.stop()
        runtime.close()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
