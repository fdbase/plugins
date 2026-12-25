# 员工离职一键交接

专为企业日常人员离职与内部转岗打造的 FDBase L2 应用插件（支持 `unix_socket`、独立 PostgreSQL 17 Schema `app_atomic_handover` 及内嵌工作台 `/apps/ext-atomic-handover`）。不用再翻聊天记录、怕漏单、怕坏账、怕交接出错改不回来——交接前先全面盘点查漏，确认无误后一键批量移交并生成防篡改交接凭证，万一选错接任人还能一键原样回退，同时自动把老员工脑子里的客户脉络汇编成接任人上手即用的《客户交接手册》和下周最紧迫待办清单。

## 核心能力

- **全量业务资产盘点与交接前预演**：一次性梳理离职或转岗员工名下的 6 类核心业务资产——**客户档案**、**在途订单**、**未结应收账款**、**外部对账页**、**待办审批**、**名下 AI 助手**。正式动数据前先出预演清单，自动揪出风险隐患（如离职人与接任人选成了同一人、同一资产重复录入、高价值逾期订单无人承接、归属人不符、外部对账页权限需复核等）。
- **一键批量交接与误操作一键回滚**：支持幂等执行，重复点击不会导致重复交接；执行前自动留存不可修改的交接前快照，逐项记录变更明细、执行人、精确时间与 SHA-256 交接凭证。如发现交接对象有误，一键即可把全部资产完整恢复到交接前状态，并保留完整可追溯的审计记录。
- **《客户交接手册》自动汇编**：自动汇总该员工名下客户的历史邮件摘要、会议纪要、单据备注、未兑现承诺与应收账款情况，按客户价值与紧急度自动排序，生成清晰易读、每条均带原文来源引用的 Markdown《客户交接手册》，以及接任人「下周最紧迫 Top 待办清单」。
- **内置离职交接工作台（`/apps/ext-atomic-handover`）**：开箱即用的纯中文可视化工作台，支持交接计划总览与状态徽章、6 类资产盘点与高价值风险预警、一键原子执行/误操作一键回滚、手册与下周待办预览复制、SHA-256 审计链核验，以及极简新建交接预演弹窗。
- **双模可靠存储（PG17 独立库 + 本地兜底）**：配置 `FDBASE_PLUGIN_DATABASE_URL`（或 `FDBASE_APP_DSN` / `--database-url`）时自动接入独立 PostgreSQL 17 Schema `app_atomic_handover`，并自动执行幂等迁移（`migrations/0001_app_atomic_handover.sql`），持久化交接计划、资产实时归属、交接前快照、防篡改哈希审计链与交接手册；未配置数据库时自动降级为内存或原子落盘本地 JSON 文件（严格 `0700`/`0600` 权限并拦截路径穿越）。

## 工具清单

| 工具名 | 风险等级 | 权限 | 说明 |
| --- | --- | --- | --- |
| `handover.create_plan` | `L0` | 只读 | 盘点离职/转岗员工名下全部业务资产，检测异常风险并生成交接预演计划。 |
| `handover.execute` | `L2` | 写操作 | 按预演计划幂等执行一键交接，保存交接前快照、逐项变更记录并签发 SHA-256 交接凭证。 |
| `handover.rollback` | `L2` | 写操作 | 误操作时一键把已交接的全部资产恢复到交接前状态，同时完整保留执行与回滚审计链。 |
| `handover.generate_playbook` | `L0` | 只读 | 自动汇编按价值与紧急度排序的《客户交接手册》（含原文来源引用）及下周最紧迫待办清单。 |
| `handover.get_audit_report` | `L0` | 只读 | 查询完整交接审计报告、交接与回滚凭证、当前资产归属状态及审计链完整性校验结果。 |

## 常用业务场景

- **核心销售离职交接**：主管选择离职销售和接任销售，先跑预演计划检查是否有高金额逾期订单或欠款无人承接；确认无阻断项后一键交接全部客户、订单、应收账款与外部对账页，同时生成《客户交接手册》发给接任人，周一上班直接按 Top 待办清单跟进。
- **员工内部转岗分摊**：部分客户转给 A、部分在途订单和待办审批转给 B，可在单条资产上指定不同接任人或按资产类型配置兜底承接人，一次预演查清所有归属。
- **交接误操作紧急止损**：交接完成后发现选错了接任人或客户尚未走完审批，立刻执行一键回滚，所有客户档案、订单、账款与 AI 助手归属瞬间恢复原状，审计报告完整记录操作来龙去脉。

## HTTP 接口与静态工作台一览

API 接口同时兼容宿主剥离前缀后的短路径与完整前缀 `/api/v1/ext/routes/ext-atomic-handover/*`：

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| `GET` | `/apps/ext-atomic-handover/*` | 内嵌员工离职交接工作台页面与静态资源。 |
| `GET` | `/healthz` | 查看服务健康状态、独立 Schema（`app_atomic_handover`）、存储模式与交接单统计。 |
| `POST` | `/plans` | 创建交接预演计划（等同 `handover.create_plan`）。 |
| `GET` | `/plans` | 查看全部交接计划摘要列表。 |
| `GET` | `/plans/{plan_id}` | 查看指定交接计划的 6 类资产盘点、风险与完整审计报告。 |
| `POST` | `/plans/{plan_id}/execute` | 执行一键交接（等同 `handover.execute`）。 |
| `POST` | `/plans/{plan_id}/rollback` | 一键回滚交接（等同 `handover.rollback`）。 |
| `GET` / `POST` | `/plans/{plan_id}/playbook` | 查看或重新汇编指定交接计划的《客户交接手册》（支持 `?refresh=1`）。 |
| `GET` | `/plans/{plan_id}/audit` | 获取防篡改审计链核验结果与完整审计报告（支持 `?verify_chain=true`）。 |
| `POST` | `/playbooks` | 生成《客户交接手册》与下周待办清单（等同 `handover.generate_playbook`）。 |
| `GET` | `/assets/{asset_id}` | 查询单条业务资产的当前归属状态。 |

## 运行环境变量说明

- `FDBASE_WIRE_TRANSPORT` / `--transport`：默认 `unix_socket`（亦支持 `reverse_ws`、`streamable_http`）。
- `FDBASE_WIRE_SOCKET` / `--socket`：宿主注入的 Unix Domain Socket 路径。
- `FDBASE_PLUGIN_TOKEN` / `--token`：插件鉴权密钥（日志与报错中自动脱敏）。
- `FDBASE_PLUGIN_DATABASE_URL`（或 `FDBASE_APP_DSN`） / `--database-url`：PostgreSQL 17 独立连接串，自动锁定 `search_path=app_atomic_handover`。
- `FDBASE_HANDOVER_STATE_FILE` / `--state-file`：未配置数据库时可选的本地原子 JSON 持久化文件路径。

## 使用示例

### 1. 生成交接预演计划（`handover.create_plan`）

```json
{
  "handover_type": "offboarding",
  "reason": "员工个人原因离职",
  "effective_date": "2026-12-31",
  "from_employee": {"id": "emp_lin", "name": "林敏", "department": "海外销售部"},
  "to_employee": {"id": "emp_chen", "name": "陈浩", "department": "海外销售部"},
  "assets": [
    {"id": "cust_001", "type": "customer", "title": "华晟精密贸易有限公司", "amount_cents": 12000000, "currency": "CNY"},
    {"id": "ord_2026_088", "type": "order", "title": "PO-2026-088 电机总成订单", "customer_id": "cust_001", "customer_name": "华晟精密贸易有限公司", "status": "overdue", "amount_cents": 6800000, "currency": "CNY", "overdue_days": 12},
    {"id": "ar_2026_055", "type": "receivable", "title": "INV-2026-055 尾款", "customer_id": "cust_001", "customer_name": "华晟精密贸易有限公司", "status": "overdue", "amount_cents": 5200000, "currency": "CNY", "overdue_days": 15, "due_date": "2026-12-10"},
    {"id": "portal_001", "type": "reconciliation_page", "title": "华晟月度外部对账页", "customer_id": "cust_001", "customer_name": "华晟精密贸易有限公司"},
    {"id": "apr_901", "type": "approval", "title": "华晟临时授信延期审批", "status": "pending", "due_date": "2026-12-27"},
    {"id": "bot_sales_01", "type": "ai_assistant", "title": "欧洲客户报价跟进助手"}
  ]
}
```

### 2. 一键执行交接（`handover.execute`）

```json
{
  "plan_id": "hdp_...",
  "executor": "hr_zhang",
  "idempotency_key": "exec-lin-20261225-01",
  "note": "销售总监已确认交接清单"
}
```

### 3. 自动汇编《客户交接手册》（`handover.generate_playbook`）

传入 `plan_id` 以及客户的历史邮件摘要、会议纪要、单据备注、未兑现承诺与应收账款，即可自动输出按紧急度排序的 Markdown《客户交接手册》与接任人下周最紧迫 Top 待办清单，每条信息均附带原文来源引用。

## 安全与联网说明

- **纯本地运行（零外网访问）**：不连接任何外部网络，前端资源完整内嵌于二进制中，所有交接数据、快照与审计记录均留在企业本地环境。
- **开源协议**：Apache-2.0。
