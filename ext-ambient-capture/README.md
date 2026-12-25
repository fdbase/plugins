# Instant Capture & Auto-Fill (`ext-ambient-capture`)

An FDBase L2 offline app plugin for zero-friction order capture and auto-fill. Turn unstructured customer messages—order emails, voice-to-text transcripts, scanned delivery slips/invoices, and forwarded chat threads—into structured, pre-checked order drafts, then confirm in one click to immediately generate bilingual quotations, accounting reconciliation records, and weekly work reports.

## L2 App Architecture

- **Transport**: `unix_socket` (FDBase Wire v2 sidecar; also supports `reverse_ws` and `streamable_http`).
- **Isolated PostgreSQL 17 Storage**: `app_schema` (`app_ambient_capture`), migrations auto-applied from `migrations/0001_app_ambient_capture.sql` with `search_path=app_ambient_capture` whenever `FDBASE_PLUGIN_DATABASE_URL` (or `FDBASE_APP_DSN`) is configured. Automatically falls back to local in-memory / atomic-JSON (`store_path`) mode when no database URL is provided.
- **Embedded Tone UI v1.3 Workbench**: Served at `/apps/ext-ambient-capture` (`nav.workspace` + `view.route` iframe slots) via Wire v2 `http.assets`, featuring three plain-Chinese views (**待确认草稿**, **已确认单据**, **工作周报**) and a progressive-disclosure **快速录单** modal.

## Key Capabilities

- **4 Field Input Modes**: Deterministic extraction for `email`, `voice_transcript`, `ocr_text`, and `chat_forward`, capturing customer name, contact person/phone/email, currency, delivery date, SKU/line items (quantity, unit, unit price, subtotal using exact `int64`/`BIGINT` integer cents), and stated total—complete with field-level confidence scores and source line/excerpt anchors (`field_evidence`).
- **Automatic Redline Pre-Checks**: Flags missing required fields, line/total math discrepancies, and gross margins below `min_margin_pct` (or below cost) in plain language before confirmation.
- **Live Draft Editing & One-Click Deliverables**: Edit pending drafts (`PATCH /drafts/{id}`) with automatic re-checking, then idempotently `confirm` or `reject`. Confirming a draft immediately produces:
  1. **Bilingual / Chinese / English Quotation & Order Confirmation** (Markdown + clean, print-ready HTML with company letterhead).
  2. **Pending-Settlement Reconciliation JSON** (exact integer cents + formatted totals for finance).
  3. **Personal / Team Weekly Work Report** (aggregated by ISO week and salesperson, ready to share).

## Tools

| Tool | Risk Level | Access | Description |
| --- | --- | --- | --- |
| `capture.ingest` | `L1` | Write | Parse an email, voice transcript, OCR slip text, or chat forward into a pre-checked `pending` order draft. |
| `capture.list_drafts` | `L0` | Read-only | List and filter drafts by `status`, `owner`, `source_type`, or `customer`. |
| `capture.confirm_draft` | `L1` | Write | Idempotently confirm a draft (with optional `patch`) and generate quotation MD/HTML, reconciliation JSON, and weekly report. |
| `capture.reject_draft` | `L1` | Write | Idempotently reject a pending draft with a recorded reason. |
| `capture.render_quote` | `L0` | Read-only | Render/re-render a bilingual, `zh-CN`, or `en` quotation (Markdown & HTML) with custom company letterhead. |
| `capture.weekly_report` | `L0` | Read-only | Generate a structured + Markdown weekly work report grouped by week and salesperson. |

## HTTP Routes (`http.invoke` & `http.assets`)

- `GET /apps/ext-ambient-capture` & `/apps/ext-ambient-capture/*` — Embedded Tone UI v1.3 workbench static assets
- `GET /healthz` — Plugin readiness, schema (`app_ambient_capture`), storage mode (`pg17` / `memory`), and draft counts
- `POST /ingest` — Capture unstructured input and create a pre-checked draft
- `GET /drafts` — List drafts (`?status=pending&owner=alice&source_type=email&customer=Acme`)
- `GET /drafts/{id}` — Retrieve a single draft with field evidence anchors
- `PATCH /drafts/{id}` — Edit a pending draft and re-run automatic redline pre-checks
- `POST /drafts/{id}/confirm` — Confirm a draft (with optional `patch`) and return all 3 deliverables
- `POST /drafts/{id}/reject` — Reject a draft with a `reason`
- `GET|POST /drafts/{id}/quote` — Render Markdown & HTML quotation (`?lang=bilingual|zh-CN|en&valid_days=15`)
- `GET|POST /reports/weekly` — Generate weekly work report (`?week=2026-W20&owner=alice`)

## Environment Variables & Flags

| Flag | Environment Variable | Default | Description |
| --- | --- | --- | --- |
| `--transport` | `FDBASE_WIRE_TRANSPORT` | `unix_socket` | Wire v2 transport (`unix_socket`, `reverse_ws`, `streamable_http`) |
| `--socket` | `FDBASE_WIRE_SOCKET` | `""` | Host Unix Domain Socket path |
| `--endpoint` | `FDBASE_WIRE_URL` / `FDBASE_WIRE_ENDPOINT` | `ws://127.0.0.1:8080/api/v1/ext/wire/ws` | Reverse WS / HTTP stream endpoint |
| `--token` | `FDBASE_PLUGIN_TOKEN` | `""` | Bearer secret for host Wire v2 auth |
| `--database-url` | `FDBASE_PLUGIN_DATABASE_URL` / `FDBASE_APP_DSN` | `""` | Isolated PostgreSQL 17 DSN (`app_ambient_capture` schema); falls back to local store when empty |
| `--store-path` | `CAPTURE_STORE_PATH` | `""` | Optional local atomic JSON persistence file in fallback mode |

## Security & Network

- **100% Offline (`egressDomains: []`)**: Zero outbound network calls and zero external CDN assets.
- **Exact Integer Money**: All unit prices, subtotals, costs, and totals use `int64` (`BIGINT` in PostgreSQL 17) minor units (cents).
- **Safe HTML Rendering & Secret Hygiene**: Generated HTML quotations and embedded UI strictly escape all dynamic values; database URLs and bearer tokens are scrubbed from logs.
- **License**: Apache-2.0.
