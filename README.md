# FDBase Official Plugins (`github.com/fdbase/plugins`)

Official plugins for [FDBase](https://github.com/fdbase/fdbase) — 42 standalone plugins covering IM chat channels, enterprise knowledge base, cloud drive & data connectors, Office document suites, official Project Management, bidirectional external PM connectors, Wave-1 & Wave-2 L2 business operations & AI governance flagship plugins, local voice/ASR, universal voice webhooks & Tier 1 Omi device cards, isolated Tier D ecosystem runtimes, and official Tier 1.5 Trusted ESM workbenches. Each plugin lives in its own folder with a manifest, an `icon.svg`, and user-facing docs (`README.md` / `README.zh-CN.md`), following the [FDBase Extension Standard](https://github.com/fdbase/fdbase/blob/main/docs/EXTENSION_STANDARD.md).

## Included Plugins (42)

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

### Enterprise KB, Cloud Drive & Data Connectors (7)
Sync documents, cloud drives, structured tables, and permissions from external workspaces into FDBase:
- [`ext-conn-feishu-docs`](ext-conn-feishu-docs/) — Feishu Docs
- [`ext-conn-feishu-drive`](ext-conn-feishu-drive/) — Feishu Drive
- [`ext-conn-feishu-bitable`](ext-conn-feishu-bitable/) — Feishu Bitable (zero-downtime projection & HITL writeback)
- [`ext-conn-gdrive`](ext-conn-gdrive/) — Google Drive
- [`ext-conn-notion`](ext-conn-notion/) — Notion
- [`ext-conn-confluence`](ext-conn-confluence/) — Confluence
- [`ext-conn-m365`](ext-conn-m365/) — Microsoft 365 (OneDrive & SharePoint)
- [`ext-tencent-meeting`](ext-tencent-meeting/) — Tencent Meeting Importer (multi-channel enterprise OpenAPI/Webhook, official `tmeet` CLI WSS, browser companion, multi-format file/audio parser, dual sinks into Space KB + Meetings Center, and embedded Tone UI v1.3 workbench)

### Office Suite & Adapters (5)
Preview, collaboratively edit, and AI-generate Office documents (Word, Excel, PowerPoint, PDF, OFD, UOF) inside FDBase spaces:
- [`ext-office-preview`](ext-office-preview/) — Office Preview (lightweight streaming PDF via Gotenberg v9 or local LibreOffice)
- [`ext-office-tools`](ext-office-tools/) — Office Tools (pure-offline OOXML template inspection, Word fill, Excel reports, PowerPoint decks)
- [`ext-office-wopi`](ext-office-wopi/) — Office WOPI Collaborative Editor (Collabora Online / ONLYOFFICE >= 10.0)
- [`ext-office-wps`](ext-office-wps/) — WPS WebOffice (thin callback adapter for customer-hosted WPS server)
- [`ext-office-yozo`](ext-office-yozo/) — Yozo DCS Office Preview (thin preview adapter for customer-hosted Yozo DCS server)

### Project Management (1)
Official AI-native project management workspace running strictly out-of-process with isolated `app_pm` schema, embedded UI, and HITL-governed approvals:
- [`ext-pm`](ext-pm/) — Project Management (boards, cycles, milestones, Gantt timelines, intake inbox, and AI-governed rescheduling)

### External PM Connectors (4)
Bidirectionally sync work items, statuses, comments, and webhooks between external issue trackers and FDBase:
- [`ext-conn-github`](ext-conn-github/) — GitHub Issues & Projects (two-way sync for GitHub Issues and Projects v2)
- [`ext-conn-linear`](ext-conn-linear/) — Linear (two-way sync for Linear Issues, Cycles, Projects, and Webhooks)
- [`ext-conn-jira`](ext-conn-jira/) — Jira (two-way sync for Jira Cloud, Data Center, and JSM issues with safe workflow writeback)
- [`ext-conn-feishu-project`](ext-conn-feishu-project/) — Feishu Project (two-way sync for Feishu Project / Meego work items with workflow node guardrails)

### Business & Operations Flagship L2 App Plugins (10)
All 5/5 Wave-1 and all 5/5 Wave-2 flagship plugins ship as full FDBase L2 App Plugins with isolated PG17 `app_<slug>` storage (`migrations/0001_app_<slug>.sql`) and embedded Tone UI v1.3 workbenches hosted at `/apps/<slug>`:

#### Wave-1: Daily Operations & Executive Flagships (5)
- [`ext-external-portal`](ext-external-portal/) — External Partner Portal (`app_external_portal` + `/apps/ext-external-portal`; login-free, time-limited reconciliation links with automatic cost/margin stripping, internal whisper isolation, line-item disputes, and tamper-evident e-signoff)
- [`ext-matrix-extractor`](ext-matrix-extractor/) — Batch Document Matrix (`app_matrix_extractor` + `/apps/ext-matrix-extractor`; concurrent extraction of contracts, quotes, customs forms, and invoices with page/snippet traceability, cross-document comparison, and red-line risk scanning)
- [`ext-ambient-capture`](ext-ambient-capture/) — Instant Capture & Auto-Fill (`app_ambient_capture` + `/apps/ext-ambient-capture`; turn order emails, voice transcripts, OCR slips, and chat forwards into pre-checked drafts, bilingual quotations, reconciliation records, and weekly reports)
- [`ext-atomic-handover`](ext-atomic-handover/) — One-Click Employee Handover (`app_atomic_handover` + `/apps/ext-atomic-handover`; inventory and atomically transfer customer accounts, orders, receivables, reconciliation pages, approvals, and AI assistants with dry-run checks, one-click rollback, and auto-compiled customer playbooks)
- [`ext-ceo-cockpit`](ext-ceo-cockpit/) — Executive Profit Cockpit (`app_ceo_cockpit` + `/apps/ext-ceo-cockpit`; exact integer-cent true profit breakdown, overdue receivables aging, stagnant inventory & delayed delivery scanning, risk alerts, and 60-second executive morning brief)

#### Wave-2: Simulation, Governance, AI FinOps & ERP Sync Flagships (5)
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

### Ecosystem Runtimes (Tier D Container, 1)
Isolated container runtimes bridging third-party plugin ecosystems safely over FDBase `ext/wire` v2:
- [`ext-dify-runtime`](ext-dify-runtime/) — Dify Plugin Runtime (isolated glibc Python 3.12 + `uv` container runtime for `.difypkg` tools, triggers, and datasources with UID `10002`, LRU idle hibernation, Host-RPC KV/File/LLM/OAuth2 refresh, and `netsec` proxy binding)

### Official Frontend Workbenches (Tier 1.5 Trusted ESM) (1)
Ed25519-signed first-party frontend workbenches hosted same-origin by `fdbased` with zero main-shell bundle bloat and zero CSP relaxation:
- [`plugin-tables-pro`](plugin-tables-pro/) — Tables Pro Workbench (VisActor VTable 60fps canvas grid, 7 views, Tone UI v1.3 overlay editors, and 4 in-table extension slots)

## Standard Plugin Folder Structure

Every plugin folder follows the same layout so FDBase and the website store can load it automatically:

```text
<slug>/
├── fdbase-extension.json   # Name, plain-language description, version, settings, and allowed domains
├── icon.svg                # Square static SVG icon (48x48, <= 16 KiB)
├── README.md               # English user guide (rendered on fdbase.com/extensions/<slug>)
├── README.zh-CN.md         # Chinese user guide
└── ...                     # Plugin source code (Go or Python) and optional compose/font manifests
```

## Packaging & Releases

- **Standalone `.fdbpkg` packages** (per OS/Arch: `linux-amd64`, `linux-arm64`, `darwin-arm64`, `<= 50 MiB`): Built by `scripts/package-tier2.sh`. Each archive includes the plugin binary, `fdbase-extension.json`, `icon.svg`, `README.md`, `README.zh-CN.md`, `LICENSE`, optional `migrations/` SQL files and compose/manifest assets, and `checksums.json`. Works without Docker.
- **Container images (GHCR)**: Multi-arch (`linux/amd64`, `linux/arm64`) non-root (`UID 10002`) images:
  - `ghcr.io/fdbase/channel-slack:<version>`
  - `ghcr.io/fdbase/channel-telegram:<version>`
  - `ghcr.io/fdbase/channel-dingtalk:<version>`
  - `ghcr.io/fdbase/channel-wechat-clawbot:<version>`
  - `ghcr.io/fdbase/channel-discord:<version>`
  - `ghcr.io/fdbase/channel-whatsapp-cloud:<version>`
  - `ghcr.io/fdbase/channel-teams:<version>`
  - `ghcr.io/fdbase/channel-feishu:<version>`
  - `ghcr.io/fdbase/channel-wecom:<version>`
  - `ghcr.io/fdbase/channel-email:<version>`
  - `ghcr.io/fdbase/ext-conn-feishu-docs:<version>`
  - `ghcr.io/fdbase/ext-conn-feishu-drive:<version>`
  - `ghcr.io/fdbase/ext-conn-feishu-bitable:<version>`
  - `ghcr.io/fdbase/ext-conn-gdrive:<version>`
  - `ghcr.io/fdbase/ext-conn-notion:<version>`
  - `ghcr.io/fdbase/ext-conn-confluence:<version>`
  - `ghcr.io/fdbase/ext-conn-m365:<version>`
  - `ghcr.io/fdbase/ext-office-preview:<version>`
  - `ghcr.io/fdbase/ext-office-tools:<version>`
  - `ghcr.io/fdbase/ext-office-wopi:<version>`
  - `ghcr.io/fdbase/ext-office-wps:<version>`
  - `ghcr.io/fdbase/ext-office-yozo:<version>`
  - `ghcr.io/fdbase/ext-pm:<version>`
  - `ghcr.io/fdbase/ext-conn-github:<version>`
  - `ghcr.io/fdbase/ext-conn-linear:<version>`
  - `ghcr.io/fdbase/ext-conn-jira:<version>`
  - `ghcr.io/fdbase/ext-conn-feishu-project:<version>`
  - `ghcr.io/fdbase/ext-external-portal:<version>`
  - `ghcr.io/fdbase/ext-matrix-extractor:<version>`
  - `ghcr.io/fdbase/ext-ambient-capture:<version>`
  - `ghcr.io/fdbase/ext-atomic-handover:<version>`
  - `ghcr.io/fdbase/ext-ceo-cockpit:<version>`
  - `ghcr.io/fdbase/ext-scenario-sandbox:<version>`
  - `ghcr.io/fdbase/ext-approval-flow:<version>`
  - `ghcr.io/fdbase/ext-ai-exam-bench:<version>`
  - `ghcr.io/fdbase/ext-ai-ledger:<version>`
  - `ghcr.io/fdbase/ext-erp-sync:<version>`
  - `ghcr.io/fdbase/ext-tencent-meeting:<version>`
  - `ghcr.io/fdbase/ext-webhook-ingest:<version>`
  - `ghcr.io/fdbase/ext-mail-archive:<version>`
  - `ghcr.io/fdbase/ext-dify-runtime:<version>` *(Tier D glibc `python:3.12-slim` + `uv` container runtime)*
- **Tier D Linux GPU container (`ext-local-asr`)**: Built from [`ext-local-asr/Dockerfile`](ext-local-asr/Dockerfile) with [`ext-local-asr/compose.local-asr-gpu.yml`](ext-local-asr/compose.local-asr-gpu.yml) (`USER 10002:10002`, `cap_drop: [ALL]`, `no-new-privileges:true`).
- **Release tags**:
  - Full release (all 40 sidecar plugins + 1 Tier D runtime + 1 Tier 1.5 ESM): `v<semver>` (e.g. `v0.10.0`)
  - Single-plugin release: `<slug>/v<semver>` (e.g. `channel-dingtalk/v0.10.0`, `channel-feishu/v0.10.0`, `ext-pm/v0.10.0`, `ext-conn-feishu-bitable/v0.10.0`, `ext-external-portal/v0.10.0`, `ext-approval-flow/v0.10.0`, `ext-local-asr/v0.10.0`, `ext-webhook-ingest/v0.10.0`, `ext-dify-runtime/v0.1.0`)

## Local Development & Verification

```bash
# Run Go vet and tests (root module + isolated ext-dify-runtime sub-module)
GOPROXY=https://proxy.golang.org,direct go vet ./...
GOPROXY=https://proxy.golang.org,direct go test -race -count=1 ./...
(cd ext-dify-runtime && GOPROXY=https://proxy.golang.org,direct CGO_ENABLED=0 go vet ./... && GOPROXY=https://proxy.golang.org,direct go test -race -count=1 ./...)

# Run Python sidecar tests (ext-local-asr)
uv run --directory ext-local-asr --with pytest pytest

# Validate manifests, icons, and READMEs
python3 scripts/validate_manifests.py

# Build .fdbpkg packages locally into dist/
bash scripts/package-tier2.sh --plugins all --targets linux/amd64,linux/arm64,darwin/arm64 --version 0.10.0
```

## FDBase Repositories

| Repository | Purpose |
| :--- | :--- |
| [`fdbase/fdbase`](https://github.com/fdbase/fdbase) | Core server, web app, SDK, and extension docs |
| [`fdbase/desktop`](https://github.com/fdbase/desktop) | macOS, Windows, and Linux desktop app |
| [`fdbase/ios`](https://github.com/fdbase/ios) | Pure-native iOS app (Swift 6 + SwiftUI) |
| [`fdbase/android`](https://github.com/fdbase/android) | Pure-native Android app (Kotlin 2 + Jetpack Compose) |
| **`fdbase/plugins`** *(this repo)* | Official IM channel, enterprise KB connector, Office suite, Project Management, PM connector, and business operations flagship plugins |
| [`fdbase/templates`](https://github.com/fdbase/templates) | Official no-code business templates and UI themes |
| [`fdbase/registry`](https://github.com/fdbase/registry) | Signed extension store catalog (`https://fdbase.com/registry/index.json`) |
| [`fdbase/site`](https://github.com/fdbase/site) | Official website (`https://fdbase.com`) and download gateway |

## License

Apache License 2.0 — Copyright © 2026 **Ningbo Xinghe Chuangzhi Technology Co., Ltd. (宁波星核创智科技有限公司)**. See [LICENSE](LICENSE) and [NOTICE](NOTICE). Official plugins remain pure Apache-2.0 so ecosystem extensions can be freely reused and built upon.
