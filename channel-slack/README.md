# Slack

Connect FDBase to Slack so your team can look up live metrics, search company docs, and approve key actions where they already work.

## What it does
- Ask AI questions in Slack channels or DMs backed by live tables and documents.
- Review and approve price edits, payouts, or workflow steps via interactive Slack cards.
- Public channels automatically mask confidential fields and restrict private files.

## Setup
1. Create a Slack App and copy its `Bot Token` and `Signing Secret`.
2. Open **Settings → Store** in FDBase, enable **Slack**, and paste your credentials.
3. Invite the app into your workspace channels.

## Permissions & Network
- **Network access**: Only connects to `slack.com`, `hooks.slack.com`, and `files.slack.com`.
- **Data safety**: Secrets are encrypted inside your own FDBase instance.
