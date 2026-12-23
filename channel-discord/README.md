# Discord Official Channel Plugin (`fdbase.channel-discord`)

Official out-of-process **Tier C Sidecar** channel plugin implementing **FDBase Extension Architecture v1.0** and **FDBase Channel Plugin Protocol v1.0** for Discord Bot API v10 and Interactions Webhooks.

## Capabilities

- **Card Tier**: Tier 1 Native Card — renders `extsdk.AbstractCardIR` into **Discord Embed + ActionRow Buttons** (`embeds` + `components` ActionRow `type: 1` with interactive Button components `type: 2`).
- **Callback Token Guard**: Discord Button `custom_id` accepts up to 100 characters, and FDBase enforces a stricter **`<= 32` bytes** `callback_token` invariant for cross-channel portability.
- **Inbound Parsing**: Parses Discord `MESSAGE_COMPONENT` (Interaction `type: 3`) button clicks into canonical FDBase `CardAction` envelopes and `MESSAGE_CREATE` / channel text events into `InboundMessage` envelopes.
- **Zero-Frontend Config**: Sensitive credentials (`bot_token`, `public_key`) are annotated with `"x-secret": true` for automatic AES-256-GCM encryption in FDBase.

## Quick Start (Reverse WebSocket Runtime)

```bash
cd plugins
go run ./cmd/fdbase-channel-plugin --server-url http://127.0.0.1:8080 --token "$FDBASE_PLUGIN_TOKEN" --adapter discord
```

## Conformance Verification

```bash
./server/bin/fdbase-conformance manifest plugins/channel-discord/fdbase-extension.json
```
