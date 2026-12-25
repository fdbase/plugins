# Tables Pro Workbench (`@fdbase/plugin-tables-pro`)

Official Tier 1.5 Ed25519-signed Trusted ESM flagship workbench plugin for FDBase Tables (`mod-tables`), delivering a 60fps canvas grid, 7 full views, Tone UI v1.3 overlay editors, and 4 standard in-table extension slots with zero main-bundle overhead.

## Key Capabilities
- **60fps Canvas Engine (`VisActor VTable` + `VTable-Gantt`)**: Smooth virtual scrolling and editing across large PostgreSQL 17 Tier-1/Tier-2 tables, paired with Tone UI v1.3 DOM overlay editors (preserving CJK IME protection, `cell_sources` BBox provenance, and batch undo).
- **7 Complete Views**:
  1. **Grid**: Column freeze, grouping, summaries, and inline editing.
  2. **Kanban**: Per-lane paginated drag-and-drop stage boards.
  3. **Calendar**: Date-range pushdown schedule view.
  4. **Gallery**: Card-based visual catalog view with attachment covers.
  5. **Gantt**: Timeline scheduling powered by `VTable-Gantt`.
  6. **Form**: Internal and anonymous public intake forms (excluding sensitive/computed fields).
  7. **Dashboard**: L1 Tone IR metrics + lazy BI charts + optional cookie-less DuckDB-Wasm OLAP sandbox.
- **4 Standard In-Table Extension Slots**:
  - `table.fieldRenderer`: Custom column cell renderers and editors.
  - `table.view`: Custom table view renderers.
  - `table.recordSidebar`: Record detail sidebars and contextual panels.
  - `table.dataSource`: External projection & sync data sources.
- **Tier 1.5 Security & Graceful Fallback**:
  - Verified against the compiled-in FDBase official Ed25519 root public key and hosted same-origin under `os.Root` (`/api/v1/ext/trusted-esm/...`) with zero CSP relaxation.
  - Enforces `hostSdkRange: ">=1.0.0 <2.0.0"`; automatically degrades to built-in compact view on SDK mismatch and to `tone_ir_compact` on mobile clients (`platforms: ["web", "desktop"]`).

## Composing with `mod-tables` & `ext-conn-feishu-bitable`
1. Enable the built-in **`mod-tables`** engine in your FDBase profile (`base`, `fde`, or `workspace`) for PG17 hybrid storage, async DAG formulas, real-time cell collaboration, and zero-trust OSP/PSP + HITL governance.
2. Install **`plugin-tables-pro`** to unlock the flagship 7-view 60fps workbench and in-table extension slots without coupling frontend releases to `fdbased`.
3. Optionally install **`ext-conn-feishu-bitable`** to project Feishu / Lark Bitable tables into `mod-tables`, review AI-extracted Staging Diffs inside Tables Pro, and cut over to native PG17 tables with zero downtime.

## Permissions & Network
- **Network access**: Strictly same-origin (`egressDomains: []`) — zero third-party network calls.
- **License**: Pure `Apache-2.0`.
