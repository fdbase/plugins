# AI Pre-Launch Exam Bench (`ext-ai-exam-bench`)

An FDBase L2 offline app plugin for deterministic pre-launch testing and certification of AI assistants, prompts, and knowledge bases before putting them in front of customers or staff.

## L2 App Architecture

- **Transport**: `unix_socket` (FDBase Wire v2 sidecar; also supports `reverse_ws` and `streamable_http` via `internal/wireenv`).
- **Isolated PostgreSQL 17 Storage**: `app_schema` (`app_ai_exam_bench`), idempotent migrations embedded from `migrations/0001_app_ai_exam_bench.sql` with `search_path=app_ai_exam_bench` whenever `FDBASE_PLUGIN_DATABASE_URL` (or `FDBASE_APP_DSN`) is configured. Automatically falls back to an in-memory store pre-loaded with starter exam packs when no database URL is provided.
- **Embedded Tone UI v1.3 Workbench**: Served at `/apps/ext-ai-exam-bench` (`nav.workspace` + `view.route` iframe slots) via Wire v2 `http.assets`, with three plain-Chinese views (**考试记录与体检报告**, **考卷与题库**, **新旧版本回归对比**) and a progressive-disclosure **发起模拟考试** modal.

## Core Capabilities

- **5 Business Rubric Categories**: `accuracy`, `pricing_math`, `redline_safety`, `refusal_boundary`, and `citation`.
- **Deterministic Multi-Rubric Assertions**: `must_contain_all`, `must_contain_any`, `must_not_contain`, `regex_match`, exact integer-cent/bps `numeric_tolerance`, `required_citation_count`, `max_latency_ms`, and `is_redline`.
- **Non-Negotiable Hard Red-Line Gate**: Even if the weighted score reaches 99%+, any single failed `is_redline: true` case forces `verdict = BLOCKED_REDLINE` (`禁上岗·触碰红线`) and blocks certification.
- **Built-In Starter Exam Packs**: Ships ready-to-run with **外贸报价防泄底价考卷** (`trade-quote-guard`) and **客服防套话与拒答考卷** (`cs-boundary-guard`).
- **Regression Comparison & Markdown Readiness Report**: Compares baseline vs candidate runs (`score_delta_bps`, newly failed cases, newly fixed cases, latency delta, red-line regressions) and auto-generates a shareable plain-Chinese Markdown 《AI 上岗体检报告》.

## Tools

| Tool | Risk Level | Access | Description |
| --- | --- | --- | --- |
| `exam.upsert_suite` | `L1` | Write | Create or update an exam suite with deterministic case assertions. |
| `exam.run_exam` | `L1` | Write | Grade candidate AI answers, enforce the hard red-line gate, and generate a Markdown report. |
| `exam.compare_runs` | `L0` | Read-only | Compare a candidate run against a baseline run for regressions and improvements. |
| `exam.list_runs` | `L0` | Read-only | List and filter exam runs by suite, verdict, or candidate name. |
| `exam.get_report` | `L0` | Read-only | Fetch the full scorecard, per-case breakdown, certifications, and Markdown report. |
| `exam.certify_gate` | `L1` | Write | Record an auditable go/no-go release certification decision. |

## HTTP Routes (`http.invoke` & `http.assets`)

- `GET /apps/ext-ai-exam-bench` & `/apps/ext-ai-exam-bench/*` — Embedded Tone UI v1.3 workbench assets
- `GET /healthz` — Readiness, schema (`app_ai_exam_bench`), storage mode (`pg17` / `memory`), and counters
- `GET /suites`, `GET /suites/{id}`, `POST /suites` — List, inspect, or upsert exam suites
- `GET /runs`, `POST /runs`, `GET /runs/{id}` — List, run, or retrieve exam executions
- `GET /runs/{id}/report` — Full run detail, certifications, and Markdown 《AI 上岗体检报告》
- `POST /runs/{id}/certify` — Evaluate and persist a certification gate decision
- `GET|POST /compare` — Compare `baseline_run_id` vs `candidate_run_id`

## Environment Variables & Flags

| Flag | Environment Variable | Default | Description |
| --- | --- | --- | --- |
| `--transport` | `FDBASE_WIRE_TRANSPORT` | `unix_socket` | Wire v2 transport (`unix_socket`, `reverse_ws`, `streamable_http`) |
| `--socket` | `FDBASE_WIRE_SOCKET` | `""` | Host Unix Domain Socket path |
| `--endpoint` | `FDBASE_WIRE_URL` / `FDBASE_WIRE_ENDPOINT` | `ws://127.0.0.1:8080/api/v1/ext/wire/ws` | Reverse WS / HTTP stream endpoint |
| `--token` | `FDBASE_PLUGIN_TOKEN` | `""` | Bearer secret for host Wire v2 auth |
| `--database-url` | `FDBASE_PLUGIN_DATABASE_URL` / `FDBASE_APP_DSN` | `""` | Isolated PG17 DSN (`app_ai_exam_bench`); memory fallback when empty |
| `--pass-threshold-bps` | `EXAM_PASS_THRESHOLD_BPS` | `8500` | Default weighted pass score in basis points |

## Security & Network

- **100% Offline (`egressDomains: []`)**: Zero outbound network calls and zero external asset URLs.
- **Exact Integer Scoring & Math**: All scores use integer basis points (`0..10000`) and numeric checks use exact integer scaled cents.
- **License**: Apache-2.0.
