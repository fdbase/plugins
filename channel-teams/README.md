# Microsoft Teams Official Channel Plugin (`fdbase.channel-teams`)

Official out-of-process **Tier C Sidecar** channel plugin implementing **FDBase Extension Architecture v1.0** and **FDBase Channel Plugin Protocol v1.0** for Microsoft Teams Bot Framework and Adaptive Cards 1.5.

## Capabilities

- **Card Tier**: Tier 1 Native Card — renders `extsdk.AbstractCardIR` into a Bot Framework Message Activity carrying an **Adaptive Card v1.5** (`application/vnd.microsoft.card.adaptive`) with `TextBlock`, `FactSet`, `Action.Submit`, and optional `Action.OpenUrl`.
- **Callback Token Guard**: Strictly enforces `<= 32` bytes per `Action.Submit` `data.callback_token` across outbound cards and inbound Bot Framework activities.
- **Inbound Parsing**: Parses Teams `Action.Submit` / `adaptiveCard/action` invoke payloads into canonical FDBase `CardAction` envelopes and Teams text messages into `InboundMessage` envelopes.
- **Zero-Frontend Config**: Sensitive credentials (`app_password`, `outgoing_webhook_secret`, `webhook_url`) are annotated with `"x-secret": true` for automatic AES-256-GCM encryption in FDBase.
- **Webhook Security**: Verifies Teams Outgoing Webhook `Authorization: HMAC <base64>` (using base64-decoded `outgoing_webhook_secret`) or `X-Teams-Signature` (`sha256=`) with constant-time comparison, refusing raw `app_password` as a webhook key and failing closed unless verified via Teams signature or Mode B HMAC (`--webhook-secret`).

## Quick Start (Reverse WebSocket Runtime)

```bash
go run ./cmd/fdbase-channel-plugin --server-url http://127.0.0.1:8080 --token "$FDBASE_PLUGIN_TOKEN" --adapter teams
```

## Conformance Verification

```bash
fdbase-conformance manifest channel-teams/fdbase-extension.json
```
