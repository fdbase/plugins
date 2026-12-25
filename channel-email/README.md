# Enterprise Email (`channel-email`)

Official out-of-process Enterprise Email channel and governed outbound reply sidecar for FDBase (ADR-0014).

## What it does
- Authenticates against Gmail, Microsoft 365, or generic enterprise mail servers via RFC 7628 SASL `XOAUTH2` (with automatic `refresh_token` renewal and caching) or TLS app password auth.
- **Governed Threaded Outbound (`channel_email.send_reply` & Ontology `send_threaded_reply`)**:
  - Supports multi-recipient `to_emails` / `cc_emails`, standard `In-Reply-To` and full `References` chains (with explicit cycle detection and RFC 5322 length truncation), `X-FDBase-Outbound-ID` echo-loop prevention header, and streaming controlled CAS/VFS attachments (zero inline Base64).
  - Enforces terminal L1 approval verification (`approval_id` + constant-time `approved_payload_hash` check) and recipient whitelist validation (requiring explicit confirmation for new external recipients outside `allowed_recipients`).
  - Applies per-thread and per-recipient sliding-window anti-loop circuit breaking (default `<= 5` emails / 10 minutes) and idempotent `outbound_id` replay caching.
  - Emits compact CloudEvents v1.0 `ext.channel-email.message.sent` (`<= 2 KiB`) for immediate archive write-back.
- **Approval Cards & Decoupled Inbound Polling**:
  - Sends HTML + plaintext approval cards with HMAC-signed PWA links and recognizes `/approve` / `/reject` / `/批准` / `/驳回` commands.
  - Supports `disable_imap_polling: true` to delegate mailbox ingestion to `ext-mail-archive` and consume `ext.ext-mail-archive.approval_command.detected` events without double IMAP polling.

## Setup
1. Choose a `provider_preset` (`gmail`, `microsoft365`, or `generic`) and configure OAuth2 (`oauth_client_id`, `oauth_client_secret`, `oauth_refresh_token`) or `password` credentials.
2. Open **Settings → Store** in FDBase, enable **Enterprise Email**, and paste your credentials.
3. Configure `host_api_base_url` for L1 approval verification and controlled CAS/VFS attachment streaming; set `disable_imap_polling: true` when running alongside `ext-mail-archive`.
4. Configure `pwa_base_url` and `pwa_sign_secret` if you want one-click signed PWA approval buttons in outbound emails.

## Permissions & Network
- **Network access**: Strictly enforces TLS >= 1.2, egress domain allowlists, SSRF protection for OAuth2/mail endpoints, and strict host-origin prefix validation for attachment streaming.
- **Data safety**: Passwords, OAuth2 secrets, refresh tokens, and signing secrets are managed in the L1 Vault (`x-secret: true`), protected against CRLF header injection, and scrubbed from all logs and errors.
