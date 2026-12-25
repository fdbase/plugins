# Batch Document Matrix (`ext-matrix-extractor`)

Fully offline FDBase L2 App Plugin for batch extraction, side-by-side comparison, red-line risk scanning, isolated PostgreSQL 17 persistence, and interactive Tone UI workbench review. Turn batches of contracts, vendor quotations, customs declarations, or invoices into a clean structured matrix where every single cell links back to its exact source page, character range, and verbatim text snippet.

## L2 App Architecture

- **Embedded Tone UI Workbench**: Served directly over ext/wire v2 (`http.assets`) at `/apps/ext-matrix-extractor` (`nav.workspace` + `view.route` iframe slots) with zero external URLs, zero cookie access, MessageChannel `api_proxy` + relative fallback, 2D matrix click-to-trace & inline cell editing, min/max & outlier comparison, red-line scanning, and one-click CSV/Markdown export.
- **Isolated PostgreSQL 17 Schema (`app_matrix_extractor`)**: Automatically runs embedded idempotent migrations (`migrations/0001_app_matrix_extractor.sql`) pinned to `search_path=app_matrix_extractor` when `FDBASE_PLUGIN_DATABASE_URL` (or `FDBASE_APP_DSN`) is provided, persisting `matrix_tasks`, `matrix_rows`, `matrix_cells`, `matrix_audit_findings`, and `matrix_cell_edits`. Falls back cleanly to an in-memory bounded store when no DSN is configured.
- **Transport**: Defaults to `unix_socket` via `internal/wireenv`, also supporting `reverse_ws` and `streamable_http`.

## Capabilities

- **Bounded Concurrent Matrix Extraction**: Process multiple paginated documents in parallel with a configurable worker pool and deterministic row ordering.
- **Built-In Business Field Extractors**:
  - `amount` / `money`: Parses amounts with currency symbols (`¥`, `$`, `€`, `£`, `CNY`, `USD`, `EUR`, `GBP`, `HKD`, `JPY`), thousands separators, and Chinese/English magnitude units (`万`, `亿`, `千`, `K`, `M`).
  - `percent` / `tax_rate`: Extracts VAT/tax rates, discounts, and percentages.
  - `date`: Extracts ISO, slash, Chinese (`YYYY年M月D日`), and English month dates.
  - `payment_term` / `days`: Extracts payment cycles (`月结60天`, `Net 45`, `T+30`, `30个工作日`, `3个月`) normalized to numeric days.
  - `clause` / `penalty` / `boolean`: Detects presence or explicit absence/uncapped wording (`违约金`, `赔偿上限`, `无违约上限`, `unlimited liability`) along with rate/amount values.
  - `party_a` / `buyer` and `party_b` / `seller`: Identifies buyer/client and seller/vendor legal entities.
  - `regex` and `keyword` / `text`: Custom regular expressions and keyword-anchored field capture.
- **Exact Page & Snippet Provenance**: Every extracted cell carries `value`, `normalized_number`, `confidence`, `page_number`, `char_start`, `char_end`, and `source_snippet`.
- **Cross-Document Comparison & Red-Line Audit**: Automatically finds min/max values, mean/standard deviation, statistical outliers, cross-document term inconsistencies, and evaluates custom or default red-line rules (such as payment cycle > 60 days, missing liability cap, or price exceeding baseline).
- **Multi-Format Export**:
  - **CSV**: RFC 4180 compliant with UTF-8 BOM (`0xEF 0xBB 0xBF`) so Excel opens CJK text cleanly.
  - **JSON**: Structured matrix data with full cell provenance and optional audit report.
  - **Markdown**: Review-ready comparison table with risk levels, comparison highlights, and verbatim source excerpts.

## Tools

| Tool | Risk Level | Access | Description |
| --- | --- | --- | --- |
| `matrix.create_and_extract` | `L1` | Write | Creates a matrix task and concurrently extracts defined columns from paginated documents. |
| `matrix.get_matrix` | `L0` | Read-only | Fetches a stored matrix with all rows, cells, provenance metadata, and latest audit summary. |
| `matrix.compare_and_audit` | `L0` | Read-only | Runs cross-document comparison and red-line risk scanning, tagging each row's risk level. |
| `matrix.update_cell` | `L1` | Write | Updates or annotates a specific cell value while tracking manual review metadata. |
| `matrix.export` | `L0` | Read-only | Exports a matrix to `csv` (UTF-8 BOM), `json`, or `markdown`. |

## HTTP Endpoints (via `http.invoke` & `/api/v1/ext/routes/ext-matrix-extractor/*`)

- `GET /apps/ext-matrix-extractor/*` — Embedded Tone UI v1.3 workbench static assets (`index.html`, `styles.css`, `rpc.js`, `app.js`).
- `GET /healthz` — Plugin health, isolated schema name (`app_matrix_extractor`), storage mode (`pg17` or `memory`), and stored task count.
- `GET /matrices` — List all stored matrix summaries.
- `POST /matrices` — Create a batch matrix task and concurrently extract fields from submitted documents.
- `GET /matrices/{matrix_id}` — Fetch full matrix task payload.
- `PATCH /matrices/{matrix_id}/cells` — Manually revise/annotate a cell while preserving provenance and audit trail.
- `GET /matrices/{matrix_id}/audit` — Fetch latest audit report (runs default comparison if not yet audited).
- `POST /matrices/{matrix_id}/audit` — Run comparison and red-line scan with custom rules in the JSON body.
- `GET /matrices/{matrix_id}/export?format=csv|json|markdown&include_provenance=true|false` — Export matrix in the requested format.

## Environment Variables

- `FDBASE_PLUGIN_DATABASE_URL` (or `FDBASE_APP_DSN`): Isolated PostgreSQL 17 connection URL for `app_matrix_extractor` (falls back to in-memory storage when empty).
- `FDBASE_WIRE_SOCKET` / `FDBASE_WIRE_URL` / `FDBASE_WIRE_TRANSPORT`: ext/wire v2 connection configuration.
- `FDBASE_PLUGIN_TOKEN`: Host bearer token (scrubbed from all error logs).

## Security & Network

- **100% Offline (`egressDomains: []`)**: Built purely with Go, pgxpool, and FDBase SDK; never contacts external domains.
- **Concurrency Safe**: Bounded worker pool for extraction and isolated transactional persistence.
- **License**: Apache-2.0.
