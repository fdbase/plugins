# Notion

Automatically sync selected Notion pages and databases into FDBase so your team's notes and playbooks power live AI answers.

## What it does
- Incrementally syncs shared Notion pages and databases whenever they change.
- Lets AI combine Notion handbooks and FAQs with your live business tables.
- Only accesses pages you explicitly share with the integration.

## Setup
1. Create an internal integration in Notion and copy the `Internal Integration Secret`.
2. Share the pages or databases you want to sync with that integration in Notion.
3. Open **Settings → Store** in FDBase, enable **Notion**, and paste the secret.

## Permissions & Network
- **Network access**: Only connects to `api.notion.com`.
- **Data safety**: Read-only sync for shared pages; tokens stay encrypted on your server.
