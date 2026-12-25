# Executive Profit Cockpit (`ext-ceo-cockpit`)

FDBase L2 App Plugin for offline executive financial analytics and risk radar. Calculates exact integer-cent pass-through true net profit across orders, customers, products/SKUs, and salespeople, tracks five-bucket overdue receivables aging, scans stagnant inventory and delayed deliveries, detects low-margin or credit-overrun shipment anomalies, and generates a 60-second executive morning brief with an embedded Tone UI v1.3 workbench.

## L2 App Plugin Architecture

- **Transport**: `unix_socket` (`ext/wire` v2) with `http.invoke`, `http.assets`, and `fdb.tool.provider`.
- **Isolated PostgreSQL 17 Storage**: Owns isolated schema `app_ceo_cockpit` (`migrations/0001_app_ceo_cockpit.sql`: `cockpit_settings`, `cockpit_analysis_runs`, `cockpit_brief_snapshots`) via `FDBASE_PLUGIN_DATABASE_URL` (or `FDBASE_APP_DSN`). Automatically falls back to a concurrency-safe in-memory store when `FDBASE_PLUGIN_DATABASE_URL` is unset.
- **Embedded Tone UI v1.3 Workbench**: Served at `/apps/ext-ceo-cockpit` (`nav.workspace` + `view.route` iframe slots) with zero external CDN dependencies, strict Tone UI tokens, and `MessageChannel` `api_proxy` communication.

## Tools

| Tool | Risk Level | Access | Description |
| --- | --- | --- | --- |
| `cockpit.profit_breakdown` | `L0` | Read-only | Computes exact integer-cent net revenue, pass-through costs (procurement, freight, refunds, rebates, FX gain/loss, misc), true net profit, and true margin across customer, product/SKU, salesperson, and order dimensions, flagging loss orders in red. |
| `cockpit.receivables_aging` | `L0` | Read-only | Buckets unpaid invoices into Current, 1–30d, 31–60d, 61–90d, and 90+d overdue tiers and ranks high-risk overdue customers. |
| `cockpit.stagnant_inventory` | `L0` | Read-only | Quantifies working capital locked in idle inventory beyond a day threshold and lists overdue or at-risk fulfillment orders. |
| `cockpit.anomaly_alerts` | `L0` | Read-only | Flags loss orders, low-margin breaches, consecutive-loss customers, credit-overrun shipments, overdue-customer releases, and severe hidden-cost erosion with order-level evidence. |
| `cockpit.morning_brief` | `L0` | Read-only | Runs all analyses together to output a 60-second executive Markdown brief plus a declarative dashboard JSON (KPI cards, charts, and detail tables). |

## HTTP Invoke Routes & Embedded Assets

Exposed under `/api/v1/ext/routes/ext-ceo-cockpit/*` (and `/apps/ext-ceo-cockpit/*` for embedded SPA assets):

- `GET /apps/ext-ceo-cockpit` / `GET /apps/ext-ceo-cockpit/*` — Embedded Tone UI v1.3 workbench (`index.html`, `styles.css`, `rpc.js`, `app.js`).
- `GET /healthz` — Health status, isolated schema (`app_ceo_cockpit`), storage mode (`pg17` or `memory`), and analysis history summary.
- `GET /config` — Inspect current threshold settings.
- `POST /config` — Atomically update thresholds (`default_currency`, `low_margin_threshold_bps`, `stagnant_days_threshold`, `high_risk_overdue_days`, `consecutive_loss_min_orders`, `max_history_records`).
- `GET /history?limit=50` — List recent analysis runs (newest first).
- `GET /brief/latest` — Retrieve the most recently generated morning brief and dashboard payload.
- `GET /briefs?limit=20` — List persisted morning brief snapshots for historical switching.
- `GET /briefs/{id}` — Retrieve a specific persisted morning brief snapshot.
- `POST /profit-breakdown` — Run true profit breakdown.
- `POST /receivables-aging` — Run receivables aging analysis.
- `POST /stagnant-inventory` — Run stagnant inventory and delivery risk scan.
- `POST /anomaly-alerts` — Run risk anomaly detection.
- `POST /morning-brief` — Generate and persist a 60-second morning brief and dashboard JSON.

## Runtime Flags & Environment Variables

- `--transport` / `FDBASE_WIRE_TRANSPORT` (default `unix_socket`)
- `--socket` / `FDBASE_WIRE_SOCKET`
- `--endpoint` / `FDBASE_WIRE_URL` or `FDBASE_WIRE_ENDPOINT`
- `--token` / `FDBASE_PLUGIN_TOKEN`
- `--database-url` / `FDBASE_PLUGIN_DATABASE_URL` (fallback `FDBASE_APP_DSN`; memory mode when empty)

## Exact Integer-Cent Accounting

All monetary calculations use `int64` minor units (cents, `BIGINT` in PostgreSQL) and `math/big` ratio math—never binary floating-point money arithmetic. Each monetary input accepts either exact `*_cents` integers (recommended for ERP pipelines) or decimal strings/numbers (parsed directly to integer cents without `float64`).

### Pass-Through Profit Formula

```text
Net Revenue     = Gross Revenue - Return Refund - Customer Rebate
Total Cost      = Procurement Cost + Freight Cost + FX Loss (+loss / -gain) + Misc Cost
True Net Profit = Net Revenue - Total Cost
Book Profit     = Gross Revenue - Procurement Cost
Hidden Leakage  = Book Profit - True Net Profit
```

## Security & Network

- **100% Offline (`egressDomains: []`)**: Zero outbound network calls and zero external frontend CDNs.
- **Read-Only Risk Classification (`L0`)**: All 5 analytical tools are read-only and never mutate external ERP ledgers.
- **License**: Apache-2.0.
