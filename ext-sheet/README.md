# Freeform Spreadsheet (`ext-sheet`)

Pure Apache-2.0 freeform spreadsheet and financial modeling plugin for FDBase. Uses the open **Univer Core `IWorkbookData`** JSON envelope (`.fdbsheet.json`), bridges `.xlsx ↔ .fdbsheet.json` via BSD-3 `github.com/xuri/excelize/v2`, connects bidirectionally with FDBase strongly typed tables (`ext-tables`), evaluates formulas headlessly in pure Go, and compiles mobile zero-WebView L1 Tone IR (`tone.blocks/v1`).

## Key Capabilities
- **Open Univer Core `IWorkbookData` Envelope (`.fdbsheet.json`)**: Standard multi-sheet `cellData`, `mergeData`, `rowData`, `columnData`, `styles`, and `freeze` structures, canonical `fdb://<space>/vfs/file/<relPath>#sheet:<name>!<range>` anchors, and 100% `fdb.docir/v2` workbook envelope projection (`ToDocIREnvelope`).
- **Bidirectional `.xlsx` Bridge (`excelize/v2`, BSD-3-Clause)**: Round-trips multi-sheet workbooks including typed values, formulas, cached values, merged cells, number/currency/percent/date formats (with Excel 1900 serial date handling), font/fill/border styles, row heights, column widths, and freeze panes, accompanied by a structured `FidelityReport` noting degraded OOXML features (conditional formatting, pivot tables, VBA macros, charts).
- **Bidirectional `ext-tables` Integration**:
  - **Promote Selection to Table (`PromoteSelectionToTable`)**: Auto-detects header rows, infers FDBase strongly typed fields (`text`, `number`, `currency`, `percent`, `date`, `checkbox`, `single_select`), opens an interactive preview modal to review/adjust inferred column types and cleaned rows before confirming submission.
  - **Live `=FDB_TABLE(table, agg, field, filter)` References**: Safely parses and evaluates live table aggregations (`SUM`, `AVG`, `COUNT`, `MIN`, `MAX`, `GET`) via host read-only callbacks or injected local snapshots with argument guidance, refresh controls, and cache timestamps.
- **Pure-Go Headless Formula Engine**: Supports `SUM`, `AVERAGE`, `COUNT`, `MIN`, `MAX`, `IF`, `ROUND`, `ABS`, `CONCAT`, `SUMIF`, `VLOOKUP`, cross-sheet cell/range references, and circular-reference detection (`#CYCLE!`).
- **Upgraded Zero-Dependency Offline UI (`< 35 KiB` gzip) + Real `UniverCoreMountAdapter`**:
  - Built-in `LightweightGridAdapter`: merged cell rendering & split/unmerge, freeze top row(s) & first column(s), quick number format toggles (currency / percent / thousands / decimal), drag-to-resize & double-click auto-fit column widths, formula autocomplete bar with live `=FDB_TABLE()` argument guide & refresh indicator, drag-selection range outline & quick stats, and interactive Promote-to-Table preview modal.
  - Concrete **`UniverCoreMountAdapter`** (`ext-sheet/ui/adapter.js`): full bidirectional bridge to Apache-2.0 `@univerjs/core` + `@univerjs/sheets` `FUniver` API (`createUniverSheet(snapshot)`, `onCommandExecuted` incremental sync, `getSnapshot()` standard `IWorkbookData` export, selection sync, and Tone UI light/dark theme bridging).
- **Mobile Zero-WebView Fallback**: Compiles workbook KPIs and worksheet previews into validated `tone.blocks/v1` L1 Tone IR (`extsdk.ValidateToneIRDocument`).
- **5 AI Agent Tools**: `sheet.create_workbook`, `sheet.import_xlsx`, `sheet.export_xlsx`, `sheet.promote_to_table`, and `sheet.render_tone_ir`.

## Optional Local Self-Hosted Univer Core (Apache-2.0) Integration
By default, `ext-sheet` renders instantly using its zero-dependency offline `LightweightGridAdapter` (`< 35 KiB` gzip, zero CDN). If your FDBase distribution bundles **local self-hosted Apache-2.0** `@univerjs/core` + `@univerjs/sheets` (strictly **no** Univer Pro plugins and **no** remote CDNs), inject a `FUniver` instance or factory before `app.js` loads:

```js
// Supplied by a local self-hosted Apache-2.0 Univer Core bundle (no CDN, no Univer Pro)
window.__FDBASE_UNIVER_FACTORY__ = ({ container, locale, darkMode }) => {
  const { univerAPI } = createLocalUniverSheets({ container, locale, darkMode });
  return { univerAPI }; // auto-wrapped by UniverCoreMountAdapter
};
// Or attach an already-initialized FUniver instance:
// window.__FDBASE_UNIVER_API__ = univerAPI;
```

`resolveSheetMountAdapter()` automatically wraps `__FDBASE_UNIVER_API__` / `__FDBASE_UNIVER_FACTORY__` with `UniverCoreMountAdapter`, delegating `createUniverSheet(snapshot)`, `onCommandExecuted` incremental sync, `getSnapshot()`, selection sync, and Tone UI `setTheme(mode, tokens)` without changing `.fdbsheet.json` persistence or host MessageChannel RPCs.

## Setup
1. Open **Settings → Store** in FDBase and install **Freeform Spreadsheet** (`ext-sheet`).
2. Open any `.fdbsheet.json` or `.xlsx` file in a Space to launch the **Spreadsheet Studio** preview tab, or open `/apps/ext-sheet`.
3. Select a tabular range and click **Promote to Table** to inspect inferred column types before confirming, or enter `=FDB_TABLE("orders","SUM","amount","status=paid")` using the formula autocomplete bar.

## License & Security
- **License**: Pure `Apache-2.0` (only `extsdk` and BSD-3 `excelize/v2`; zero GPL/AGPL, HyperFormula, Handsontable, Univer Pro, or unioffice dependencies).
- **Network**: Strictly offline (`egressDomains: []`) with zero external CDNs or fonts.
- **Sandbox**: Runs as a non-root sidecar over `ext/wire` v2 with fail-closed `canWriteSpace` RBAC; embedded UI runs inside `SandboxedSlotIframe` (`sandbox="allow-scripts allow-forms"`) with zero `fetch()`, zero `innerHTML`, zero hardcoded hex colors, and Tone UI v1.3 semantic tokens.
