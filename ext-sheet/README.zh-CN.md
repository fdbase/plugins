# 自由测算表（`ext-sheet`）

面向 FDBase 的纯 Apache-2.0 自由电子表格与财务测算引擎插件。采用开源 **Univer Core `IWorkbookData`** 开放 JSON 信封（`.fdbsheet.json`），基于 BSD-3 `github.com/xuri/excelize/v2` 提供 `.xlsx ↔ .fdbsheet.json` 双向专项转换，与强类型多维表 `ext-tables` 双向打通（选区交互式预览晋升多维表 + `=FDB_TABLE()` 活数据引用），内置纯 Go 无头公式重算引擎与移动端零 WebView L1 Tone IR 降级视图。

## 核心能力
- **标准 Univer Core `IWorkbookData` 信封（`.fdbsheet.json`）**：完整支持多 Sheet `cellData`、`mergeData`、`rowData`、`columnData`、`styles`、`freeze` 结构，提供规范锚点 `fdb://<space>/vfs/file/<relPath>#sheet:<name>!<range>` 与 100% 对齐 `fdb.docir/v2` 的工作簿 IR 投影（`ToDocIREnvelope`）。
- **`.xlsx ↔ .fdbsheet.json` 双向专项桥（`excelize/v2`）**：覆盖多工作表、强类型值、公式与缓存值、合并单元格、数字/货币/百分比/日期格式（含 Excel 1900 日期序列号处理）、基础字体/填充/边框/对齐样式、行高列宽、冻结窗格，并输出结构化 `FidelityReport` 标记条件格式/透视表/宏/图表等降级提示。
- **与 FDBase `ext-tables` 双向打通**：
  - **选区交互式晋升多维表（`PromoteSelectionToTable`）**：框选高亮区域后点击「Promote to Table」，在预览弹窗中查看自动识别的表头行、推断字段类型（支持提交前微调 `text`/`number`/`currency`/`percent`/`date`/`checkbox`/`single_select`）与清洗后数据表，确认后再提交。
  - **`=FDB_TABLE(table, agg, field, filter)` 活引用求值**：输入公式时自动弹出参数引导条与刷新状态徽章，支持 `SUM`/`AVG`/`COUNT`/`MIN`/`MAX`/`GET` 聚合与一键刷新。
- **纯 Go 安全无头公式求值器**：支持 `SUM`/`AVERAGE`/`COUNT`/`MIN`/`MAX`/`IF`/`ROUND`/`ABS`/`CONCAT`/`SUMIF`/`VLOOKUP`、跨表单元格与区域引用及循环引用防护（`#CYCLE!`）。
- **极轻离线前端（`< 35 KiB` gzip）与真实 `UniverCoreMountAdapter` 挂载层**：
  - 默认零依赖 `LightweightGridAdapter`：支持单元格合并显示与拆分、冻结首行/首列、数字格式快捷切换（货币/百分比/千分位/小数）、拖拽调整列宽与双击自适应、公式自动补全提示条（含 `=FDB_TABLE()` 实时参数引导）、框选高亮统计与晋升预览确认弹窗。
  - 完整 **`UniverCoreMountAdapter`**（`ext-sheet/ui/adapter.js`）：实现与开源 Apache-2.0 `@univerjs/core` + `@univerjs/sheets` `FUniver` API 的双向桥接（`createUniverSheet(snapshot)`、`onCommandExecuted` 增量同步、`getSnapshot()` 导出标准 `IWorkbookData`、选区变更同步、Tone UI 深浅色主题桥接）。
- **移动端零 WebView 降级**：通过 `extsdk.ValidateToneIRDocument` 严格校验输出 `tone.blocks/v1` L1 Tone IR。
- **5 个 AI Agent 工具**：`sheet.create_workbook`、`sheet.import_xlsx`、`sheet.export_xlsx`、`sheet.promote_to_table`、`sheet.render_tone_ir`。

## 可选本地自托管 Univer Core（Apache-2.0）集成说明
默认情况下，`ext-sheet` 通过零依赖离线 `LightweightGridAdapter` 毫秒级启动（总 gzip `< 35 KiB`，零外链 CDN）。若发行版在本地自托管了 **纯 Apache-2.0** `@univerjs/core` + `@univerjs/sheets`（严禁引入任何 Univer Pro 插件或外链 CDN），可在 `app.js` 加载前注入 `FUniver` 实例或工厂：

```js
// 由本地自托管 Apache-2.0 Univer Core 资产包提供（零 CDN、零 Univer Pro）
window.__FDBASE_UNIVER_FACTORY__ = ({ container, locale, darkMode }) => {
  const { univerAPI } = createLocalUniverSheets({ container, locale, darkMode });
  return { univerAPI }; // resolveSheetMountAdapter() 自动包装为 UniverCoreMountAdapter
};
// 或直接注入已初始化的 FUniver 实例：
// window.__FDBASE_UNIVER_API__ = univerAPI;
```

`UniverCoreMountAdapter` 会自动完成 `createUniverSheet(snapshot)` 挂载、`onCommandExecuted` 增量变更同步、`getSnapshot()` 标准 `IWorkbookData` 导出、选区同步与 Tone UI 深浅色主题切换，完全复用 `.fdbsheet.json` 持久化与宿主 MessageChannel RPC 协议。

## 启用方式
1. 在 FDBase「设置 → 应用商店」中安装并启用 **自由测算表（`ext-sheet`）**。
2. 在任意空间中打开 `.fdbsheet.json` 或 `.xlsx` 文件即可在「自由测算表」标签页中编辑，或直接访问 `/apps/ext-sheet`。
3. 框选数据区域后点击「Promote to Table」预览并确认推断列类型，或在公式栏输入 `=FDB_TABLE("orders", "SUM", "amount", "status=paid")` 联动多维表数据。

## 开源合规与安全说明
- **开源协议**：纯 `Apache-2.0`（仅依赖 `extsdk` 与 BSD-3 `excelize/v2`，零 GPL/AGPL/HyperFormula/Handsontable/Univer Pro/unioffice 依赖）。
- **联网范围**：完全离线运行（`egressDomains: []`），前端零外链 CDN 与外部字体。
- **沙箱与权限**：非特权 Sidecar 通过 `ext/wire` v2 通信，写操作强制 `canWriteSpace` 最小权限校验；前端运行于 `SandboxedSlotIframe`（`sandbox="allow-scripts allow-forms"`），零 `fetch()`、零 `innerHTML`、零硬编码 `#hex`、全量继承 Tone UI v1.3 语义变量。
