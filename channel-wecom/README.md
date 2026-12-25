# WeCom / Enterprise WeChat (`channel-wecom`)

Official out-of-process Enterprise WeChat (WeCom) IM channel sidecar for FDBase.

## What it does
- Authenticates with WeCom `gettoken` with thread-safe in-memory caching and automatic refresh retry on token expiry (`40001`/`40014`/`42001`).
- Pushes `text`, `markdown`, `textcard`, and interactive `template_card` messages via `/cgi-bin/message/send` and updates cards in place via `/cgi-bin/message/update_template_card`.
- Verifies `msg_signature` (SHA1) in constant time and performs official WeCom AES-256-CBC (PKCS#7 32-byte block) decryption with strict `corp_id` binding for both GET `echostr` URL verification and POST XML/JSON event callbacks (`template_card_event` approval buttons with `<= 32B` callback tokens).

## Setup
1. Create a self-built application in the Enterprise WeChat Admin Console and copy `CorpID`, `AgentId`, `Secret`, callback `Token`, and `EncodingAESKey`.
2. Open **Settings → Store** in FDBase, enable **WeCom (Enterprise WeChat)**, and enter your credentials.
3. Configure the WeCom Receive Message URL to point to your FDBase webhook gateway.

## Permissions & Network
- **Network access**: Strictly limited to `qyapi.weixin.qq.com`.
- **Data safety**: `secret`, `token`, and `encoding_aes_key` are stored in the L1 Vault (`x-secret: true`) and scrubbed from all logs and error responses.
