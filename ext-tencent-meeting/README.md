# Tencent Meeting Importer (`ext-tencent-meeting`)

Official out-of-process FDBase sidecar plugin (`fdbase.ext/v2`, Apache-2.0) that imports Tencent Meeting transcripts, AI minutes, chapters, action items, and recordings into FDBase Spaces and the built-in Meetings Center.

## Highlights

- **Five Compliant Ingestion Channels (Zero Cookie Scraping / Zero Join-Bots)**:
  1. **Enterprise OpenAPI + Webhook**: Official AK/SK HMAC-SHA256 (Hex-then-Base64) REST client, AES-256-CBC Webhook verification (`GET` challenge + `POST` `successfully received callback`), `trace_id` deduplication, and `<= 30`-day compensation sync windows. Supports both **FDBase Unified Webhook Gateway** (`GET/POST /api/v1/webhooks/connectors/{token}` -> Wire v2 `connector.ingest_webhook`, zero Nginx needed) and optional standalone `:8091/webhook/wemeet`.
  2. **Official `tmeet` CLI (OAuth2 + WSS Event Bus)**: Event-driven `tmeet event consume` & share-URL import (`tmeet record content --action minutes`) with automatic `500246` quota circuit breaking.
  3. **Browser Companion (Chrome MV3 + Tampermonkey `.user.js`)**: Passive WebAPI capture + virtual-scroll DOM fallback with zero Tencent Cookie exfiltration and explicit `download_allowed` signaling.
  4. **Multi-Format File & Audio Import**: Deterministic four-state parser for `.docx` (paragraphs + action-item tables), `.txt` (4 transcript formats), `.srt`, `.vtt`, `.pdf`, plus optional `ffmpeg` 16 kHz mono 32 kbps Opus audio slimming and VAD chunk planning.
  5. **Desktop Dual-Track Fallback**: Monotonic low-to-high quality upgrade (`10 -> 20 -> 30 -> 40 -> 50`) that preserves user notes and `fdb_meeting_id` without duplicate meeting cards.
- **Dual Sinks into FDBase**:
  - **Space Knowledge Base**: `cap.kb.connector/v1` incremental sync with fail-closed `intersection` ACL and optional Space VFS Markdown mirror (`PUT /api/v1/spaces/{slug}/file`) to activate Living KB Gardener P1 and semantic RAG indexing.
  - **Meetings Center**: Millisecond-indexed JSON import (`POST /api/v1/spaces/{slug}/meetings`) using native `source: "tencent_meeting"` (with automatic fallback to `"im_import"` on legacy hosts), enforcing `consent_ack: true` and `enable_cross_meeting_voiceprint: false`.
- **Embedded Tone UI v1.3 Workbench (`/apps/ext-tencent-meeting`)**: Strictly sandboxed iframe (`<= 35 KiB` gzipped), `MessageChannel` `api_proxy`, automatic 2 MiB chunked uploads, and progressive disclosure settings.

## Security & Compliance

- Runs strictly as non-root `UID 10002:10002` with `read_only` root filesystem compatibility and isolated PostgreSQL 17 schema `app_tencent_meeting` (with automatic in-memory/JSON fallback when `FDBASE_PLUGIN_DATABASE_URL` is unset).
- All credentials are marked `x-secret: true` (L1 Vault managed), never persisted in `app_tencent_meeting`, and scrubbed from logs and errors.
- Outbound HTTP enforces `SafeDialContext` SSRF protection (blocking loopback, RFC1918, `169.254.169.254`, `::1`, and cross-allowlist 30x redirects).
- External meeting content is sanitized and fenced inside `untrusted_meeting_transcript` blocks to prevent Prompt Injection.

## Quick Start

### Tier 2 Standalone `.fdbpkg` (Binary / Local Dev)

```bash
bash scripts/package-tier2.sh \
  --plugins ext-tencent-meeting \
  --targets linux/amd64,linux/arm64,darwin/arm64 \
  --version 0.2.0
```

### Tier 3 Sidecar Container (Docker Production)

Build the image (`ext-tencent-meeting` target with static `ffmpeg` on UID 10002, or `runtime-plugin` for ultra-minimal `scratch`), then run with `FDBASE_WIRE_URL`, `FDBASE_PLUGIN_TOKEN`, optional `FDBASE_PLUGIN_DATABASE_URL`, `FDBASE_API_BASE_URL`, and optional `WEMEET_WEBHOOK_ADDR` (e.g. `0.0.0.0:8091`) for enterprise webhooks.
