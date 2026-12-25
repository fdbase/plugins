// Modular UniverCoreMountAdapter (real Apache-2.0 @univerjs/core + @univerjs/sheets FUniver bridge)
// and default zero-dependency LightweightGridAdapter for ext-sheet.
// Strictly offline, pure DOM APIs, Tone UI semantic tokens.

import { colIndexToName, formatA1, isLiveTableFormula } from "./formula.js";

const UNIVER_SHEET_UNIT_TYPE = 2;
const DEFAULT_ROW_HEIGHT = 26;
const DEFAULT_COL_WIDTH = 96;
const ROW_HEADER_WIDTH = 44;

function normalizeWorkbookSnapshot(raw, fallbackMeta) {
  const src = raw && typeof raw === "object" ? raw : {};
  const sheets = src.sheets && typeof src.sheets === "object" ? src.sheets : {};
  const sheetOrder = Array.isArray(src.sheetOrder) && src.sheetOrder.length
    ? src.sheetOrder.filter((id) => Boolean(sheets[id]))
    : Object.keys(sheets);
  return {
    id: src.id || "wb_default",
    name: src.name || "Untitled Workbook",
    appVersion: src.appVersion || "0.6.0-fdbase",
    locale: src.locale || "zh-CN",
    styles: src.styles && typeof src.styles === "object" ? src.styles : {},
    sheetOrder,
    sheets,
    meta: src.meta || fallbackMeta || undefined,
  };
}

function buildSelectionPayload(sheetId, startRow, startCol, endRow, endCol) {
  const sr = Math.max(0, Number(startRow) || 0);
  const sc = Math.max(0, Number(startCol) || 0);
  const er = Math.max(0, Number(endRow !== undefined ? endRow : sr) || 0);
  const ec = Math.max(0, Number(endCol !== undefined ? endCol : sc) || 0);
  const r1 = Math.min(sr, er);
  const r2 = Math.max(sr, er);
  const c1 = Math.min(sc, ec);
  const c2 = Math.max(sc, ec);
  const activeRef = formatA1(sr, sc);
  const rangeRef = r1 === r2 && c1 === c2 ? activeRef : `${formatA1(r1, c1)}:${formatA1(r2, c2)}`;
  return { sheetId, activeRow: sr, activeCol: sc, activeRef, r1, c1, r2, c2, rangeRef };
}

function isSelectionCommand(id) {
  return typeof id === "string" && (id.includes("set-selections") || id.includes("selection"));
}

function isSheetSwitchCommand(id) {
  return typeof id === "string" && id.includes("set-worksheet-active");
}

function isMutationCommand(id) {
  if (typeof id !== "string" || !id) return false;
  if (isSelectionCommand(id) || isSheetSwitchCommand(id)) return false;
  return id.startsWith("sheet.mutation.") || id.startsWith("sheet.command.") || id.includes("mutation.");
}

export class SheetMountAdapter {
  constructor(kind = "abstract") {
    this.kind = kind;
  }
  mount(_container, _workbook, _callbacks) { throw new Error("not implemented"); }
  loadWorkbook(_wb) { throw new Error("not implemented"); }
  getSnapshot() { throw new Error("not implemented"); }
  setActiveSheet(_sheetId) { throw new Error("not implemented"); }
  getActiveSheet() { throw new Error("not implemented"); }
  getSelection() { throw new Error("not implemented"); }
  selectCell(_r, _c, _extend) {}
  startInlineEdit(_r, _c, _initialChar) {}
  setTheme(_mode, _tokens) {}
  refresh() {}
  unmount() {}
}

/**
 * Concrete bidirectional mount layer for self-hosted Apache-2.0 @univerjs/core + @univerjs/sheets (FUniver).
 * Supports createUniverSheet(snapshot), onCommandExecuted incremental sync, getSnapshot() standard IWorkbookData
 * export, selection change sync, and Tone UI light/dark theme bridging.
 */
export class UniverCoreMountAdapter extends SheetMountAdapter {
  constructor(options = {}) {
    super("univer-core");
    this.univerAPI = options.univerAPI || null;
    this.createUniver = typeof options.createUniver === "function" ? options.createUniver : null;
    this.container = null;
    this.callbacks = {};
    this.wb = null;
    this.fWorkbook = null;
    this.activeSheetId = "";
    this.selection = { startRow: 0, startCol: 0, endRow: 0, endCol: 0 };
    this.themeMode = "light";
    this.themeTokens = {};
    this._meta = null;
    this._syncing = false;
    this._ownsUniver = false;
    this._disposables = [];
  }

  mount(container, workbook, callbacks = {}) {
    this.container = container;
    this.callbacks = callbacks || {};
    if (!this.univerAPI && this.createUniver) {
      const created = this.createUniver({
        container,
        locale: (workbook && workbook.locale) || "zh-CN",
        darkMode: this.themeMode === "dark",
      });
      this.univerAPI = (created && created.univerAPI) || created;
      this._ownsUniver = true;
    }
    if (!this.univerAPI) {
      throw new Error("UniverCoreMountAdapter requires a self-hosted FUniver instance (univerAPI) or createUniver factory");
    }
    this._bindUniverEvents();
    this.createUniverSheet(workbook);
    this.setTheme(this.themeMode, this.themeTokens);
    return this.fWorkbook;
  }

  createUniverSheet(snapshot) {
    const normalized = normalizeWorkbookSnapshot(snapshot, this._meta);
    this._meta = normalized.meta || this._meta;
    const prevId = this.wb && this.wb.id;
    this.wb = JSON.parse(JSON.stringify(normalized));
    this._syncing = true;
    try {
      if (prevId && this.fWorkbook && typeof this.univerAPI.disposeUnit === "function") {
        try { this.univerAPI.disposeUnit(prevId); } catch { /* ignore stale unit */ }
      }
      if (typeof this.univerAPI.createUniverSheet === "function") {
        this.fWorkbook = this.univerAPI.createUniverSheet(JSON.parse(JSON.stringify(normalized)));
      } else if (typeof this.univerAPI.createUnit === "function") {
        this.fWorkbook = this.univerAPI.createUnit(UNIVER_SHEET_UNIT_TYPE, JSON.parse(JSON.stringify(normalized)));
      } else {
        throw new Error("FUniver instance does not expose createUniverSheet(snapshot)");
      }
      const fSheet = this.fWorkbook && typeof this.fWorkbook.getActiveSheet === "function"
        ? this.fWorkbook.getActiveSheet()
        : null;
      this.activeSheetId = (fSheet && typeof fSheet.getSheetId === "function" && fSheet.getSheetId())
        || normalized.sheetOrder[0] || "";
      this.selection = { startRow: 0, startCol: 0, endRow: 0, endCol: 0 };
      this._bindWorkbookSelectionListener();
    } finally {
      this._syncing = false;
    }
    if (this.callbacks.onSelectionChange) this.callbacks.onSelectionChange(this.getSelection());
    return this.fWorkbook;
  }

  loadWorkbook(wb) {
    return this.createUniverSheet(wb);
  }

  getSnapshot() {
    let raw = this.wb;
    if (this.fWorkbook) {
      if (typeof this.fWorkbook.save === "function") raw = this.fWorkbook.save();
      else if (typeof this.fWorkbook.getSnapshot === "function") raw = this.fWorkbook.getSnapshot();
    }
    const snap = normalizeWorkbookSnapshot(raw, this._meta);
    this.wb = snap;
    return snap;
  }

  setActiveSheet(sheetId) {
    if (!sheetId) return;
    this.activeSheetId = sheetId;
    if (this.fWorkbook && typeof this.fWorkbook.setActiveSheet === "function") {
      this._syncing = true;
      try {
        const target = typeof this.fWorkbook.getSheetBySheetId === "function"
          ? this.fWorkbook.getSheetBySheetId(sheetId) || sheetId
          : sheetId;
        this.fWorkbook.setActiveSheet(target);
      } finally {
        this._syncing = false;
      }
    }
    this.selection = { startRow: 0, startCol: 0, endRow: 0, endCol: 0 };
    if (this.callbacks.onSelectionChange) this.callbacks.onSelectionChange(this.getSelection());
  }

  getActiveSheet() {
    const snap = this.getSnapshot();
    if (!snap || !snap.sheets) return null;
    if (this.fWorkbook && typeof this.fWorkbook.getActiveSheet === "function") {
      const fSheet = this.fWorkbook.getActiveSheet();
      const id = fSheet && typeof fSheet.getSheetId === "function" ? fSheet.getSheetId() : "";
      if (id && snap.sheets[id]) {
        this.activeSheetId = id;
        return snap.sheets[id];
      }
    }
    return snap.sheets[this.activeSheetId] || snap.sheets[snap.sheetOrder[0]] || null;
  }

  getSelection() {
    if (this.fWorkbook && typeof this.fWorkbook.getActiveSheet === "function") {
      const fSheet = this.fWorkbook.getActiveSheet();
      const selObj = fSheet && typeof fSheet.getSelection === "function" ? fSheet.getSelection() : null;
      const activeRange = selObj && typeof selObj.getActiveRange === "function" ? selObj.getActiveRange() : null;
      const r = activeRange && typeof activeRange.getRange === "function" ? activeRange.getRange() : null;
      if (r && typeof r.startRow === "number" && typeof r.startColumn === "number") {
        this.selection = {
          startRow: r.startRow,
          startCol: r.startColumn,
          endRow: r.endRow !== undefined ? r.endRow : r.startRow,
          endCol: r.endColumn !== undefined ? r.endColumn : r.startColumn,
        };
      }
    }
    return buildSelectionPayload(
      this.activeSheetId,
      this.selection.startRow,
      this.selection.startCol,
      this.selection.endRow,
      this.selection.endCol
    );
  }

  selectCell(r, c, extend = false) {
    const nr = Math.max(0, Number(r) || 0);
    const nc = Math.max(0, Number(c) || 0);
    if (extend) {
      this.selection.endRow = nr;
      this.selection.endCol = nc;
    } else {
      this.selection = { startRow: nr, startCol: nc, endRow: nr, endCol: nc };
    }
    const sel = this.getSelection();
    if (this.fWorkbook && typeof this.fWorkbook.getActiveSheet === "function") {
      const fSheet = this.fWorkbook.getActiveSheet();
      if (fSheet && typeof fSheet.getRange === "function") {
        const range = fSheet.getRange(sel.r1, sel.c1, sel.r2 - sel.r1 + 1, sel.c2 - sel.c1 + 1);
        if (range && typeof range.activate === "function") range.activate();
      }
    }
    if (this.callbacks.onSelectionChange) this.callbacks.onSelectionChange(sel);
  }

  setTheme(mode, tokens = {}) {
    this.themeMode = mode === "dark" ? "dark" : "light";
    this.themeTokens = tokens && typeof tokens === "object" ? { ...tokens } : {};
    const isDark = this.themeMode === "dark";
    if (this.container && this.container.setAttribute) {
      this.container.setAttribute("data-theme", this.themeMode);
      for (const [k, v] of Object.entries(this.themeTokens)) {
        if (k.startsWith("--tone-") && typeof v === "string" && this.container.style) {
          this.container.style.setProperty(k, v);
        }
      }
    }
    if (this.univerAPI) {
      if (typeof this.univerAPI.toggleDarkMode === "function") {
        this.univerAPI.toggleDarkMode(isDark);
      }
      if (typeof this.univerAPI.setTheme === "function") {
        this.univerAPI.setTheme({
          mode: this.themeMode,
          darkMode: isDark,
          primary: this.themeTokens["--tone-primary"] || "",
          accent: this.themeTokens["--tone-accent"] || "",
          surface: this.themeTokens["--tone-bg-surface"] || "",
          background: this.themeTokens["--tone-bg"] || "",
          border: this.themeTokens["--tone-border"] || "",
          ink: this.themeTokens["--tone-ink"] || "",
        });
      }
    }
  }

  refresh() {
    if (this.fWorkbook && typeof this.fWorkbook.refresh === "function") {
      this.fWorkbook.refresh();
    }
  }

  unmount() {
    while (this._disposables.length) {
      const d = this._disposables.pop();
      try {
        if (typeof d === "function") d();
        else if (d && typeof d.dispose === "function") d.dispose();
      } catch { /* ignore cleanup error */ }
    }
    if (this._ownsUniver && this.univerAPI && typeof this.univerAPI.dispose === "function") {
      try { this.univerAPI.dispose(); } catch { /* ignore */ }
    }
    this.fWorkbook = null;
    if (this.container && typeof this.container.replaceChildren === "function") {
      this.container.replaceChildren();
    }
  }

  _bindUniverEvents() {
    if (typeof this.univerAPI.onCommandExecuted === "function") {
      const d = this.univerAPI.onCommandExecuted((cmd) => this._handleCommandExecuted(cmd));
      if (d) this._disposables.push(d);
    }
    if (typeof this.univerAPI.onSelectionChange === "function") {
      const d = this.univerAPI.onSelectionChange((ranges) => this._handleSelectionPayload(ranges));
      if (d) this._disposables.push(d);
    }
  }

  _bindWorkbookSelectionListener() {
    if (this.fWorkbook && typeof this.fWorkbook.onSelectionChange === "function") {
      const d = this.fWorkbook.onSelectionChange((ranges) => this._handleSelectionPayload(ranges));
      if (d) this._disposables.push(d);
    }
  }

  _handleSelectionPayload(ranges) {
    if (this._syncing) return;
    const first = Array.isArray(ranges) ? ranges[0] : ranges;
    const r = (first && first.range) || first;
    if (r && typeof r.startRow === "number" && typeof r.startColumn === "number") {
      this.selection = {
        startRow: r.startRow,
        startCol: r.startColumn,
        endRow: r.endRow !== undefined ? r.endRow : r.startRow,
        endCol: r.endColumn !== undefined ? r.endColumn : r.startColumn,
      };
      if (this.callbacks.onSelectionChange) this.callbacks.onSelectionChange(this.getSelection());
    }
  }

  _handleCommandExecuted(command) {
    if (this._syncing || !command || !command.id) return;
    const id = String(command.id);
    const params = command.params || {};
    if (isSheetSwitchCommand(id)) {
      if (params.subUnitId) this.activeSheetId = params.subUnitId;
      if (this.callbacks.onSelectionChange) this.callbacks.onSelectionChange(this.getSelection());
      return;
    }
    if (isSelectionCommand(id)) {
      const list = params.selections || params.ranges;
      if (list) this._handleSelectionPayload(list);
      else if (this.callbacks.onSelectionChange) this.callbacks.onSelectionChange(this.getSelection());
      return;
    }
    if (isMutationCommand(id)) {
      const snap = this.getSnapshot();
      const delta = {
        commandId: id,
        sheetId: params.subUnitId || this.activeSheetId,
        params,
        timestamp: Date.now(),
      };
      if (this.callbacks.onCommandExecuted) this.callbacks.onCommandExecuted(delta, snap);
      if (this.callbacks.onWorkbookChange) this.callbacks.onWorkbookChange(snap, delta);
    }
  }
}

export function resolveSheetMountAdapter(env = globalThis) {
  const hostEnv = env || {};
  const external = hostEnv.__FDBASE_UNIVER_ADAPTER__;
  if (external && typeof external.mount === "function" && typeof external.loadWorkbook === "function") {
    return external;
  }
  if (hostEnv.__FDBASE_UNIVER_API__ || typeof hostEnv.__FDBASE_UNIVER_FACTORY__ === "function") {
    return new UniverCoreMountAdapter({
      univerAPI: hostEnv.__FDBASE_UNIVER_API__ || null,
      createUniver: hostEnv.__FDBASE_UNIVER_FACTORY__ || null,
    });
  }
  return new LightweightGridAdapter();
}

export function resolveStyle(wb, cell) {
  if (!cell || !cell.s) return null;
  if (typeof cell.s === "string") return (wb && wb.styles && wb.styles[cell.s]) || null;
  if (typeof cell.s === "object") return cell.s;
  return null;
}

export function formatCellDisplay(wb, cell) {
  if (!cell || cell.v === undefined || cell.v === null || cell.v === "") return "";
  const st = resolveStyle(wb, cell);
  const pat = st && st.n && st.n.pattern ? String(st.n.pattern) : "";
  if (typeof cell.v === "number") {
    if (pat.includes("%")) {
      const decMatch = /\.([0#]+)%/.exec(pat);
      const frac = decMatch ? decMatch[1].length : 0;
      return `${(cell.v * 100).toFixed(frac)}%`;
    }
    if (/[¥￥$€£]/.test(pat)) {
      const sym = pat.includes("$") ? "$" : pat.includes("€") ? "€" : pat.includes("£") ? "£" : "¥";
      const decMatch = /\.([0#]+)/.exec(pat);
      const frac = decMatch ? decMatch[1].length : 2;
      return `${sym}${cell.v.toLocaleString("en-US", { minimumFractionDigits: frac, maximumFractionDigits: frac })}`;
    }
    if (pat.includes("#,##0")) {
      const decMatch = /\.([0#]+)/.exec(pat);
      const frac = decMatch ? decMatch[1].length : 0;
      return cell.v.toLocaleString("en-US", { minimumFractionDigits: frac, maximumFractionDigits: frac });
    }
    if (/^0\.(0+)$/.test(pat)) {
      const frac = pat.split(".")[1].length;
      return cell.v.toFixed(frac);
    }
    if (/yyyy/i.test(pat) && cell.v > 20000 && cell.v < 80000) {
      const dt = new Date(Date.UTC(1899, 11, 30) + Math.round(cell.v) * 86400000);
      return dt.toISOString().slice(0, 10);
    }
    return Number.isInteger(cell.v) ? String(cell.v) : String(Math.round(cell.v * 10000) / 10000);
  }
  if (typeof cell.v === "boolean") return cell.v ? "TRUE" : "FALSE";
  return String(cell.v);
}

export class LightweightGridAdapter extends SheetMountAdapter {
  constructor() {
    super("lite-grid");
    this.container = null;
    this.wb = null;
    this.callbacks = {};
    this.activeSheetId = "";
    this.selection = { startRow: 0, startCol: 0, endRow: 0, endCol: 0 };
    this.dragging = false;
    this.resizing = null;
    this.editingKey = null;
    this._onMouseMove = (ev) => this._handleGlobalMouseMove(ev);
    this._onMouseUp = () => this._handleGlobalMouseUp();
  }

  mount(container, workbook, callbacks = {}) {
    this.container = container;
    this.callbacks = callbacks || {};
    window.addEventListener("mousemove", this._onMouseMove);
    window.addEventListener("mouseup", this._onMouseUp);
    this.loadWorkbook(workbook);
  }

  unmount() {
    window.removeEventListener("mousemove", this._onMouseMove);
    window.removeEventListener("mouseup", this._onMouseUp);
    if (this.container) this.container.replaceChildren();
  }

  loadWorkbook(wb) {
    this.wb = wb;
    const order = (wb && wb.sheetOrder) || [];
    if (!this.activeSheetId || !wb.sheets[this.activeSheetId]) {
      this.activeSheetId = order[0] || "";
    }
    this.selection = { startRow: 0, startCol: 0, endRow: 0, endCol: 0 };
    this.editingKey = null;
    this.refresh();
  }

  getSnapshot() {
    return this.wb;
  }

  setActiveSheet(sheetId) {
    if (!this.wb || !this.wb.sheets[sheetId]) return;
    this.activeSheetId = sheetId;
    this.selection = { startRow: 0, startCol: 0, endRow: 0, endCol: 0 };
    this.editingKey = null;
    this.refresh();
    if (this.callbacks.onSelectionChange) this.callbacks.onSelectionChange(this.getSelection());
  }

  getActiveSheet() {
    if (!this.wb || !this.wb.sheets) return null;
    return this.wb.sheets[this.activeSheetId] || this.wb.sheets[this.wb.sheetOrder[0]] || null;
  }

  getSelection() {
    return buildSelectionPayload(
      this.activeSheetId,
      this.selection.startRow,
      this.selection.startCol,
      this.selection.endRow,
      this.selection.endCol
    );
  }

  selectCell(r, c, extend = false) {
    const sh = this.getActiveSheet();
    const maxR = Math.min(Math.max((sh && sh.rowCount) || 50, 50), 200) - 1;
    const maxC = Math.min(Math.max((sh && sh.columnCount) || 26, 26), 52) - 1;
    const nr = Math.max(0, Math.min(maxR, r));
    const nc = Math.max(0, Math.min(maxC, c));
    if (extend) {
      this.selection.endRow = nr;
      this.selection.endCol = nc;
    } else {
      this.selection = { startRow: nr, startCol: nc, endRow: nr, endCol: nc };
    }
    this.editingKey = null;
    this.refresh();
    if (this.callbacks.onSelectionChange) this.callbacks.onSelectionChange(this.getSelection());
  }

  startInlineEdit(r, c, initialChar = null) {
    this.selection = { startRow: r, startCol: c, endRow: r, endCol: c };
    this.editingKey = `${r}:${c}`;
    this.refresh(initialChar);
  }

  _colWidth(sh, c) {
    const cw = sh.columnData && sh.columnData[String(c)] && sh.columnData[String(c)].w;
    return cw ? Math.max(48, Math.min(420, Math.round(cw))) : DEFAULT_COL_WIDTH;
  }

  _rowHeight(sh, r) {
    const rh = sh.rowData && sh.rowData[String(r)] && sh.rowData[String(r)].h;
    return rh ? Math.max(22, Math.min(120, Math.round(rh))) : DEFAULT_ROW_HEIGHT;
  }

  _handleGlobalMouseMove(ev) {
    if (!this.resizing) return;
    const { col, startX, origW, th } = this.resizing;
    const nextW = Math.max(48, Math.min(420, Math.round(origW + (ev.clientX - startX))));
    this.resizing.nextW = nextW;
    th.style.width = `${nextW}px`;
    th.style.minWidth = `${nextW}px`;
    const sh = this.getActiveSheet();
    if (sh) {
      if (!sh.columnData) sh.columnData = {};
      sh.columnData[String(col)] = { ...(sh.columnData[String(col)] || {}), w: nextW };
    }
  }

  _handleGlobalMouseUp() {
    this.dragging = false;
    if (this.resizing) {
      const { col, nextW } = this.resizing;
      this.resizing = null;
      if (this.callbacks.onColumnResize && nextW) this.callbacks.onColumnResize(col, nextW);
      this.refresh();
    }
  }

  _autoFitColumn(sh, col) {
    let maxLen = 4;
    for (const rowMap of Object.values(sh.cellData || {})) {
      const cell = rowMap && rowMap[String(col)];
      if (!cell) continue;
      const text = formatCellDisplay(this.wb, cell);
      maxLen = Math.max(maxLen, text.length);
    }
    const nextW = Math.max(68, Math.min(340, maxLen * 9 + 26));
    if (!sh.columnData) sh.columnData = {};
    sh.columnData[String(col)] = { ...(sh.columnData[String(col)] || {}), w: nextW };
    if (this.callbacks.onColumnResize) this.callbacks.onColumnResize(col, nextW);
    this.refresh();
  }

  refresh(initialEditChar = null) {
    if (!this.container) return;
    const sh = this.getActiveSheet();
    if (!sh) {
      this.container.replaceChildren();
      return;
    }
    const prevScrollTop = this.container.scrollTop;
    const prevScrollLeft = this.container.scrollLeft;

    const rows = Math.min(Math.max(sh.rowCount || 50, 50), 200);
    const cols = Math.min(Math.max(sh.columnCount || 26, 26), 52);
    const sel = this.getSelection();
    const freezeRows = (sh.freeze && sh.freeze.ySplit) || 0;
    const freezeCols = (sh.freeze && sh.freeze.xSplit) || 0;

    // Precompute sticky offsets for frozen columns & rows.
    const colWidths = [];
    const colLefts = [];
    let accLeft = ROW_HEADER_WIDTH;
    for (let c = 0; c < cols; c += 1) {
      const w = this._colWidth(sh, c);
      colWidths.push(w);
      colLefts.push(accLeft);
      accLeft += w;
    }
    const rowTops = [];
    let accTop = DEFAULT_ROW_HEIGHT;
    for (let r = 0; r < rows; r += 1) {
      rowTops.push(accTop);
      accTop += this._rowHeight(sh, r);
    }

    // Build merge lookup maps.
    const mergeMaster = new Map();
    const mergeCovered = new Set();
    for (const m of sh.mergeData || []) {
      const sr = Math.max(0, m.startRow);
      const sc = Math.max(0, m.startColumn);
      const er = Math.min(rows - 1, m.endRow);
      const ec = Math.min(cols - 1, m.endColumn);
      if (er < sr || ec < sc) continue;
      mergeMaster.set(`${sr}:${sc}`, { rowSpan: er - sr + 1, colSpan: ec - sc + 1, endRow: er, endCol: ec });
      for (let mr = sr; mr <= er; mr += 1) {
        for (let mc = sc; mc <= ec; mc += 1) {
          if (mr !== sr || mc !== sc) mergeCovered.add(`${mr}:${mc}`);
        }
      }
    }

    const table = document.createElement("table");
    table.className = "sh-grid-table";

    const thead = document.createElement("thead");
    const hr = document.createElement("tr");
    const corner = document.createElement("th");
    corner.className = "sh-corner";
    hr.appendChild(corner);

    for (let c = 0; c < cols; c += 1) {
      const th = document.createElement("th");
      th.className = "sh-col-hdr";
      if (c >= sel.c1 && c <= sel.c2) th.classList.add("is-col-selected");
      const w = colWidths[c];
      th.style.width = `${w}px`;
      th.style.minWidth = `${w}px`;
      if (freezeCols > 0 && c < freezeCols) {
        th.classList.add("is-frozen-hdr");
        th.style.left = `${colLefts[c]}px`;
        if (c === freezeCols - 1) th.classList.add("is-frozen-col");
      }
      const lbl = document.createElement("span");
      lbl.textContent = colIndexToName(c);
      th.appendChild(lbl);

      const handle = document.createElement("span");
      handle.className = "sh-col-resizer";
      handle.title = "Drag to resize column (double-click to auto-fit)";
      handle.addEventListener("mousedown", (ev) => {
        ev.preventDefault();
        ev.stopPropagation();
        this.resizing = { col: c, startX: ev.clientX, origW: colWidths[c], nextW: colWidths[c], th };
      });
      handle.addEventListener("dblclick", (ev) => {
        ev.preventDefault();
        ev.stopPropagation();
        this._autoFitColumn(sh, c);
      });
      th.appendChild(handle);
      hr.appendChild(th);
    }
    thead.appendChild(hr);
    table.appendChild(thead);

    const tbody = document.createElement("tbody");
    for (let r = 0; r < rows; r += 1) {
      const tr = document.createElement("tr");
      const rh = this._rowHeight(sh, r);
      tr.style.height = `${rh}px`;

      const rowHdr = document.createElement("th");
      rowHdr.className = "sh-row-hdr";
      if (r >= sel.r1 && r <= sel.r2) rowHdr.classList.add("is-row-selected");
      if (freezeRows > 0 && r < freezeRows) {
        rowHdr.classList.add("is-frozen-hdr");
        rowHdr.style.top = `${rowTops[r]}px`;
        if (r === freezeRows - 1) rowHdr.classList.add("is-frozen-row");
      }
      rowHdr.textContent = String(r + 1);
      tr.appendChild(rowHdr);

      const rowMap = (sh.cellData && sh.cellData[String(r)]) || {};
      for (let c = 0; c < cols; c += 1) {
        const key = `${r}:${c}`;
        if (mergeCovered.has(key)) continue;
        const td = document.createElement("td");
        td.className = "sh-cell";
        td.dataset.r = String(r);
        td.dataset.c = String(c);

        const mm = mergeMaster.get(key);
        const endR = mm ? mm.endRow : r;
        const endC = mm ? mm.endCol : c;
        if (mm) {
          if (mm.rowSpan > 1) td.rowSpan = mm.rowSpan;
          if (mm.colSpan > 1) td.colSpan = mm.colSpan;
          td.classList.add("is-merged");
        }

        const cell = rowMap[String(c)] || null;
        const st = resolveStyle(this.wb, cell);
        if (st) {
          if (st.bl === 1) td.classList.add("is-bold");
          if (st.it === 1) td.classList.add("is-italic");
          if (st.ht === 1) td.classList.add("is-align-left");
          else if (st.ht === 2) td.classList.add("is-align-center");
          else if (st.ht === 3) td.classList.add("is-align-right");
          if (st.bg && st.bg.rgb) td.classList.add("is-header-row");
        } else if (cell && typeof cell.v === "number") {
          td.classList.add("is-align-right");
        }
        if (cell && isLiveTableFormula(cell.f)) td.classList.add("is-live-ref");
        if (cell && typeof cell.v === "string" && cell.v.startsWith("#")) td.classList.add("is-error");

        const isFrozenR = freezeRows > 0 && r < freezeRows;
        const isFrozenC = freezeCols > 0 && c < freezeCols;
        if (isFrozenR) {
          td.classList.add("is-frozen-cell");
          td.style.top = `${rowTops[r]}px`;
          if (endR === freezeRows - 1) td.classList.add("is-frozen-row");
        }
        if (isFrozenC) {
          td.classList.add("is-frozen-cell");
          td.style.left = `${colLefts[c]}px`;
          if (endC === freezeCols - 1) td.classList.add("is-frozen-col");
        }
        if (isFrozenR && isFrozenC) td.classList.add("is-frozen-corner");

        const overlapsSel = !(endR < sel.r1 || r > sel.r2 || endC < sel.c1 || c > sel.c2);
        if (overlapsSel) {
          td.classList.add("is-in-range");
          if (r === sel.r1) td.classList.add("is-range-top");
          if (endR === sel.r2) td.classList.add("is-range-bottom");
          if (c === sel.c1) td.classList.add("is-range-left");
          if (endC === sel.c2) td.classList.add("is-range-right");
        }
        if (r === sel.activeRow && c === sel.activeCol) td.classList.add("is-active");

        if (this.editingKey === key) {
          const inp = document.createElement("input");
          inp.className = "sh-inline-editor";
          inp.type = "text";
          inp.value = initialEditChar !== null ? initialEditChar : (cell && cell.f) || (cell && cell.v !== undefined ? String(cell.v) : "");
          inp.addEventListener("input", () => {
            if (this.callbacks.onFormulaDraft) this.callbacks.onFormulaDraft(inp.value);
          });
          inp.addEventListener("keydown", (ev) => {
            if (ev.key === "Enter") {
              ev.preventDefault();
              this._commitInline(r, c, inp.value, 1, 0);
            } else if (ev.key === "Tab") {
              ev.preventDefault();
              this._commitInline(r, c, inp.value, 0, ev.shiftKey ? -1 : 1);
            } else if (ev.key === "Escape") {
              ev.preventDefault();
              this.editingKey = null;
              if (this.callbacks.onFormulaDraft) this.callbacks.onFormulaDraft("");
              this.refresh();
            }
          });
          inp.addEventListener("blur", () => {
            if (this.editingKey === key) this._commitInline(r, c, inp.value, 0, 0);
          });
          td.appendChild(inp);
          queueMicrotask(() => {
            inp.focus();
            if (this.callbacks.onFormulaDraft) this.callbacks.onFormulaDraft(inp.value);
          });
        } else {
          td.textContent = formatCellDisplay(this.wb, cell);
          td.addEventListener("mousedown", (ev) => {
            if (ev.button !== 0) return;
            this.dragging = true;
            this.selectCell(r, c, ev.shiftKey);
          });
          td.addEventListener("mouseenter", () => {
            if (!this.dragging) return;
            this.selection.endRow = endR;
            this.selection.endCol = endC;
            this.refresh();
            if (this.callbacks.onSelectionChange) this.callbacks.onSelectionChange(this.getSelection());
          });
          td.addEventListener("dblclick", () => this.startInlineEdit(r, c));
        }

        tr.appendChild(td);
      }
      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    this.container.replaceChildren(table);
    this.container.scrollTop = prevScrollTop;
    this.container.scrollLeft = prevScrollLeft;
  }

  _commitInline(r, c, rawText, dr, dc) {
    this.editingKey = null;
    if (this.callbacks.onFormulaDraft) this.callbacks.onFormulaDraft("");
    if (this.callbacks.onCellEdit) this.callbacks.onCellEdit(r, c, rawText);
    if (dr !== 0 || dc !== 0) {
      this.selectCell(r + dr, c + dc, false);
    } else {
      this.refresh();
    }
  }
}
