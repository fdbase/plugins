import { HostRPCClient } from "./rpc.js";

const rpc = new HostRPCClient();

const DIMS = [
  { id: "department", label: "按部门" },
  { id: "employee", label: "按员工" },
  { id: "project", label: "按项目" },
  { id: "model", label: "按模型" },
];

const SCOPE_LABELS = {
  global: "全公司总预算",
  department: "部门",
  project: "项目",
  employee: "员工",
};

const ALERT_TYPE_META = {
  exceeded: { label: "已超红线", cls: "lg-badge-red" },
  warning: { label: "触及预警", cls: "lg-badge-yellow" },
  spike_anomaly: { label: "花费突增", cls: "lg-badge-yellow" },
};

const state = {
  periodMonth: currentMonthStr(),
  view: "overview",
  dim: "department",
  summary: null,
  breakdown: null,
  alerts: null,
  events: [],
  budgets: [],
  pricing: [],
  settings: null,
  markdownPreview: "",
};

const elPeriod = document.getElementById("period-input");
const elViewRoot = document.getElementById("view-root");
const elBanner = document.getElementById("status-banner");
const elModalUsage = document.getElementById("modal-usage");
const elFormUsage = document.getElementById("form-usage");
const elModelSelect = document.getElementById("usage-model-select");
const elModalBudget = document.getElementById("modal-budget");
const elFormBudget = document.getElementById("form-budget");
const elBudgetScopeType = document.getElementById("budget-scope-type");
const elBudgetScopeVal = document.getElementById("budget-scope-value");

function currentMonthStr() {
  const d = new Date();
  return `${d.getUTCFullYear()}-${String(d.getUTCMonth() + 1).padStart(2, "0")}`;
}

function el(tag, props = {}, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "className") node.className = v;
    else if (k === "textContent") node.textContent = String(v);
    else if (k.startsWith("on") && typeof v === "function") node.addEventListener(k.slice(2).toLowerCase(), v);
    else if (k === "style" && typeof v === "object") Object.assign(node.style, v);
    else node.setAttribute(k, String(v));
  }
  for (const ch of children) {
    if (ch === undefined || ch === null || ch === false) continue;
    node.appendChild(typeof ch === "string" || typeof ch === "number" ? document.createTextNode(String(ch)) : ch);
  }
  return node;
}

function clearNode(node) {
  while (node.firstChild) node.removeChild(node.firstChild);
}

function showBanner(msg, isError = false) {
  elBanner.textContent = msg || "";
  elBanner.classList.toggle("is-error", isError);
  elBanner.classList.toggle("is-hidden", !msg);
}

function formatNum(n) {
  return Number(n || 0).toLocaleString("zh-CN");
}

function formatCentsYuan(cents) {
  const v = Number(cents || 0);
  const neg = v < 0;
  const abs = Math.abs(Math.trunc(v));
  return `${neg ? "-" : ""}${Math.floor(abs / 100)}.${String(abs % 100).padStart(2, "0")}`;
}

function populateModelSelect() {
  clearNode(elModelSelect);
  const rules = state.pricing.length
    ? state.pricing
    : [{ model: "deepseek-chat" }, { model: "qwen-max" }, { model: "gemini-2.5-pro" }, { model: "gpt-4o" }, { model: "claude-sonnet-4" }];
  for (const r of rules) {
    elModelSelect.appendChild(el("option", { value: r.model, textContent: r.model }));
  }
}

async function refreshAll() {
  showBanner("");
  try {
    const q = { period_month: state.periodMonth };
    const [summary, breakdown, alerts, usageRes, budgetRes, pricingRes, settings] = await Promise.all([
      rpc.api("GET", "/summary", { query: q }),
      rpc.api("GET", "/breakdown", { query: { period_month: state.periodMonth, group_by: state.dim } }),
      rpc.api("GET", "/alerts", { query: q }),
      rpc.api("GET", "/usage", { query: { period_month: state.periodMonth, limit: 100 } }),
      rpc.api("GET", "/budgets"),
      rpc.api("GET", "/pricing"),
      rpc.api("GET", "/settings"),
    ]);
    state.summary = summary;
    state.breakdown = breakdown;
    state.alerts = alerts;
    state.events = (usageRes && usageRes.events) || [];
    state.budgets = (budgetRes && budgetRes.budgets) || [];
    state.pricing = (pricingRes && pricingRes.rules) || [];
    state.settings = settings;
    populateModelSelect();
    render();
  } catch (err) {
    showBanner(err.message || "加载账本数据失败", true);
    render();
  }
}

async function switchDimension(dim) {
  state.dim = dim;
  try {
    state.breakdown = await rpc.api("GET", "/breakdown", {
      query: { period_month: state.periodMonth, group_by: state.dim },
    });
    render();
  } catch (err) {
    showBanner(err.message || "切换维度失败", true);
  }
}

function render() {
  clearNode(elViewRoot);
  if (!state.summary) {
    elViewRoot.appendChild(renderEmptyCard("正在加载账本数据…", false));
    return;
  }
  if (state.view === "overview") {
    renderOverview();
  } else if (state.view === "budgets") {
    renderBudgetsView();
  } else {
    renderLedgerView();
  }
}

function renderEmptyCard(title, showActions = true) {
  const box = el("section", { className: "lg-empty" },
    el("h2", { textContent: title }),
    el("p", { className: "lg-muted", textContent: "记录一笔 AI 用量或点击「体验示例账本」，立即看清各部门真实 AI 花费、节省工时与回本倍数。" }),
  );
  if (showActions) {
    box.appendChild(el("div", { className: "lg-empty-actions" },
      el("button", { className: "lg-btn", type: "button", textContent: "体验示例账本", onClick: runDemoSeed }),
      el("button", { className: "lg-btn lg-btn-primary", type: "button", textContent: "记一笔用量", onClick: () => elModalUsage.showModal() }),
    ));
  }
  return box;
}

function renderOverview() {
  const s = state.summary;
  const a = state.alerts || { alerts: [], budget_statuses: [] };
  const bd = state.breakdown || { rows: [] };

  // KPI Grid
  const budgetCls = s.health_signal === "red" ? "is-red" : s.health_signal === "yellow" ? "is-yellow" : "";
  const budgetBadge = s.suggest_throttle
    ? el("span", { className: "lg-badge lg-badge-red", textContent: "建议限流" })
    : s.active_alert_count > 0
      ? el("span", { className: "lg-badge lg-badge-yellow", textContent: `${s.active_alert_count} 条预警` })
      : el("span", { className: "lg-badge lg-badge-green", textContent: "平稳可控" });

  const kpiGrid = el("section", { className: "lg-kpi-grid", "aria-label": "核心经营指标" },
    el("article", { className: "lg-kpi" },
      el("div", { className: "lg-kpi-label" }, el("span", { textContent: "本月总花费" }), el("span", { className: "lg-badge", textContent: s.period_month })),
      el("div", { className: "lg-kpi-val", textContent: s.total_cost_display || "¥0.00" }),
      el("div", { className: "lg-kpi-sub", textContent: `消耗 ${formatNum(s.total_tokens)} 词元 · 单次均价 ${s.avg_cost_per_task_display || "¥0.00"}` }),
    ),
    el("article", { className: "lg-kpi" },
      el("div", { className: "lg-kpi-label" }, el("span", { textContent: "完成任务数" }), el("span", { className: "lg-badge lg-badge-green", textContent: `成功率 ${s.success_rate_pct || "N/A"}` })),
      el("div", { className: "lg-kpi-val", textContent: `${formatNum(s.completed_tasks)} 笔` }),
      el("div", { className: "lg-kpi-sub", textContent: `总调用 ${formatNum(s.total_tasks)} 笔 · 失败 ${formatNum(s.failed_tasks)} 笔（损耗 ${s.failed_cost_display || "¥0.00"}）` }),
    ),
    el("article", { className: "lg-kpi" },
      el("div", { className: "lg-kpi-label" }, el("span", { textContent: "折算节省工时与回本倍数" }), el("span", { className: "lg-badge lg-badge-green", textContent: `回本 ${s.roi.roi_multiple_display}` })),
      el("div", { className: "lg-kpi-val", textContent: `${s.roi.saved_hours_display} 小时` }),
      el("div", { className: "lg-kpi-sub", textContent: `折算人工 ${s.roi.estimated_labor_saved_display} · 净节省 ${s.roi.net_savings_display}` }),
    ),
    el("article", { className: `lg-kpi ${budgetCls}` },
      el("div", { className: "lg-kpi-label" }, el("span", { textContent: "预算水位" }), budgetBadge),
      el("div", { className: "lg-kpi-val", textContent: s.budget_utilization_pct === "N/A" ? "未设红线" : s.budget_utilization_pct }),
      el("div", { className: "lg-kpi-sub", textContent: a.budget_statuses.length ? `已监控 ${a.budget_statuses.length} 条预算红线` : "点击右上角「设预算红线」开启保护" }),
    ),
  );
  elViewRoot.appendChild(kpiGrid);

  if (s.total_tasks === 0) {
    elViewRoot.appendChild(renderEmptyCard(`${state.periodMonth} 暂无 AI 用量记录`, true));
    return;
  }

  // Breakdown Card with Dimension Switch & One-Click Exports
  const seg = el("div", { className: "lg-seg", role: "group", "aria-label": "分摊维度切换" });
  for (const d of DIMS) {
    seg.appendChild(el("button", {
      type: "button",
      className: `lg-seg-btn${state.dim === d.id ? " is-active" : ""}`,
      textContent: d.label,
      onClick: () => switchDimension(d.id),
    }));
  }

  const exportActions = el("div", { className: "lg-actions" },
    el("button", { type: "button", className: "lg-btn lg-btn-sm", textContent: "导出财务 CSV 对账单", onClick: handleExportCSV }),
    el("button", { type: "button", className: "lg-btn lg-btn-sm", textContent: "复制高管月报", onClick: handleExportMarkdown }),
  );

  const bdCard = el("section", { className: "lg-card" },
    el("div", { className: "lg-card-head" },
      el("h2", { className: "lg-card-title", textContent: "多维花费分摊与投入产出" }),
      seg,
      exportActions,
    ),
  );

  // Visual bars
  const barList = el("div", { className: "lg-bar-list" });
  for (const r of bd.rows.slice(0, 8)) {
    const pctNum = Math.min(100, Math.max(2, Math.round((r.share_bps || 0) / 100)));
    const barCls = r.budget_status === "exceeded" ? "is-red" : r.budget_status === "warning" ? "is-yellow" : "";
    barList.appendChild(el("div", { className: "lg-bar-row" },
      el("div", { className: "lg-bar-meta" },
        el("span", { textContent: `${r.key}（${r.completed_tasks}/${r.task_count} 笔 · 回本 ${r.roi.roi_multiple_display}）` }),
        el("span", { textContent: `${r.cost_display} · ${r.share_pct}` }),
      ),
      el("div", { className: "lg-bar-track" },
        el("div", { className: `lg-bar-fill ${barCls}`, style: { width: `${pctNum}%` } }),
      ),
    ));
  }
  bdCard.appendChild(barList);

  // Table
  const tbody = el("tbody");
  for (const r of bd.rows) {
    const utilCell = r.budget_utilization_pct
      ? el("span", {
          className: `lg-badge ${r.budget_status === "exceeded" ? "lg-badge-red" : r.budget_status === "warning" ? "lg-badge-yellow" : "lg-badge-green"}`,
          textContent: r.budget_utilization_pct,
        })
      : el("span", { className: "lg-muted", textContent: "-" });
    tbody.appendChild(el("tr", {},
      el("td", { textContent: r.key }),
      el("td", { className: "lg-num", textContent: r.cost_display }),
      el("td", { className: "lg-num", textContent: r.share_pct }),
      el("td", { className: "lg-num", textContent: `${r.completed_tasks}/${r.task_count}` }),
      el("td", { className: "lg-num", textContent: `${r.roi.saved_hours_display} h` }),
      el("td", { className: "lg-num", textContent: r.roi.estimated_labor_saved_display }),
      el("td", { className: "lg-num", textContent: r.roi.roi_multiple_display }),
      el("td", { className: "lg-num" }, utilCell),
    ));
  }
  bdCard.appendChild(el("div", { className: "lg-table-wrap" },
    el("table", { className: "lg-table" },
      el("thead", {}, el("tr", {},
        el("th", { textContent: "分摊对象" }),
        el("th", { className: "lg-num", textContent: "AI 花费" }),
        el("th", { className: "lg-num", textContent: "占比" }),
        el("th", { className: "lg-num", textContent: "完成/总数" }),
        el("th", { className: "lg-num", textContent: "节省工时" }),
        el("th", { className: "lg-num", textContent: "折算人工价值" }),
        el("th", { className: "lg-num", textContent: "回本倍数" }),
        el("th", { className: "lg-num", textContent: "预算水位" }),
      )),
      tbody,
    ),
  ));

  if (state.markdownPreview) {
    bdCard.appendChild(el("pre", { className: "lg-pre", textContent: state.markdownPreview }));
  }
  elViewRoot.appendChild(bdCard);

  // Active Alerts Panel
  elViewRoot.appendChild(renderAlertsCard(a));
}

function renderAlertsCard(a) {
  const card = el("section", { className: "lg-card" },
    el("div", { className: "lg-card-head" },
      el("h2", { className: "lg-card-title", textContent: "预算红线与异常突增预警" }),
      a.suggest_throttle
        ? el("span", { className: "lg-badge lg-badge-red", textContent: "建议开启熔断限流" })
        : el("span", { className: "lg-badge lg-badge-green", textContent: "无高危超限" }),
    ),
  );
  if (!a.alerts || a.alerts.length === 0) {
    card.appendChild(el("p", { className: "lg-muted", textContent: "当前账期无预算超限或日花费突增告警。" }));
    return card;
  }
  const list = el("div", { className: "lg-alert-list" });
  for (const item of a.alerts) {
    const meta = ALERT_TYPE_META[item.alert_type] || { label: "风险提示", cls: "lg-badge-yellow" };
    const badges = el("div", { className: "lg-actions" },
      el("span", { className: `lg-badge ${meta.cls}`, textContent: meta.label }),
      item.suggest_throttle ? el("span", { className: "lg-badge lg-badge-red", textContent: "建议限流" }) : null,
    );
    list.appendChild(el("article", { className: `lg-alert-item is-${item.severity || "high"}` },
      el("div", { className: "lg-alert-head" },
        el("strong", { textContent: item.title }),
        badges,
      ),
      el("p", { className: "lg-muted", textContent: `${item.message} ${item.recommendation}` }),
    ));
  }
  card.appendChild(list);
  return card;
}

function renderBudgetsView() {
  const a = state.alerts || { alerts: [], budget_statuses: [] };
  elViewRoot.appendChild(renderAlertsCard(a));

  const card = el("section", { className: "lg-card" },
    el("div", { className: "lg-card-head" },
      el("h2", { className: "lg-card-title", textContent: "全部月度预算红线配置" }),
      el("button", { type: "button", className: "lg-btn lg-btn-primary lg-btn-sm", textContent: "新增或调整红线", onClick: () => elModalBudget.showModal() }),
    ),
  );

  if (!a.budget_statuses.length && !state.budgets.length) {
    card.appendChild(el("p", { className: "lg-muted", textContent: "尚未设置任何预算红线。建议先为全公司或核心部门设置月度硬上限。" }));
    elViewRoot.appendChild(card);
    return;
  }

  const statusById = new Map((a.budget_statuses || []).map((bs) => [bs.budget_id, bs]));
  const tbody = el("tbody");
  for (const b of state.budgets) {
    const live = statusById.get(b.id);
    const utilText = live ? live.utilization_pct : "0.00%";
    const spentText = live ? live.spent_display : "¥0.00";
    const statusCls = live && live.status === "exceeded" ? "lg-badge-red" : live && live.status === "warning" ? "lg-badge-yellow" : "lg-badge-green";
    tbody.appendChild(el("tr", {},
      el("td", { textContent: SCOPE_LABELS[b.scope_type] || b.scope_type }),
      el("td", { textContent: b.scope_value === "*" ? "全公司" : b.scope_value }),
      el("td", { textContent: b.period_month === "*" ? "每月长期" : b.period_month }),
      el("td", { className: "lg-num", textContent: spentText }),
      el("td", { className: "lg-num", textContent: b.hard_cap_display }),
      el("td", { className: "lg-num", textContent: b.warn_pct }),
      el("td", { className: "lg-num" }, el("span", { className: `lg-badge ${statusCls}`, textContent: utilText })),
      el("td", { className: "lg-num" },
        el("button", {
          type: "button",
          className: "lg-btn lg-btn-sm lg-btn-danger",
          textContent: "删除",
          onClick: () => handleDeleteBudget(b.id),
        }),
      ),
    ));
  }

  card.appendChild(el("div", { className: "lg-table-wrap" },
    el("table", { className: "lg-table" },
      el("thead", {}, el("tr", {},
        el("th", { textContent: "范围" }),
        el("th", { textContent: "对象" }),
        el("th", { textContent: "生效账期" }),
        el("th", { className: "lg-num", textContent: "当月已用" }),
        el("th", { className: "lg-num", textContent: "硬上限" }),
        el("th", { className: "lg-num", textContent: "预警线" }),
        el("th", { className: "lg-num", textContent: "水位" }),
        el("th", { className: "lg-num", textContent: "操作" }),
      )),
      tbody,
    ),
  ));
  elViewRoot.appendChild(card);
}

function renderLedgerView() {
  // Hourly rate & settings card
  const st = state.settings || { default_currency: "CNY", hourly_rate_cents: 15000 };
  const rateInput = el("input", { className: "lg-input", type: "text", inputmode: "decimal", value: formatCentsYuan(st.hourly_rate_cents) });
  const saveRateBtn = el("button", {
    type: "button",
    className: "lg-btn lg-btn-primary lg-btn-sm",
    textContent: "更新时薪基准",
    onClick: async () => {
      try {
        await rpc.api("POST", "/settings", { body: { hourly_rate: rateInput.value.trim() } });
        showBanner("已更新人工时薪折算基准，回本倍数已同步重算");
        await refreshAll();
      } catch (err) {
        showBanner(err.message || "更新时薪失败", true);
      }
    },
  });

  elViewRoot.appendChild(el("section", { className: "lg-card" },
    el("div", { className: "lg-card-head" },
      el("h2", { className: "lg-card-title", textContent: "人工折算时薪设置" }),
      el("div", { className: "lg-actions" },
        el("span", { className: "lg-muted", textContent: "每小时人工成本（元）：" }),
        rateInput,
        saveRateBtn,
      ),
    ),
  ));

  // Recent Usage Events Table
  const evCard = el("section", { className: "lg-card" },
    el("div", { className: "lg-card-head" },
      el("h2", { className: "lg-card-title", textContent: `${state.periodMonth} 用量明细流水（最近 ${state.events.length} 笔）` }),
    ),
  );
  if (!state.events.length) {
    evCard.appendChild(el("p", { className: "lg-muted", textContent: "本期暂无明细记录。" }));
  } else {
    const tbody = el("tbody");
    for (const ev of state.events) {
      tbody.appendChild(el("tr", {},
        el("td", { textContent: (ev.occurred_at || "").slice(0, 10) }),
        el("td", { textContent: ev.department }),
        el("td", { textContent: ev.employee }),
        el("td", { textContent: ev.project }),
        el("td", { textContent: ev.model }),
        el("td", {}, el("span", { className: `lg-badge ${ev.status === "failed" ? "lg-badge-red" : "lg-badge-green"}`, textContent: ev.status === "failed" ? "失败" : "完成" })),
        el("td", { className: "lg-num", textContent: formatNum(ev.input_tokens + ev.output_tokens + ev.cached_tokens) }),
        el("td", { className: "lg-num", textContent: ev.cost_display }),
        el("td", { className: "lg-num", textContent: `${ev.saved_minutes} 分钟` }),
      ));
    }
    evCard.appendChild(el("div", { className: "lg-table-wrap" },
      el("table", { className: "lg-table" },
        el("thead", {}, el("tr", {},
          el("th", { textContent: "日期" }),
          el("th", { textContent: "部门" }),
          el("th", { textContent: "员工" }),
          el("th", { textContent: "项目" }),
          el("th", { textContent: "模型" }),
          el("th", { textContent: "状态" }),
          el("th", { className: "lg-num", textContent: "总词元" }),
          el("th", { className: "lg-num", textContent: "精确花费" }),
          el("th", { className: "lg-num", textContent: "节省人工" }),
        )),
        tbody,
      ),
    ));
  }
  elViewRoot.appendChild(evCard);

  // Model Pricing Catalog Table
  const pCard = el("section", { className: "lg-card" },
    el("div", { className: "lg-card-head" },
      el("h2", { className: "lg-card-title", textContent: "模型费率目录（元 / 百万词元）" }),
    ),
  );
  const ptbody = el("tbody");
  for (const r of state.pricing) {
    ptbody.appendChild(el("tr", {},
      el("td", { textContent: r.model }),
      el("td", { className: "lg-num", textContent: formatCentsYuan(r.input_cents_per_1m) }),
      el("td", { className: "lg-num", textContent: formatCentsYuan(r.output_cents_per_1m) }),
      el("td", { className: "lg-num", textContent: formatCentsYuan(r.cached_input_cents_per_1m) }),
    ));
  }
  pCard.appendChild(el("div", { className: "lg-table-wrap" },
    el("table", { className: "lg-table" },
      el("thead", {}, el("tr", {},
        el("th", { textContent: "模型" }),
        el("th", { className: "lg-num", textContent: "输入单价" }),
        el("th", { className: "lg-num", textContent: "输出单价" }),
        el("th", { className: "lg-num", textContent: "缓存输入单价" }),
      )),
      ptbody,
    ),
  ));
  elViewRoot.appendChild(pCard);
}

async function handleExportCSV() {
  try {
    const res = await rpc.api("GET", "/export", {
      query: { period_month: state.periodMonth, group_by: state.dim, format: "csv" },
    });
    const blob = new Blob([res.csv_content || ""], { type: "text/csv;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = res.csv_filename || `ai-cost-${state.periodMonth}.csv`;
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(url);
    showBanner(`已导出 Excel 对账单：${a.download}`);
  } catch (err) {
    showBanner(err.message || "导出 CSV 失败", true);
  }
}

async function handleExportMarkdown() {
  try {
    const res = await rpc.api("GET", "/export", {
      query: { period_month: state.periodMonth, group_by: state.dim, format: "markdown" },
    });
    state.markdownPreview = res.markdown_content || "";
    render();
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(state.markdownPreview);
      showBanner("高管月报已复制到剪贴板，同时已在下方展开预览");
    } else {
      showBanner("高管月报已在下方展开，可直接全选复制");
    }
  } catch (err) {
    showBanner(err.message || "生成月报失败", true);
  }
}

async function handleDeleteBudget(id) {
  try {
    await rpc.api("DELETE", `/budgets/${encodeURIComponent(id)}`);
    showBanner("已删除该条预算红线");
    await refreshAll();
  } catch (err) {
    showBanner(err.message || "删除预算失败", true);
  }
}

async function runDemoSeed() {
  try {
    await rpc.api("POST", "/demo-seed", { query: { period_month: state.periodMonth } });
    showBanner(`已加载 ${state.periodMonth} 示例企业 AI 账本与预算红线`);
    await refreshAll();
  } catch (err) {
    showBanner(err.message || "加载示例账本失败", true);
  }
}

function bindEvents() {
  elPeriod.value = state.periodMonth;
  elPeriod.addEventListener("change", () => {
    if (elPeriod.value) {
      state.periodMonth = elPeriod.value;
      state.markdownPreview = "";
      refreshAll();
    }
  });

  document.querySelectorAll(".lg-tab").forEach((btn) => {
    btn.addEventListener("click", () => {
      state.view = btn.dataset.view;
      document.querySelectorAll(".lg-tab").forEach((b) => {
        const active = b.dataset.view === state.view;
        b.classList.toggle("is-active", active);
        b.setAttribute("aria-selected", active ? "true" : "false");
      });
      render();
    });
  });

  document.getElementById("btn-demo-seed").addEventListener("click", runDemoSeed);
  document.getElementById("btn-open-usage").addEventListener("click", () => elModalUsage.showModal());
  document.getElementById("btn-open-budget").addEventListener("click", () => elModalBudget.showModal());

  document.querySelectorAll("[data-close-dialog]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const dlg = document.getElementById(btn.dataset.closeDialog);
      if (dlg) dlg.close();
    });
  });

  elBudgetScopeType.addEventListener("change", () => {
    const isGlobal = elBudgetScopeType.value === "global";
    elBudgetScopeVal.readOnly = isGlobal;
    elBudgetScopeVal.value = isGlobal ? "*" : "";
    elBudgetScopeVal.required = !isGlobal;
  });

  elFormUsage.addEventListener("submit", async (e) => {
    e.preventDefault();
    const fd = new FormData(elFormUsage);
    const payload = {
      department: String(fd.get("department") || "").trim(),
      model: String(fd.get("model") || "").trim(),
      saved_minutes: Number(fd.get("saved_minutes") || 0),
      employee: String(fd.get("employee") || "").trim(),
      project: String(fd.get("project") || "").trim(),
      input_tokens: Number(fd.get("input_tokens") || 0),
      output_tokens: Number(fd.get("output_tokens") || 0),
      cached_tokens: Number(fd.get("cached_tokens") || 0),
      task_type: String(fd.get("task_type") || "").trim(),
      status: String(fd.get("status") || "completed"),
      plugin_slug: String(fd.get("plugin_slug") || "").trim(),
      occurred_at: String(fd.get("occurred_at") || "").trim(),
      idempotency_key: String(fd.get("idempotency_key") || "").trim(),
      note: String(fd.get("note") || "").trim(),
    };
    const rawCost = String(fd.get("cost") || "").trim();
    if (rawCost) payload.cost = rawCost;
    try {
      const res = await rpc.api("POST", "/usage", { body: payload });
      elModalUsage.close();
      elFormUsage.reset();
      showBanner(res.deduplicated ? "已拦截重复流水号，未重复入账" : `入账成功：${res.event.cost_display}`);
      await refreshAll();
    } catch (err) {
      showBanner(err.message || "入账失败", true);
    }
  });

  elFormBudget.addEventListener("submit", async (e) => {
    e.preventDefault();
    const fd = new FormData(elFormBudget);
    const warnPct = Number(fd.get("warn_pct") || 80);
    const payload = {
      scope_type: String(fd.get("scope_type") || "global"),
      scope_value: String(fd.get("scope_value") || "*").trim(),
      hard_cap: String(fd.get("hard_cap") || "").trim(),
      warn_bps: Math.round(warnPct * 100),
      period_month: String(fd.get("period_month") || "").trim() || "*",
      note: String(fd.get("note") || "").trim(),
    };
    try {
      await rpc.api("POST", "/budgets", { body: payload });
      elModalBudget.close();
      elFormBudget.reset();
      elBudgetScopeVal.value = "*";
      elBudgetScopeVal.readOnly = true;
      showBanner("预算红线已保存并生效");
      await refreshAll();
    } catch (err) {
      showBanner(err.message || "保存预算失败", true);
    }
  });
}

async function boot() {
  bindEvents();
  await rpc.syncTheme();
  await refreshAll();
}

boot();
