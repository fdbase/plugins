import { HostRPCClient } from "./rpc.js";

const rpc = new HostRPCClient();

const ADAPTER_LABELS = {
  kingdee_k3cloud: "金蝶云星空",
  yonyou_yonsuite: "用友 YonSuite/U8",
  postgres_readonly: "PostgreSQL 只读视图",
  mysql_csv_bridge: "MySQL/CSV 桥接",
  structured_payload: "结构化直灌",
};

const ENTITY_LABELS = {
  customers: "客户档案",
  products: "商品与 SKU",
  inventory: "库存结存",
  orders: "销售/采购订单",
  receivables: "应收账款",
  invoices: "发票与回款",
};

const state = {
  tab: "connections",
  connections: [],
  runs: [],
  records: [],
  summary: { connections_total: 0, runs_total: 0, records_total: 0, conflicts_open: 0 },
  filterConnKind: "",
  filterRunConn: "",
  filterConflict: "",
  filterRecEntity: "",
  filterRecQ: "",
};

const el = (id) => document.getElementById(id);

function clearNode(node) {
  while (node.firstChild) node.removeChild(node.firstChild);
}

function make(tag, cls, text) {
  const n = document.createElement(tag);
  if (cls) n.className = cls;
  if (text !== undefined && text !== null) n.textContent = String(text);
  return n;
}

function showBanner(msg, kind = "") {
  const b = el("status-banner");
  b.className = "erp-banner";
  if (kind === "error") b.classList.add("is-error");
  if (kind === "success") b.classList.add("is-success");
  b.textContent = msg;
}

function hideBanner() {
  el("status-banner").className = "erp-banner is-hidden";
}

function formatCents(cents) {
  const n = Number(cents || 0);
  const neg = n < 0;
  const abs = Math.abs(Math.trunc(n));
  const yuan = Math.floor(abs / 100);
  const fen = String(abs % 100).padStart(2, "0");
  return `${neg ? "-" : ""}${yuan}.${fen}`;
}

function formatTime(iso) {
  if (!iso) return "尚未执行";
  try {
    return new Date(iso).toLocaleString("zh-CN", { hour12: false });
  } catch (_) {
    return String(iso);
  }
}

function switchTab(name) {
  state.tab = name;
  document.querySelectorAll(".erp-tab").forEach((btn) => {
    btn.classList.toggle("is-active", btn.dataset.tab === name);
  });
  ["connections", "runs", "records"].forEach((t) => {
    el(`panel-${t}`).classList.toggle("is-hidden", t !== name);
  });
}

function renderKPIs() {
  el("kpi-conns").textContent = String(state.summary.connections_total || 0);
  el("kpi-runs").textContent = String(state.summary.runs_total || 0);
  el("kpi-records").textContent = String(state.summary.records_total || 0);
  el("kpi-conflicts").textContent = String(state.summary.conflicts_open || 0);
}

function renderConnSelectors() {
  const runFilter = el("filter-run-conn");
  const syncSelect = el("sync-conn-select");
  const prevRun = runFilter.value;
  const prevSync = syncSelect.value;

  clearNode(runFilter);
  runFilter.appendChild(make("option", "", "全部数据源"));
  runFilter.firstChild.value = "";

  clearNode(syncSelect);
  for (const c of state.connections) {
    const o1 = make("option", "", `${c.name} (${ADAPTER_LABELS[c.adapter_kind] || c.adapter_kind})`);
    o1.value = c.connection_id;
    runFilter.appendChild(o1);

    const o2 = make("option", "", `${c.name} (${ADAPTER_LABELS[c.adapter_kind] || c.adapter_kind})`);
    o2.value = c.connection_id;
    syncSelect.appendChild(o2);
  }
  runFilter.value = prevRun;
  if (prevSync && state.connections.some((c) => c.connection_id === prevSync)) {
    syncSelect.value = prevSync;
  }
}

function renderConnections() {
  const wrap = el("connections-list");
  clearNode(wrap);
  const filtered = state.connections.filter((c) => !state.filterConnKind || c.adapter_kind === state.filterConnKind);
  if (filtered.length === 0) {
    wrap.appendChild(make("div", "erp-empty", "暂无数据源连接，请点击右上角「新增数据源」接入金蝶、用友或只读数据库。"));
    return;
  }

  for (const c of filtered) {
    const card = make("article", "erp-row-card");
    const main = make("div", "erp-row-main");

    const head = make("div", "erp-row-head");
    head.appendChild(make("span", "erp-row-title", c.name));
    head.appendChild(make("span", "erp-badge erp-badge-accent", ADAPTER_LABELS[c.adapter_kind] || c.adapter_kind));
    head.appendChild(make("span", "erp-badge", `默认实体：${ENTITY_LABELS[c.default_entity] || c.default_entity}`));
    const testCls = c.last_test_status === "ok" ? "erp-badge erp-badge-ok" : c.last_test_status === "failed" ? "erp-badge erp-badge-danger" : "erp-badge";
    const testText = c.last_test_status === "ok" ? "连通正常" : c.last_test_status === "failed" ? "测试失败" : "待测试";
    head.appendChild(make("span", testCls, testText));
    if (c.has_secret) {
      head.appendChild(make("span", "erp-badge", `凭据：${c.secret_mask || "已配置"}`));
    }
    main.appendChild(head);

    const meta = make("div", "erp-row-meta");
    if (c.endpoint_url) meta.appendChild(make("span", "", `地址：${c.endpoint_url}`));
    if (c.database_label) meta.appendChild(make("span", "", `库名：${c.database_label}`));
    if (c.source_view_or_form) meta.appendChild(make("span", "", `对象/视图：${c.source_view_or_form}`));
    meta.appendChild(make("span", "", `游标字段：${c.cursor_field}`));
    const cursors = c.cursors || [];
    if (cursors.length > 0) {
      const curText = cursors.map((x) => `${ENTITY_LABELS[x.entity_type] || x.entity_type}=${x.last_cursor || "起点"}(${x.records_total}条)`).join("；");
      meta.appendChild(make("span", "", `水位线：${curText}`));
    }
    main.appendChild(meta);

    if (c.last_test_message) {
      main.appendChild(make("div", "erp-row-meta", `最近测试：${c.last_test_message}（${formatTime(c.last_tested_at)}）`));
    }
    card.appendChild(main);

    const actions = make("div", "erp-row-actions");
    const btnTest = make("button", "erp-btn erp-btn-sm", "连通测试");
    btnTest.type = "button";
    btnTest.addEventListener("click", () => handleTestConnection(c.connection_id));
    actions.appendChild(btnTest);

    const btnDry = make("button", "erp-btn erp-btn-sm", "试跑预览");
    btnDry.type = "button";
    btnDry.addEventListener("click", () => openSyncDialog(c.connection_id, c.default_entity, true));
    actions.appendChild(btnDry);

    const btnSync = make("button", "erp-btn erp-btn-primary erp-btn-sm", "正式同步");
    btnSync.type = "button";
    btnSync.addEventListener("click", () => openSyncDialog(c.connection_id, c.default_entity, false));
    actions.appendChild(btnSync);

    const btnDel = make("button", "erp-btn erp-btn-danger erp-btn-sm", "删除");
    btnDel.type = "button";
    btnDel.addEventListener("click", () => handleDeleteConnection(c.connection_id, c.name));
    actions.appendChild(btnDel);

    card.appendChild(actions);
    wrap.appendChild(card);
  }
}

function renderRuns() {
  const wrap = el("runs-list");
  clearNode(wrap);
  const filtered = state.runs.filter((r) => !state.filterRunConn || r.connection_id === state.filterRunConn);
  if (filtered.length === 0) {
    wrap.appendChild(make("div", "erp-empty", "暂无同步或试跑记录。建议先执行「试跑预览」核对差异与金额对账。"));
    return;
  }

  for (const r of filtered) {
    const card = make("article", "erp-card");
    const head = make("div", "erp-row-head");
    head.appendChild(make("span", "erp-row-title", `${r.connection_name || r.connection_id} · ${ENTITY_LABELS[r.entity_type] || r.entity_type}`));
    head.appendChild(make("span", r.dry_run ? "erp-badge erp-badge-accent" : "erp-badge erp-badge-ok", r.dry_run ? "试跑预览（零写入）" : "正式提交"));
    if (r.conflict_count > 0) head.appendChild(make("span", "erp-badge erp-badge-warn", `冲突 ${r.conflict_count}`));
    if (r.error_count > 0) head.appendChild(make("span", "erp-badge erp-badge-danger", `异常行 ${r.error_count}`));
    card.appendChild(head);

    const meta = make("div", "erp-row-meta");
    meta.appendChild(make("span", "", `新增 ${r.created_count} / 更新 ${r.updated_count} / 未变 ${r.unchanged_count} / 冲突 ${r.conflict_count} / 错误 ${r.error_count}`));
    meta.appendChild(make("span", "", `游标：${r.cursor_before || "起点"} → ${r.cursor_after || "起点"}`));
    meta.appendChild(make("span", "", `时间：${formatTime(r.finished_at)}`));
    card.appendChild(meta);

    const rec = r.reconciliation || {};
    const reconLine = make("div", "erp-row-meta");
    reconLine.appendChild(make("span", "", `源批次总额：¥${formatCents(rec.source_amount_cents)}`));
    reconLine.appendChild(make("span", "", `台账总额：¥${formatCents(rec.synced_amount_cents)}`));
    reconLine.appendChild(make("span", "", `对账差额：¥${formatCents(rec.delta_amount_cents)}`));
    card.appendChild(reconLine);

    if (Array.isArray(r.sample_diffs) && r.sample_diffs.length > 0) {
      const box = make("div", "erp-diff-box");
      box.appendChild(make("div", "", `差异抽样（共 ${r.sample_diffs.length} 条）：`));
      for (const d of r.sample_diffs.slice(0, 5)) {
        const line = `[${d.action}] ${d.external_id} ${d.name || ""} — 金额 ¥${formatCents(d.amount_before_cents)} → ¥${formatCents(d.amount_after_cents)}${d.reason ? `（${d.reason}）` : ""}`;
        box.appendChild(make("div", "erp-mono", line));
      }
      card.appendChild(box);
    }

    wrap.appendChild(card);
  }
}

function renderRecords() {
  const tbody = el("records-tbody");
  clearNode(tbody);
  if (state.records.length === 0) {
    const tr = document.createElement("tr");
    const td = make("td", "", "暂无已同步业务台账记录。");
    td.colSpan = 7;
    tr.appendChild(td);
    tbody.appendChild(tr);
    return;
  }

  for (const r of state.records) {
    const tr = document.createElement("tr");

    const tdCode = document.createElement("td");
    tdCode.appendChild(make("div", "erp-row-title", r.code || r.external_id));
    tdCode.appendChild(make("div", "erp-mono", `${ENTITY_LABELS[r.entity_type] || r.entity_type} · ${r.external_id}`));
    tr.appendChild(tdCode);

    const tdName = document.createElement("td");
    tdName.appendChild(make("div", "", r.name || "-"));
    if (r.conflict_state === "conflict" && r.conflict_reason) {
      tdName.appendChild(make("div", "erp-badge erp-badge-warn", `冲突原因：${r.conflict_reason}`));
    }
    tr.appendChild(tdName);

    const tdAmt = document.createElement("td");
    tdAmt.appendChild(make("div", "", `${r.currency || "CNY"} ${r.amount_display || formatCents(r.amount_cents)}`));
    if (r.conflict_state === "conflict") {
      tdAmt.appendChild(make("div", "erp-mono", `源值：${formatCents(r.conflict_amount_cents)}`));
    }
    tr.appendChild(tdAmt);

    tr.appendChild(make("td", "", String(r.quantity || 0)));

    const tdStat = document.createElement("td");
    tdStat.appendChild(make("span", r.conflict_state === "conflict" ? "erp-badge erp-badge-warn" : "erp-badge erp-badge-ok", r.conflict_state === "conflict" ? "冲突待裁决" : `${r.status} · v${r.version}`));
    tr.appendChild(tdStat);

    tr.appendChild(make("td", "erp-mono", (r.content_sha256 || "").slice(0, 12)));

    const tdAct = document.createElement("td");
    if (r.conflict_state === "conflict") {
      const box = make("div", "erp-row-actions");
      const bSrc = make("button", "erp-btn erp-btn-primary erp-btn-sm", "以源为准");
      bSrc.type = "button";
      bSrc.addEventListener("click", () => handleResolveConflict(r.record_id, "keep_source"));
      box.appendChild(bSrc);

      const bLoc = make("button", "erp-btn erp-btn-sm", "保留本地");
      bLoc.type = "button";
      bLoc.addEventListener("click", () => handleResolveConflict(r.record_id, "keep_local"));
      box.appendChild(bLoc);

      const bSkip = make("button", "erp-btn erp-btn-warn erp-btn-sm", "跳过");
      bSkip.type = "button";
      bSkip.addEventListener("click", () => handleResolveConflict(r.record_id, "skip"));
      box.appendChild(bSkip);
      tdAct.appendChild(box);
    } else {
      tdAct.appendChild(make("span", "erp-subtitle", r.resolution ? `已裁决：${r.resolution}` : "一致"));
    }
    tr.appendChild(tdAct);
    tbody.appendChild(tr);
  }
}

async function loadAll() {
  try {
    const [cRes, rRes, recRes] = await Promise.all([
      rpc.api("GET", "/connections"),
      rpc.api("GET", "/runs", { query: { limit: 50 } }),
      rpc.api("GET", "/records", {
        query: {
          conflict_state: state.filterConflict,
          entity_type: state.filterRecEntity,
          q: state.filterRecQ,
          limit: 200,
        },
      }),
    ]);
    state.connections = cRes.connections || [];
    state.summary = cRes.summary || state.summary;
    state.runs = rRes.runs || [];
    state.records = recRes.records || [];
    renderKPIs();
    renderConnSelectors();
    renderConnections();
    renderRuns();
    renderRecords();
  } catch (err) {
    showBanner(err.message || "加载数据失败", "error");
  }
}

async function handleTestConnection(connID) {
  hideBanner();
  try {
    const res = await rpc.api("POST", `/connections/${encodeURIComponent(connID)}/test`);
    showBanner(res.ok ? `连通测试通过（${res.latency_ms} ms）：${res.message}` : `连通测试失败：${res.message}`, res.ok ? "success" : "error");
    await loadAll();
  } catch (err) {
    showBanner(err.message || "连通测试失败", "error");
  }
}

async function handleDeleteConnection(connID, name) {
  try {
    await rpc.api("DELETE", `/connections/${encodeURIComponent(connID)}`);
    showBanner(`已删除数据源「${name}」`, "success");
    await loadAll();
  } catch (err) {
    showBanner(err.message || "删除失败", "error");
  }
}

async function handleResolveConflict(recordID, resolution) {
  try {
    await rpc.api("POST", `/records/${encodeURIComponent(recordID)}/resolve`, {
      body: { resolution },
    });
    showBanner(`冲突已处理（策略：${resolution}）`, "success");
    await loadAll();
  } catch (err) {
    showBanner(err.message || "冲突处理失败", "error");
  }
}

function openSyncDialog(connID, entityType, dryRun) {
  const dlg = el("dialog-sync-run");
  if (connID) el("sync-conn-select").value = connID;
  if (entityType) el("sync-entity-select").value = entityType;
  el("sync-dry-run").checked = Boolean(dryRun);
  dlg.showModal();
}

function bindEvents() {
  document.querySelectorAll(".erp-tab").forEach((btn) => {
    btn.addEventListener("click", () => switchTab(btn.dataset.tab));
  });

  el("btn-refresh").addEventListener("click", () => {
    hideBanner();
    loadAll();
  });

  el("filter-conn-kind").addEventListener("change", (e) => {
    state.filterConnKind = e.target.value;
    renderConnections();
  });

  el("filter-run-conn").addEventListener("change", (e) => {
    state.filterRunConn = e.target.value;
    renderRuns();
  });

  document.querySelectorAll(".erp-seg-btn").forEach((btn) => {
    btn.addEventListener("click", () => {
      state.filterConflict = btn.dataset.conflict || "";
      document.querySelectorAll(".erp-seg-btn").forEach((b) => b.classList.toggle("is-active", b === btn));
      loadAll();
    });
  });

  el("filter-rec-entity").addEventListener("change", (e) => {
    state.filterRecEntity = e.target.value;
    loadAll();
  });

  el("filter-rec-q").addEventListener("input", (e) => {
    state.filterRecQ = e.target.value.trim();
    loadAll();
  });

  // New connection dialog
  const connDlg = el("dialog-new-conn");
  el("btn-open-new-conn").addEventListener("click", () => connDlg.showModal());
  el("btn-close-new-conn").addEventListener("click", () => connDlg.close());
  el("btn-cancel-new-conn").addEventListener("click", () => connDlg.close());

  el("form-new-conn").addEventListener("submit", async (e) => {
    e.preventDefault();
    const fd = new FormData(e.target);
    const kind = String(fd.get("adapter_kind") || "");
    const target = String(fd.get("endpoint_or_db") || "").trim();
    const secretVal = String(fd.get("secret_value") || "").trim();
    const body = {
      adapter_kind: kind,
      name: String(fd.get("name") || "").trim(),
      default_entity: String(fd.get("default_entity") || "customers"),
      account_id: String(fd.get("account_id") || "").trim(),
      username: String(fd.get("username") || "").trim(),
      source_view_or_form: String(fd.get("source_view_or_form") || "").trim(),
      cursor_field: String(fd.get("cursor_field") || "").trim(),
      rate_limit_rpm: Number(fd.get("rate_limit_rpm") || 60),
      timeout_seconds: Number(fd.get("timeout_seconds") || 30),
    };
    if (kind === "kingdee_k3cloud" || kind === "yonyou_yonsuite") {
      body.endpoint_url = target;
      if (secretVal) body.app_secret = secretVal;
    } else if (kind === "postgres_readonly") {
      body.database_label = target;
      if (secretVal) body.dsn = secretVal;
    } else {
      body.database_label = target;
      if (secretVal) body.token = secretVal;
    }
    const fmRaw = String(fd.get("field_mapping") || "").trim();
    if (fmRaw) {
      try {
        body.field_mapping = JSON.parse(fmRaw);
      } catch (_) {
        showBanner("自定义字段映射必须是合法 JSON 对象", "error");
        return;
      }
    }
    try {
      await rpc.api("POST", "/connections", { body });
      connDlg.close();
      e.target.reset();
      showBanner("数据源连接已安全保存（凭据已脱敏）", "success");
      await loadAll();
    } catch (err) {
      showBanner(err.message || "保存数据源失败", "error");
    }
  });

  // Sync run dialog
  const syncDlg = el("dialog-sync-run");
  el("btn-open-sync").addEventListener("click", () => openSyncDialog("", "", true));
  el("btn-close-sync").addEventListener("click", () => syncDlg.close());
  el("btn-cancel-sync").addEventListener("click", () => syncDlg.close());

  el("form-sync-run").addEventListener("submit", async (e) => {
    e.preventDefault();
    const fd = new FormData(e.target);
    const dryRun = el("sync-dry-run").checked;
    const body = {
      connection_id: String(fd.get("connection_id") || ""),
      entity_type: String(fd.get("entity_type") || "customers"),
      dry_run: dryRun,
      reset_cursor: fd.get("reset_cursor") === "on",
      csv_data: String(fd.get("csv_data") || ""),
    };
    try {
      const report = await rpc.api("POST", "/sync/run", { body });
      syncDlg.close();
      const mode = report.dry_run ? "试跑预览完成（零写入）" : "正式同步完成";
      showBanner(`${mode}：新增 ${report.created_count}，更新 ${report.updated_count}，未变 ${report.unchanged_count}，冲突 ${report.conflict_count}，错误 ${report.error_count}`, "success");
      switchTab("runs");
      await loadAll();
    } catch (err) {
      showBanner(err.message || "执行同步失败", "error");
    }
  });
}

async function boot() {
  bindEvents();
  await Promise.allSettled([rpc.getContext(), rpc.syncTheme()]);
  await loadAll();
}

boot();
