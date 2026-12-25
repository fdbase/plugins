# AI Workload & Cost Ledger (`ext-ai-ledger`)

`ext-ai-ledger` is an FDBase L2 App Plugin (`fdbase.ext/v2`) that gives founders, finance teams, and department leads exact visibility into AI spend, completed workload, multi-dimensional cost allocation, human-hours ROI, and monthly budget guardrails — built with **100% pure `int64` / `big.Int` micro-unit integer arithmetic** (zero `float64` money drift).

## Key Capabilities

- **Exact Integer Micro-Unit Accounting**: Tracks every AI call in `cost_micro_units` (`1,000,000 = 1.00` major currency unit, `10,000 = 1 cent`) and `cost_cents` (`BIGINT` in PostgreSQL 17). Supports automatic pricing from the configurable model catalog (input, output, and cached input rates per 1M tokens) as well as explicit cost ingestion and `idempotency_key` deduplication.
- **Multi-Dimensional Attribution & ROI**: Attributes every task across `department`, `employee`, `project`, `plugin_slug`, `model`, `task_type`, and `status` (`completed` / `failed`). Computes `estimated_labor_saved_cents`, `net_savings_cents`, and `roi_bps` (return multiple) against a configurable human hourly rate (`hourly_rate_cents`). Failed calls still account for token cost without inflating saved labor hours.
- **Budget Guardrails & Spike Anomaly Detection**: Enforces monthly (or recurring `*`) budgets at `global`, `department`, `project`, and `employee` scopes with configurable soft warning (`warn_bps`, default 80%) and hard cap (`hard_cap_cents`), plus daily spend spike detection (`spike_anomaly`) emitting structured alerts and `suggest_throttle` circuit-breaker recommendations.
- **Cost Allocation Exports**: One-click export of Excel-friendly **UTF-8 BOM CSV** statements (with formula-injection sanitization) and plain-Chinese **Markdown** executive monthly digests.
- **Isolated PostgreSQL 17 Storage (`app_ai_ledger`)**: Connects via `FDBASE_PLUGIN_DATABASE_URL` (fallback `FDBASE_APP_DSN`), pins `search_path=app_ai_ledger`, and auto-applies idempotent migrations. Falls back cleanly to a thread-safe in-memory store when no DSN is configured.
- **Embedded Tone UI v1.3 Workbench (`/apps/ext-ai-ledger`)**: Zero-dependency, XSS-safe pure-DOM SPA (`<= 35 KiB` gzipped) featuring KPI cards, dimension switcher (`按部门`/`按员工`/`按项目`/`按模型`), active budget alerts, quick usage/budget modals, and one-click CSV/Markdown export.

## Registered Tools (`ext/wire` v2)

| Tool | Risk | Scope | Purpose |
| --- | --- | --- | --- |
| `ledger.record_usage` | `L1` | `space:write` | Record an AI usage event with auto-pricing, attribution, saved minutes, and `idempotency_key` dedup. |
| `ledger.set_budget` | `L1` | `space:write` | Configure monthly or recurring spend hard caps and soft warning thresholds per scope. |
| `ledger.summary` | `L0` | `space:read` | Monthly executive totals, token volume, ROI metrics, daily spend series, and budget health. |
| `ledger.breakdown` | `L0` | `space:read` | Multi-dimensional cost & ROI breakdown by department, employee, project, model, plugin, or task type. |
| `ledger.check_alerts` | `L0` | `space:read` | Evaluate all budget policies and daily spend spike anomalies (`warning` / `exceeded` / `spike_anomaly`). |
| `ledger.export_statement` | `L0` | `space:read` | Generate UTF-8 BOM CSV allocation sheets and plain-Chinese Markdown executive digests. |

## REST & Embedded Web Routes

Served over `ext/wire` v2 (`http.invoke` & `http.assets`):

- `GET /apps/ext-ai-ledger` & `GET /apps/ext-ai-ledger/*` — Embedded Tone UI v1.3 workbench.
- `GET /api/v1/ext/routes/ext-ai-ledger/healthz` — Health, isolated schema `app_ai_ledger`, storage mode, and row counts.
- `GET|POST /settings` — View or update currency, `hourly_rate_cents`, `default_warn_bps`, `spike_multiplier_bps`, `spike_min_cents`.
- `GET|POST /pricing` — List or upsert model token pricing rules.
- `GET|POST /usage` — Query usage ledger or record a new event.
- `GET|POST /budgets`, `DELETE /budgets/{id}` — Manage budget guardrails.
- `GET|POST /summary`, `GET|POST /breakdown`, `GET|POST /alerts`, `GET|POST /export` (`?download=1` for raw BOM CSV/Markdown attachment), `POST /demo-seed`.

## Environment Variables

- `FDBASE_WIRE_TRANSPORT` (default `unix_socket`), `FDBASE_WIRE_SOCKET`, `FDBASE_WIRE_URL`
- `FDBASE_PLUGIN_TOKEN`
- `FDBASE_PLUGIN_DATABASE_URL` (compat: `FDBASE_APP_DSN`; empty runs in-memory mode)

## Security & License

- **Offline-Only (`egressDomains: []`)**: Zero external network calls or third-party CDN assets.
- **License**: Apache-2.0.
