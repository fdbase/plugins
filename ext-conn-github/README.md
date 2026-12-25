# GitHub Issues & Projects

Keep GitHub Issues and Projects v2 in two-way sync with FDBase work items so engineering progress, discussions, and approvals stay connected.

## What it does
- Incrementally syncs GitHub Issues into FDBase work items with canonical status, priority, assignee, and lineage metadata.
- Receives real-time GitHub webhooks (`issues` and `issue_comment`) with strict HMAC-SHA256 verification and loop prevention.
- Supports approval-gated writeback for creating issues, updating fields/status, posting comments, and updating Projects v2 fields.

## Setup
1. Create a Fine-grained Personal Access Token (or GitHub App installation token) with **Issues (Read & Write)** and optional **Projects (Read & Write)** permissions.
2. Configure a repository or organization webhook pointing to your FDBase connector webhook URL and set a strong webhook secret.
3. Open **Settings -> Store** in FDBase, enable **GitHub Issues & Projects**, fill in the repository owner/name and Vault-encrypted secrets.
4. *(GitHub Enterprise Server)* If you self-host GHE, set `ghe_base_url` to your HTTPS API endpoint and explicitly allow that exact hostname in your FDBase egress allowlist.

## Permissions & Network
- **Network access**: Only connects to `api.github.com` by default (or an administrator-allowlisted HTTPS GitHub Enterprise host).
- **Data safety**: Tokens and webhook secrets are encrypted in the FDBase Vault, never logged, and all high-risk writebacks require FDBase HITL approval.
