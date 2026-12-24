# Discord Official Channel Plugin (`fdbase.channel-discord`)

Official out-of-process **Tier C Sidecar** channel plugin implementing **FDBase Extension Architecture v1.0** and **FDBase Channel Plugin Protocol v1.0** for Discord Bot API v10 and Interactions Webhooks.

## Capabilities

- **Card Tier**: Tier 1 Native Card — renders `extsdk.AbstractCardIR` into **Discord Embed + ActionRow Buttons** (`embeds` + `components` ActionRow `type: 1` with interactive Button components `type: 2`).
- **Callback Token Guard**: Discord Button `custom_id` accepts up to 100 characters, and FDBase enforces a stricter **`<= 32` bytes** `callback_token` invariant for cross-channel portability.
- **Inbound Parsing**: Parses Discord `MESSAGE_COMPONENT` (Interaction `type: 3`) button clicks into canonical FDBase `CardAction` envelopes and `MESSAGE_CREATE` / channel text events into `InboundMessage` envelopes.
- **Zero-Frontend Config**: Sensitive credentials (`bot_token`, `public_key`, `webhook_url`) are annotated with `"x-secret": true` for automatic AES-256-GCM encryption in FDBase.
- **Webhook Security**: Verifies `X-Signature-Ed25519` and `X-Signature-Timestamp` (±300s replay window) with Ed25519 verification, failing closed unless verified via Discord signature or Mode B HMAC (`--webhook-secret`).

## Quick Start (Reverse WebSocket Runtime)

```bash
go run ./cmd/fdbase-channel-plugin --server-url http://127.0.0.1:8080 --token "$FDBASE_PLUGIN_TOKEN" --adapter discord
```

## Conformance Verification

```bash
fdbase-conformance manifest channel-discord/fdbase-extension.json
```
