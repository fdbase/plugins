# Slack Official Channel Plugin (`fdbase.channel-slack`)

Official out-of-process **Tier C Sidecar** channel plugin implementing **FDBase Extension Architecture v1.0** and **FDBase Channel Plugin Protocol v1.0** for Slack workspaces.

## Capabilities

- **Card Tier**: Tier 1 Native Card — renders `extsdk.AbstractCardIR` into **Slack Block Kit** (`header`, `section`, `actions` buttons, `context` PWA link).
- **Callback Token Guard**: Strictly enforces `<= 32` bytes per `callback_token` across all action buttons.
- **Inbound Parsing**: Parses both Slack `block_actions` approval clicks and `event_callback` messages into canonical FDBase `CardAction` / `InboundMessage` envelopes.
- **Zero-Frontend Config**: Sensitive fields (`bot_token`, `signing_secret`, `app_token`, `webhook_url`) are annotated with `"x-secret": true` for automatic AES-256-GCM encryption in FDBase.
- **Webhook Security**: Verifies `X-Slack-Signature` (`v0=` HMAC-SHA256) and `X-Slack-Request-Timestamp` (±300s replay window) using constant-time comparison, failing closed unless verified via Slack signature or Mode B HMAC (`--webhook-secret`).

## Quick Start (Reverse WebSocket Runtime)

```bash
go run ./cmd/fdbase-channel-plugin --server-url http://127.0.0.1:8080 --token "$FDBASE_PLUGIN_TOKEN" --adapter slack
```

## Conformance Verification

```bash
fdbase-conformance manifest channel-slack/fdbase-extension.json
```
