# 自由测算表（`ext-sheet`）

面向 FDBase 的纯 Apache-2.0 自由电子表格与财务测算引擎插件。采用开源 **Univer Core `IWorkbookData`** 开放 JSON 信封（`.fdbsheet.json`），基于 BSD-3 `github.com/xuri/excelize/v2` 提供 `.xlsx ↔ .fdbsheet.json` 双向专项转换，与强类型多维表 `ext-tables` 双向打通（选区一键晋升多维表 + `=FDB_TABLE()` 活数据引用），内置纯 Go 无头公式重算引擎与移动端零 WebView L1 Tone IR 降级视图。

## 核心能力
- **标准 Univer Core `IWorkbookData` 信封（`.fdbsheet.json`）**：完整支持多 Sheet `cellData`、`mergeData`、`rowData`、`columnData`、`styles`、`freeze` 结构，提供规范锚点 `fdb://<space>/vfs/file/<relPath>#sheet:<name>!<range>` 与 100% 对齐 `fdb.docir/v2` 的工作簿 IR 投影（`ToDocIREnvelope`）。
- **`.xlsx ↔ .fdbsheet.json` 双向专项桥（`excelize/v2`）**：覆盖多工作表、强类型值、公式与缓存值、合并单元格、数字/货币/百分比/日期格式（含 Excel 1900 日期序列号处理）、基础字体/填充/边框/对齐样式、行高列宽、冻结窗格，并输出结构化 `FidelityReport` 标记条件格式/透视表/宏/图表等降级提示。
- **与 FDBase `ext-tables` 双向打通**：
  - **选区晋升多维表（`PromoteSelectionToTable`）**：针对指定区域（如 `A1:F50`）自动识别表头行，推断 FDBase 强类型字段（`text`/`number`/`currency`/`percent`/`date`/`checkbox`/`single_select`），生成可直接提交给 `ext-tables` 的建表 Schema、清洗记录载荷与单元格溯源锚点。
  - **`=FDB_TABLE(table, agg, field, filter)` 活引用求值**：支持在测算公式中实时聚合多维表数据（`SUM`/`AVG`/`COUNT`/`MIN`/`MAX`/`GET`），支持宿主只读回调与本地快照注入，附带缓存时间戳与零注入安全校验。
- **纯 Go 安全无头公式求值器**：支持 `SUM`/`AVERAGE`/`COUNT`/`MIN`/`MAX`/`IF`/`ROUND`/`ABS`/`CONCAT`/`SUMIF`/`VLOOKUP`、跨表单元格与区域引用及循环引用防护（`#CYCLE!`）。
- **极轻离线前端（`< 35 KiB` gzip）与 `UniverCoreMountAdapter`**：开箱即用的零依赖 A1:Z50 可编辑网格（公式栏、多 Sheet 标签、单元格格式、实时重算、框选晋升多维表、导入导出 `.xlsx`），并预留模块化 `UniverCoreMountAdapter` 接口以无缝接入 Apache-2.0 `@univerjs/sheets`。
- **移动端零 WebView 降级**：通过 `extsdk.ValidateToneIRDocument` 严格校验输出 `tone.blocks/v1` L1 Tone IR。
- **5 个 AI Agent 工具**：`sheet.create_workbook`、`sheet.import_xlsx`、`sheet.export_xlsx`、`sheet.promote_to_table`、`sheet.render_tone_ir`。

## 启用方式
1. 在 FDBase「设置 → 应用商店」中安装并启用 **自由测算表（`ext-sheet`）**。
2. 在任意空间中打开 `.fdbsheet.json` 或 `.xlsx` 文件即可在「自由测算表」标签页中编辑，或直接访问 `/apps/ext-sheet`。
3. 框选规范数据区域后点击「晋升为多维表」，或在单元格中编写 `=FDB_TABLE("orders", "SUM", "amount", "status=paid")` 联动多维表数据。

## 开源合规与安全说明
- **开源协议**：纯 `Apache-2.0`（仅依赖 `extsdk` 与 BSD-3 `excelize/v2`，零 GPL/AGPL/HyperFormula/Handsontable/Univer Pro/unioffice 依赖）。
- **联网范围**：完全离线运行（`egressDomains: []`），前端零外链 CDN 与外部字体。
- **沙箱与权限**：非特权 Sidecar 通过 `ext/wire` v2 通信，写操作强制 `canWriteSpace` 最小权限校验；前端运行于 `SandboxedSlotIframe`（`sandbox="allow-scripts allow-forms"`），零 `fetch()`、零 `innerHTML`、全量继承 Tone UI v1.3 语义变量。
