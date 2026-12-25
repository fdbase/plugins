# Feishu / Lark (`channel-feishu`)

Official out-of-process Feishu / Lark IM channel sidecar for FDBase.

## What it does
- Authenticates via Feishu/Lark `tenant_access_token` with thread-safe in-memory caching and automatic refresh retry on token expiry.
- Sends plain text, rich-text (`post`), and Interactive Card 2.0 (`interactive`) messages via `/open-apis/im/v1/messages`, and updates approval cards in place via `PATCH /open-apis/im/v1/messages/{message_id}`.
- Verifies incoming Feishu Event Callbacks with constant-time `X-Lark-Signature` SHA256 validation, optional AES-256-CBC event decryption, `url_verification` handshake, and `<= 32B` approval callback token enforcement.

## Setup
1. Create a self-built Enterprise App in the Feishu/Lark Open Platform and copy `App ID`, `App Secret`, `Verification Token`, and `Encrypt Key`.
2. Open **Settings → Store** in FDBase, enable **Feishu / Lark**, and enter your credentials.
3. Point the Feishu Event Subscription and Card Action Callback URLs to your FDBase webhook gateway.

## Permissions & Network
- **Network access**: Strictly limited to `open.feishu.cn` and `open.larksuite.com`.
- **Data safety**: `app_secret`, `verification_token`, and `encrypt_key` are managed in the L1 Vault (`x-secret: true`) and scrubbed from all error responses and logs.
