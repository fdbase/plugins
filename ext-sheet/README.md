# Freeform Spreadsheet (`ext-sheet`)

Pure Apache-2.0 freeform spreadsheet and financial modeling plugin for FDBase. Uses the open **Univer Core `IWorkbookData`** JSON envelope (`.fdbsheet.json`), bridges `.xlsx ↔ .fdbsheet.json` via BSD-3 `github.com/xuri/excelize/v2`, connects bidirectionally with FDBase strongly typed tables (`ext-tables`), evaluates formulas headlessly in pure Go, and compiles mobile zero-WebView L1 Tone IR (`tone.blocks/v1`).

## Key Capabilities
- **Open Univer Core `IWorkbookData` Envelope (`.fdbsheet.json`)**: Standard multi-sheet `cellData`, `mergeData`, `rowData`, `columnData`, `styles`, and `freeze` structures, canonical `fdb://<space>/vfs/file/<relPath>#sheet:<name>!<range>` anchors, and 100% `fdb.docir/v2` workbook envelope projection (`ToDocIREnvelope`).
- **Bidirectional `.xlsx` Bridge (`excelize/v2`, BSD-3-Clause)**: Round-trips multi-sheet workbooks including typed values, formulas, cached values, merged cells, number/currency/percent/date formats (with Excel 1900 serial date handling), font/fill/border styles, row heights, column widths, and freeze panes, accompanied by a structured `FidelityReport` noting degraded OOXML features (conditional formatting, pivot tables, VBA macros, charts).
- **Bidirectional `ext-tables` Integration**:
  - **Promote Selection to Table (`PromoteSelectionToTable`)**: Auto-detects header rows, infers FDBase strongly typed fields (`text`, `number`, `currency`, `percent`, `date`, `checkbox`, `single_select` / `select`), and outputs a ready-to-submit `ext-tables` schema + cleaned records payload with cell provenance anchors.
  - **Live `=FDB_TABLE(table, agg, field, filter)` References**: Safely parses and evaluates live table aggregations (`SUM`, `AVG`, `COUNT`, `MIN`, `MAX`, `GET`) via host read-only callbacks or injected local snapshots with strict anti-injection validation and cache timestamps.
- **Pure-Go Headless Formula Engine**: Supports `SUM`, `AVERAGE`, `COUNT`, `MIN`, `MAX`, `IF`, `ROUND`, `ABS`, `CONCAT`, `SUMIF`, `VLOOKUP`, cross-sheet cell/range references, and circular-reference detection (`#CYCLE!`).
- **Embedded Offline UI (`< 35 KiB` gzip) + `UniverCoreMountAdapter`**: Zero-dependency A1:Z50 interactive grid with formula bar, multi-sheet tabs, formatting, live recalculation, drag-selection promotion to multi-dimensional tables, `.xlsx` import/export, and pluggable `UniverCoreMountAdapter` for seamless upgrade to Apache-2.0 `@univerjs/sheets`.
- **Mobile Zero-WebView Fallback**: Compiles workbook KPIs and worksheet previews into validated `tone.blocks/v1` L1 Tone IR (`extsdk.ValidateToneIRDocument`).
- **5 AI Agent Tools**: `sheet.create_workbook`, `sheet.import_xlsx`, `sheet.export_xlsx`, `sheet.promote_to_table`, and `sheet.render_tone_ir`.

## Setup
1. Open **Settings → Store** in FDBase and install **Freeform Spreadsheet** (`ext-sheet`).
2. Open any `.fdbsheet.json` or `.xlsx` file in a Space to launch the **Spreadsheet Studio** preview tab, or open `/apps/ext-sheet`.
3. Use AI Agent tools (`sheet.create_workbook`, `sheet.import_xlsx`, `sheet.promote_to_table`) or click **Promote to Table** after selecting a range in the grid.

## License & Security
- **License**: Pure `Apache-2.0` (only `extsdk` and BSD-3 `excelize/v2`; zero GPL/AGPL, HyperFormula, Handsontable, Univer Pro, or unioffice dependencies).
- **Network**: Strictly offline (`egressDomains: []`) with zero external CDNs or fonts.
- **Sandbox**: Runs as a non-root sidecar over `ext/wire` v2 with fail-closed `canWriteSpace` RBAC; embedded UI runs inside `SandboxedSlotIframe` (`sandbox="allow-scripts allow-forms"`) with zero `fetch()`, zero `innerHTML`, and Tone UI v1.3 semantic tokens.
