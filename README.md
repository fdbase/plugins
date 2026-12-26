# FDBase Official Plugins (`github.com/fdbase/plugins`)

Official plugins for [FDBase](https://github.com/fdbase/fdbase) — **49 standalone plugins** covering IM chat channels, enterprise knowledge base, cloud drive & data connectors, Office & collaborative document suites, official Project Management, bidirectional external PM connectors, Wave-1 & Wave-2 L2 business operations & AI governance flagship plugins, enterprise mail archiving, local voice/ASR, universal voice webhooks & Tier 1 Omi device cards, isolated Tier D ecosystem runtimes, and official Tier 1.5 Trusted ESM workbenches. Each plugin lives in its own folder with a manifest, an `icon.svg`, and user-facing docs (`README.md` / `README.zh-CN.md`), following the [FDBase Extension Standard](https://github.com/fdbase/fdbase/blob/main/docs/EXTENSION_STANDARD.md).

## Included Plugins (49)

### IM Channels (10)
Connect your team's daily chat tool or enterprise mailbox so members can ask AI questions and approve actions right inside chat:
- [`channel-feishu`](channel-feishu/) — Feishu / Lark
- [`channel-wecom`](channel-wecom/) — WeCom (Enterprise WeChat)
- [`channel-email`](channel-email/) — Enterprise Email (SMTP/IMAP & XOAUTH2)
- [`channel-dingtalk`](channel-dingtalk/) — DingTalk
- [`channel-wechat-clawbot`](channel-wechat-clawbot/) — WeChat
- [`channel-slack`](channel-slack/) — Slack
- [`channel-teams`](channel-teams/) — Microsoft Teams
- [`channel-telegram`](channel-telegram/) — Telegram
- [`channel-discord`](channel-discord/) — Discord
- [`channel-whatsapp-cloud`](channel-whatsapp-cloud/) — WhatsApp

### Enterprise KB, Cloud Drive & Data Connectors (8)
Sync documents, cloud drives, structured tables, meetings, and permissions from external workspaces into FDBase:
- [`ext-conn-feishu-docs`](ext-conn-feishu-docs/) — Feishu Docs
- [`ext-conn-feishu-drive`](ext-conn-feishu-drive/) — Feishu Drive
- [`ext-conn-feishu-bitable`](ext-conn-feishu-bitable/) — Feishu Bitable (zero-downtime projection & HITL writeback)
- [`ext-conn-gdrive`](ext-conn-gdrive/) — Google Drive
- [`ext-conn-notion`](ext-conn-notion/) — Notion
- [`ext-conn-confluence`](ext-conn-confluence/) — Confluence
- [`ext-conn-m365`](ext-conn-m365/) — Microsoft 365 (OneDrive & SharePoint)
- [`ext-tencent-meeting`](ext-tencent-meeting/) — Tencent Meeting Importer (multi-channel enterprise OpenAPI/Webhook, official `tmeet` CLI WSS, browser companion, multi-format file/audio parser, dual sinks into Space KB + Meetings Center, and embedded Tone UI v1.3 workbench)

### Office Suite, Collaborative Editors & Adapters (10)
Preview, parse, collaboratively edit, and AI-generate Office documents, rich docs, spreadsheets, slide decks, and whiteboards inside FDBase spaces:
- [`ext-office-preview`](ext-office-preview/) — Office Preview (lightweight streaming PDF via Gotenberg v9 or local LibreOffice)
- [`ext-office-tools`](ext-office-tools/) — Office Tools (pure-offline OOXML template inspection, Word fill, Excel reports, PowerPoint decks, corporate presets, PDF blind watermark & Ed25519 seal)
- [`ext-office-refinery-pro`](ext-office-refinery-pro/) — Office Refinery Pro (Tier-3 isolated high-precision Kreuzberg/Xberg + IBM Docling parser adapter with ADR-0007 zero-tampering numeric integrity verification)
- [`ext-office-wopi`](ext-office-wopi/) — Office WOPI Collaborative Editor (Collabora Online / ONLYOFFICE >= 10.0)
- [`ext-office-wps`](ext-office-wps/) — WPS WebOffice (thin callback adapter for customer-hosted WPS server)
- [`ext-office-yozo`](ext-office-yozo/) — Yozo DCS Office Preview (thin preview adapter for customer-hosted Yozo DCS server)
- [`ext-doc`](ext-doc/) — Collaborative Rich Document Editor (Yjs / y-protocols real-time collaborative doc workbench with PG17 HA cluster bus)
- [`ext-sheet`](ext-sheet/) — Collaborative Spreadsheet Workbench (Univer Core interactive spreadsheet editor over `ext/wire` v2)
- [`ext-slides`](ext-slides/) — Presentation & Slide Deck Workbench (interactive slide deck studio over `ext/wire` v2)
- [`ext-whiteboard`](ext-whiteboard/) — Infinite Canvas & Diagram Whiteboard (Excalidraw / XYFlow interactive canvas over `ext/wire` v2)

### Project Management (1)
Official AI-native project management workspace running strictly out-of-process with isolated `app_pm` schema, embedded UI, and HITL-governed approvals:
- [`ext-pm`](ext-pm/) — Project Management (boards, cycles, milestones, Gantt timelines, intake inbox, mobile Tone IR endpoints, and AI-governed rescheduling)

### External PM Connectors (4)
Bidirectionally sync work items, statuses, comments, and webhooks between external issue trackers and FDBase:
- [`ext-conn-github`](ext-conn-github/) — GitHub Issues & Projects (two-way sync for GitHub Issues and Projects v2)
- [`ext-conn-linear`](ext-conn-linear/) — Linear (two-way sync for Linear Issues, Cycles, Projects, and Webhooks)
- [`ext-conn-jira`](ext-conn-jira/) — Jira (two-way sync for Jira Cloud, Data Center, and JSM issues with safe workflow writeback)
- [`ext-conn-feishu-project`](ext-conn-feishu-project/) — Feishu Project (two-way sync for Feishu Project / Meego work items with workflow node guardrails)

### Business & Operations Flagship L2 App Plugins (11)
All 5 Wave-1, 5 Wave-2, and Enterprise Mail Archive flagship plugins ship as full FDBase L2 App Plugins with isolated PG17 `app_<slug>` storage (`migrations/`) and embedded Tone UI v1.3 workbenches hosted at `/apps/<slug>`:

#### Wave-1: Daily Operations & Executive Flagships (5)
- [`ext-external-portal`](ext-external-portal/) — External Partner Portal (`app_external_portal` + `/apps/ext-external-portal`; login-free, time-limited reconciliation links with automatic cost/margin stripping, internal whisper isolation, line-item disputes, and tamper-evident e-signoff)
- [`ext-matrix-extractor`](ext-matrix-extractor/) — Batch Document Matrix (`app_matrix_extractor` + `/apps/ext-matrix-extractor`; concurrent extraction of contracts, quotes, customs forms, and invoices with page/snippet traceability, cross-document comparison, and red-line risk scanning)
- [`ext-ambient-capture`](ext-ambient-capture/) — Instant Capture & Auto-Fill (`app_ambient_capture` + `/apps/ext-ambient-capture`; turn order emails, voice transcripts, OCR slips, and chat forwards into pre-checked drafts, bilingual quotations, reconciliation records, and weekly reports)
- [`ext-atomic-handover`](ext-atomic-handover/) — One-Click Employee Handover (`app_atomic_handover` + `/apps/ext-atomic-handover`; inventory and atomically transfer customer accounts, orders, receivables, reconciliation pages, approvals, and AI assistants with dry-run checks, one-click rollback, and auto-compiled customer playbooks)
- [`ext-ceo-cockpit`](ext-ceo-cockpit/) — Executive Profit Cockpit (`app_ceo_cockpit` + `/apps/ext-ceo-cockpit`; exact integer-cent true profit breakdown, overdue receivables aging, stagnant inventory & delayed delivery scanning, risk alerts, and 60-second executive morning brief)

#### Wave-2: Simulation, Governance, AI FinOps, ERP Sync & Mail Archive Flagships (6)
- [`ext-scenario-sandbox`](ext-scenario-sandbox/) — Business Scenario Sandbox (`app_scenario_sandbox` + `/apps/ext-scenario-sandbox`; exact integer-cent what-if simulations for pricing, discount, freight, FX, hiring, payment terms, and inventory, with 12-week rolling cash-flow stress testing, break-even analysis, sensitivity ranking, and side-by-side plan comparison)
- [`ext-approval-flow`](ext-approval-flow/) — Enterprise Approval Flow (`app_approval_flow` + `/apps/ext-approval-flow`; universal multi-stage conditional routing with serial/all-sign/any-sign steps, exact integer-cent/bps rules, strict anti-self-approval guards, SLA overdue tracking, and tamper-evident SHA-256 hash-chained audit ledger)
- [`ext-ai-exam-bench`](ext-ai-exam-bench/) — AI Pre-Launch Exam Bench (`app_ai_exam_bench` + `/apps/ext-ai-exam-bench`; certify AI assistants, prompts, and knowledge bases before deployment with deterministic multi-rubric exams, non-negotiable red-line vetoes, version regression diffs, and Markdown readiness reports)
- [`ext-ai-ledger`](ext-ai-ledger/) — AI Workload & Cost Ledger (`app_ai_ledger` + `/apps/ext-ai-ledger`; exact integer micro-unit AI cost accounting, model pricing catalog, multi-dimensional attribution, human-hours ROI calculation, monthly budget guardrails with spike anomaly detection, and Excel-ready BOM CSV / Markdown cost statements)
- [`ext-erp-sync`](ext-erp-sync/) — Kingdee, Yonyou & Database Sync (`app_erp_sync` + `/apps/ext-erp-sync`; incremental sync for customers, products, inventory, orders, receivables, and invoices from Kingdee K3Cloud, Yonyou YonSuite/U8, PostgreSQL read-only views, and CSV/structured bridges with dry-run reconciliation, conflict guardrails, and strict SSRF & secret protection)
- [`ext-mail-archive`](ext-mail-archive/) — Enterprise Mail Archive & Memory (`app_ext_mail_archive` + `/apps/ext-mail-archive`; streaming IMAP/offline archiver over L2-CAS-01, wash-on-ingest 3-stage pipeline, fail-closed single-copy multi-principal ACL with BCC protection, Prompt Injection defense, Ontology `wire_provider`, and Tone UI timeline workbench; ADR-0014)

### Local Voice, Speech AI & Webhook Ingest (2)
Privacy-first, pure-software speech-to-text, 192d CAM++ speaker diarization, universal inbound voice webhooks, and Tier 1 Ed25519 declarative device cards over `ext/wire` v2:
- [`ext-local-asr`](ext-local-asr/) — Local ASR & Speaker Diarization (dual-form Python sidecar: Mac Tier C zero-resident-VRAM MLX/ANE + Linux GPU Tier D OCI container)
- [`ext-webhook-ingest`](ext-webhook-ingest/) — Universal Webhook & Omi Voice Ingest (Go sidecar for Omi memory/transcript and generic audio/transcript webhooks, HMAC-SHA256 replay protection, audio magic-byte validation, pure-Go `env32:v1` audio fingerprinting, and Tier 1 Ed25519 pure JSON Omi device card `devices/omi-ble-v1.json`)

### Ecosystem Runtimes (Tier D Container, 2)
Isolated container runtimes bridging third-party plugin ecosystems safely over FDBase `ext/wire` v2:
- [`ext-dify-runtime`](ext-dify-runtime/) — Dify Plugin Runtime (isolated glibc Python 3.12 + `uv` container runtime for `.difypkg` tools, triggers, and datasources with UID `10002`, LRU idle hibernation, Host-RPC KV/File/LLM/OAuth2 refresh, and `netsec` proxy binding)
- [`ext-js-connectors`](ext-js-connectors/) — JS Connectors Runtime (isolated Debian glibc Node 22 container runtime for pure-MIT Activepieces pieces and clean-room Apache-2.0 community connectors over `ext/wire` v2)

### Official Frontend Workbenches (Tier 1.5 Trusted ESM) (1)
Ed25519-signed first-party frontend workbenches hosted same-origin by `fdbased` with zero main-shell bundle bloat and zero CSP relaxation:
- [`plugin-tables-pro`](plugin-tables-pro/) — Tables Pro Workbench (60fps canvas grid, 7 views, Tone UI v1.3 overlay editors, and 4 in-table extension slots)

## Standard Plugin Folder Structure

Every plugin folder follows the same layout so FDBase and the website store can load it automatically:

```text
<slug>/
├── fdbase-extension.json   # Name, plain-language description, version, settings, and allowed domains
├── icon.svg                # Square static SVG icon (48x48, <= 16 KiB)
├── README.md               # English user guide (rendered on fdbase.com/extensions/<slug>)
├── README.zh-CN.md         # Chinese user guide
└── ...                     # Plugin source code (Go, Python, or Node/ESM) and optional compose/migrations
```

## Packaging & Releases

- **Standalone Tier 2 `.fdbpkg` packages** (46 sidecar plugins: 45 Go + 1 Python `ext-local-asr`; per OS/Arch `linux-amd64`, `linux-arm64`, `darwin-arm64`, `<= 50 MiB`): Built by `scripts/package-tier2.sh`. Each deterministic PAX archive includes `package.json` (`{os, arch, entrypoint}`), the plugin binary/entrypoint, `fdbase-extension.json`, `icon.svg`, `README.md`, `README.zh-CN.md`, `LICENSE`, optional `migrations/` SQL files and compose/manifest assets, flat `checksums.json`, and Ed25519 `signature.ed25519` (`--require-signature` fail-closed in release CI). Works without Docker.
- **Tier 1.5 Trusted ESM `.fdbpkg`** (`plugin-tables-pro`, `<= 16 MiB`): Built and Ed25519-signed by `scripts/package-trusted-esm.sh --require-signature`.
- **Container images (GHCR, 48 images)**: Multi-arch (`linux/amd64`, `linux/arm64`) non-root (`UID 10002`) images with SLSA provenance + SBOM:
  - 45 Go sidecar images assembled zero-QEMU via parameterized `Dockerfile` (`runtime-prebuilt` / `runtime-plugin`):
    `ghcr.io/fdbase/{channel-slack,channel-telegram,channel-dingtalk,channel-wechat-clawbot,channel-discord,channel-whatsapp-cloud,channel-teams,channel-feishu,channel-wecom,channel-email,ext-conn-feishu-docs,ext-conn-feishu-drive,ext-conn-feishu-bitable,ext-conn-gdrive,ext-conn-notion,ext-conn-confluence,ext-conn-m365,ext-office-preview,ext-office-refinery-pro,ext-office-tools,ext-office-wopi,ext-office-wps,ext-office-yozo,ext-doc,ext-sheet,ext-slides,ext-whiteboard,ext-pm,ext-conn-github,ext-conn-linear,ext-conn-jira,ext-conn-feishu-project,ext-external-portal,ext-matrix-extractor,ext-ambient-capture,ext-atomic-handover,ext-ceo-cockpit,ext-scenario-sandbox,ext-approval-flow,ext-ai-exam-bench,ext-ai-ledger,ext-erp-sync,ext-mail-archive,ext-tencent-meeting,ext-webhook-ingest}:<version>`
  - 3 Tier D container images built from dedicated Dockerfiles:
    - `ghcr.io/fdbase/ext-dify-runtime:<version>` (`ext-dify-runtime/Dockerfile`, Python 3.12 + `uv`)
    - `ghcr.io/fdbase/ext-js-connectors:<version>` (`ext-js-connectors/Dockerfile`, Debian glibc Node 22)
    - `ghcr.io/fdbase/ext-local-asr:<version>` (`ext-local-asr/Dockerfile`, Linux GPU container with `compose.local-asr-gpu.yml`)
- **Release tags**:
  - Full release (46 Tier 2 sidecar `.fdbpkg` + 1 Tier 1.5 Trusted ESM `.fdbpkg` + 48 GHCR OCI images): `v<semver>` (e.g. `v0.16.0`)
  - Single-plugin release: `<slug>/v<semver>` (e.g. `channel-dingtalk/v0.16.0`, `ext-pm/v0.16.0`, `ext-office-refinery-pro/v0.10.0`, `ext-js-connectors/v0.1.0`, `plugin-tables-pro/v1.0.0`, `ext-local-asr/v0.10.0`, `ext-dify-runtime/v0.1.0`)

## Local Development & Verification

```bash
# Run Go vet and tests (root module + isolated ext-dify-runtime sub-module)
GOPROXY=https://proxy.golang.org,direct go vet ./...
GOPROXY=https://proxy.golang.org,direct go test -race -count=1 ./...
(cd ext-dify-runtime && GOPROXY=https://proxy.golang.org,direct CGO_ENABLED=0 go vet ./... && GOPROXY=https://proxy.golang.org,direct go test -race -count=1 ./...)

# Run Node 22 & Python test suites
(cd ext-js-connectors && node --test test/*.test.ts)
node --test plugin-tables-pro/test/plugin.test.mjs
uv run --directory ext-local-asr --with pytest pytest

# Validate manifests, icons, READMEs & packaging/signing unit tests
python3 scripts/validate_manifests.py
python3 -m unittest discover -s scripts -p "test_*.py" -v

# Build signed .fdbpkg packages locally into dist/
bash scripts/package-tier2.sh --plugins all --targets linux/amd64,linux/arm64,darwin/arm64 --require-signature
```

## FDBase Repositories

| Repository | Purpose |
| :--- | :--- |
| [`fdbase/fdbase`](https://github.com/fdbase/fdbase) | Core server, web app, SDK, and extension docs |
| [`fdbase/desktop`](https://github.com/fdbase/desktop) | macOS, Windows, and Linux desktop app |
| [`fdbase/ios`](https://github.com/fdbase/ios) | Pure-native iOS app (Swift 6 + SwiftUI) |
| [`fdbase/android`](https://github.com/fdbase/android) | Pure-native Android app (Kotlin 2 + Jetpack Compose) |
| **`fdbase/plugins`** *(this repo)* | 49 official IM channel, enterprise KB connector, Office/collab suite, Project Management, PM connector, business flagship, voice/ASR, Tier D runtime & Trusted ESM plugins |
| [`fdbase/workspace-suite`](https://github.com/fdbase/workspace-suite) | 4 official collaborative workspace sidecars (`workspace-calendar`, `workspace-meetings`, `workspace-projects`, `workspace-hub-chat`) |
| [`fdbase/templates`](https://github.com/fdbase/templates) | Official no-code business templates, device cards, and UI themes |
| [`fdbase/registry`](https://github.com/fdbase/registry) | Signed extension store catalog (`https://fdbase.com/registry/index.json`) |
| [`fdbase/site`](https://github.com/fdbase/site) | Official website (`https://fdbase.com`) and download gateway |

## License

Apache License 2.0 — Copyright © 2026 **Ningbo Xinghe Chuangzhi Technology Co., Ltd. (宁波星核创智科技有限公司)**. See [LICENSE](LICENSE) and [NOTICE](NOTICE). Official plugins remain pure Apache-2.0 so ecosystem extensions can be freely reused and built upon.
