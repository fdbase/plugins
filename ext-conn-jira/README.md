# Jira

Two-way connector between Jira Cloud, Jira Data Center, or Jira Service Management (JSM) and FDBase unified work items.

## What it does
- Incrementally syncs Jira issues using JQL `updated >=` cursors while preserving immutable Jira `issue.id` lineage and human-readable keys (`ENG-42`).
- Receives real-time Jira webhooks with HMAC-SHA256 signature verification and Origin Tag loop prevention.
- Performs approval-gated writebacks (`create_issue`, `update_issue`, `transition_issue`, `link_issue`, `add_comment`), probing legal workflow transitions and required fields before any status change.

## Setup
1. Generate a Jira Cloud **API Token** (or a Data Center **Personal Access Token**) and configure an optional **Webhook Secret** in Jira.
2. Open **Settings → Store** in FDBase, enable **Jira**, and enter your site URL, deployment mode, account email (Cloud), and secret credentials.
3. Select target project keys or an optional JQL filter, then run a connection test to start syncing.

## Permissions & Network
- **Network access**: Connects to `*.atlassian.net` and `api.atlassian.com` by default. Self-hosted private Jira Data Center instances must be explicitly allowlisted by exact hostname via `FDBASE_NETSEC_ALLOW_PRIVATE_HOSTS` over HTTPS TLS; SSRF protection is never globally disabled.
- **Data safety**: `api_token` and `webhook_secret` are stored encrypted in the FDBase L1 Vault (`x-secret: true`), passed only transiently in memory per RPC, and scrubbed from all logs and errors.
