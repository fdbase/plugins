# Feishu Docs

Sync your team's Feishu / Lark documents and wikis into FDBase automatically while preserving original access permissions.

## What it does
- Incrementally syncs Feishu docs and wiki spaces as your team writes—no manual exports needed.
- Mirrors existing user and department permissions so restricted docs stay restricted.
- Grounds AI answers with citations to the original Feishu pages (supports both Feishu and Lark).

## Setup
1. Create a self-built app in the Feishu Open Platform with read access to Docs & Wiki and copy its `App ID` and `App Secret`.
2. Open **Settings → Store** in FDBase, enable **Feishu Docs**, and enter your credentials.
3. Select the wiki spaces you want to sync.

## Permissions & Network
- **Network access**: Only connects to `open.feishu.cn` and `open.larksuite.com`.
- **Data safety**: Read-only access within authorized spaces; secrets stay encrypted on your server.
