# Local ASR & Speaker Diarization (`ext-local-asr`)

Privacy-first, zero-egress speech-to-text, 192-dimensional CAM++ speaker diarization, 0.1s zero-GPU transcript reprocessing, and self-evolving glossary plugin for FDBase (`fdbase.asr/v1` over `ext/wire` v2).

`ext-local-asr` is a thin, stateless Python wire v2 adapter over the shared `local-asr` engine (`local_asr.service`), supporting two deployment profiles under one unified RPC contract:

- **Form A — Mac / Mac mini Sidecar (Tier C, Zero Resident VRAM)**: Keeps a lightweight wire shell resident (`< 25 MB` RAM, zero preloaded weights). Loads Apple Silicon MLX `Qwen3-ASR-1.7B-8bit` + CoreML/ANE `senko` (`CAM++` 192d) strictly on demand per job and unloads immediately in `finally` (`idle_unload_sec=0`).
- **Form B — Enterprise Linux GPU Container (Tier D OCI)**: Pluggable PyTorch/vLLM `FireRedASR2S` / `Qwen3-ASR` + `3D-Speaker CAM++` (isomorphic 192d `campp-192-v1` vector space) with configurable `idle_unload_sec`, running strictly as non-root `USER 10002:10002` with `cap_drop: [ALL]` and `no-new-privileges:true`.

## RPC Tools (`ext/wire` v2)

All 4 tools are exposed via `tool.list` and `tool.invoke` (with `tool.call` compatibility) and return structured JSON in `ToolResult.data`.

| Tool | Risk Level | Compute | Description |
| --- | --- | --- | --- |
| `asr.transcribe` | `L0` (read-only) | GPU / ANE | Streams audio from an authorized `audio_ticket_url` (`/api/v1/ext/vfs-stream/{ticket}`) to a `0700` temp file, runs ASR + 192d CAM++ diarization + multi-prototype matching + dynamic Top-24 hotwords & `pypinyin` correction, and deletes the temp file in `finally`. |
| `asr.reprocess` | `L0` (read-only) | 0 GPU (~0.06s CPU) | Re-matches `speaker_centroids` against updated multi-prototype `voiceprints`, applies `speaker_overrides`, and re-runs glossary/pinyin rules without loading any model. |
| `asr.extract_voiceprint` | `L0` (read-only) | ANE / GPU | Streams an authorized audio segment via `audio_ticket_url` (`start_sec`..`end_sec`) and returns an L2-normalized 192d `embedding_192d` (`campp-192-v1`), `quality_score`, and `speech_duration_sec`. |
| `asr.evolve_diff` | `L0` (read-only) | 0 GPU (<0.05s CPU) | Diffs `raw_text` against `edited_text` to mine homophone/near-homophone vocabulary candidates for tenant glossary review. |

## Form A: Mac / Mac mini Sidecar Startup (Tier C, Zero Resident VRAM)

Install `local-asr` and `ext-local-asr` in a Python 3.12 virtual environment on Apple Silicon, then launch the sidecar with `idle_unload_sec=0`:

```bash
# 1. Install the optional `local-asr` core engine (source or wheel, not on PyPI)
#    and the `ext-local-asr` wire v2 adapter
pip install -e ./local-asr
pip install -e ./ext-local-asr

# (Optional) Run protocol/security/mock unit tests without `local-asr` installed:
pip install -e "./ext-local-asr[dev]" && pytest ext-local-asr/tests

# 2. Start zero-resident-VRAM sidecar over Reverse WebSocket
export FDBASE_PLUGIN_TOKEN="<vault-issued-plugin-token>"
fdbase-ext-local-asr \
  --mode mac_sidecar \
  --transport reverse_ws \
  --endpoint ws://127.0.0.1:8080/api/v1/ext/wire/ws \
  --idle-unload-sec 0
```

To use Streamable HTTP instead of Reverse WebSocket:

```bash
fdbase-ext-local-asr \
  --mode mac_sidecar \
  --transport streamable_http \
  --endpoint http://127.0.0.1:8080/api/v1/ext/wire/stream \
  --idle-unload-sec 0
```

Optional loopback HTTP probe (`/healthz`, `/health`, `/v1/models`, desktop compute offload `/v1/asr/{transcribe,reprocess,extract_voiceprint,evolve_diff}`, and OpenAI-compatible `POST /v1/audio/transcriptions`):

```bash
fdbase-ext-local-asr \
  --mode mac_sidecar \
  --enable-http-compat \
  --http-listen 127.0.0.1:18095
```

## Form B: Linux GPU Container Deployment (Tier D OCI)

Build and deploy the hardened non-root container (`USER 10002:10002`) with `compose.local-asr-gpu.yml`.
For full GPU inference inside the container, layer the `local-asr` core package (from source or wheel), `pip install './ext-local-asr[gpu]'`, and your chosen GPU backend (`fireredasr`, `vllm`, or `torch`/`transformers` + `modelscope`):

```bash
docker build -t ghcr.io/fdbase/ext-local-asr:0.9.0 ./ext-local-asr

# In production, pin by immutable @sha256 digest:
export FDBASE_EXT_LOCAL_ASR_IMAGE="ghcr.io/fdbase/ext-local-asr@sha256:<digest>"
export FDBASE_PLUGIN_TOKEN="<vault-issued-plugin-token>"
export FDBASE_WIRE_ENDPOINT="ws://fdbase:8080/api/v1/ext/wire/ws"
export FDBASE_ALLOWED_HOST_ORIGINS="http://fdbase:8080"
docker compose -f ext-local-asr/compose.local-asr-gpu.yml up -d
```

Supported Linux GPU engines (`FDBASE_ASR_LINUX_ENGINE`):
- `firered_asr2s`: FireRedASR2S PyTorch backend
- `qwen3_asr_vllm`: vLLM-served Qwen3-ASR-1.7B backend
- `qwen3_asr_pytorch`: Native PyTorch Qwen3-ASR-1.7B backend

Diarization uses `3D-Speaker CAM++` (`campp-192-v1`), preserving mathematical vector-space compatibility with Mac `senko` CoreML `CAM++` voiceprints.

## Environment Variables

| Variable | Default | Description |
| --- | --- | --- |
| `FDBASE_WIRE_TRANSPORT` | `reverse_ws` | `reverse_ws` or `streamable_http`. |
| `FDBASE_WIRE_ENDPOINT` | `ws://127.0.0.1:8080/api/v1/ext/wire/ws` | FDBase control plane wire v2 URL. |
| `FDBASE_PLUGIN_TOKEN` | *(empty)* | Bearer secret (`X-FDBase-Plugin-Token` / `Authorization: Bearer`), Vault-managed `x-secret`. |
| `FDBASE_ALLOWED_HOST_ORIGINS` | *(derived from endpoint)* | Comma-separated authorized FDBase origins for SSRF-safe ticket streaming. |
| `FDBASE_ASR_MODE` | `auto` | `auto`, `mac_sidecar`, or `linux_gpu_oci`. |
| `FDBASE_ASR_MODEL` | `Qwen3-ASR-1.7B-8bit` | ASR model identifier. |
| `FDBASE_ASR_LINUX_ENGINE` | `firered_asr2s` | `firered_asr2s`, `qwen3_asr_vllm`, or `qwen3_asr_pytorch`. |
| `FDBASE_ASR_DIARIZER` | `auto` | `auto`, `senko_coreml`, or `speaker3d_campp`. |
| `FDBASE_ASR_IDLE_UNLOAD_SEC` | `0` | `0` for immediate unload after each job; `>0` for Linux GPU idle timer. |
| `FDBASE_ASR_BATCH_SIZE` | `8` | Length-bucketed decode batch size (`1..32`). |
| `FDBASE_ASR_MAX_AUDIO_BYTES` | `536870912` | Max streamed audio size per ticket (512 MiB). |
| `FDBASE_ASR_ENABLE_HTTP_COMPAT` | `false` | Enable loopback `/healthz` + `/v1/audio/transcriptions`. |
| `FDBASE_ASR_HTTP_LISTEN` | `127.0.0.1:18095` | Loopback bind address for HTTP compat probe. |
| `FDBASE_ASR_HTTP_API_TOKEN` | *(empty)* | Optional Bearer token for `/v1/audio/transcriptions` (`x-secret`). |

## Security Boundaries

- **Strict SSRF Defense**: Every `audio_ticket_url` is validated against `allowed_host_origins` (exact scheme/host/port match), restricted to `/api/v1/ext/vfs-stream/` with zero path traversal, blocks embedded credentials, link-local/cloud metadata IPs, and unconditionally disables HTTP redirects.
- **Zero-Copy Streaming & Ephemeral `0700` Cleanup**: Audio streams directly in 64 KiB chunks into a `0700` temporary directory (`0600` file) with a strict byte ceiling, and is unconditionally deleted in `finally` on both success and failure.
- **Zero Host Privilege Escalation & Zero Egress**: Manifest declares `egressDomains: []`, `scopes: ["space:read"]`, `x-secret: true` for all tokens, never accesses `.master.key` or `~/.config/local-asr/`, and runs container workloads as `USER 10002:10002` with `cap_drop: [ALL]` and `no-new-privileges:true`.
- **License**: Apache-2.0.
