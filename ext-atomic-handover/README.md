# One-Click Employee Handover

Offline, zero-external-dependency employee offboarding and role-transfer handover plugin for FDBase. Inventory all business assets owned by a departing or transferring employee, dry-run risk checks before touching production ownership, execute idempotent atomic transfers with immutable SHA-256 receipts, roll back mistakes in one click, and auto-compile a prioritized Markdown customer handover playbook with source citations and next-week top todos.

## Core Capabilities

- **Full-Asset Dry-Run Plan**: Covers 6 business asset types—customer accounts (`customer`), active orders (`order`), open receivables (`receivable`), external reconciliation pages (`reconciliation_page`), pending approvals (`approval`), and AI assistants (`ai_assistant`). Automatically flags blockers and warnings such as identical departing/receiving employee, duplicate asset IDs, unassigned assets, high-value overdue items at risk, ownership mismatches, and external page access reviews.
- **Idempotent Atomic Execution & One-Click Rollback**: Captures immutable pre-handover snapshots, records item-by-item changes with executor and timestamp, mints a deterministic SHA-256 receipt, and supports atomic rollback back to the exact pre-handover state while preserving a tamper-evident hash-chained audit trail.
- **Customer Handover Playbook Compiler**: Aggregates historical email summaries, meeting notes, order remarks, open promises, and receivables per customer, ranks customers by value and urgency, and generates a clean Markdown handover handbook with inline `[来源: ...]` source citations plus the successor's top urgent next-week action list.
- **Thread-Safe Persistence**: In-memory by default with optional crash-safe atomic local JSON file persistence (`state_file`), fully `-race` verified.

## Tools

| Tool | Risk Level | Access | Description |
| --- | --- | --- | --- |
| `handover.create_plan` | `L0` | Read-only | Inventory assets, detect handover blockers/warnings, and create a dry-run handover plan. |
| `handover.execute` | `L2` | Write | Idempotently execute a dry-run plan, snapshot pre-handover state, transfer ownership, and issue a SHA-256 receipt. |
| `handover.rollback` | `L2` | Write | Atomically restore all transferred assets to their pre-handover snapshots and append rollback proof to the audit trail. |
| `handover.generate_playbook` | `L0` | Read-only | Compile a prioritized Markdown customer handover playbook with source citations and top next-week todos. |
| `handover.get_audit_report` | `L0` | Read-only | Retrieve full plan audit reports, execution/rollback receipts, live asset states, and hash-chain verification results. |

## HTTP Routes (`http.invoke`)

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/healthz` | Health status and handover store metrics. |
| `POST` | `/plans` | Create a dry-run handover plan (`handover.create_plan`). |
| `GET` | `/plans` | List summary records for all handover plans. |
| `GET` | `/plans/{plan_id}` | Get full audit report and hash-chain verification (`handover.get_audit_report`). |
| `POST` | `/plans/{plan_id}/execute` | Execute a handover plan (`handover.execute`). |
| `POST` | `/plans/{plan_id}/rollback` | Roll back an executed handover plan (`handover.rollback`). |
| `POST` | `/playbooks` | Generate a customer handover playbook (`handover.generate_playbook`). |
| `GET` | `/assets/{asset_id}` | Inspect current live ownership state of a tracked asset. |

## Quick Example

### 1. Create a Dry-Run Handover Plan (`handover.create_plan`)

```json
{
  "handover_type": "offboarding",
  "reason": "Employee resignation",
  "effective_date": "2026-12-31",
  "from_employee": {"id": "emp_alice", "name": "Alice Lin", "department": "Overseas Sales"},
  "to_employee": {"id": "emp_bob", "name": "Bob Chen", "department": "Overseas Sales"},
  "assets": [
    {"id": "cust_001", "type": "customer", "title": "Acme Trading GmbH", "amount_cents": 12000000, "currency": "CNY"},
    {"id": "ord_2026_088", "type": "order", "title": "PO-2026-088 Motor Batch", "customer_id": "cust_001", "customer_name": "Acme Trading GmbH", "status": "overdue", "amount_cents": 6800000, "currency": "CNY", "overdue_days": 12},
    {"id": "ar_2026_055", "type": "receivable", "title": "INV-2026-055 Balance", "customer_id": "cust_001", "customer_name": "Acme Trading GmbH", "status": "overdue", "amount_cents": 5200000, "currency": "CNY", "overdue_days": 15, "due_date": "2026-12-10"},
    {"id": "portal_001", "type": "reconciliation_page", "title": "Acme Monthly Reconciliation Portal", "customer_id": "cust_001", "customer_name": "Acme Trading GmbH"},
    {"id": "apr_901", "type": "approval", "title": "Credit Limit Extension Approval", "status": "pending", "due_date": "2026-12-27"},
    {"id": "bot_sales_01", "type": "ai_assistant", "title": "EU Quotation Follow-up Assistant"}
  ]
}
```

### 2. Execute (`handover.execute`) & Rollback (`handover.rollback`)

```json
{
  "plan_id": "hdp_...",
  "executor": "hr_admin",
  "idempotency_key": "exec-alice-20261225-01",
  "note": "Approved by VP Sales"
}
```

If a mistake is discovered after execution, call `handover.rollback` with `plan_id`, `operator`, and `reason` to restore every asset atomically and keep the complete audit history.

## Security & Network

- **100% Offline (`egressDomains: []`)**: Pure Go standard library business logic; zero external network requests.
- **License**: Apache-2.0.
