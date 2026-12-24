# WeChat ClawBot Official 1v1 Channel Plugin (`fdbase.channel-wechat-clawbot`)

Official compliant out-of-process **Tier C Sidecar** channel plugin implementing **FDBase Extension Architecture v1.0** and **FDBase Channel Plugin Protocol v1.0** for WeChat ClawBot 1v1 messaging.

## Compliance Statement

- **100% Official API Only**: Strictly integrates with official WeChat ClawBot 1v1 bot APIs and standard FDBase Mobile PWA signed links.
- **Zero Unofficial Hooks**: Contains no client reverse-engineering, memory hooking, desktop protocol scraping, or account-risk workarounds (`"unofficial": false`).

## Capabilities

- **Card Tier**: Tier 3 Plaintext Command + Signed Mobile PWA Link — degrades `extsdk.AbstractCardIR` gracefully into a clean 1v1 structured card message featuring:
  - Reply commands: `/批准 <shortID>` and `/驳回 <shortID>`
  - Tamper-evident HMAC-SHA256 signed Mobile PWA approval direct link (`aid`, `exp`, `sig`)
  - Strictly validated `<= 32`-byte `callback_token` mapping
- **Inbound Parsing**: Parses 1v1 text replies (`/批准 <shortID> [note]`, `/驳回 <shortID> [note]`, `/approve`, `/reject`) into `CardAction` events, and normal 1v1 messages into `InboundMessage` events.
- **Zero-Frontend Config**: Sensitive fields (`clawbot_api_token`, `webhook_signing_secret`, `pwa_sign_secret`) are annotated with `"x-secret": true`.
- **Webhook Security**: Verifies `X-ClawBot-Timestamp` (±300s replay window) and `X-ClawBot-Signature` (`sha256=` HMAC-SHA256) using constant-time comparison, failing closed unless verified via ClawBot signature or Mode B HMAC (`--webhook-secret`).

## Quick Start (Reverse WebSocket Runtime)

```bash
go run ./cmd/fdbase-channel-plugin --server-url http://127.0.0.1:8080 --token "$FDBASE_PLUGIN_TOKEN" --adapter wechat-clawbot
```

## Conformance Verification

```bash
fdbase-conformance manifest channel-wechat-clawbot/fdbase-extension.json
```
