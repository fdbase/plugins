# Confluence

Automatically sync your Confluence spaces and pages into FDBase so your team and AI always work from the latest documentation.

## What it does
- Incrementally syncs selected Confluence spaces and pages without manual exports.
- Grounds AI answers with direct references back to source pages.
- Supports both Confluence Cloud and self-hosted Data Center.

## Setup
1. Generate a read-only `API Token` in your Atlassian or Confluence account.
2. Open **Settings → Store** in FDBase, enable **Confluence**, and enter your site URL and token.
3. Choose the spaces you want to keep in sync.

## Permissions & Network
- **Network access**: Only connects to `*.atlassian.net` and `api.atlassian.com`.
- **Data safety**: Read-only sync by default; credentials stay encrypted on your server.
