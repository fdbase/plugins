# ext-approval-flow — Enterprise Approval Flow (FDBase L2 App Plugin)

Universal company approval workflows for quotes, low-margin exceptions, procurement payments, contract sealing, expense reimbursement, leave, and high-risk AI actions — packaged as an offline, PG17 schema-isolated FDBase L2 sidecar app plugin with an embedded Tone UI v1.3 workbench.

## Key Capabilities

1. **Conditional Multi-Stage Routing Engine (`engine.go`)**:
   - Deterministic routing predicates evaluated with exact `int64` integer math (`amount_cents` in cents, `margin_bps` in basis points where `100 bps = 1%`) plus `category`, `department`, and `urgency`.
   - Stage modes: `serial` (sequential step-by-step), `all` (unanimous joint sign-off), and `any` (first-approver-wins), plus stage `cc` lists and per-stage `sla_hours` deadlines.
   - 4 built-in templates out of the box: **超低毛利特批** (`low_margin_discount`), **采购付款审批** (`procurement_payment`), **合同用印审批** (`contract_seal`), and **通用费用报销** (`general_expense`).
2. **Governance Redlines & State Machine**:
   - Full lifecycle: `pending` → `approved` / `rejected` / `returned` (edit & resubmit with routing re-evaluation) / `cancelled` (applicant withdrawal), plus `delegate` (slot-preserving handoff) and `remind` (SLA escalation).
   - **Strict Anti-Self-Approval**: Blocks applicants from approving, rejecting, returning, or delegating their own requests when `allow_self_approve == false` (the default).
   - **Duplicate-Vote & Authorization Guards**: Rejects duplicate votes by the same approver on a stage, rejects non-assigned or out-of-order serial approvers, and enforces `idempotency_key` deduplication on submission.
3. **Tamper-Evident SHA-256 Hash-Chained Audit Ledger**:
   - Every submission, approval, rejection, return, delegation, withdrawal, reminder, and resubmission appends a SHA-256 linked audit record (`prev_hash` → `entry_hash`).
   - Built-in cryptographic verification (`GET /audit/verify` and `approval.check_sla_and_audit`) detects any field tampering, deletion, or chain break.
4. **L2 Isolated Storage & Embedded Tone UI Workbench**:
   - **PostgreSQL 17 `app_approval_flow`**: Automatically connects via host-injected `FDBASE_PLUGIN_DATABASE_URL` (or `FDBASE_APP_DSN`), pins `search_path=app_approval_flow`, and applies idempotent migrations in `migrations/0001_app_approval_flow.sql`. Falls back cleanly to an in-memory store when no DSN is configured.
   - **Tone UI v1.3 Workbench (`/apps/ext-approval-flow`)**: Sandboxed iframe SPA (`<= 35 KiB` gzipped) communicating via host MessageChannel `api_proxy` with zero cookies, zero external URLs, and plain-Chinese L0 UX.

## Tools (`ext/wire` v2)

| Tool | Scope | Description |
| --- | --- | --- |
| `approval.upsert_template` | `space:write` | Create or update an approval workflow template and its conditional stages |
| `approval.submit` | `space:write` | Submit a request with exact `amount_cents`/`margin_bps` and optional `idempotency_key` |
| `approval.decide` | `space:write` | Execute `approve`, `reject`, `return`, `delegate`, `cancel`, `remind`, or `resubmit` |
| `approval.list_inbox` | `space:read` | List pending inbox items, user-submitted requests, or all workspace approvals with KPI summary |
| `approval.get_detail` | `space:read` | Fetch full stage timeline, votes, delegations, SLA status, and verified audit trail |
| `approval.check_sla_and_audit` | `space:read` | Detect SLA-overdue pending approvals and cryptographically verify the SHA-256 audit ledger |

## REST Routes (`/api/v1/ext/routes/ext-approval-flow`)

- `GET /healthz` — Health check with `schema` (`app_approval_flow`) and `storage_mode` (`pg17` / `memory`)
- `GET /templates`, `POST /templates` — List or upsert approval workflow templates
- `GET /requests`, `POST /requests` — List (`scope=inbox|submitted|all`) or submit approval requests
- `GET /requests/{id}` — Full request detail + stage timeline + verified audit trail
- `POST /requests/{id}/decide` — Execute `approve` / `reject` / `return` / `delegate` / `cancel` / `remind`
- `POST /requests/{id}/resubmit` — Modify and resubmit a returned request
- `GET /audit/verify`, `POST /audit/verify` — Check SLA overdue items (optionally auto-remind) and verify the SHA-256 audit ledger

## Running Locally

```bash
# In-memory mode over Unix Domain Socket (managed by FDBase supervisor)
FDBASE_WIRE_SOCKET=/tmp/fdbase-wire.sock \
FDBASE_PLUGIN_TOKEN=dev-secret \
  go run ./ext-approval-flow

# PostgreSQL 17 isolated app_approval_flow schema mode
FDBASE_WIRE_SOCKET=/tmp/fdbase-wire.sock \
FDBASE_PLUGIN_TOKEN=dev-secret \
FDBASE_PLUGIN_DATABASE_URL="postgres://app_user:secret@127.0.0.1:5432/fdbase?sslmode=disable" \
  go run ./ext-approval-flow
```

## License

Apache-2.0. See [LICENSE](./LICENSE).
