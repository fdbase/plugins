import { HostRPCClient } from "./rpc.js";

const rpc = new HostRPCClient();

const state = {
  view: "matrix",
  matrices: [],
  currentId: "",
  task: null,
  activeCell: null,
  previewExport: null,
  customMaxDays: "",
  customMaxAmount: "",
};

const PRESETS = {
  procurement: [
    { key: "supplier", title: "供应商", type: "party_b" },
    { key: "total_amount", title: "含税总价", type: "amount", keywords: ["含税总价", "报价总额", "合同总价", "Grand Total", "Total Amount"] },
    { key: "tax_rate", title: "税率", type: "tax_rate", keywords: ["增值税税率", "税率", "VAT Rate", "VAT"] },
    { key: "payment_days", title: "付款账期", type: "payment_term" },
    { key: "penalty_cap", title: "违约上限", type: "penalty" },
  ],
  legal: [
    { key: "party_a", title: "甲方", type: "party_a" },
    { key: "party_b", title: "乙方", type: "party_b" },
    { key: "total_amount", title: "合同总价", type: "amount", keywords: ["合同总价", "含税总价", "Contract Value", "Total Amount"] },
    { key: "signed_date", title: "签订日期", type: "date" },
    { key: "payment_days", title: "付款账期", type: "payment_term" },
    { key: "penalty_cap", title: "违约上限", type: "penalty" },
  ],
  customs: [
    { key: "supplier", title: "卖方/供货商", type: "party_b" },
    { key: "amount", title: "申报金额", type: "amount", keywords: ["申报总额", "FOB总价", "Invoice Total", "含税总价", "Total Amount"] },
    { key: "tax_rate", title: "税率", type: "tax_rate" },
    { key: "doc_date", title: "单据日期", type: "date" },
    { key: "incoterm", title: "贸易条款", type: "keyword", keywords: ["贸易条款", "Incoterm", "起运港"] },
  ],
};

function el(tag, attrs = {}, children = []) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "className") node.className = v;
    else if (k === "text") node.textContent = String(v);
    else if (k.startsWith("on") && typeof v === "function") node.addEventListener(k.slice(2).toLowerCase(), v);
    else node.setAttribute(k, String(v));
  }
  const list = Array.isArray(children) ? children : [children];
  for (const c of list) {
    if (c === undefined || c === null || c === false) continue;
    node.appendChild(typeof c === "string" || typeof c === "number" ? document.createTextNode(String(c)) : c);
  }
  return node;
}

function clearNode(node) {
  while (node.firstChild) node.removeChild(node.firstChild);
}

function showBanner(msg, kind = "") {
  const b = document.getElementById("status-banner");
  b.textContent = msg;
  b.className = "mx-banner" + (kind ? ` is-${kind}` : "");
  if (!msg) b.classList.add("is-hidden");
}

function hideBanner() {
  const b = document.getElementById("status-banner");
  b.textContent = "";
  b.className = "mx-banner is-hidden";
}

function riskLabel(level) {
  switch ((level || "").toLowerCase()) {
    case "high":
      return "高风险";
    case "medium":
      return "中风险";
    case "low":
      return "低风险";
    default:
      return "正常";
  }
}

function riskBadgeClass(level) {
  switch ((level || "").toLowerCase()) {
    case "high":
      return "mx-badge mx-badge-high";
    case "medium":
      return "mx-badge mx-badge-medium";
    case "low":
      return "mx-badge mx-badge-low";
    default:
      return "mx-badge mx-badge-ok";
  }
}

function formatTime(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  const pad = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

function parseDocumentsText(rawText) {
  const text = String(rawText || "").trim();
  if (!text) return [];
  const headerRe = /^===\s*(.+?)\s*===\s*$/gm;
  const matches = [];
  let m;
  while ((m = headerRe.exec(text)) !== null) {
    matches.push({ title: m[1].trim(), index: m.index, end: headerRe.lastIndex });
  }
  const chunks = [];
  if (matches.length > 0) {
    for (let i = 0; i < matches.length; i++) {
      const start = matches[i].end;
      const end = i + 1 < matches.length ? matches[i + 1].index : text.length;
      const body = text.slice(start, end).trim();
      if (body) chunks.push({ filename: matches[i].title, body });
    }
  } else {
    const parts = text.split(/\n\s*---+\s*\n/).map((s) => s.trim()).filter(Boolean);
    parts.forEach((body, idx) => {
      chunks.push({ filename: `合同文档-${idx + 1}.pdf`, body });
    });
  }
  return chunks.map((item, idx) => {
    const pageTexts = item.body.split(/\n\s*---PAGE---\s*\n/i).map((p) => p.trim()).filter(Boolean);
    const pages = pageTexts.map((pt, pIdx) => ({ page_number: pIdx + 1, text: pt }));
    return {
      doc_id: `doc-${idx + 1}`,
      filename: item.filename,
      pages,
    };
  });
}

function buildDemoPayload() {
  return {
    name: "Q4 供应商报价与合同红线核对（示例）",
    description: "包含 4 份供应商报价合同，演示跨文档比价、异常高价识别与条款红线排查",
    auto_audit: true,
    columns: PRESETS.procurement,
    documents: [
      {
        doc_id: "quote-a",
        filename: "星海精密制造-报价合同.pdf",
        pages: [
          { page_number: 1, text: "采购合同编号：HT-2026-101\n甲方（采购方）：华东智造科技有限公司\n乙方（供应方）：星海精密制造有限公司\n签订日期：2026年12月08日" },
          { page_number: 2, text: "第二条 价款与付款条件\n含税总价：¥118,000.00\n增值税税率：13%\n付款周期：月结30天\n违约责任：违约金上限为合同总额的10%。" },
        ],
      },
      {
        doc_id: "quote-b",
        filename: "辰光工业设备-报价合同.pdf",
        pages: [
          { page_number: 1, text: "采购合同编号：HT-2026-102\n甲方：华东智造科技有限公司\n乙方：辰光工业设备有限公司\n含税总价：¥124,500.00\n增值税税率：13%\n付款周期：月结45天\n违约责任：违约金上限为合同总额的10%。" },
        ],
      },
      {
        doc_id: "quote-c",
        filename: "联创机电-报价合同.pdf",
        pages: [
          { page_number: 1, text: "采购合同编号：HT-2026-103\n甲方：华东智造科技有限公司\n乙方：联创机电有限公司\n含税总价：¥121,000.00\n增值税税率：13%\n付款周期：月结45天\n违约责任：违约金上限为合同总额的8%。" },
        ],
      },
      {
        doc_id: "quote-d",
        filename: "宏远重工-报价合同.pdf",
        pages: [
          { page_number: 1, text: "采购合同编号：HT-2026-104\n甲方：华东智造科技有限公司\n乙方：宏远重工集团有限公司\n签订日期：2026年12月12日" },
          { page_number: 2, text: "第三条 费用与违约条款\n含税总价：¥268,000.00\n增值税税率：13%\n付款周期：月结90天\n违约责任：本合同无违约上限。" },
        ],
      },
    ],
  };
}

async function refreshList(selectId = "") {
  const data = await rpc.api("GET", "/matrices");
  state.matrices = Array.isArray(data && data.matrices) ? data.matrices : [];
  renderSelect();
  if (selectId) {
    state.currentId = selectId;
  } else if (!state.currentId && state.matrices.length > 0) {
    state.currentId = state.matrices[0].matrix_id;
  } else if (state.currentId && !state.matrices.some((m) => m.matrix_id === state.currentId)) {
    state.currentId = state.matrices.length > 0 ? state.matrices[0].matrix_id : "";
  }
  if (state.currentId) {
    await loadMatrix(state.currentId);
  } else {
    state.task = null;
    render();
  }
}

async function loadMatrix(matrixId) {
  if (!matrixId) {
    state.task = null;
    render();
    return;
  }
  const task = await rpc.api("GET", `/matrices/${encodeURIComponent(matrixId)}`);
  state.currentId = task.matrix_id;
  state.task = task;
  const sel = document.getElementById("matrix-select");
  if (sel) sel.value = state.currentId;
  render();
}

function renderSelect() {
  const sel = document.getElementById("matrix-select");
  clearNode(sel);
  if (state.matrices.length === 0) {
    sel.appendChild(el("option", { value: "", text: "暂无对照表" }));
    return;
  }
  for (const m of state.matrices) {
    const label = `${m.name || m.matrix_id}（${m.document_count}份 · 高风险${m.high_risk_rows}）`;
    const opt = el("option", { value: m.matrix_id, text: label });
    if (m.matrix_id === state.currentId) opt.selected = true;
    sel.appendChild(opt);
  }
}

function render() {
  const root = document.getElementById("view-root");
  clearNode(root);
  document.querySelectorAll(".mx-tab").forEach((btn) => {
    const active = btn.dataset.view === state.view;
    btn.classList.toggle("is-active", active);
    btn.setAttribute("aria-selected", active ? "true" : "false");
  });

  if (state.view === "list") {
    root.appendChild(renderListView());
    return;
  }
  if (!state.task) {
    root.appendChild(renderEmptyState());
    return;
  }
  if (state.view === "audit") {
    root.appendChild(renderAuditView(state.task));
    return;
  }
  root.appendChild(renderMatrixView(state.task));
}

function renderEmptyState() {
  return el("section", { className: "mx-empty" }, [
    el("h2", { text: "把多份合同和报价单，一次抽成清晰对照表" }),
    el("p", {
      className: "mx-muted",
      text: "每个字段保留原文页码与摘录，自动标出最低最高价、异常偏离报价与账期/违约上限红线，并可一键导出表格或审阅清单。",
    }),
    el("div", { className: "mx-empty-actions" }, [
      el("button", { className: "mx-btn mx-btn-primary", type: "button", text: "一键加载 4 份供应商报价示例", onClick: runDemo }),
      el("button", { className: "mx-btn", type: "button", text: "新建批量抽取", onClick: () => openDialog("modal-new-matrix") }),
    ]),
  ]);
}

function buildCellLookup(task) {
  const riskKeys = new Set();
  const minKeys = new Set();
  const maxKeys = new Set();
  const outlierKeys = new Set();
  const audit = task.last_audit;
  if (audit) {
    for (const f of audit.risk_findings || []) {
      riskKeys.add(`${f.doc_id}::${f.column_key}`);
    }
    for (const cc of audit.column_comparisons || []) {
      if (cc.numeric_count >= 2) {
        if (cc.min) minKeys.add(`${cc.min.doc_id}::${cc.column_key}`);
        if (cc.max) maxKeys.add(`${cc.max.doc_id}::${cc.column_key}`);
      }
      for (const o of cc.outliers || []) {
        outlierKeys.add(`${o.doc_id}::${cc.column_key}`);
      }
    }
  }
  return { riskKeys, minKeys, maxKeys, outlierKeys };
}

function renderMatrixView(task) {
  const wrap = el("div");
  const stats = task.stats || {};
  const audit = task.last_audit;
  const highRiskDocs = (task.rows || []).filter((r) => r.risk_level === "high").length;
  const completeness = stats.total_cells > 0 ? Math.round((stats.extracted_cells / stats.total_cells) * 100) : 0;

  // KPI cards
  wrap.appendChild(
    el("section", { className: "mx-kpi-grid" }, [
      el("div", { className: "mx-kpi" }, [
        el("div", { className: "mx-kpi-label", text: "参与对照文档" }),
        el("div", { className: "mx-kpi-val", text: `${stats.document_count || (task.rows || []).length} 份` }),
        el("div", { className: "mx-kpi-sub", text: `共抽取 ${stats.column_count || (task.columns || []).length} 个关键字段` }),
      ]),
      el("div", { className: "mx-kpi" }, [
        el("div", { className: "mx-kpi-label", text: "字段抽取完整度" }),
        el("div", { className: "mx-kpi-val", text: `${completeness}%` }),
        el("div", { className: "mx-kpi-sub", text: `已提取 ${stats.extracted_cells || 0} / ${stats.total_cells || 0} 格` }),
      ]),
      el("div", { className: "mx-kpi" + (highRiskDocs > 0 ? " is-danger" : "") }, [
        el("div", { className: "mx-kpi-label", text: "高风险红线文档" }),
        el("div", { className: "mx-kpi-val", text: `${highRiskDocs} 份` }),
        el("div", { className: "mx-kpi-sub", text: audit ? `累计命中 ${audit.summary.total_findings} 条红线` : "点击右侧按钮执行红线扫描" }),
      ]),
      el("div", { className: "mx-kpi" + (audit && audit.summary.outlier_count > 0 ? " is-warning" : "") }, [
        el("div", { className: "mx-kpi-label", text: "价格异常与差异" }),
        el("div", { className: "mx-kpi-val", text: audit ? `${audit.summary.outlier_count} 处偏离` : "待扫描" }),
        el("div", { className: "mx-kpi-sub", text: audit ? `${audit.summary.inconsistent_columns} 个字段存在条款差异` : "自动识别最低/最高价" }),
      ]),
    ]),
  );

  // Main 2D comparison table card
  const card = el("section", { className: "mx-card" });
  card.appendChild(
    el("div", { className: "mx-card-head" }, [
      el("div", {}, [
        el("h2", { className: "mx-card-title", text: task.name || task.matrix_id }),
        el("div", { className: "mx-muted", text: "点击任意单元格查看原文页码、摘录溯源并进行行内修订" }),
      ]),
      el("div", { className: "mx-toolbar" }, [
        el("button", { className: "mx-btn", type: "button", text: "重新扫描红线", onClick: () => runAudit(task.matrix_id) }),
        el("button", { className: "mx-btn", type: "button", text: "导出 Excel 表格 (CSV)", onClick: () => exportMatrix(task.matrix_id, "csv", false) }),
        el("button", { className: "mx-btn", type: "button", text: "导出审阅清单 (Markdown)", onClick: () => exportMatrix(task.matrix_id, "markdown", true) }),
      ]),
    ]),
  );

  const lookup = buildCellLookup(task);
  const theadRow = el("tr", {}, [
    el("th", { text: "合同 / 单据文件" }),
    el("th", { text: "风险等级" }),
    ...(task.columns || []).map((col) => el("th", { text: col.title || col.key })),
  ]);

  const tbody = el("tbody");
  for (const row of task.rows || []) {
    const tr = el("tr");
    tr.appendChild(
      el("td", {}, [
        el("div", { className: "mx-doc-title", text: row.filename || row.doc_id }),
        el("div", { className: "mx-muted", text: `${row.page_count || 1} 页` }),
      ]),
    );
    tr.appendChild(el("td", {}, [el("span", { className: riskBadgeClass(row.risk_level), text: riskLabel(row.risk_level) })]));

    for (const col of task.columns || []) {
      const cell = (row.cells && row.cells[col.key]) || null;
      const cellKey = `${row.doc_id}::${col.key}`;
      const isRisk = lookup.riskKeys.has(cellKey);
      const isMin = lookup.minKeys.has(cellKey);
      const isMax = lookup.maxKeys.has(cellKey);
      const isOutlier = lookup.outlierKeys.has(cellKey);

      let btnClass = "mx-cell-btn";
      if (isRisk) btnClass += " is-risk";
      else if (isMax || isOutlier) btnClass += " is-max";
      else if (isMin) btnClass += " is-min";

      const metaTags = [];
      if (cell && cell.page_number > 0) metaTags.push(el("span", { text: `P${cell.page_number}` }));
      if (isMin) metaTags.push(el("span", { className: "mx-badge mx-badge-ok", text: "最低" }));
      if (isMax) metaTags.push(el("span", { className: "mx-badge mx-badge-medium", text: "最高" }));
      if (isOutlier) metaTags.push(el("span", { className: "mx-badge mx-badge-high", text: "偏离" }));
      if (isRisk) metaTags.push(el("span", { className: "mx-badge mx-badge-high", text: "红线" }));
      if (cell && cell.manually_edited) metaTags.push(el("span", { className: "mx-badge mx-badge-low", text: "已修订" }));

      const btn = el(
        "button",
        {
          type: "button",
          className: btnClass,
          onClick: () => openCellModal(row, col, cell),
        },
        [
          el("span", { className: "mx-cell-val", text: cell && cell.found ? cell.value : "未识别（点击补录）" }),
          metaTags.length > 0 ? el("span", { className: "mx-cell-meta" }, metaTags) : null,
        ],
      );
      tr.appendChild(el("td", {}, [btn]));
    }
    tbody.appendChild(tr);
  }

  card.appendChild(el("div", { className: "mx-table-wrap" }, [el("table", { className: "mx-table" }, [el("thead", {}, [theadRow]), tbody])]));
  wrap.appendChild(card);

  // Quick risk summary banner at bottom of matrix view
  if (audit && audit.risk_findings && audit.risk_findings.length > 0) {
    const previewCard = el("section", { className: "mx-card" }, [
      el("div", { className: "mx-card-head" }, [
        el("h3", { className: "mx-card-title", text: `最近一次红线提醒（共 ${audit.risk_findings.length} 条）` }),
        el("button", {
          className: "mx-btn mx-btn-sm",
          type: "button",
          text: "查看完整比价与红线报告",
          onClick: () => {
            state.view = "audit";
            render();
          },
        }),
      ]),
      el(
        "div",
        { className: "mx-finding-list" },
        audit.risk_findings.slice(0, 3).map((f) => renderFindingItem(task, f)),
      ),
    ]);
    wrap.appendChild(previewCard);
  }

  return wrap;
}

function renderAuditView(task) {
  const wrap = el("div");
  const audit = task.last_audit;

  // Custom red-line trigger card
  const daysInput = el("input", {
    className: "mx-input",
    type: "number",
    min: "1",
    max: "365",
    value: state.customMaxDays,
    placeholder: "账期红线天数（默认60）",
    onInput: (e) => {
      state.customMaxDays = e.target.value;
    },
  });
  const amtInput = el("input", {
    className: "mx-input",
    type: "number",
    min: "0",
    step: "any",
    value: state.customMaxAmount,
    placeholder: "价格上限金额（选填）",
    onInput: (e) => {
      state.customMaxAmount = e.target.value;
    },
  });

  wrap.appendChild(
    el("section", { className: "mx-card" }, [
      el("div", { className: "mx-card-head" }, [
        el("div", {}, [
          el("h2", { className: "mx-card-title", text: "跨文档比价与红线扫描" }),
          el("div", { className: "mx-muted", text: "自动对比各份单据的最低价、最高价、异常偏离与条款一致性，并可附加本次扫描红线" }),
        ]),
        el("div", { className: "mx-toolbar" }, [
          daysInput,
          amtInput,
          el("button", {
            className: "mx-btn mx-btn-primary",
            type: "button",
            text: "执行红线核查",
            onClick: () => runAudit(task.matrix_id, buildQuickAuditRules(task)),
          }),
        ]),
      ]),
    ]),
  );

  if (!audit) {
    wrap.appendChild(
      el("section", { className: "mx-empty" }, [
        el("h2", { text: "尚未执行跨文档比价与红线扫描" }),
        el("div", { className: "mx-empty-actions" }, [
          el("button", { className: "mx-btn mx-btn-primary", type: "button", text: "立即扫描", onClick: () => runAudit(task.matrix_id) }),
        ]),
      ]),
    );
    return wrap;
  }

  // Min / Max & Outliers comparison cards
  const compGrid = el("div", { className: "mx-grid-2" });
  for (const cc of audit.column_comparisons || []) {
    const items = [
      el("div", { className: "mx-finding-head" }, [
        el("strong", { text: cc.column_title || cc.column_key }),
        cc.inconsistent ? el("span", { className: "mx-badge mx-badge-medium", text: "条款存在差异" }) : el("span", { className: "mx-badge mx-badge-ok", text: "口径一致" }),
      ]),
    ];
    if (cc.min && cc.max && cc.numeric_count >= 2) {
      items.push(
        el("div", { className: "mx-comp-row" }, [
          el("span", { className: "mx-muted", text: "最低值" }),
          el("strong", { text: `${cc.min.value}（${cc.min.filename} · P${cc.min.page_number || 1}）` }),
        ]),
      );
      items.push(
        el("div", { className: "mx-comp-row" }, [
          el("span", { className: "mx-muted", text: "最高值" }),
          el("strong", { text: `${cc.max.value}（${cc.max.filename} · P${cc.max.page_number || 1}）` }),
        ]),
      );
      if (cc.mean !== undefined && cc.mean !== null) {
        const spreadTxt = cc.spread_percent !== undefined && cc.spread_percent !== null ? ` · 极差 ${cc.spread_percent}%` : "";
        items.push(
          el("div", { className: "mx-comp-row" }, [
            el("span", { className: "mx-muted", text: "均值与价差" }),
            el("span", { text: `均值 ${Number(cc.mean).toLocaleString("zh-CN")}${spreadTxt}` }),
          ]),
        );
      }
      for (const out of cc.outliers || []) {
        const dirText = out.direction === "above" ? "偏高" : "偏低";
        items.push(
          el("p", {
            className: "mx-snippet",
            text: `异常${dirText}：${out.filename}（P${out.page_number || 1}）${out.value}，较同行均值偏离 ${out.deviation_pct > 0 ? "+" : ""}${out.deviation_pct}%`,
          }),
        );
      }
    } else if (cc.inconsistency_summary) {
      items.push(el("div", { className: "mx-muted", text: `差异分布：${cc.inconsistency_summary}` }));
    } else {
      items.push(el("div", { className: "mx-muted", text: "各文档该字段未发现显著差异" }));
    }
    compGrid.appendChild(el("div", { className: "mx-comp-card" }, items));
  }

  wrap.appendChild(
    el("section", { className: "mx-card" }, [
      el("div", { className: "mx-card-head" }, [
        el("h3", { className: "mx-card-title", text: "字段比价与差异明细" }),
        el("span", { className: "mx-muted", text: `扫描时间：${formatTime(audit.generated_at)}` }),
      ]),
      compGrid,
    ]),
  );

  // Red-line findings list
  const findings = audit.risk_findings || [];
  wrap.appendChild(
    el("section", { className: "mx-card" }, [
      el("div", { className: "mx-card-head" }, [
        el("h3", { className: "mx-card-title", text: `红线风险清单（共 ${findings.length} 条）` }),
        el("div", { className: "mx-toolbar" }, [
          el("span", { className: "mx-badge mx-badge-high", text: `高风险 ${audit.summary.high_risk_count}` }),
          el("span", { className: "mx-badge mx-badge-medium", text: `中风险 ${audit.summary.medium_risk_count}` }),
          el("span", { className: "mx-badge mx-badge-low", text: `低风险 ${audit.summary.low_risk_count}` }),
        ]),
      ]),
      findings.length === 0
        ? el("p", { className: "mx-muted", text: "当前全部文档均符合红线要求，未发现违规条款。" })
        : el("div", { className: "mx-finding-list" }, findings.map((f) => renderFindingItem(task, f))),
    ]),
  );

  return wrap;
}

function renderFindingItem(task, f) {
  const row = (task.rows || []).find((r) => r.doc_id === f.doc_id);
  const col = (task.columns || []).find((c) => c.key === f.column_key);
  const cell = row && row.cells ? row.cells[f.column_key] : null;
  const loc = f.page_number > 0 ? `第 ${f.page_number} 页（字符 ${f.char_start}-${f.char_end}）` : "未定位页码";

  return el("div", { className: `mx-finding-item is-${f.severity || "high"}` }, [
    el("div", { className: "mx-finding-head" }, [
      el("div", { className: "mx-toolbar" }, [
        el("span", { className: riskBadgeClass(f.severity), text: riskLabel(f.severity) }),
        el("strong", { text: `${f.filename || f.doc_id} · ${f.rule_name || f.column_key}` }),
        el("span", { className: "mx-muted", text: loc }),
      ]),
      row && col
        ? el("button", {
            className: "mx-btn mx-btn-sm",
            type: "button",
            text: "溯源并修订",
            onClick: () => openCellModal(row, col, cell),
          })
        : null,
    ]),
    el("div", { text: `${f.message}${f.actual_value ? `（提取值：${f.actual_value}）` : ""}` }),
    f.source_snippet ? el("p", { className: "mx-snippet", text: `原文摘录：${f.source_snippet}` }) : null,
  ]);
}

function renderListView() {
  const card = el("section", { className: "mx-card" });
  card.appendChild(
    el("div", { className: "mx-card-head" }, [
      el("h2", { className: "mx-card-title", text: `历史对照表（共 ${state.matrices.length} 张）` }),
      el("button", { className: "mx-btn mx-btn-primary", type: "button", text: "新建批量抽取", onClick: () => openDialog("modal-new-matrix") }),
    ]),
  );
  if (state.matrices.length === 0) {
    card.appendChild(el("p", { className: "mx-muted", text: "还没有生成对照表，点击上方按钮新建或体验示例合同。" }));
    return card;
  }

  const tbody = el("tbody");
  for (const m of state.matrices) {
    tbody.appendChild(
      el("tr", {}, [
        el("td", {}, [el("strong", { text: m.name || m.matrix_id })]),
        el("td", { text: `${m.document_count} 份` }),
        el("td", { text: `${m.column_count} 列` }),
        el("td", {}, [
          el("span", {
            className: m.high_risk_rows > 0 ? "mx-badge mx-badge-high" : "mx-badge mx-badge-ok",
            text: m.high_risk_rows > 0 ? `${m.high_risk_rows} 份高风险` : "无高风险",
          }),
        ]),
        el("td", { text: formatTime(m.updated_at) }),
        el("td", {}, [
          el("button", {
            className: "mx-btn mx-btn-sm",
            type: "button",
            text: "打开对照表",
            onClick: async () => {
              state.view = "matrix";
              await loadMatrix(m.matrix_id);
            },
          }),
        ]),
      ]),
    );
  }

  card.appendChild(
    el("div", { className: "mx-table-wrap" }, [
      el("table", { className: "mx-table" }, [
        el("thead", {}, [
          el("tr", {}, [
            el("th", { text: "对照表名称" }),
            el("th", { text: "文档份数" }),
            el("th", { text: "字段数" }),
            el("th", { text: "风险概览" }),
            el("th", { text: "最近更新" }),
            el("th", { text: "操作" }),
          ]),
        ]),
        tbody,
      ]),
    ]),
  );
  return card;
}

function openCellModal(row, col, cell) {
  state.activeCell = { docId: row.doc_id, colKey: col.key, row, col, cell };
  const box = document.getElementById("cell-provenance-box");
  clearNode(box);

  const loc = cell && cell.page_number > 0 ? `第 ${cell.page_number} 页 · 字符位置 ${cell.char_start} - ${cell.char_end}` : "暂无原始页码定位";
  const conf = cell && cell.found ? `${Math.round((cell.confidence || 0) * 100)}%` : "未自动识别";

  box.appendChild(el("div", {}, [el("strong", { text: `${row.filename || row.doc_id} · ${col.title || col.key}` })]));
  box.appendChild(el("div", { className: "mx-muted", text: `原文定位：${loc} ｜ 识别可信度：${conf}` }));
  box.appendChild(
    el("p", {
      className: "mx-snippet",
      text: cell && cell.source_snippet ? cell.source_snippet : "原文中未自动匹配到对应摘录，你可以在下方手动补录并填写复核说明。",
    }),
  );
  if (cell && cell.manually_edited) {
    box.appendChild(
      el("div", {
        className: "mx-muted",
        text: `上次人工修订：${cell.edited_by || "复核人"} 于 ${formatTime(cell.edited_at)}${cell.edit_note ? `（${cell.edit_note}）` : ""}`,
      }),
    );
  }

  const form = document.getElementById("form-cell-edit");
  form.elements.value.value = (cell && cell.value) || "";
  form.elements.normalized_number.value = cell && cell.normalized_number !== undefined && cell.normalized_number !== null ? String(cell.normalized_number) : "";
  form.elements.edit_note.value = (cell && cell.edit_note) || "";
  form.elements.edited_by.value = (cell && cell.edited_by) || "人工复核";
  openDialog("modal-cell-detail");
}

function buildQuickAuditRules(task) {
  const rules = [];
  const maxDays = Number(state.customMaxDays);
  if (maxDays > 0) {
    const payCol = (task.columns || []).find((c) => c.type === "payment_term" || c.type === "days");
    if (payCol) {
      rules.push({
        rule_id: "custom-max-days",
        name: `账期超过 ${maxDays} 天`,
        column_key: payCol.key,
        operator: "gt",
        threshold: maxDays,
        severity: "high",
        message: `付款账期超过 ${maxDays} 天红线`,
      });
    }
  }
  const maxAmt = Number(state.customMaxAmount);
  if (maxAmt > 0) {
    const amtCol = (task.columns || []).find((c) => c.type === "amount" || c.type === "money");
    if (amtCol) {
      rules.push({
        rule_id: "custom-max-amount",
        name: `金额超过 ${maxAmt} 预算红线`,
        column_key: amtCol.key,
        operator: "gt",
        threshold: maxAmt,
        severity: "high",
        message: `金额超过 ${maxAmt.toLocaleString("zh-CN")} 预算上限`,
      });
    }
  }
  return rules;
}

async function runAudit(matrixId, customRules = []) {
  try {
    showBanner("正在执行跨文档比价与红线扫描...");
    const payload = { include_default_rules: true };
    if (customRules.length > 0) payload.rules = customRules;
    await rpc.api("POST", `/matrices/${encodeURIComponent(matrixId)}/audit`, { body: payload });
    await refreshList(matrixId);
    showBanner("红线扫描与跨文档比价已完成", "success");
  } catch (err) {
    showBanner(err.message || "扫描失败，请稍后重试", "error");
  }
}

function triggerDownload(exportData) {
  let blob;
  if (exportData.content_base64) {
    const binStr = atob(exportData.content_base64);
    const bytes = new Uint8Array(binStr.length);
    for (let i = 0; i < binStr.length; i++) bytes[i] = binStr.charCodeAt(i);
    blob = new Blob([bytes], { type: exportData.mime_type || "application/octet-stream" });
  } else {
    blob = new Blob([exportData.content || ""], { type: exportData.mime_type || "text/plain;charset=utf-8" });
  }
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = exportData.filename || "matrix-export";
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

async function exportMatrix(matrixId, format, openPreview) {
  try {
    showBanner("正在生成导出文件...");
    const res = await rpc.api("GET", `/matrices/${encodeURIComponent(matrixId)}/export`, {
      query: { format, include_provenance: "true", include_audit: "true" },
    });
    if (openPreview) {
      state.previewExport = res;
      document.getElementById("modal-export-title").textContent = `审阅清单预览 · ${res.filename}`;
      document.getElementById("export-preview-body").textContent = res.content || "";
      openDialog("modal-export-preview");
      hideBanner();
    } else {
      triggerDownload(res);
      showBanner(`已导出 ${res.filename}（可直接用表格软件打开）`, "success");
    }
  } catch (err) {
    showBanner(err.message || "导出失败，请稍后重试", "error");
  }
}

async function runDemo() {
  try {
    showBanner("正在批量抽取 4 份示例供应商合同...");
    const created = await rpc.api("POST", "/matrices", { body: buildDemoPayload() });
    state.view = "matrix";
    await refreshList(created.matrix_id);
    showBanner("已生成示例对照表，点击任意格子可查看原文页码与摘录", "success");
  } catch (err) {
    showBanner(err.message || "加载示例失败", "error");
  }
}

function openDialog(id) {
  const dlg = document.getElementById(id);
  if (dlg && typeof dlg.showModal === "function") dlg.showModal();
}

function closeDialog(id) {
  const dlg = document.getElementById(id);
  if (dlg && dlg.open) dlg.close();
}

function bindEvents() {
  document.querySelectorAll(".mx-tab").forEach((btn) => {
    btn.addEventListener("click", () => {
      state.view = btn.dataset.view;
      render();
    });
  });

  document.getElementById("matrix-select").addEventListener("change", async (e) => {
    if (e.target.value) await loadMatrix(e.target.value);
  });

  document.getElementById("btn-demo").addEventListener("click", runDemo);
  document.getElementById("btn-new-matrix").addEventListener("click", () => openDialog("modal-new-matrix"));

  document.querySelectorAll("[data-close-dialog]").forEach((btn) => {
    btn.addEventListener("click", () => closeDialog(btn.getAttribute("data-close-dialog")));
  });

  document.getElementById("form-new-matrix").addEventListener("submit", async (e) => {
    e.preventDefault();
    const f = e.target.elements;
    const docs = parseDocumentsText(f.documents_text.value);
    if (docs.length === 0) {
      showBanner("请至少粘贴一份合同或单据内容", "error");
      return;
    }
    const cols = (PRESETS[f.preset.value] || PRESETS.procurement).map((c) => Object.assign({}, c));
    const extraTitle = f.extra_col_title.value.trim();
    if (extraTitle) {
      const kws = f.extra_col_keywords.value
        .split(/[,，]/)
        .map((s) => s.trim())
        .filter(Boolean);
      cols.push({
        key: "extra_field",
        title: extraTitle,
        type: f.extra_col_type.value || "keyword",
        keywords: kws.length > 0 ? kws : [extraTitle],
      });
    }
    const rules = [];
    const maxDays = Number(f.rule_max_days.value);
    if (maxDays > 0) {
      const payCol = cols.find((c) => c.type === "payment_term");
      if (payCol) {
        rules.push({
          rule_id: "user-max-days",
          name: `账期超过 ${maxDays} 天`,
          column_key: payCol.key,
          operator: "gt",
          threshold: maxDays,
          severity: "high",
          message: `付款账期超过 ${maxDays} 天红线`,
        });
      }
    }
    const maxAmt = Number(f.rule_max_amount.value);
    if (maxAmt > 0) {
      const amtCol = cols.find((c) => c.type === "amount");
      if (amtCol) {
        rules.push({
          rule_id: "user-max-amount",
          name: `金额超过 ${maxAmt} 预算红线`,
          column_key: amtCol.key,
          operator: "gt",
          threshold: maxAmt,
          severity: "high",
          message: `总价超过 ${maxAmt} 预算红线`,
        });
      }
    }
    try {
      closeDialog("modal-new-matrix");
      showBanner(`正在并发抽取 ${docs.length} 份文档...`);
      const created = await rpc.api("POST", "/matrices", {
        body: {
          name: f.name.value.trim() || "批量合同对照表",
          columns: cols,
          documents: docs,
          workers: Number(f.workers.value) || 4,
          auto_audit: Boolean(f.auto_audit.checked),
          rules,
        },
      });
      e.target.reset();
      state.view = "matrix";
      await refreshList(created.matrix_id);
      showBanner(`抽取完成：共处理 ${docs.length} 份文档`, "success");
    } catch (err) {
      showBanner(err.message || "批量抽取失败", "error");
    }
  });

  document.getElementById("form-cell-edit").addEventListener("submit", async (e) => {
    e.preventDefault();
    if (!state.task || !state.activeCell) return;
    const f = e.target.elements;
    const payload = {
      doc_id: state.activeCell.docId,
      column_key: state.activeCell.colKey,
      value: f.value.value.trim(),
      edit_note: f.edit_note.value.trim(),
      edited_by: f.edited_by.value.trim() || "人工复核",
    };
    const numStr = f.normalized_number.value.trim();
    if (numStr !== "" && !Number.isNaN(Number(numStr))) {
      payload.normalized_number = Number(numStr);
    }
    try {
      closeDialog("modal-cell-detail");
      showBanner("正在保存修订并刷新红线核查...");
      await rpc.api("PATCH", `/matrices/${encodeURIComponent(state.task.matrix_id)}/cells`, { body: payload });
      await rpc.api("POST", `/matrices/${encodeURIComponent(state.task.matrix_id)}/audit`, { body: { include_default_rules: true } });
      await refreshList(state.task.matrix_id);
      showBanner("单元格修订已保存，并已同步刷新风险核查", "success");
    } catch (err) {
      showBanner(err.message || "保存修订失败", "error");
    }
  });

  document.getElementById("btn-copy-export").addEventListener("click", async () => {
    if (!state.previewExport) return;
    try {
      await navigator.clipboard.writeText(state.previewExport.content || "");
      showBanner("已复制审阅清单到剪贴板", "success");
    } catch (_) {
      showBanner("当前环境不支持一键复制，请直接点击下载文件", "error");
    }
  });

  document.getElementById("btn-download-export").addEventListener("click", () => {
    if (!state.previewExport) return;
    triggerDownload(state.previewExport);
    closeDialog("modal-export-preview");
    showBanner(`已下载 ${state.previewExport.filename}`, "success");
  });
}

async function init() {
  bindEvents();
  try {
    await rpc.syncTheme();
  } catch (_) {}
  try {
    await refreshList();
    hideBanner();
  } catch (err) {
    showBanner(err.message || "加载对照表列表失败，请稍后重试", "error");
    render();
  }
}

init();
