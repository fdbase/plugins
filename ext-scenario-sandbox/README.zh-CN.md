# 经营模拟沙盘（`ext-scenario-sandbox`）

面向老板、财务负责人与经营管理者的 FDBase **L2 应用插件**（`fdbase.ext/v2`）。在做出调价、打折、海运涨价应对、汇率锁汇、扩招加人、放宽客户账期或集中备货等经营决策之前，先在沙盘里用**纯整数分**把未来盈利与 12 周现金流算明白。

## 核心能力

- **100% 纯整数分与万分比核算**：全部金额采用 `int64` 整数分、比例采用整数万分比（`10000 = 100.00%`），配合高精度整数四舍五入，彻底杜绝浮点误差。
- **全要素经营基线与多杠杆推演**：录入单月或单季营收、采购制造成本、海运物流、退货返点、固定开销、外币结算敞口、应收/应付账期、账面现金与银行授信；实时调节调价、销量、原材料、运费、汇率、固定费用增减、回款账期变化与一次性集中备货冲击。
- **盈亏平衡线与未来 12 周滚动现金流**：精确测算盈亏平衡营收与件数；结合应收/应付账期切换窗口逐周推演未来 12 周收支，自动标出最低现金槽位、账面断流周与授信穿底预警，给出大白话结论（`稳健可干` / `谨慎微调` / `现金流或亏损预警`）。
- **敏感度排行与价量二维矩阵**：自动找出最影响净利的核心经营杠杆，并输出 5×5 调价 × 销量红黄绿盈亏安全矩阵。
- **多方案横向对比与一键导出简报**：支持 2–5 个方案同屏对比净利差额、净利率、最低现金槽位与盈亏平衡线变化，自动按风险收益比优选推荐，支持固化不可变命名快照及一键复制 Markdown 简报或导出 CSV 表格。
- **内置 Tone UI v1.3 工作台**：通过 `ext/wire` v2 `http.assets` 挂载于 `/apps/ext-scenario-sandbox`，零外链、零 Cookie、渐进式 L0→L2 交互，自动跟随宿主亮暗主题切换。

## 运行与存储隔离（L2 独立 Schema）

- **通信协议**：默认 Unix Domain Socket（`FDBASE_WIRE_SOCKET`），通过 `internal/wireenv` 自动兼容 `reverse_ws` 与 `streamable_http`。
- **PG17 独立 Schema**：配置 `FDBASE_PLUGIN_DATABASE_URL`（或 `FDBASE_APP_DSN`）后自动锁定 `search_path=app_scenario_sandbox` 并执行幂等迁移（`migrations/0001_app_scenario_sandbox.sql`），所有金额列严格使用 `BIGINT`。
- **零数据库自动回退**：未配置数据库连接时自动降级为线程安全内存存储，方便本地体验与单元测试。
- **严格离线**：`permissions.egressDomains` 为空数组，无任何外部网络请求。

## 工具清单（`ext/wire` v2）

| 工具名 | 权限范围 | 说明 |
| --- | --- | --- |
| `sandbox.create_baseline` | `space:write` | 创建或更新月度/季度经营基线 |
| `sandbox.simulate` | `space:write` | 执行单方案沙盘推演，可选保存不可变快照 |
| `sandbox.compare_scenarios` | `space:read` | 横向对比 2–5 个方案并按风险调整得分推荐最优解 |
| `sandbox.cashflow_stress` | `space:read` | 输出 12 周现金流明细并叠加三项极端抗压测试 |
| `sandbox.sensitivity_grid` | `space:read` | 排序单因子敏感度并生成价量二维盈亏矩阵 |
| `sandbox.export_brief` | `space:read` | 导出大白话 Markdown 决策简报与精确小数 CSV |

## 本地构建与校验

```bash
go vet ./ext-scenario-sandbox/...
go test -race -count=1 ./ext-scenario-sandbox/...
go build -trimpath -buildvcs=false -o /tmp/ext-scenario-sandbox ./ext-scenario-sandbox
```
