# 拍照语音自动录单（`ext-ambient-capture`）

专为一线销售、外贸业务员和跟单人员打造的 FDBase L2 离线录单应用插件。平时收到的**询盘/订单邮件、打完电话后的口述语音文字、手写送货单/发票拍照识别文字、微信群聊转发记录**，直接丢进来就能自动整理成标准待确认订单草稿；系统先帮你查缺项、核对算术账和检查毛利底线，人工扫一眼修改补齐或 1 秒点确认，立刻自动吐出**中英文报价确认单、待对账明细和本周个人工作周报**。

## L2 应用架构

- **通信方式**：默认通过 FDBase Wire v2 `unix_socket` 与宿主通信（兼容 `reverse_ws` / `streamable_http`）。
- **独立 PostgreSQL 17 Schema 隔离存储**：声明 `app_schema`（`app_ambient_capture`），启动时自动执行内置幂等迁移 `migrations/0001_app_ambient_capture.sql`（通过 `FDBASE_PLUGIN_DATABASE_URL` 或 `FDBASE_APP_DSN` 注入，全连接固定 `search_path=app_ambient_capture`）；未配置数据库时自动降级为内存或本地原子 JSON 文件模式（`store_path`）。
- **内置 Tone UI v1.3 录单工作台**：挂载于 `/apps/ext-ambient-capture`（提供 `nav.workspace` 与 `view.route` 槽位），纯中文大白话界面，包含**待确认草稿**（原文摘录与行号证据、红黄提醒、在线修改补齐与一键确认/驳回）、**已确认单据**（中英文报价单预览复制与待对账汇总）、**工作周报**（按周/业务员汇总、各币种总额卡片、热销商品排行与一键复制周报）以及**快速录单**弹窗。

## 核心能力

- **四种常见现场输入，直接自动录单**：
  - `email`（询盘/订单邮件）、`voice_transcript`（口述语音转文字）、`ocr_text`（手写送货单/发票识别文字）、`chat_forward`（微信/群聊转发记录）。
  - 每个识别字段均保留**把握度**、**原文摘录**与**行号定位**（`field_evidence`）；所有金额一律以 `int64` / PostgreSQL `BIGINT` 精确整数分计算，零浮点误差。
- **草稿箱与自动红线预检**：
  - 新录单默认进入待确认草稿箱（`pending`），支持通过 `PATCH /drafts/{id}` 在确认前直接修改补齐并即时重算红线。
  - 自动拦截缺客户名、缺商品明细、数量×单价与原文小计/总价不符、低于成本价等硬红线，并对低于 `min_margin_pct` 毛利底线、缺联系方式/交期发出清晰中文提醒。
- **1 秒确认入库，立刻拿到三份实用成果**：
  1. **带公司抬头的标准中英文报价确认单**（支持中英双语 / 中文 / 英文，输出 Markdown 与可打印 HTML）。
  2. **财务待对账明细 JSON**（含单号、客户、币种、逐行单价小计、成本与毛利）。
  3. **个人 / 团队工作周报**（按 ISO 自然周与业务员自动汇总，一键复制发群汇报）。

## 工具清单

| 工具名 | 风险等级 | 权限 | 说明 |
| --- | --- | --- | --- |
| `capture.ingest` | `L1` | 写操作 | 接入邮件、语音转文字、拍照识别文字或聊天转发，抽取字段并完成红线预检，生成待确认草稿。 |
| `capture.list_drafts` | `L0` | 只读 | 按状态（待确认/已确认/已驳回）、业务员、来源类型或客户名筛选查看草稿箱。 |
| `capture.confirm_draft` | `L1` | 写操作 | 确认单据入库（支持同时微调字段），幂等生效并立刻生成报价确认单、待对账明细与个人工作周报。 |
| `capture.reject_draft` | `L1` | 写操作 | 驳回待确认草稿并记录驳回原因，排除在正式成交与对账统计之外。 |
| `capture.render_quote` | `L0` | 只读 | 随时为任意草稿或已确认订单重新渲染双语 / 中文 / 英文版报价确认单（Markdown + HTML）。 |
| `capture.weekly_report` | `L0` | 只读 | 按周（如 `2026-W20`）和业务员汇总已确认单据，生成结构化业绩统计与大白话工作周报。 |

## HTTP 接口与静态工作台路由

- `GET /apps/ext-ambient-capture` 与 `/apps/ext-ambient-capture/*`：内置 Tone UI 录单工作台静态资源
- `GET /healthz`：查看运行状态、隔离 Schema（`app_ambient_capture`）、存储模式（`pg17` / `memory`）与单据统计
- `POST /ingest`：提交现场文本并生成待确认草稿
- `GET /drafts`：筛选查询草稿列表（支持 `status`、`owner`、`source_type`、`customer`）
- `GET /drafts/{id}`：查看单条草稿详情与原文证据
- `PATCH /drafts/{id}`：修改待确认草稿并重新执行红线检查
- `POST /drafts/{id}/confirm`：一键确认草稿（支持 `patch` 微调）并立刻返回三份产出
- `POST /drafts/{id}/reject`：驳回草稿并记录原因
- `GET|POST /drafts/{id}/quote`：生成或导出报价确认单（支持 `lang=bilingual|zh-CN|en`、`valid_days`）
- `GET|POST /reports/weekly`：按周/按人导出工作周报（支持 `week`、`date`、`owner`）

## 运行参数与环境变量

- `--database-url` / `FDBASE_PLUGIN_DATABASE_URL`（兼容 `FDBASE_APP_DSN`）：PostgreSQL 17 独立 `app_ambient_capture` 连接串；留空时自动切换为本地内存/JSON 文件模式。
- `--transport` / `FDBASE_WIRE_TRANSPORT`：默认 `unix_socket`（配合 `--socket` / `FDBASE_WIRE_SOCKET`）。
- `--token` / `FDBASE_PLUGIN_TOKEN`：宿主鉴权令牌（日志自动脱敏）。
- 配置项：`company_name`、`company_name_zh`、`default_currency`、`min_margin_pct`、`store_path`、`max_input_bytes`。

## 安全与联网说明

- **纯离线零外网（`egressDomains: []`）**：零外部域名访问、零外部 CDN 资源，所有解析、存储与工作台前端均完全离线运行。
- **安全转义与精确算账**：生成的 HTML 报价单与内置工作台严格转义动态内容；金额全部以 `int64` / `BIGINT` 整数分核算，零浮点误差；日志自动脱敏令牌与数据库连接串。
- **开源协议**：Apache-2.0。
