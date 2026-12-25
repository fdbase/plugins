# Enterprise Email (`channel-email`)

Official out-of-process SMTP/IMAP & XOAUTH2 Enterprise Email channel sidecar for FDBase.

## What it does
- Authenticates against Gmail, Microsoft 365, or generic enterprise mail servers via RFC 7628 SASL `XOAUTH2` (with automatic `refresh_token` renewal and caching) or TLS app password auth.
- Polls inbound emails over IMAPS (`UID SEARCH UNSEEN` + `UID FETCH BODY.PEEK[]`), parses RFC 5322 & MIME multipart messages, preserves reply threading (`References` / `In-Reply-To`), extracts attachments, and recognizes `/approve` / `/reject` / `/批准` / `/驳回` approval reply commands.
- Sends threaded `multipart/alternative` outbound replies and HTML + plaintext approval cards with HMAC-signed PWA links over TLS SMTP (`STARTTLS` / implicit TLS).

## Setup
1. Choose a `provider_preset` (`gmail`, `microsoft365`, or `generic`) and configure OAuth2 (`oauth_client_id`, `oauth_client_secret`, `oauth_refresh_token`) or `password` credentials.
2. Open **Settings → Store** in FDBase, enable **Enterprise Email**, and paste your credentials.
3. Configure `pwa_base_url` and `pwa_sign_secret` if you want one-click signed PWA approval buttons in outbound emails.

## Permissions & Network
- **Network access**: Strictly enforces TLS >= 1.2 and egress domain allowlists for OAuth2 token exchanges and standard mail endpoints.
- **Data safety**: Passwords, OAuth2 secrets, refresh tokens, and signing secrets are managed in the L1 Vault (`x-secret: true`), protected against CRLF header injection, and scrubbed from all logs and errors.
