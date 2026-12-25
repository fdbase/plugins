# Business Scenario Sandbox (`ext-scenario-sandbox`)

An FDBase **L2 App Plugin** (`fdbase.ext/v2`) that lets founders, CFOs, and operations managers run exact integer-cent **what-if simulations** before making pricing, discount, freight, FX, hiring, payment-term, or inventory purchase decisions.

## Key Capabilities

- **100% Pure `int64` Integer-Cent & Basis-Point Math**: Zero `float64` in financial calculations (`10000 bps = 100.00%`), backed by `math/big` half-away-from-zero rounding to eliminate floating-point drift.
- **Multi-Lever What-If Engine**: Model baseline monthly/quarterly revenue, unit cost, freight, returns/rebates, fixed overhead, FX exposure, AR/AP payment days, starting cash, and credit limit; apply price, volume, raw material, freight, FX, fixed overhead, payment-term shift, and upfront inventory burst shocks.
- **Break-Even & 12-Week Rolling Cash-Flow Projection**: Calculates exact break-even revenue & unit volume, tracks weekly inflows/outflows across AR/AP working-capital transition gaps, flags the minimum cash trough, cash-out week, and credit-limit breach week.
- **Sensitivity Ranking & 2D Profit Grid**: Ranks single-factor levers by profit impact spread and generates a 5×5 Price × Volume verdict grid.
- **Side-by-Side Comparison & Executive Briefs**: Compare 2–5 candidate plans with pure-integer risk-adjusted ranking, save immutable named snapshots, and export plain-language Markdown briefs or exact-decimal CSV tables.
- **Embedded Tone UI v1.3 Workbench**: Served at `/apps/ext-scenario-sandbox` via `ext/wire` v2 `http.assets`, zero external URLs, zero cookies, progressive L0→L2 disclosure, dark/light theme sync via host MessageChannel `api_proxy`.

## Storage & Runtime (L2 App Schema Isolation)

- **Transport**: `unix_socket` (`FDBASE_WIRE_SOCKET`), with automatic `reverse_ws` / `streamable_http` support via `internal/wireenv`.
- **Database Isolation**: Dedicated PostgreSQL 17 schema `app_scenario_sandbox` (`FDBASE_PLUGIN_DATABASE_URL` or `FDBASE_APP_DSN`). Migrations in `migrations/0001_app_scenario_sandbox.sql` use strictly `BIGINT` money/bps columns with zero `CREATE SCHEMA` or cross-schema foreign keys.
- **Zero-PG Fallback**: Automatically runs with a thread-safe in-memory store when `FDBASE_PLUGIN_DATABASE_URL` is unset.
- **Offline Invariant**: `permissions.egressDomains: []` (zero outbound network calls).

## Tools (`ext/wire` v2)

| Tool Name | Scope | Purpose |
| --- | --- | --- |
| `sandbox.create_baseline` | `space:write` | Save or update a monthly/quarterly operating baseline |
| `sandbox.simulate` | `space:write` | Run a what-if simulation and optionally save an immutable snapshot |
| `sandbox.compare_scenarios` | `space:read` | Compare 2–5 scenarios side-by-side and rank the best risk-adjusted plan |
| `sandbox.cashflow_stress` | `space:read` | Run a 12-week cash-flow stress test with 3 built-in extreme shock checks |
| `sandbox.sensitivity_grid` | `space:read` | Rank profit sensitivity drivers and build a 2D Price × Volume grid |
| `sandbox.export_brief` | `space:read` | Render a plain-language Markdown executive brief and exact-decimal CSV |

## REST Routes (`/api/v1/ext/routes/ext-scenario-sandbox`)

- `GET /healthz`, `GET/PUT /config`
- `GET/POST /baselines`, `GET/DELETE /baselines/{id}`
- `POST /simulate`, `GET /snapshots`, `GET /snapshots/{id}`
- `POST /compare`, `GET /comparisons`, `GET /comparisons/{id}`
- `POST /cashflow-stress`, `POST /sensitivity`, `POST /export`, `POST /demo`

## Build & Verify

```bash
go vet ./ext-scenario-sandbox/...
go test -race -count=1 ./ext-scenario-sandbox/...
go build -trimpath -buildvcs=false -o /tmp/ext-scenario-sandbox ./ext-scenario-sandbox
```
