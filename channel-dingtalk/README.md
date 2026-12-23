# DingTalk Official Channel Plugin (`fdbase.channel-dingtalk`)

Official out-of-process **Tier C Sidecar** channel plugin implementing **FDBase Extension Architecture v1.0** and **FDBase Channel Plugin Protocol v1.0** for DingTalk Open Platform.

## Capabilities

- **Card Tier**: Tier 1 Native Card — renders `extsdk.AbstractCardIR` into DingTalk **ActionCard** (`msgtype: "actionCard"`) with structured Markdown fields and action buttons carrying `<= 32`-byte callback tokens.
- **Inbound Parsing**: Parses DingTalk ActionCard interactive callbacks and robot text messages into canonical FDBase `CardAction` / `InboundMessage` envelopes.
- **Zero-Frontend Config**: Sensitive fields (`app_secret`, `robot_sign_secret`) are annotated with `"x-secret": true`.

## Quick Start (Reverse WebSocket Runtime)

```bash
cd plugins
go run ./cmd/fdbase-channel-plugin --server-url http://127.0.0.1:8080 --token "$FDBASE_PLUGIN_TOKEN" --adapter dingtalk
```

## Conformance Verification

```bash
./server/bin/fdbase-conformance manifest plugins/channel-dingtalk/fdbase-extension.json
```
