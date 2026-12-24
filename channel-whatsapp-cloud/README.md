# WhatsApp Business Cloud Official Channel Plugin (`fdbase.channel-whatsapp-cloud`)

Official compliant out-of-process **Tier C Sidecar** channel plugin implementing **FDBase Extension Architecture v1.0** and **FDBase Channel Plugin Protocol v1.0** for the Meta **WhatsApp Business Cloud API**.

## Compliance Statement

- **100% Official Meta Cloud API Only**: Strictly communicates with `https://graph.facebook.com` using authorized System User tokens and official Cloud API webhooks.
- **Zero Unofficial Libraries**: Contains no Baileys/WebSocket reverse-engineering, QR-code scraping, or unofficial WhatsApp Web client hooks (`"unofficial": false`).

## Capabilities

- **Card Tier**: Tier 2 Interactive Reply Buttons — renders `extsdk.AbstractCardIR` into official WhatsApp Cloud `type: "interactive"` (`interactive.type: "button"`) payloads with structured header/body/footer and reply buttons.
- **Callback Token Guard**: Strictly enforces `<= 32` bytes per `reply.id` (`callback_token`) across all interactive buttons and inbound callbacks.
- **Inbound Parsing**: Parses official `whatsapp_business_account` webhook envelopes (`interactive.button_reply` / `interactive.list_reply` -> `CardAction`; `text` messages -> `InboundMessage`).
- **Zero-Frontend Config**: All sensitive credentials (`access_token`, `app_secret`, `verify_token`) are annotated with `"x-secret": true`.
- **Webhook Security**: Verifies Meta `hub.verify_token` GET challenges and `X-Hub-Signature-256` (`sha256=` HMAC-SHA256) using constant-time comparison, failing closed unless verified via Meta signature or Mode B HMAC (`--webhook-secret`).

## Quick Start (Reverse WebSocket Runtime)

```bash
go run ./cmd/fdbase-channel-plugin --server-url http://127.0.0.1:8080 --token "$FDBASE_PLUGIN_TOKEN" --adapter whatsapp-cloud
```

## Conformance Verification

```bash
fdbase-conformance manifest channel-whatsapp-cloud/fdbase-extension.json
```
