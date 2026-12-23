# Slack Official Channel Plugin (`fdbase.channel-slack`)

Official out-of-process **Tier C Sidecar** channel plugin implementing **FDBase Extension Architecture v1.0** and **FDBase Channel Plugin Protocol v1.0** for Slack workspaces.

## Capabilities

- **Card Tier**: Tier 1 Native Card — renders `extsdk.AbstractCardIR` into **Slack Block Kit** (`header`, `section`, `actions` buttons, `context` PWA link).
- **Callback Token Guard**: Strictly enforces `<= 32` bytes per `callback_token` across all action buttons.
- **Inbound Parsing**: Parses both Slack `block_actions` approval clicks and `event_callback` messages into canonical FDBase `CardAction` / `InboundMessage` envelopes.
- **Zero-Frontend Config**: All sensitive credentials (`bot_token`, `signing_secret`, `app_token`) are annotated with `"x-secret": true` for automatic AES-256-GCM encryption in FDBase.

## Quick Start (Reverse WebSocket Runtime)

```bash
cd plugins
go run ./cmd/fdbase-channel-plugin --server-url http://127.0.0.1:8080 --token "$FDBASE_PLUGIN_TOKEN" --adapter slack
```

## Conformance Verification

```bash
./server/bin/fdbase-conformance manifest plugins/channel-slack/fdbase-extension.json
```
