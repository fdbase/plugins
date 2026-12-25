# AI 工作量与花费账本（`ext-ai-ledger`）

专为企业老板、财务和团队负责人打造的 FDBase L2 独立应用插件（纯离线 AI 成本核算与投入产出看板）。用**100% 纯整数微元（`1,000,000 = 1.00 元`）精确计账**，彻底消除浮点误差，帮企业一眼看清：本月 AI 到底花了多少钱、钱花在哪个部门/员工/项目/模型上、AI 实际完成了多少笔任务、折算省下了多少人工与回本倍数，并实时守住月度预算红线、捕获异常突增、一键导出财务对账单。

## L2 独立应用能力

- **独立数据库隔离（PG17 `app_ai_ledger`）**：通过宿主注入的 `FDBASE_PLUGIN_DATABASE_URL`（兼容 `FDBASE_APP_DSN`）在独立 `app_ai_ledger` Schema 内持久化用量流水（含 `idempotency_key` 局部唯一防重索引）、月度预算红线、模型费率目录与时薪配置；未配置数据库地址时自动退回并发安全的内存模式。
- **内置 Tone UI 账本工作台（`/apps/ext-ai-ledger`）**：内置「总览与分摊」「预算与预警」「明细与费率」三大视图，展示四大核心指标卡（本月总花费 / 完成任务数 / 折算节省工时与回本倍数 / 预算水位），支持 `按部门`/`按员工`/`按项目`/`按模型` 实时切换、`记一笔用量` 与 `设预算红线` 弹窗，以及一键导出财务 CSV 与复制高管月报。
- **纯离线零外网（`egressDomains: []`）**：默认采用 `unix_socket` 传输，无外部 CDN 与第三方联网请求。

## 六大核心工具

| 工具名 | 风险等级 | 所需权限 | 大白话说明 |
| --- | --- | --- | --- |
| `ledger.record_usage` | `L1` | `space:write` | **记录 AI 用量与花费**：登记一笔任务消耗与节省人工分钟数；省略显式花费时自动按模型费率表以纯整数微元计价，支持幂等键防重。 |
| `ledger.set_budget` | `L1` | `space:write` | **设置月度预算红线**：为全公司、部门、项目或员工配置月度（或长期）硬上限与黄灯预警水位（默认 80%）。 |
| `ledger.summary` | `L0` | `space:read` | **查询 AI 花费与 ROI 总览**：按月汇总总花费、任务完成率、Token 消耗、折算节省人工价值、净节省、回本倍数与预算健康度。 |
| `ledger.breakdown` | `L0` | `space:read` | **多维花费与工作量拆解**：按部门、员工、项目、模型、插件或任务类型排榜，精确输出每项占比、回本倍数与对应预算水位。 |
| `ledger.check_alerts` | `L0` | `space:read` | **预算水位与异常突增巡检**：实时检查预算预警（`warning`）、超限（`exceeded`）及单日花费异常突增（`spike_anomaly`），自动给出熔断限流建议（`suggest_throttle`）。 |
| `ledger.export_statement` | `L0` | `space:read` | **导出成本分摊对账单**：一键输出 Excel 直接打开不乱码的 **UTF-8 BOM CSV** 成本分摊表（防公式注入）以及大白话中文 **Markdown** 高管月报。 |

## 内置 HTTP 接口与静态工作台

通过 `/api/v1/ext/routes/ext-ai-ledger/*` 与 `/apps/ext-ai-ledger/*` 提供完整服务：

- `GET /apps/ext-ai-ledger` / `GET /apps/ext-ai-ledger/*`：内置账本工作台静态页面。
- `GET /healthz`：查看运行状态、隔离 Schema（`app_ai_ledger`）、存储模式（`pg17` / `memory`）与记录数。
- `GET /settings` / `POST /settings`：查看或调整结算币种、人工时薪基准、默认预警线与突增监测参数。
- `GET /pricing` / `POST /pricing`：查看或自定义各模型每百万词元输入/输出/缓存单价（整数分）。
- `GET /usage` / `POST /usage`：查询月度明细流水或写入新用量。
- `GET /budgets` / `POST /budgets` / `DELETE /budgets/{id}`：管理月度预算红线。
- `GET|POST /summary`、`GET|POST /breakdown`、`GET|POST /alerts`、`GET|POST /export`（支持 `?download=1` 直接下载 BOM CSV）、`POST /demo-seed`。

## 运行环境变量

- `FDBASE_WIRE_TRANSPORT`（默认 `unix_socket`）、`FDBASE_WIRE_SOCKET`、`FDBASE_WIRE_URL`
- `FDBASE_PLUGIN_TOKEN`
- `FDBASE_PLUGIN_DATABASE_URL`（兼容 `FDBASE_APP_DSN`，未设置时自动使用内存模式）

## 开源协议

Apache-2.0。
