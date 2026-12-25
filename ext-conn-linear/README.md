# Linear

Synchronize Linear issues, cycles, and comments into FDBase work items and write approved updates back over Linear's GraphQL API.

## What it does
- Incrementally syncs Linear issues ordered by `updatedAt` with canonical status, priority, assignee, cycle, and full lineage fields.
- Ingests real-time Linear webhooks (`Issue` and `Comment`) with strict `Linear-Signature` HMAC-SHA256 verification, replay-window checks, and loop prevention.
- Supports approval-gated GraphQL writeback for creating issues, updating issues, adding comments, and changing cycles.

## Setup
1. Create a Linear Personal API Key (or OAuth 2.0 application token) in Linear **Settings -> API**.
2. Create a Linear Webhook targeting your FDBase connector webhook URL and copy its signing secret.
3. Open **Settings -> Store** in FDBase, enable **Linear**, and paste the API key and webhook signing secret (optional: filter by `team_id` or `team_key`).

## Permissions & Network
- **Network access**: Only connects to `api.linear.app` over HTTPS (TLS 1.2+).
- **Data safety**: Credentials stay encrypted in the FDBase L1 Vault, are never written to logs, and writebacks are governed by FDBase approvals.
