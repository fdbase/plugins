# Feishu Project

Two-way connector between Feishu Project (Meego) work items and FDBase unified project tracking.

## What it does
- Automatically exchanges and refreshes short-lived `plugin_token` credentials in memory without persisting tokens to disk.
- Incrementally syncs Feishu Project requirements, bugs, and tasks with immutable `work_item_id` lineage, canonical status/priority mapping, and lossless `custom_fields`.
- Verifies inbound Feishu Project webhooks with SHA-256 signature checks, replay-window enforcement, and Origin Tag echo suppression, and guards `transition_node` writebacks by querying legal workflow transitions first.

## Setup
1. Create a plugin credential in **Feishu Project Open Platform** to obtain your `Plugin ID`, `Plugin Secret`, and target `project_key`.
2. Open **Settings → Store** in FDBase, enable **Feishu Project**, and fill in your credentials, operator `user_key`, and optional webhook keys.
3. Choose the work item types (`story`, `issue`, `task`) you want to sync and save.

## Permissions & Network
- **Network access**: Only connects to `project.feishu.cn`, `open.feishu.cn`, and `open.larksuite.com` over HTTPS TLS with strict SSRF dial protection.
- **Data safety**: `plugin_secret`, `webhook_encrypt_key`, and `webhook_verification_token` are marked `x-secret: true` in the FDBase L1 Vault; exchanged `plugin_token` values live strictly in memory and are scrubbed from all logs and errors.
