# 多维表格旗舰工作台（`@fdbase/plugin-tables-pro`）

FDBase 官方 Tier 1.5 Ed25519 签名受信任 ESM 多维表格旗舰工作台插件，与内置数据引擎 `mod-tables` 组合提供 60fps 画布网格、7 大视图、Tone UI v1.3 浮层编辑器与表内 4 大标准扩展槽，且对 Web 主壳首包零增量。

## 核心特性
- **VisActor VTable 60fps 画布渲染**：基于纯 MIT 的 `VisActor VTable` 与 `VTable-Gantt` 承载大规模数据流畅滚动与甘特排期，编辑态挂载 Tone UI v1.3 DOM 浮层编辑器，完整保留中文 IME 防竞态、`cell_sources` 原文 BBox 溯源与批量撤销。
- **完整 7 大视图**：
  1. **表格（Grid）**：冻结列、分组汇总、条件格式与实时单元格协同。
  2. **看板（Kanban）**：泳道独立分页与拖拽流转。
  3. **日历（Calendar）**：日期区间下推排期视图。
  4. **画册（Gallery）**：基于附件封面图的可视化卡片视图。
  5. **甘特（Gantt）**：项目排产与里程碑时间线视图。
  6. **表单（Form）**：支持内部录入与匿名公开外链表单（自动剔除敏感列与公式列）。
  7. **仪表盘（Dashboard）**：默认 L1 Tone IR 指标卡片 + 懒加载图表 + 可选独立无 Cookie 的 DuckDB-Wasm OLAP 计算沙箱。
- **表内 4 大标准扩展槽**：
  - `table.fieldRenderer`：自定义字段渲染器与编辑器。
  - `table.view`：自定义多维表视图插件。
  - `table.recordSidebar`：记录详情侧栏与业务上下文面板。
  - `table.dataSource`：外部同步表数据源插件槽。
- **Tier 1.5 安全边界与多端降级**：
  - 仅允许经主仓内置官方 Ed25519 根公钥验签的官方插件启用 `trusted_esm`，由服务端经 `os.Root` 同源只读托管，零 CSP 放宽；第三方表内插件仍严格限定 `tone_ir` 或 `sandboxed_iframe`。
  - 声明 `hostSdkRange: ">=1.0.0 <2.0.0"`、`platforms: ["web", "desktop"]` 与 `mobileFallback: "tone_ir_compact"`，手机端自动降级为 L1 Tone IR 轻量卡片/表单视图，宿主 SDK 不兼容时自动回退内置轻视图，永不白屏。

## 与 `mod-tables` / `ext-conn-feishu-bitable` 组合使用
1. **`mod-tables`（内置引擎）**：负责 PG17 64 路分区 / Tier-2 物理表存储、双轨公式与异步 DAG、实时协同 Room Hub、四端一致 OSP/PSP 与 `approval_lock_fields` HITL 审批。
2. **`plugin-tables-pro`（本插件）**：承载旗舰 7 视图交互与表内 4 大扩展槽，脱离 `fdbased` 独立按周高频发版。
3. **`ext-conn-feishu-bitable`（可选连接器）**：一键将飞书 / Lark 多维表格以零停机影子投影接入 `mod-tables`，在本工作台中审阅 AI 抽取 Diff、走 HITL 审批写回或零拷贝切换为原生表。

## 权限与联网说明
- **联网范围**：纯同源运行（`egressDomains: []`），零多余出网域名。
- **开源协议**：纯 `Apache-2.0`。
