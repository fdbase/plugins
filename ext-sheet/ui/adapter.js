// Modular UniverCoreMountAdapter interface & default zero-dependency LightweightGridAdapter.
// When the FDBase host or external bundle supplies Apache-2.0 @univerjs/sheets via
// window.__FDBASE_UNIVER_ADAPTER__, ext-sheet delegates the canvas seamlessly while
// keeping the exact same IWorkbookData (.fdbsheet.json) contract.

import { colIndexToName, formatA1, isLiveTableFormula } from "./formula.js";

export class UniverCoreMountAdapter {
  constructor() {
    this.kind = "abstract";
  }
  mount(_container, _workbook, _callbacks) { throw new Error("not implemented"); }
  loadWorkbook(_wb) { throw new Error("not implemented"); }
  setActiveSheet(_sheetId) { throw new Error("not implemented"); }
  getActiveSheet() { throw new Error("not implemented"); }
  getSelection() { throw new Error("not implemented"); }
  setTheme(_mode, _tokens) {}
  refresh() {}
  unmount() {}
}

export function resolveSheetMountAdapter() {
  const external = window.__FDBASE_UNIVER_ADAPTER__;
  if (external && typeof external.mount === "function" && typeof external.loadWorkbook === "function") {
    return external;
  }
  return new LightweightGridAdapter();
}

export function formatCellDisplay(wb, cell) {
  if (!cell || cell.v === undefined || cell.v === null || cell.v === "") return "";
  const st = resolveStyle(wb, cell);
  const pat = st && st.n && st.n.pattern ? String(st.n.pattern) : "";
  if (typeof cell.v === "number") {
    if (pat.includes("%")) return `${(cell.v * 100).toFixed(1)}%`;
    if (/[¥￥$€£]/.test(pat)) {
      const sym = pat.includes("$") ? "$" : pat.includes("€") ? "€" : "¥";
      return `${sym}${cell.v.toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`;
    }
    if (pat.includes("#,##0")) {
      return cell.v.toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
    }
    return Number.isInteger(cell.v) ? String(cell.v) : String(Math.round(cell.v * 10000) / 10000);
  }
  if (typeof cell.v === "boolean") return cell.v ? "TRUE" : "FALSE";
  return String(cell.v);
}

export function resolveStyle(wb, cell) {
  if (!cell || !cell.s) return null;
  if (typeof cell.s === "string") return (wb && wb.styles && wb.styles[cell.s]) || null;
  if (typeof cell.s === "object") return cell.s;
  return null;
}

export class LightweightGridAdapter extends UniverCoreMountAdapter {
  constructor() {
    super();
    this.kind = "lite-grid";
    this.container = null;
    this.wb = null;
    this.callbacks = {};
    this.activeSheetId = "";
    this.selection = { startRow: 0, startCol: 0, endRow: 0, endCol: 0 };
    this.dragging = false;
    this.editingKey = null;
    this._onMouseUp = () => { this.dragging = false; };
  }

  mount(container, workbook, callbacks = {}) {
    this.container = container;
    this.callbacks = callbacks;
    window.addEventListener("mouseup", this._onMouseUp);
    this.loadWorkbook(workbook);
  }

  unmount() {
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
    const r1 = Math.min(this.selection.startRow, this.selection.endRow);
    const r2 = Math.max(this.selection.startRow, this.selection.endRow);
    const c1 = Math.min(this.selection.startCol, this.selection.endCol);
    const c2 = Math.max(this.selection.startCol, this.selection.endCol);
    const activeRef = formatA1(this.selection.startRow, this.selection.startCol);
    const rangeRef = r1 === r2 && c1 === c2 ? activeRef : `${formatA1(r1, c1)}:${formatA1(r2, c2)}`;
    return {
      sheetId: this.activeSheetId,
      activeRow: this.selection.startRow,
      activeCol: this.selection.startCol,
      activeRef,
      r1, c1, r2, c2,
      rangeRef,
    };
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

  refresh(initialEditChar = null) {
    if (!this.container) return;
    const sh = this.getActiveSheet();
    if (!sh) {
      this.container.replaceChildren();
      return;
    }
    const rows = Math.min(Math.max(sh.rowCount || 50, 50), 200);
    const cols = Math.min(Math.max(sh.columnCount || 26, 26), 52);
    const sel = this.getSelection();
    const freezeRows = (sh.freeze && sh.freeze.ySplit) || 0;

    // Build merge lookup maps.
    const mergeMaster = new Map();
    const mergeCovered = new Set();
    for (const m of sh.mergeData || []) {
      mergeMaster.set(`${m.startRow}:${m.startColumn}`, {
        rowSpan: m.endRow - m.startRow + 1,
        colSpan: m.endColumn - m.startColumn + 1,
      });
      for (let mr = m.startRow; mr <= m.endRow; mr += 1) {
        for (let mc = m.startColumn; mc <= m.endColumn; mc += 1) {
          if (mr !== m.startRow || mc !== m.startColumn) mergeCovered.add(`${mr}:${mc}`);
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
      th.textContent = colIndexToName(c);
      const cw = sh.columnData && sh.columnData[String(c)] && sh.columnData[String(c)].w;
      if (cw) th.style.width = `${Math.max(64, Math.min(320, cw))}px`;
      hr.appendChild(th);
    }
    thead.appendChild(hr);
    table.appendChild(thead);

    const tbody = document.createElement("tbody");
    for (let r = 0; r < rows; r += 1) {
      const tr = document.createElement("tr");
      const rh = sh.rowData && sh.rowData[String(r)] && sh.rowData[String(r)].h;
      if (rh) tr.style.height = `${Math.max(22, Math.min(120, rh))}px`;

      const rowHdr = document.createElement("th");
      rowHdr.className = "sh-row-hdr";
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
        if (mm) {
          if (mm.rowSpan > 1) td.rowSpan = mm.rowSpan;
          if (mm.colSpan > 1) td.colSpan = mm.colSpan;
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
        if (freezeRows > 0 && r === freezeRows - 1) td.classList.add("is-frozen-row");
        if (r >= sel.r1 && r <= sel.r2 && c >= sel.c1 && c <= sel.c2) td.classList.add("is-in-range");
        if (r === sel.activeRow && c === sel.activeCol) td.classList.add("is-active");

        if (this.editingKey === key) {
          const inp = document.createElement("input");
          inp.className = "sh-inline-editor";
          inp.type = "text";
          inp.value = initialEditChar !== null ? initialEditChar : (cell && cell.f) || (cell && cell.v !== undefined ? String(cell.v) : "");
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
              this.refresh();
            }
          });
          inp.addEventListener("blur", () => {
            if (this.editingKey === key) this._commitInline(r, c, inp.value, 0, 0);
          });
          td.appendChild(inp);
          queueMicrotask(() => inp.focus());
        } else {
          td.textContent = formatCellDisplay(this.wb, cell);
          td.addEventListener("mousedown", (ev) => {
            if (ev.button !== 0) return;
            this.dragging = true;
            this.selectCell(r, c, ev.shiftKey);
          });
          td.addEventListener("mouseenter", () => {
            if (!this.dragging) return;
            this.selection.endRow = r;
            this.selection.endCol = c;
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
  }

  _commitInline(r, c, rawText, dr, dc) {
    this.editingKey = null;
    if (this.callbacks.onCellEdit) this.callbacks.onCellEdit(r, c, rawText);
    if (dr !== 0 || dc !== 0) {
      this.selectCell(r + dr, c + dc, false);
    } else {
      this.refresh();
    }
  }
}
