# ext-erp-sync — Kingdee, Yonyou & Database Sync

FDBase L2 App Plugin (`fdbase.ext/v2`) for safely syncing master data and financial/operational records between **Kingdee K3Cloud** (金蝶云星空), **Yonyou YonSuite / U8** (用友), **PostgreSQL read-only views**, and **MySQL / CSV structured bridges** into FDBase.

## Key Capabilities

- **Multi-Adapter Incremental Sync**:
  - `kingdee_k3cloud`: Kingdee K3Cloud WebAPI (`LoginByAppSecret` / `ValidateUser` + `ExecuteBillQuery`) with built-in presets (`BD_CUSTOMER`, `BD_MATERIAL`, `STK_Inventory`, `SAL_SaleOrder`, `AR_receivable`, `IV_SalesInvoice`).
  - `yonyou_yonsuite`: Yonyou YonSuite / U8 OpenAPI (HMAC-SHA256 token signing + incremental `pubts` query) with built-in presets (`customer`, `product`, `stock`, `salesorder`, `receivable`, `invoice`).
  - `postgres_readonly`: Real `pgx/v5` read-only view sync (`default_transaction_read_only=on`, `pgx.ReadOnly` transaction, strict identifier validation, parameterized queries only).
  - `mysql_csv_bridge` & `structured_payload`: Incremental CSV snapshot and structured JSON bridge ingestion.
- **Incremental Cursor Watermarks & SHA-256 Deduplication**: Tracks `(connection_id, entity_type) -> last_cursor` and canonical record `content_sha256` to classify `created`, `updated`, `unchanged`, `conflict`, and `error` rows deterministically.
- **Exact Integer-Cent Money Math**: All amounts are normalized into `BIGINT` (`amount_cents`) with zero floating-point arithmetic.
- **Mandatory Dry-Run Preview & Reconciliation**: Run `dry_run: true` to inspect exact counts, field-level sample diffs, and cent-exact reconciliation totals with zero mutation to `erp_records` or `erp_cursors`.
- **Conflict Guardrails**: Never silently clobbers locally modified, stale, or already conflicted records; supports explicit `keep_source`, `keep_local`, and `skip` resolutions.

## Security & Hygiene

- All secret fields in `configSchema` declare `"format": "password"`, `"writeOnly": true`, and `"x-secret": true`.
- Strict SSRF & cloud metadata blocker (`169.254.169.254`, `fd00:ec2::254`, `metadata.google.internal`, `file://`, raw IP literals and non-HTTPS on Kingdee/Yonyou public endpoints, DNS-rebinding dial guard, redirect guard).
- Read-only SQL identifier guard (`^[a-zA-Z_][a-zA-Z0-9_.]*$`, rejecting `INSERT`, `UPDATE`, `DELETE`, `DROP`, `ALTER`, `TRUNCATE`, `;`, `--`, `/*`).
- Plaintext credentials are never returned in API responses or logged (`ScrubSecrets` everywhere).

## L2 Runtime, Storage & Workbench

- **Transport**: `unix_socket` (with `wireenv` auto-resolution for `reverse_ws` / `streamable_http`).
- **Isolated PostgreSQL 17 Schema**: `app_erp_sync` (`FDBASE_PLUGIN_DATABASE_URL` / `FDBASE_APP_DSN`), automatic in-memory fallback when DSN is unset.
- **Embedded Tone UI v1.3 Workbench**: Served at `/apps/ext-erp-sync` via `http.assets`, calling `/api/v1/ext/routes/ext-erp-sync/*` over `MessageChannel` `api_proxy`.
- **Tools**: `erp.upsert_connection`, `erp.list_connections`, `erp.test_connection`, `erp.sync_run`, `erp.list_records`, `erp.resolve_conflict`.
