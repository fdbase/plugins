import { SheetHostClient } from "./rpc.js";
import { recalculateWorkbookClient, isLiveTableFormula, colIndexToName, FORMULA_CATALOG } from "./formula.js";
import { resolveSheetMountAdapter, resolveStyle } from "./adapter.js";

const STORAGE_KEY = "fdbase.ext-sheet.standalone.v1";
const PROMOTE_FIELD_TYPES = ["text", "number", "currency", "percent", "date", "checkbox", "single_select"];

const host = new SheetHostClient();
const adapter = resolveSheetMountAdapter();
const el = (id) => document.getElementById(id);

const state = {
  workbook: loadStandaloneWorkbook(),
  hostContext: null,
  lastPromotedPayload: null,
  lastLiveRefreshAt: "",
  assistMatches: [],
  assistIdx: 0,
};

function createSampleWorkbook() {
  return {
    id: "wb_q4_model",
    name: "Q4 营收与利润测算模型",
    appVersion: "0.6.0-fdbase",
    locale: "zh-CN",
    styles: {
      s_title: { bl: 1, fs: 13, bg: { rgb: "rgb(244,244,245)" }, ht: 1 },
      s_header: { bl: 1, bg: { rgb: "rgb(228,228,231)" }, ht: 2 },
      s_currency: { ht: 3, n: { pattern: "¥#,##0.00" } },
      s_currency_bold: { bl: 1, ht: 3, bg: { rgb: "rgb(244,244,245)" }, n: { pattern: "¥#,##0.00" } },
      s_percent: { ht: 3, n: { pattern: "0.0%" } },
      s_date: { ht: 2, n: { pattern: "yyyy-mm-dd" } },
    },
    sheetOrder: ["sheet_rev", "sheet_assumptions"],
    sheets: {
      sheet_rev: {
        id: "sheet_rev",
        name: "营收测算",
        rowCount: 50,
        columnCount: 26,
        freeze: { xSplit: 0, ySplit: 2, startRow: 2, startColumn: 0 },
        mergeData: [{ startRow: 0, startColumn: 0, endRow: 0, endColumn: 6 }],
        columnData: { "0": { w: 152 }, "1": { w: 96 }, "2": { w: 124 }, "3": { w: 96 }, "4": { w: 124 }, "5": { w: 112 }, "6": { w: 86 } },
        cellData: {
          "0": { "0": { v: "2026 Q4 业务线营收与毛利测算表", t: 1, s: "s_title" } },
          "1": {
            "0": { v: "业务线", t: 1, s: "s_header" },
            "1": { v: "区域", t: 1, s: "s_header" },
            "2": { v: "预计营收", t: 1, s: "s_header" },
            "3": { v: "毛利率", t: 1, s: "s_header" },
            "4": { v: "预计毛利", t: 1, s: "s_header" },
            "5": { v: "上线日期", t: 1, s: "s_header" },
            "6": { v: "已审批", t: 1, s: "s_header" },
          },
          "2": {
            "0": { v: "企业知识引擎", t: 1 }, "1": { v: "华东", t: 1 },
            "2": { v: 420000, t: 2, s: "s_currency" }, "3": { v: 0.72, t: 2, s: "s_percent" },
            "4": { f: "=ROUND(C3*D3, 2)", v: 302400, t: 2, s: "s_currency" },
            "5": { v: "2026-10-15", t: 1, s: "s_date" }, "6": { v: true, t: 3 },
          },
          "3": {
            "0": { v: "AI 合同审查套件", t: 1 }, "1": { v: "华北", t: 1 },
            "2": { v: 310000, t: 2, s: "s_currency" }, "3": { v: 0.68, t: 2, s: "s_percent" },
            "4": { f: "=ROUND(C4*D4, 2)", v: 210800, t: 2, s: "s_currency" },
            "5": { v: "2026-11-01", t: 1, s: "s_date" }, "6": { v: true, t: 3 },
          },
          "4": {
            "0": { v: "多维表行业模板", t: 1 }, "1": { v: "华东", t: 1 },
            "2": { v: 185000, t: 2, s: "s_currency" }, "3": { v: 0.78, t: 2, s: "s_percent" },
            "4": { f: "=ROUND(C5*D5, 2)", v: 144300, t: 2, s: "s_currency" },
            "5": { v: "2026-11-20", t: 1, s: "s_date" }, "6": { v: false, t: 3 },
          },
          "5": {
            "0": { v: "合计 / 均值", t: 1, s: "s_currency_bold" }, "1": { v: "全区", t: 1, s: "s_currency_bold" },
            "2": { f: "=SUM(C3:C5)", v: 915000, t: 2, s: "s_currency_bold" },
            "3": { f: "=AVERAGE(D3:D5)", v: 0.7267, t: 2, s: "s_percent" },
            "4": { f: "=SUM(E3:E5)", v: 657500, t: 2, s: "s_currency_bold" },
            "5": { f: "=IF(E6>=600000,\"达标\",\"待优化\")", v: "达标", t: 1 },
            "6": { f: "=COUNT(C3:C5)", v: 3, t: 2 },
          },
          "7": {
            "0": { v: "多维表已付款实收（活引用）", t: 1, s: "s_header" },
            "2": { f: "=FDB_TABLE(\"orders\", \"SUM\", \"amount\", \"status=paid\")", v: 528000, t: 2, s: "s_currency_bold" },
            "3": { f: "=ROUND(C8/C6, 4)", v: 0.577, t: 2, s: "s_percent" },
          },
        },
      },
      sheet_assumptions: {
        id: "sheet_assumptions",
        name: "假设参数",
        rowCount: 50,
        columnCount: 26,
        freeze: { xSplit: 0, ySplit: 1, startRow: 1, startColumn: 0 },
        mergeData: [],
        cellData: {
          "0": { "0": { v: "参数项", t: 1, s: "s_header" }, "1": { v: "数值", t: 1, s: "s_header" }, "2": { v: "说明", t: 1, s: "s_header" } },
          "1": { "0": { v: "目标毛利线", t: 1 }, "1": { v: 600000, t: 2, s: "s_currency" }, "2": { v: "Q4 经营目标底线", t: 1 } },
          "2": { "0": { v: "税率", t: 1 }, "1": { v: 0.06, t: 2, s: "s_percent" }, "2": { v: "现代服务业增值税率", t: 1 } },
        },
      },
    },
    meta: { spaceSlug: "finance", relPath: "models/q4-revenue.fdbsheet.json" },
  };
}

function loadStandaloneWorkbook() {
  try {
    const raw = window.localStorage.getItem(STORAGE_KEY);
    if (raw) {
      const parsed = JSON.parse(raw);
      if (parsed && parsed.sheets && Array.isArray(parsed.sheetOrder) && parsed.sheetOrder.length) return parsed;
    }
  } catch { /* expected in opaque sandboxed iframe */ }
  const sample = createSampleWorkbook();
  recalculateWorkbookClient(sample);
  return sample;
}

function persistLocal() {
  try { window.localStorage.setItem(STORAGE_KEY, JSON.stringify(state.workbook)); } catch { /* noop */ }
}

function showStatus(msg) {
  const bar = el("status-bar");
  bar.textContent = msg;
  bar.hidden = false;
  clearTimeout(showStatus._t);
  showStatus._t = setTimeout(() => { bar.hidden = true; }, 3600);
}

function ensureCell(sh, r, c) {
  if (!sh.cellData) sh.cellData = {};
  if (!sh.cellData[String(r)]) sh.cellData[String(r)] = {};
  if (!sh.cellData[String(r)][String(c)]) sh.cellData[String(r)][String(c)] = {};
  return sh.cellData[String(r)][String(c)];
}

function applyCellInput(r, c, rawText) {
  const sh = adapter.getActiveSheet();
  if (!sh) return;
  const trimmed = String(rawText ?? "").trim();
  if (!trimmed) {
    if (sh.cellData && sh.cellData[String(r)]) delete sh.cellData[String(r)][String(c)];
  } else {
    const cell = ensureCell(sh, r, c);
    if (trimmed.startsWith("=")) {
      cell.f = trimmed;
      if (isLiveTableFormula(trimmed)) {
        cell.custom = { ...(cell.custom || {}), fdb_table_cached_at: new Date().toISOString().slice(11, 19) };
      }
    } else {
      delete cell.f;
      if (/^(true|false)$/i.test(trimmed)) {
        cell.v = trimmed.toLowerCase() === "true";
        cell.t = 3;
      } else if (/^-?\d+(\.\d+)?$/.test(trimmed)) {
        cell.v = Number(trimmed);
        cell.t = 2;
      } else {
        cell.v = rawText;
        cell.t = 1;
      }
    }
  }
  recalculateWorkbookClient(state.workbook);
  persistLocal();
  adapter.refresh();
  syncFormulaBar();
  renderSheetTabs();
  updateFormulaAssist("");
}

function mutateSelectionStyle(mutator) {
  const sh = adapter.getActiveSheet();
  if (!sh) return;
  const sel = adapter.getSelection();
  for (let r = sel.r1; r <= sel.r2; r += 1) {
    for (let c = sel.c1; c <= sel.c2; c += 1) {
      const cell = ensureCell(sh, r, c);
      const base = resolveStyle(state.workbook, cell);
      const copy = base ? JSON.parse(JSON.stringify(base)) : {};
      mutator(copy);
      cell.s = copy;
    }
  }
  persistLocal();
  adapter.refresh();
  syncFormulaBar();
}

function selectionOverlapsMerge(sh, sel) {
  return (sh && Array.isArray(sh.mergeData) ? sh.mergeData : []).some(
    (m) => !(m.endRow < sel.r1 || m.startRow > sel.r2 || m.endColumn < sel.c1 || m.startColumn > sel.c2)
  );
}

function computeSelectionStats(sh, sel) {
  if (!sh || (sel.r1 === sel.r2 && sel.c1 === sel.c2)) return "";
  let count = 0;
  let numCount = 0;
  let sum = 0;
  for (let r = sel.r1; r <= sel.r2; r += 1) {
    const rowMap = sh.cellData && sh.cellData[String(r)];
    if (!rowMap) continue;
    for (let c = sel.c1; c <= sel.c2; c += 1) {
      const cell = rowMap[String(c)];
      if (!cell || cell.v === undefined || cell.v === "") continue;
      count += 1;
      if (typeof cell.v === "number") { numCount += 1; sum += cell.v; }
    }
  }
  if (!count) return "";
  if (numCount > 0) {
    const avg = sum / numCount;
    return `Count: ${count} · Sum: ${sum.toLocaleString("en-US", { maximumFractionDigits: 2 })} · Avg: ${avg.toLocaleString("en-US", { maximumFractionDigits: 2 })}`;
  }
  return `Count: ${count}`;
}

function syncFormulaBar() {
  const sh = adapter.getActiveSheet();
  const sel = adapter.getSelection();
  el("active-cell-ref").textContent = sel.activeRef;
  el("selection-range-label").textContent = `Selection: ${sel.rangeRef}`;
  el("selection-summary").textContent = computeSelectionStats(sh, sel);

  const cell = sh && sh.cellData && sh.cellData[String(sel.activeRow)] && sh.cellData[String(sel.activeRow)][String(sel.activeCol)];
  const rawExpr = (cell && cell.f) || (cell && cell.v !== undefined ? String(cell.v) : "");
  el("formula-input").value = rawExpr;

  const livePill = el("live-ref-pill");
  const refreshLiveBtn = el("btn-refresh-live");
  if (cell && isLiveTableFormula(cell.f)) {
    const modeTag = host.isConnected() ? "Host Live" : "Local Snapshot";
    const cachedAt = (cell.custom && cell.custom.fdb_table_cached_at) || state.lastLiveRefreshAt || "ready";
    livePill.textContent = `=FDB_TABLE() · ${modeTag} (${cachedAt})`;
    livePill.hidden = false;
    refreshLiveBtn.hidden = false;
  } else {
    livePill.hidden = true;
    refreshLiveBtn.hidden = true;
  }

  const st = resolveStyle(state.workbook, cell);
  const pat = (st && st.n && st.n.pattern) || "";
  el("fmt-bold").classList.toggle("is-active", Boolean(st && st.bl === 1));
  el("fmt-italic").classList.toggle("is-active", Boolean(st && st.it === 1));
  el("fmt-numfmt").value = pat;
  document.querySelectorAll("[data-numfmt]").forEach((btn) => {
    btn.classList.toggle("is-active", btn.dataset.numfmt === pat);
  });

  const hasMerge = selectionOverlapsMerge(sh, sel);
  const mergeBtn = el("btn-merge");
  mergeBtn.textContent = hasMerge ? "Unmerge" : "Merge";
  mergeBtn.classList.toggle("is-active", hasMerge);

  const fz = (sh && sh.freeze) || {};
  el("btn-freeze-row").classList.toggle("is-active", Boolean(fz.ySplit > 0));
  el("btn-freeze-col").classList.toggle("is-active", Boolean(fz.xSplit > 0));
}

function updateFormulaAssist(rawValue) {
  const box = el("formula-assist");
  const guide = el("formula-param-guide");
  const list = el("formula-suggestions");
  const text = String(rawValue || "");
  if (!text.startsWith("=")) {
    box.hidden = true;
    state.assistMatches = [];
    return;
  }

  // Detect =FDB_TABLE(...) parameter guidance with active argument highlighting.
  const fdbMatch = /FDB_TABLE\s*\(([^)]*)$/i.exec(text);
  guide.replaceChildren();
  if (fdbMatch) {
    const argIdx = Math.min(3, fdbMatch[1].split(",").length - 1);
    const meta = FORMULA_CATALOG[0];
    const title = document.createElement("span");
    title.textContent = `Live Ref 参数引导 (${host.isConnected() ? "已连宿主" : "本地快照"}):`;
    guide.appendChild(title);
    meta.params.forEach((p, idx) => {
      const chip = document.createElement("span");
      chip.className = `sh-param-chip${idx === argIdx ? " is-active" : ""}`;
      chip.textContent = `${p.label}: ${p.hint}`;
      guide.appendChild(chip);
    });
    guide.hidden = false;
  } else {
    guide.hidden = true;
  }

  // Filter function autocomplete suggestions by trailing identifier token.
  const tokMatch = /([A-Za-z_][A-Za-z0-9_]*)$/.exec(text);
  const prefix = tokMatch ? tokMatch[1].toUpperCase() : "";
  const matches = prefix
    ? FORMULA_CATALOG.filter((fn) => fn.name.startsWith(prefix))
    : FORMULA_CATALOG.slice(0, 6);

  state.assistMatches = matches;
  state.assistIdx = Math.min(state.assistIdx, Math.max(0, matches.length - 1));
  list.replaceChildren();

  matches.slice(0, 7).forEach((fn, idx) => {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = `sh-suggest-item${idx === state.assistIdx ? " is-active" : ""}`;
    const nameSpan = document.createElement("span");
    nameSpan.className = "sh-suggest-fn";
    nameSpan.textContent = fn.signature;
    const descSpan = document.createElement("span");
    descSpan.textContent = fn.summary;
    btn.append(nameSpan, descSpan);
    btn.addEventListener("mousedown", (ev) => {
      ev.preventDefault();
      applyFormulaSuggestion(fn);
    });
    list.appendChild(btn);
  });

  box.hidden = guide.hidden && matches.length === 0;
}

function applyFormulaSuggestion(fn) {
  const inp = el("formula-input");
  const cur = inp.value || "=";
  if (/^=[A-Za-z_]*$/.test(cur.trim())) {
    inp.value = fn.template;
  } else {
    inp.value = cur.replace(/([A-Za-z_][A-Za-z0-9_]*)$/, `${fn.name}(`);
  }
  inp.focus();
  updateFormulaAssist(inp.value);
}

function renderSheetTabs() {
  const list = el("sheet-tab-list");
  list.replaceChildren();
  const active = adapter.getActiveSheet();
  let formulaCount = 0;
  let liveCount = 0;
  for (const sid of state.workbook.sheetOrder || []) {
    const sh = state.workbook.sheets[sid];
    if (!sh) continue;
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = `sh-sheet-tab${active && active.id === sid ? " is-active" : ""}`;
    btn.textContent = sh.name;
    btn.addEventListener("click", () => {
      adapter.setActiveSheet(sid);
      renderSheetTabs();
      syncFormulaBar();
    });
    list.appendChild(btn);
    for (const rowMap of Object.values(sh.cellData || {})) {
      for (const cell of Object.values(rowMap || {})) {
        if (cell && cell.f) {
          formulaCount += 1;
          if (isLiveTableFormula(cell.f)) liveCount += 1;
        }
      }
    }
  }
  el("sheet-stats").textContent = `${(state.workbook.sheetOrder || []).length} sheets · ${formulaCount} formulas · ${liveCount} live refs`;
}

function slugify(text) {
  const s = String(text || "").toLowerCase().replace(/[^a-z0-9_-]+/g, "-").replace(/^-+|-+$/g, "");
  return s || "promoted-sheet-table";
}

function localPromotePreview(sh, sel) {
  const { r1, r2, c1, c2 } = sel;
  if (r2 - r1 < 1) throw new Error("Select at least 2 rows (header + data) to promote.");
  const headerRow = r1;
  const fields = [];
  for (let c = c1; c <= c2; c += 1) {
    const hCell = sh.cellData && sh.cellData[String(headerRow)] && sh.cellData[String(headerRow)][String(c)];
    const name = (hCell && hCell.v !== undefined && String(hCell.v).trim()) || `Column ${colIndexToName(c)}`;
    let inferred = "text";
    let confidence = 0.85;
    const sampleCell = sh.cellData && sh.cellData[String(headerRow + 1)] && sh.cellData[String(headerRow + 1)][String(c)];
    const st = resolveStyle(state.workbook, sampleCell);
    const pat = (st && st.n && st.n.pattern) || "";
    if (sampleCell && typeof sampleCell.v === "boolean") { inferred = "checkbox"; confidence = 0.98; }
    else if (pat.includes("%")) { inferred = "percent"; confidence = 0.96; }
    else if (/[¥￥$€£]/.test(pat)) { inferred = "currency"; confidence = 0.96; }
    else if (/yy|mm|dd/i.test(pat) || /^\d{4}-\d{2}-\d{2}$/.test(String(sampleCell?.v || ""))) { inferred = "date"; confidence = 0.95; }
    else if (sampleCell && typeof sampleCell.v === "number") { inferred = "number"; confidence = 0.92; }
    fields.push({
      field_key: `fld_col_${c - c1 + 1}`,
      name,
      type: inferred,
      source_column: colIndexToName(c),
      inferred_confidence: confidence,
    });
  }
  const records = [];
  for (let r = headerRow + 1; r <= r2; r += 1) {
    const data = {};
    for (let i = 0; i < fields.length; i += 1) {
      const cell = sh.cellData && sh.cellData[String(r)] && sh.cellData[String(r)][String(c1 + i)];
      if (cell && cell.v !== undefined) data[fields[i].field_key] = cell.v;
    }
    if (Object.keys(data).length) records.push({ data });
  }
  const tableName = `${state.workbook.name || "Sheet"} - ${sh.name}`;
  return {
    sheet_name: sh.name,
    range: sel.rangeRef,
    header_row_index: headerRow + 1,
    create_table: { slug: slugify(sh.id || sh.name), name: tableName, fields },
    records,
    row_count: records.length,
    column_count: fields.length,
  };
}

function renderPromotePreviewJSON() {
  const previewBox = el("promote-preview");
  previewBox.replaceChildren();
  const pre = document.createElement("pre");
  pre.className = "sh-preview-pre";
  pre.textContent = JSON.stringify(state.lastPromotedPayload, null, 2);
  previewBox.appendChild(pre);
}

function openPromoteModal(payload) {
  state.lastPromotedPayload = JSON.parse(JSON.stringify(payload));
  const ct = state.lastPromotedPayload.create_table || { fields: [] };
  el("promote-summary").textContent = `${payload.sheet_name}!${payload.range} -> ${payload.column_count} 个强类型字段，${payload.row_count} 条清洗记录（表头第 ${payload.header_row_index} 行）。`;
  el("promote-table-name").value = ct.name || "";
  el("promote-table-slug").value = ct.slug || "promoted-sheet-table";

  const fieldsBox = el("promote-fields");
  fieldsBox.replaceChildren();
  for (const f of ct.fields || []) {
    const row = document.createElement("div");
    row.className = "sh-field-pill";

    const colSpan = document.createElement("span");
    colSpan.className = "sh-field-col";
    colSpan.textContent = f.source_column || "-";

    const nameInp = document.createElement("input");
    nameInp.type = "text";
    nameInp.className = "sh-input";
    nameInp.value = f.name || f.field_key;
    nameInp.addEventListener("input", () => {
      f.name = nameInp.value;
      renderPromotePreviewJSON();
    });

    const typeSel = document.createElement("select");
    typeSel.className = "sh-select";
    for (const t of PROMOTE_FIELD_TYPES) {
      const opt = document.createElement("option");
      opt.value = t;
      opt.textContent = t;
      if (f.type === t) opt.selected = true;
      typeSel.appendChild(opt);
    }
    typeSel.addEventListener("change", () => {
      f.type = typeSel.value;
      renderPromotePreviewJSON();
    });

    const confSpan = document.createElement("span");
    confSpan.className = "sh-field-conf";
    confSpan.textContent = `${Math.round((f.inferred_confidence || 0.9) * 100)}%`;

    row.append(colSpan, nameInp, typeSel, confSpan);
    fieldsBox.appendChild(row);
  }

  // Render cleaned data preview table via pure DOM APIs.
  const wrap = el("promote-table-wrap");
  wrap.replaceChildren();
  const tbl = document.createElement("table");
  tbl.className = "sh-preview-table";
  const thead = document.createElement("thead");
  const thr = document.createElement("tr");
  for (const f of ct.fields || []) {
    const th = document.createElement("th");
    th.textContent = `${f.name} (${f.type})`;
    thr.appendChild(th);
  }
  thead.appendChild(thr);
  tbl.appendChild(thead);

  const tbody = document.createElement("tbody");
  for (const rec of (payload.records || []).slice(0, 8)) {
    const tr = document.createElement("tr");
    for (const f of ct.fields || []) {
      const td = document.createElement("td");
      const val = rec.data && rec.data[f.field_key];
      td.textContent = val === undefined || val === null ? "" : String(val);
      tr.appendChild(td);
    }
    tbody.appendChild(tr);
  }
  tbl.appendChild(tbody);
  wrap.appendChild(tbl);

  renderPromotePreviewJSON();
  const modal = el("promote-modal");
  if (typeof modal.showModal === "function") modal.showModal();
  else modal.setAttribute("open", "open");
}

function closePromoteModal() {
  const modal = el("promote-modal");
  if (typeof modal.close === "function" && modal.open) modal.close();
  else modal.removeAttribute("open");
}

function downloadBlob(blob, filename) {
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

function base64ToUint8Array(b64) {
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i += 1) out[i] = bin.charCodeAt(i);
  return out;
}

function arrayBufferToBase64(buf) {
  const bytes = new Uint8Array(buf);
  let bin = "";
  for (let i = 0; i < bytes.length; i += 1) bin += String.fromCharCode(bytes[i]);
  return btoa(bin);
}

async function runRecalculate(label = "Recalculated") {
  state.lastLiveRefreshAt = new Date().toISOString().slice(11, 19);
  if (host.isConnected()) {
    try {
      const res = await host.api("POST", `/workbooks/${encodeURIComponent(state.workbook.id || "default")}/recalc`, { body: state.workbook });
      if (res && res.workbook) {
        state.workbook = res.workbook;
        adapter.loadWorkbook(state.workbook);
        renderSheetTabs();
        syncFormulaBar();
        showStatus(`${label}: server evaluated ${res.recalc ? res.recalc.formula_cells : 0} formula(s) (${state.lastLiveRefreshAt}).`);
        return;
      }
    } catch (err) {
      showStatus(`Server recalc fallback: ${err.message}`);
    }
  }
  recalculateWorkbookClient(state.workbook);
  adapter.refresh();
  syncFormulaBar();
  showStatus(`${label}: formulas evaluated locally (${state.lastLiveRefreshAt}).`);
}

function bindEvents() {
  el("wb-title-input").addEventListener("input", (ev) => {
    state.workbook.name = ev.target.value;
    persistLocal();
  });

  const formulaInput = el("formula-input");
  formulaInput.addEventListener("input", (ev) => updateFormulaAssist(ev.target.value));
  formulaInput.addEventListener("focus", (ev) => updateFormulaAssist(ev.target.value));
  formulaInput.addEventListener("blur", () => setTimeout(() => { el("formula-assist").hidden = true; }, 160));
  formulaInput.addEventListener("keydown", (ev) => {
    if (!el("formula-assist").hidden && state.assistMatches.length > 0) {
      if (ev.key === "Tab") {
        ev.preventDefault();
        applyFormulaSuggestion(state.assistMatches[state.assistIdx] || state.assistMatches[0]);
        return;
      }
      if (ev.key === "ArrowDown") {
        ev.preventDefault();
        state.assistIdx = (state.assistIdx + 1) % state.assistMatches.length;
        updateFormulaAssist(formulaInput.value);
        return;
      }
      if (ev.key === "ArrowUp") {
        ev.preventDefault();
        state.assistIdx = (state.assistIdx - 1 + state.assistMatches.length) % state.assistMatches.length;
        updateFormulaAssist(formulaInput.value);
        return;
      }
    }
    if (ev.key === "Enter") {
      ev.preventDefault();
      const sel = adapter.getSelection();
      applyCellInput(sel.activeRow, sel.activeCol, ev.target.value);
    } else if (ev.key === "Escape") {
      el("formula-assist").hidden = true;
    }
  });

  el("fmt-bold").addEventListener("click", () => mutateSelectionStyle((st) => { st.bl = st.bl === 1 ? 0 : 1; }));
  el("fmt-italic").addEventListener("click", () => mutateSelectionStyle((st) => { st.it = st.it === 1 ? 0 : 1; }));
  document.querySelectorAll("[data-align]").forEach((btn) => {
    btn.addEventListener("click", () => mutateSelectionStyle((st) => { st.ht = parseInt(btn.dataset.align, 10); }));
  });
  document.querySelectorAll("[data-numfmt]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const pat = btn.dataset.numfmt;
      mutateSelectionStyle((st) => {
        if (st.n && st.n.pattern === pat) delete st.n;
        else st.n = { pattern: pat };
      });
    });
  });
  el("fmt-numfmt").addEventListener("change", (ev) => {
    const pat = ev.target.value;
    mutateSelectionStyle((st) => {
      if (pat) st.n = { pattern: pat };
      else delete st.n;
    });
  });

  el("btn-merge").addEventListener("click", () => {
    const sh = adapter.getActiveSheet();
    const sel = adapter.getSelection();
    if (!sh) return;
    if (!Array.isArray(sh.mergeData)) sh.mergeData = [];
    const overlapping = sh.mergeData.filter(
      (m) => !(m.endRow < sel.r1 || m.startRow > sel.r2 || m.endColumn < sel.c1 || m.startColumn > sel.c2)
    );
    if (overlapping.length > 0) {
      sh.mergeData = sh.mergeData.filter((m) => !overlapping.includes(m));
      showStatus(`Split ${overlapping.length} merged region(s) in ${sel.rangeRef}.`);
    } else if (sel.r1 !== sel.r2 || sel.c1 !== sel.c2) {
      sh.mergeData.push({ startRow: sel.r1, startColumn: sel.c1, endRow: sel.r2, endColumn: sel.c2 });
      showStatus(`Merged ${sel.rangeRef}.`);
    } else {
      showStatus("Select multiple cells to merge, or select a merged cell to split.");
      return;
    }
    persistLocal();
    adapter.refresh();
    syncFormulaBar();
  });

  el("btn-freeze-row").addEventListener("click", () => {
    const sh = adapter.getActiveSheet();
    if (!sh) return;
    const sel = adapter.getSelection();
    const prevX = (sh.freeze && sh.freeze.xSplit) || 0;
    if (sh.freeze && sh.freeze.ySplit > 0) {
      if (prevX > 0) sh.freeze = { xSplit: prevX, ySplit: 0, startRow: 0, startColumn: prevX };
      else delete sh.freeze;
      showStatus("Unfroze top rows.");
    } else {
      const y = Math.max(1, sel.activeRow + 1);
      sh.freeze = { xSplit: prevX, ySplit: y, startRow: y, startColumn: prevX };
      showStatus(`Froze top ${y} row(s).`);
    }
    persistLocal();
    adapter.refresh();
    syncFormulaBar();
  });

  el("btn-freeze-col").addEventListener("click", () => {
    const sh = adapter.getActiveSheet();
    if (!sh) return;
    const sel = adapter.getSelection();
    const prevY = (sh.freeze && sh.freeze.ySplit) || 0;
    if (sh.freeze && sh.freeze.xSplit > 0) {
      if (prevY > 0) sh.freeze = { xSplit: 0, ySplit: prevY, startRow: prevY, startColumn: 0 };
      else delete sh.freeze;
      showStatus("Unfroze left columns.");
    } else {
      const x = Math.max(1, sel.activeCol + 1);
      sh.freeze = { xSplit: x, ySplit: prevY, startRow: prevY, startColumn: x };
      showStatus(`Froze first ${x} column(s).`);
    }
    persistLocal();
    adapter.refresh();
    syncFormulaBar();
  });

  el("btn-add-sheet").addEventListener("click", () => {
    const n = (state.workbook.sheetOrder || []).length + 1;
    const sid = `sheet_${Date.now()}`;
    state.workbook.sheets[sid] = { id: sid, name: `Sheet${n}`, rowCount: 50, columnCount: 26, mergeData: [], cellData: {} };
    state.workbook.sheetOrder.push(sid);
    adapter.setActiveSheet(sid);
    renderSheetTabs();
    syncFormulaBar();
    persistLocal();
  });

  el("btn-recalc").addEventListener("click", () => runRecalculate("Recalculated"));
  el("btn-refresh-live").addEventListener("click", () => runRecalculate("Live =FDB_TABLE() refreshed"));

  el("btn-promote").addEventListener("click", async () => {
    const sh = adapter.getActiveSheet();
    const sel = adapter.getSelection();
    if (!sh) return;
    const targetRange = sel.r1 === sel.r2 ? "A2:G5" : sel.rangeRef;
    if (host.isConnected()) {
      try {
        const payload = await host.api("POST", "/promote-to-table", {
          body: { workbook: state.workbook, sheet_name: sh.name, range: targetRange },
        });
        openPromoteModal(payload);
        return;
      } catch (err) {
        showStatus(`Promote preview fallback: ${err.message}`);
      }
    }
    try {
      const effectiveSel = sel.r1 === sel.r2 ? { r1: 1, c1: 0, r2: 4, c2: 6, rangeRef: "A2:G5" } : sel;
      openPromoteModal(localPromotePreview(sh, effectiveSel));
    } catch (err) {
      showStatus(err.message);
    }
  });

  el("promote-table-name").addEventListener("input", (ev) => {
    if (!state.lastPromotedPayload) return;
    state.lastPromotedPayload.create_table.name = ev.target.value;
    renderPromotePreviewJSON();
  });
  el("promote-table-slug").addEventListener("input", (ev) => {
    if (!state.lastPromotedPayload) return;
    state.lastPromotedPayload.create_table.slug = slugify(ev.target.value);
    renderPromotePreviewJSON();
  });

  el("btn-close-modal").addEventListener("click", closePromoteModal);
  el("btn-cancel-promote").addEventListener("click", closePromoteModal);
  el("btn-copy-promote-json").addEventListener("click", async () => {
    if (!state.lastPromotedPayload) return;
    try {
      await navigator.clipboard.writeText(JSON.stringify(state.lastPromotedPayload, null, 2));
      showStatus("Copied ext-tables schema & records JSON to clipboard.");
    } catch {
      showStatus("JSON payload ready in details panel.");
    }
  });
  el("btn-confirm-promote").addEventListener("click", async () => {
    if (!state.lastPromotedPayload) return;
    const ct = state.lastPromotedPayload.create_table || {};
    const slug = slugify(el("promote-table-slug").value || ct.slug);
    ct.slug = slug;
    ct.name = (el("promote-table-name").value || ct.name || slug).trim();

    if (host.isConnected()) {
      try {
        await host.api("POST", "/promote-to-table", {
          body: {
            workbook: state.workbook,
            sheet_name: state.lastPromotedPayload.sheet_name,
            range: state.lastPromotedPayload.range,
            table_name: ct.name,
            table_slug: ct.slug,
          },
        });
        const rows = (state.lastPromotedPayload.records || []).map((r) => r.data || {});
        await host.api("POST", "/table-snapshots", { body: { table: ct.slug, rows } });
        closePromoteModal();
        showStatus(`已晋升多维表「${ct.name}」(${ct.slug}, ${rows.length} 行) 并同步至活引用缓存。`);
        return;
      } catch (err) {
        showStatus(`Commit failed: ${err.message}`);
        return;
      }
    }
    downloadBlob(
      new Blob([JSON.stringify(state.lastPromotedPayload, null, 2)], { type: "application/json" }),
      `${ct.slug}.ext-tables.json`
    );
    closePromoteModal();
    showStatus(`已确认晋升「${ct.name}」(${(ct.fields || []).length} 字段 / ${state.lastPromotedPayload.row_count} 行)，并导出 ext-tables 载荷。`);
  });

  el("btn-save").addEventListener("click", async () => {
    const snap = adapter.getSnapshot ? adapter.getSnapshot() : state.workbook;
    if (snap && snap.sheets) state.workbook = snap;
    persistLocal();
    if (!host.isConnected()) {
      downloadBlob(new Blob([JSON.stringify(state.workbook, null, 2)], { type: "application/json" }), `${state.workbook.id || "workbook"}.fdbsheet.json`);
      showStatus("Saved locally and downloaded .fdbsheet.json.");
      return;
    }
    try {
      const saved = await host.api("PUT", `/workbooks/${encodeURIComponent(state.workbook.id || "default")}`, { body: state.workbook });
      state.workbook = saved;
      adapter.loadWorkbook(saved);
      showStatus("Saved workbook to FDBase.");
    } catch (err) {
      showStatus(`Save failed: ${err.message}`);
    }
  });

  el("btn-export-xlsx").addEventListener("click", async () => {
    if (!host.isConnected()) {
      downloadBlob(new Blob([JSON.stringify(state.workbook, null, 2)], { type: "application/json" }), `${state.workbook.id || "workbook"}.fdbsheet.json`);
      showStatus("Standalone mode: exported .fdbsheet.json (connect FDBase host for .xlsx export).");
      return;
    }
    try {
      const res = await host.api("POST", "/export/xlsx", { body: { workbook: state.workbook } });
      const bytes = base64ToUint8Array(res.content_base64);
      downloadBlob(new Blob([bytes], { type: res.mime_type }), res.filename || "workbook.xlsx");
      showStatus(`Exported ${res.filename} (fidelity ${res.fidelity_report ? res.fidelity_report.fidelity_score : 100}/100).`);
    } catch (err) {
      showStatus(`Export .xlsx failed: ${err.message}`);
    }
  });

  el("input-import-xlsx").addEventListener("change", (ev) => {
    const file = ev.target.files && ev.target.files[0];
    if (!file) return;
    const reader = new FileReader();
    if (file.name.toLowerCase().endsWith(".json")) {
      reader.onload = () => {
        try {
          const parsed = JSON.parse(String(reader.result || "{}"));
          if (parsed && parsed.sheets) {
            state.workbook = parsed;
            recalculateWorkbookClient(state.workbook);
            adapter.loadWorkbook(state.workbook);
            el("wb-title-input").value = state.workbook.name || "";
            renderSheetTabs();
            syncFormulaBar();
            showStatus(`Loaded ${file.name}.`);
          }
        } catch (err) {
          showStatus(`Invalid JSON: ${err.message}`);
        }
      };
      reader.readAsText(file);
    } else {
      reader.onload = async () => {
        if (!host.isConnected()) {
          showStatus("Connect FDBase host sidecar to convert binary .xlsx files.");
          return;
        }
        try {
          const b64 = arrayBufferToBase64(reader.result);
          const res = await host.api("POST", "/import/xlsx", { body: { content_base64: b64, filename: file.name, evaluate_formulas: true } });
          if (res && res.workbook) {
            state.workbook = res.workbook;
            adapter.loadWorkbook(state.workbook);
            el("wb-title-input").value = state.workbook.name || "";
            renderSheetTabs();
            syncFormulaBar();
            const score = res.fidelity_report ? res.fidelity_report.fidelity_score : 100;
            showStatus(`Imported ${file.name} (fidelity ${score}/100).`);
          }
        } catch (err) {
          showStatus(`Import .xlsx failed: ${err.message}`);
        }
      };
      reader.readAsArrayBuffer(file);
    }
    ev.target.value = "";
  });

  el("btn-comment").addEventListener("click", async () => {
    const sh = adapter.getActiveSheet();
    const sel = adapter.getSelection();
    const space = (state.workbook.meta && state.workbook.meta.spaceSlug) || "default";
    const rel = (state.workbook.meta && state.workbook.meta.relPath) || `${state.workbook.id || "workbook"}.fdbsheet.json`;
    const uri = `fdb://${space}/vfs/file/${rel}#sheet:${encodeURIComponent(sh ? sh.name : "Sheet1")}!${sel.rangeRef}`;
    if (!host.isConnected()) {
      showStatus(`Anchor URI: ${uri}`);
      return;
    }
    try {
      await host.openResourceDrawer(uri, `${sh ? sh.name : "Sheet1"}!${sel.rangeRef}`);
    } catch (err) {
      showStatus(`Comment drawer unavailable: ${err.message}`);
    }
  });

  document.addEventListener("keydown", (ev) => {
    const modal = el("promote-modal");
    if (modal && modal.open) return;
    const tag = document.activeElement && document.activeElement.tagName;
    if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return;
    const sel = adapter.getSelection();
    if (ev.key === "ArrowDown") { ev.preventDefault(); adapter.selectCell(sel.activeRow + 1, sel.activeCol, ev.shiftKey); }
    else if (ev.key === "ArrowUp") { ev.preventDefault(); adapter.selectCell(sel.activeRow - 1, sel.activeCol, ev.shiftKey); }
    else if (ev.key === "ArrowRight") { ev.preventDefault(); adapter.selectCell(sel.activeRow, sel.activeCol + 1, ev.shiftKey); }
    else if (ev.key === "ArrowLeft") { ev.preventDefault(); adapter.selectCell(sel.activeRow, sel.activeCol - 1, ev.shiftKey); }
    else if (ev.key === "Enter" || ev.key === "F2") { ev.preventDefault(); adapter.startInlineEdit(sel.activeRow, sel.activeCol); }
    else if (ev.key === "Delete" || ev.key === "Backspace") { ev.preventDefault(); applyCellInput(sel.activeRow, sel.activeCol, ""); }
    else if (ev.key.length === 1 && !ev.metaKey && !ev.ctrlKey && !ev.altKey) {
      ev.preventDefault();
      adapter.startInlineEdit(sel.activeRow, sel.activeCol, ev.key);
    }
  });
}

async function initHost() {
  const port = await host.waitForPort(450);
  if (!port) return;
  el("mode-badge").textContent = "FDBase";
  try {
    const snap = await host.syncTheme();
    if (snap) adapter.setTheme(snap.mode, snap.tokens);
    host.onTheme((s) => adapter.setTheme(s.mode, s.tokens));
    state.hostContext = await host.getContext();
    const wb = await host.api("GET", "/workbooks/default");
    if (wb && wb.sheets) {
      state.workbook = wb;
      el("wb-title-input").value = wb.name || "";
      adapter.loadWorkbook(wb);
      renderSheetTabs();
      syncFormulaBar();
    }
  } catch (err) {
    showStatus(`Host sync note: ${err.message}`);
  }
}

el("adapter-badge").textContent = adapter.kind === "lite-grid"
  ? "Lite Grid (Univer IR)"
  : adapter.kind === "univer-core"
    ? "Univer Core (FUniver)"
    : `Adapter: ${adapter.kind}`;
el("wb-title-input").value = state.workbook.name || "";
adapter.mount(el("grid-mount"), state.workbook, {
  onSelectionChange: () => syncFormulaBar(),
  onCellEdit: (r, c, raw) => applyCellInput(r, c, raw),
  onColumnResize: () => persistLocal(),
  onFormulaDraft: (draft) => updateFormulaAssist(draft),
  onWorkbookChange: (snap) => {
    if (snap && snap.sheets) {
      state.workbook = snap;
      persistLocal();
      renderSheetTabs();
      syncFormulaBar();
    }
  },
});
renderSheetTabs();
syncFormulaBar();
bindEvents();
initHost();
