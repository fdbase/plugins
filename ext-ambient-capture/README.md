# Instant Capture & Auto-Fill (`ext-ambient-capture`)

A zero-dependency, offline order capture and auto-fill plugin for FDBase. Turn unstructured customer messages—order emails, voice-to-text transcripts, scanned delivery slips/invoices, and forwarded chat threads—into structured, pre-checked order drafts, then confirm in one click to immediately generate bilingual quotations, accounting reconciliation records, and weekly work reports.

## Key Capabilities

- **4 Field Input Modes**: Deterministic extraction for `email`, `voice_transcript`, `ocr_text`, and `chat_forward`, capturing customer name, contact person/phone/email, currency, delivery date, SKU/line items (quantity, unit, unit price, subtotal using exact integer cents), and stated total—complete with field-level confidence scores and source text excerpts.
- **Automatic Redline Pre-Checks**: Flags missing required fields, line/total math discrepancies, and gross margins below your configured threshold (`min_margin_pct`) in plain language before an order is confirmed.
- **One-Click Confirm & Instant Deliverables**: Idempotent `confirm` (with optional manual edits) and `reject` workflow. Confirming a draft immediately produces:
  1. **Bilingual / Chinese / English Quotation & Order Confirmation** (Markdown + clean, print-ready HTML with company letterhead).
  2. **Pending-Settlement Reconciliation JSON** (exact integer cents + formatted totals for finance).
  3. **Personal / Team Weekly Work Report** (aggregated by ISO week and salesperson, ready to share).
- **Concurrency-Safe & Atomic Local Persistence**: Pure in-memory mode or optional atomic temp-file-and-rename JSON persistence (`store_path`), fully protected for concurrent requests.

## Tools

| Tool | Risk Level | Access | Description |
| --- | --- | --- | --- |
| `capture.ingest` | `L1` | Write | Parse an email, voice transcript, OCR slip text, or chat forward into a pre-checked `pending` order draft. |
| `capture.list_drafts` | `L0` | Read-only | List and filter drafts by `status`, `owner`, `source_type`, or `customer`. |
| `capture.confirm_draft` | `L1` | Write | Idempotently confirm a draft (with optional `patch`) and generate quotation MD/HTML, reconciliation JSON, and weekly report. |
| `capture.reject_draft` | `L1` | Write | Idempotently reject a pending draft with a recorded reason. |
| `capture.render_quote` | `L0` | Read-only | Render/re-render a bilingual, `zh-CN`, or `en` quotation (Markdown & HTML) with custom company letterhead. |
| `capture.weekly_report` | `L0` | Read-only | Generate a structured + Markdown weekly work report grouped by week and salesperson. |

## HTTP Routes (`http.invoke`)

- `GET /healthz` — Plugin readiness and draft counts (`pending`, `confirmed`, `rejected`, `total`)
- `POST /ingest` — Capture unstructured input and create a pre-checked draft
- `GET /drafts` — List drafts (`?status=pending&owner=alice&source_type=email&customer=Acme`)
- `GET /drafts/{id}` — Retrieve a single draft by ID
- `POST /drafts/{id}/confirm` — Confirm a draft (with optional `patch`) and return all 3 deliverables
- `POST /drafts/{id}/reject` — Reject a draft with a `reason`
- `GET|POST /drafts/{id}/quote` — Render Markdown & HTML quotation (`?lang=bilingual|zh-CN|en&valid_days=15`)
- `GET|POST /reports/weekly` — Generate weekly work report (`?week=2026-W20&owner=alice`)

## Example Workflow

### 1. `capture.ingest`

```json
{
  "source_type": "email",
  "owner": "alice",
  "raw_text": "From: Sarah Miller <sarah@acme-trading.de>\nWe (Acme Trading GmbH) would like to order for delivery by 2026-06-01:\n1. SKU: BT-200 Wireless Speaker - 500 pcs x $18.50 = $9,250.00\n2. SKU: CH-065 GaN 65W Charger - 200 pcs @ $25.00 = $5,000.00\nTotal: $14,250.00\nTel: +49-30-5550192"
}
```

### 2. `capture.confirm_draft`

```json
{
  "draft_id": "drf_000001",
  "confirmed_by": "alice",
  "language": "bilingual"
}
```

Returns the confirmed draft together with `artifacts.quote` (Markdown + HTML), `artifacts.reconciliation` (accounting JSON), and `artifacts.weekly_report` (updated weekly summary).

## Security & Network

- **100% Offline (`egressDomains: []`)**: Built exclusively on the Go standard library and FDBase Wire v2 SDK with zero outbound network calls.
- **Exact Integer Money**: All unit prices, subtotals, costs, and totals are calculated in integer minor units (cents) with zero floating-point drift.
- **Safe HTML Rendering**: Every user-supplied field in generated HTML quotations is strictly HTML-escaped.
- **License**: Apache-2.0.
