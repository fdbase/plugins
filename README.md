# FDBase Official Plugins (`github.com/fdbase/plugins`)

Official out-of-process cloud code plugins (**ADR-0005 Species 1**) for [FDBase](https://github.com/fdbase/fdbase), built cleanly against the independent zero-dependency Go SDK [`github.com/fdbase/fdbase/server/pkg/extsdk`](https://github.com/fdbase/fdbase/tree/main/server/pkg/extsdk).

## Included Plugins

### IM Channel Sidecars (`cmd/fdbase-channel-plugin` + 7 Channel Manifests)
Single static multi-channel sidecar binary (`fdbase-channel-plugin`) implementing `ext/wire` v2 (Reverse WebSocket & Streamable HTTP), interactive approval cards (`<= 32B` callback tokens), and webhook HMAC verification:
- `channel-slack` — Slack (Events API + Block Kit)
- `channel-telegram` — Telegram Bot API
- `channel-dingtalk` — DingTalk Enterprise Bot
- `channel-wechat-clawbot` — WeChat ClawBot
- `channel-discord` — Discord Interactions
- `channel-whatsapp-cloud` — WhatsApp Cloud API
- `channel-teams` — Microsoft Teams Bot Framework

### Enterprise KB Connectors (`cap.kb.connector/v1`)
Tier C out-of-process sidecars with incremental sync cursors, zero-Base64 `AttachmentRef` streaming, Vault-managed `x-secret` credentials, strict `egressDomains` allowlists, and external ACL mirroring:
- `ext-conn-feishu-docs` — Feishu / Lark Docs & Wiki
- `ext-conn-notion` — Notion Pages & Databases
- `ext-conn-confluence` — Atlassian Confluence Cloud / Data Center

## Packaging & Delivery (ADR-0005)

- **Tier 2 (Per-Arch Lightweight `.fdbpkg`, `<= 50 MiB`)**: Built per OS/Arch (`linux-amd64`, `linux-arm64`, `darwin-arm64`) via `scripts/package-tier2.sh` with deterministic `tar.gz` + embedded `checksums.json` + release `SHA256SUMS.txt` (never multi-arch fat bundles). Runs under UID `10002` (`no-new-privileges`) with automatic Wire Token injection—works cleanly even in zero-Docker deployments.
- **Tier 3 (OCI Container Images)**: Multi-arch (`linux/amd64`, `linux/arm64`) minimal `scratch` + CA certs images running as non-root UID `10002`:
  - `ghcr.io/fdbase/channel-plugin:<version>` (all 7 IM channels)
  - `ghcr.io/fdbase/ext-conn-feishu-docs:<version>`
  - `ghcr.io/fdbase/ext-conn-notion:<version>`
  - `ghcr.io/fdbase/ext-conn-confluence:<version>`
- **Release Tagging**: Full ecosystem releases use `v<semver>` (e.g. `v0.8.0`, publishing all 11 Tier 2 `.fdbpkg` bundles + `SHA256SUMS.txt` + all 4 OCI images); independent per-plugin releases use `<plugin-slug>/v<semver>` (e.g. `channel-bundle/v0.8.0`, `ext-conn-feishu-docs/v0.8.0`).

## Local Development & Verification

```bash
# Vet and run full race test suite against formal extsdk
GOPROXY=https://proxy.golang.org,direct go vet ./...
GOPROXY=https://proxy.golang.org,direct go test -race -count=1 ./...

# Validate all plugin manifests & repository hygiene
python3 scripts/validate_manifests.py

# Package deterministic per-arch Tier 2 .fdbpkg bundles into dist/
bash scripts/package-tier2.sh --plugins all --targets linux/amd64,linux/arm64,darwin/arm64 --version 0.8.0
```

## FDBase Open-Source Ecosystem (7-Repo Topology)

| Repository | Role |
| :--- | :--- |
| [`fdbase/fdbase`](https://github.com/fdbase/fdbase) | Core Go control plane, L1/L2 open protocols, 19 built-in L3 modules, Web Studio, `extsdk` & `fdbase-conformance` |
| [`fdbase/desktop`](https://github.com/fdbase/desktop) | Cross-platform Electron thin shell (`< 3,000 LOC`) + native Rust `edge/` daemon (zero embedded PG17/Docker) |
| [`fdbase/mobile`](https://github.com/fdbase/mobile) | Pure-native Android (Kotlin 2 + Compose) & iOS (Swift 6 + SwiftUI) clients with native 14+9 L1 Tone IR |
| **`fdbase/plugins`** *(this repo)* | Official Gold-certified cloud code plugins (7 IM channels & 3 enterprise KB connectors) |
| [`fdbase/templates`](https://github.com/fdbase/templates) | Official zero-code industry templates & pure-JSON OKLCH Tone UI v1.3 themes |
| [`fdbase/registry`](https://github.com/fdbase/registry) | Ed25519-signed ecosystem catalog (`https://fdbase.com/registry/index.json`) |
| [`fdbase/site`](https://github.com/fdbase/site) | Official website (`https://fdbase.com`) & Cloudflare R2 edge gateway (`/releases/*` & `/registry/*`) |

## License

Apache-2.0 — see [LICENSE](LICENSE).
