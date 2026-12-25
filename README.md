# FDBase Official Plugins (`github.com/fdbase/plugins`)

Official plugins for [FDBase](https://github.com/fdbase/fdbase) — 10 standalone plugins covering chat apps and document connectors. Each plugin lives in its own folder with a manifest, an `icon.svg`, and user-facing docs (`README.md` / `README.zh-CN.md`), following the [FDBase Extension Standard](https://github.com/fdbase/fdbase/blob/main/docs/EXTENSION_STANDARD.md).

## Included Plugins (10)

### Chat & Approval Channels (7)
Connect your team's daily chat tool so members can ask AI questions and approve actions right inside chat:
- [`channel-dingtalk`](channel-dingtalk/) — DingTalk
- [`channel-wechat-clawbot`](channel-wechat-clawbot/) — WeChat
- [`channel-slack`](channel-slack/) — Slack
- [`channel-teams`](channel-teams/) — Microsoft Teams
- [`channel-telegram`](channel-telegram/) — Telegram
- [`channel-discord`](channel-discord/) — Discord
- [`channel-whatsapp-cloud`](channel-whatsapp-cloud/) — WhatsApp

### Knowledge & Document Connectors (3)
Sync documents and permissions from external workspaces into FDBase:
- [`ext-conn-feishu-docs`](ext-conn-feishu-docs/) — Feishu Docs
- [`ext-conn-notion`](ext-conn-notion/) — Notion
- [`ext-conn-confluence`](ext-conn-confluence/) — Confluence

## Standard Plugin Folder Structure

Every plugin folder follows the same layout so FDBase and the website store can load it automatically:

```text
<slug>/
├── fdbase-extension.json   # Name, plain-language description, version, settings, and allowed domains
├── icon.svg                # Square static SVG icon (48x48, <= 16 KiB)
├── README.md               # English user guide (rendered on fdbase.com/extensions/<slug>)
├── README.zh-CN.md         # Chinese user guide
└── ...                     # Plugin Go source code (for standalone connector plugins)
```

## Packaging & Releases

- **Standalone `.fdbpkg` packages** (per OS/Arch: `linux-amd64`, `linux-arm64`, `darwin-arm64`, `<= 50 MiB`): Built by `scripts/package-tier2.sh`. Each archive includes the plugin binary, `fdbase-extension.json`, `icon.svg`, `README.md`, `README.zh-CN.md`, `LICENSE`, and `checksums.json`. Works without Docker.
- **Container images (GHCR)**: Multi-arch (`linux/amd64`, `linux/arm64`) non-root images:
  - `ghcr.io/fdbase/channel-plugin:<version>`
  - `ghcr.io/fdbase/ext-conn-feishu-docs:<version>`
  - `ghcr.io/fdbase/ext-conn-notion:<version>`
  - `ghcr.io/fdbase/ext-conn-confluence:<version>`
- **Release tags**:
  - Full release (all 10 plugins): `v<semver>` (e.g. `v0.8.2`)
  - Single-plugin release: `<slug>/v<semver>` (e.g. `channel-dingtalk/v0.8.2`, `ext-conn-feishu-docs/v0.8.2`)

## Local Development & Verification

```bash
# Run Go vet and tests
GOPROXY=https://proxy.golang.org,direct go vet ./...
GOPROXY=https://proxy.golang.org,direct go test -race -count=1 ./...

# Validate manifests, icons, and READMEs
python3 scripts/validate_manifests.py

# Build .fdbpkg packages locally into dist/
bash scripts/package-tier2.sh --plugins all --targets linux/amd64,linux/arm64,darwin/arm64 --version 0.8.2
```

## FDBase Repositories

| Repository | Purpose |
| :--- | :--- |
| [`fdbase/fdbase`](https://github.com/fdbase/fdbase) | Core server, web app, SDK, and extension docs |
| [`fdbase/desktop`](https://github.com/fdbase/desktop) | macOS, Windows, and Linux desktop app |
| [`fdbase/mobile`](https://github.com/fdbase/mobile) | iOS and Android apps |
| **`fdbase/plugins`** *(this repo)* | Official chat channel and document connector plugins |
| [`fdbase/templates`](https://github.com/fdbase/templates) | Official no-code business templates and UI themes |
| [`fdbase/registry`](https://github.com/fdbase/registry) | Signed extension store catalog (`https://fdbase.com/registry/index.json`) |
| [`fdbase/site`](https://github.com/fdbase/site) | Official website (`https://fdbase.com`) and download gateway |

## License

Apache License 2.0 — Copyright © 2026 **Ningbo Xinghe Chuangzhi Technology Co., Ltd. (宁波星核创智科技有限公司)**. See [LICENSE](LICENSE) and [NOTICE](NOTICE). Official plugins remain pure Apache-2.0 so ecosystem extensions can be freely reused and built upon.
