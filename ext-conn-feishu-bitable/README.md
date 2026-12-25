# Feishu Bitable

Connect your team's Feishu / Lark Bitable tables into FDBase with zero downtime: start with shadow read-only projection, enable HITL-approved bidirectional writeback, and convert to a native PostgreSQL-backed FDBase table whenever you are ready.

## What it does
- **Automatic Schema Discovery**: Paste a Feishu Bitable URL (`/base/{app_token}`) or Wiki node URL (`/wiki/{node_token}`) to resolve tables, options, colors, relations, and read-only system columns automatically.
- **Incremental Sync & CDC**: Combines watermarked `records/search` pagination (500 rows/page) with `drive.file.bitable_record_changed_v1` event ingestion and `records/batch_get` (100 rows/batch) plus a 30-second hash anti-loop guard.
- **Full Field Fidelity & Safe Media Transfer**: Maps 20+ Feishu field types bidirectionally, strips read-only columns (`19`, `20`, `1001`–`1005`) prior to writeback, and streams attachments via `drive/v1/medias/{file_token}/download` with concurrency and size caps—never storing expiring `tmp_url` links.
- **Controlled HITL Writeback**: Requires a non-empty `approval_id` and idempotent `request_id`, verifies `source_checksum` to prevent clobbering newer edits, uploads new files via two-stage `upload_all`, and writes in 500-row batches under conservative 15/8 QPS rate limits.

## Setup
1. Create a self-built app in the Feishu / Lark Open Platform with `bitable:app:readonly`, `drive:drive:readonly`, and `contact:user.id:readonly` (add `bitable:app` and `drive:drive` when enabling writeback), then copy its `App ID` and `App Secret`.
2. Open **Settings → Store** in FDBase, enable **Feishu Bitable**, and enter your credentials in the L1 Vault.
3. Paste your Feishu Bitable or Wiki URL to discover the schema and launch your first shadow projection sync.

## Permissions & Network
- **Network access**: Strictly restricted to `open.feishu.cn` and `open.larksuite.com` with SSRF, DNS-rebinding, and cross-origin redirect blocking.
- **Data safety**: Secrets stay encrypted in the FDBase L1 Vault; writebacks cannot bypass HITL approval.
