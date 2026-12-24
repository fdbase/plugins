# Telegram Official Channel Plugin (`fdbase.channel-telegram`)

Official out-of-process **Tier C Sidecar** channel plugin implementing **FDBase Extension Architecture v1.0** and **FDBase Channel Plugin Protocol v1.0** for the official Telegram Bot API.

## Capabilities

- **Card Tier**: Tier 2 Inline Buttons — renders `extsdk.AbstractCardIR` into Telegram `sendMessage` payloads with `reply_markup.inline_keyboard`.
- **Callback Token Guard**: Telegram allows up to 64 bytes for `callback_data`, and FDBase enforces a stricter **`<= 32` bytes** `callback_token` invariant for cross-channel portability.
- **Inbound Parsing**: Parses Telegram `callback_query` button taps and `message` updates into canonical FDBase `CardAction` / `InboundMessage` envelopes.
- **Zero-Frontend Config**: Sensitive fields (`bot_token`, `webhook_secret_token`) are annotated with `"x-secret": true`.
- **Webhook Security**: Verifies `X-Telegram-Bot-Api-Secret-Token` using constant-time comparison and scrubs `bot_token` from all outbound transport errors, failing closed unless verified via Telegram secret or Mode B HMAC (`--webhook-secret`).

## Quick Start (Reverse WebSocket Runtime)

```bash
go run ./cmd/fdbase-channel-plugin --server-url http://127.0.0.1:8080 --token "$FDBASE_PLUGIN_TOKEN" --adapter telegram
```

## Conformance Verification

```bash
fdbase-conformance manifest channel-telegram/fdbase-extension.json
```
