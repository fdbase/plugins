# Universal Webhook & Omi Voice Ingest (`ext-webhook-ingest`)

Pure-software FDBase `ext/wire` v2 sidecar plugin implementing **ADR-0011 Step 2**:
- Inbound HTTP webhook receiver for **Omi open-source BLE wearables/apps** and **generic third-party voice recorders / transcript relays**;
- **Tier 1 Ed25519 declarative JSON device cards** (`devices/omi-ble-v1.json`) with canonical JSON signing and verification (`crypto/ed25519`), zero hardware firmware code, and zero committed private keys;
- Standardized delivery into the FDBase Step 2 Meetings Capture Control Plane (`POST /api/v1/meetings/capture-sessions`, `.../segments`, `.../finalize`) with 64-hex `sha256` digests and pure-Go `env32:v1` 32-bin RMS audio energy envelope fingerprints.

## Inbound Webhook Endpoints

| Method & Path | Purpose | Max Payload |
| :--- | :--- | :--- |
| `POST /webhooks/omi/memory` | Ingest Omi memory / conversation webhooks (`transcript_segments` / `segments`, `structured`) as `source_type: "omi_ble"` | `<= 4 MiB` |
| `POST /webhooks/omi/transcript` | Ingest Omi real-time transcript segments (`session_id`, `segments[]`, optional `finalize`) as `source_type: "omi_ble"` | `<= 4 MiB` |
| `POST /webhooks/generic/audio` | Ingest multipart or raw audio (`WAV`/`FLAC`/`OGG`/`MP3`/`M4A`), validate magic bytes, compute `sha256` & `env32:v1` (for WAV/PCM) | `<= 256 MiB` |
| `POST /webhooks/generic/transcript` | Ingest generic recorder / bridge JSON transcript segments as `source_type: "webhook"` | `<= 4 MiB` |
| `GET /healthz`, `GET /health` | Liveness and non-secret runtime stats | — |

## Security & Anti-Abuse Controls

1. **Fail-Closed Authentication**: Enabled by default (`require_auth=true`). Supports constant-time HMAC-SHA256 verification (`X-FDBase-Signature` or `X-Omi-Signature` over `<timestamp>.<body>` with `hmac.Equal` and `±300s` replay window via `X-FDBase-Timestamp`) and optional Bearer Token (`Authorization: Bearer ...`). Secrets are injected solely through FDBase L1 Vault environment variables and scrubbed from all logs and error responses.
2. **Idempotency Deduplication**: Bounded FIFO + TTL cache keyed by `delivery_id` (`X-FDBase-Delivery-ID` / `Idempotency-Key` / JSON `delivery_id`) and payload `sha256`.
3. **Audio Magic-Byte Inspection**: Verifies actual leading bytes for `WAV` (`RIFF....WAVE`), `FLAC` (`fLaC`), `OGG` (`OggS`), `MP3` (`ID3` / MPEG sync), and `M4A` (`....ftyp`). Non-audio uploads are rejected with `415 Unsupported Media Type`.
4. **SSRF Hardening**: Blocks non-`http(s)` schemes, cloud metadata endpoints (`169.254.169.254`, `100.100.100.200`, `fd00:ec2::254`, `metadata.google.internal`), link-local/private/loopback DNS rebinding, and non-allowlisted outbound hosts.

## `ext/wire` v2 Tools

- `webhook_ingest.status`: Runtime health, non-secret auth status, loaded device cards, and ingestion metrics.
- `webhook_ingest.list_device_cards`: List embedded and external Tier 1 pure JSON device cards.
- `webhook_ingest.verify_device_card`: Validate schema and verify Ed25519 signature over canonical JSON.
- `webhook_ingest.ingest_test_payload`: Dry-run or live test Omi/generic payload normalization and `env32:v1` fingerprinting.

## Environment Variables (L1 Vault)

- `FDBASE_WIRE_TRANSPORT` / `FDBASE_WIRE_URL` / `FDBASE_WIRE_SOCKET` / `FDBASE_PLUGIN_TOKEN`
- `FDBASE_WEBHOOK_LISTEN` (default `127.0.0.1:18096`)
- `FDBASE_WEBHOOK_HMAC_SECRET` (Vault secret)
- `FDBASE_WEBHOOK_BEARER_TOKEN` (optional Vault secret)
- `FDBASE_CONTROL_PLANE_URL` (default `http://127.0.0.1:8080`)
- `FDBASE_CONTROL_PLANE_TOKEN` (Vault secret, falls back to `FDBASE_PLUGIN_TOKEN`)

## License

Apache License 2.0. Pure software, zero hardware firmware code.
