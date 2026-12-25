import { HostRPCClient } from "./rpc.js";

const rpc = new HostRPCClient();

const ASSET_TYPES = [
  { key: "customer", label: "客户档案" },
  { key: "order", label: "在途订单" },
  { key: "receivable", label: "未结应收账款" },
  { key: "reconciliation_page", label: "外部对账页" },
  { key: "approval", label: "待办审批" },
  { key: "ai_assistant", label: "名下 AI 助手" },
];

const ASSET_TYPE_MAP = Object.fromEntries(ASSET_TYPES.map((t) => [t.key, t.label]));

const STATUS_META = {
  draft: { label: "预演就绪", cls: "ho-badge-accent" },
  blocked: { label: "阻断待修复", cls: "ho-badge-danger" },
  executed: { label: "已完成交接", cls: "ho-badge-ok" },
  rolled_back: { label: "已一键回滚", cls: "ho-badge-warn" },
};

const state = {
  view: "overview",
  health: null,
  plans: [],
  selectedPlanId: "",
  planDetail: null,
  playbook: null,
  audit: null,
  filterStatus: "all",
  filterQuery: "",
  execNote: "",
  ackWarnings: false,
  userId: "",
};

const els = {
  storagePill: document.getElementById("storage-pill"),
  banner: document.getElementById("status-banner"),
  root: document.getElementById("view-root"),
  tabs: Array.from(document.querySelectorAll(".ho-tab")),
  btnRefresh: document.getElementById("btn-refresh"),
  btnOpenCreate: document.getElementById("btn-open-create"),
  modalCreate: document.getElementById("modal-create"),
  formCreate: document.getElementById("form-create"),
  createAssetsList: document.getElementById("create-assets-list"),
  createL2Details: document.getElementById("create-l2-details"),
  thresholdHint: document.getElementById("threshold-hint"),
  btnFillDemo: document.getElementById("btn-fill-demo"),
  btnAddAssetRow: document.getElementById("btn-add-asset-row"),
  modalRollback: document.getElementById("modal-rollback"),
  formRollback: document.getElementById("form-rollback"),
  rollbackTargetDesc: document.getElementById("rollback-target-desc"),
  modalPbEnrich: document.getElementById("modal-playbook-enrich"),
  formPbEnrich: document.getElementById("form-playbook-enrich"),
};

function el(tag, attrs, children) {
  const node = document.createElement(tag);
  if (attrs) {
    for (const [k, v] of Object.entries(attrs)) {
      if (v === undefined || v === null) continue;
      if (k === "className") {
        node.className = v;
      } else if (k === "text") {
        node.textContent = String(v);
      } else if (k.startsWith("on") && typeof v === "function") {
        node.addEventListener(k.slice(2).toLowerCase(), v);
      } else if (k === "checked" || k === "disabled" || k === "selected") {
        node[k] = Boolean(v);
      } else {
        node.setAttribute(k, String(v));
      }
    }
  }
  if (Array.isArray(children)) {
    for (const c of children) {
      if (c === undefined || c === null) continue;
      node.appendChild(typeof c === "string" ? document.createTextNode(c) : c);
    }
  }
  return node;
}

function showBanner(msg, kind = "") {
  if (!msg) {
    els.banner.className = "ho-banner is-hidden";
    els.banner.textContent = "";
    return;
  }
  els.banner.textContent = msg;
  els.banner.className = `ho-banner${kind ? ` is-${kind}` : ""}`;
}

function formatMoney(cents, currency = "CNY") {
  const num = Number(cents || 0);
  if (!num) return "-";
  const neg = num < 0;
  const abs = Math.abs(num);
  const whole = Math.floor(abs / 100);
  const frac = String(abs % 100).padStart(2, "0");
  const cur = (currency || "CNY").toUpperCase();
  return `${neg ? "-" : ""}${cur} ${whole.toLocaleString("en-US")}.${frac}`;
}

function formatTime(iso) {
  if (!iso) return "-";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  const pad = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

function formatEmp(emp) {
  if (!emp) return "未指定";
  if (emp.name && emp.id && emp.name !== emp.id) return `${emp.name} (${emp.id})`;
  return emp.name || emp.id || "未指定";
}

function parseEmpInput(raw, dept) {
  const s = String(raw || "").trim();
  if (!s) return { id: "", name: "", department: String(dept || "").trim() };
  const m = s.match(/^(.+?)\s*[（(]([^()（）]+)[)）]\s*$/);
  if (m) {
    return { id: m[2].trim(), name: m[1].trim(), department: String(dept || "").trim() };
  }
  const safeId = s.toLowerCase().replace(/[^a-z0-9_-]+/g, "_").replace(/^_+|_+$/g, "");
  return {
    id: safeId || `emp_${Math.abs(hashText(s)).toString(16).slice(0, 6)}`,
    name: s,
    department: String(dept || "").trim(),
  };
}

function hashText(str) {
  let h = 2166136261;
  for (let i = 0; i < str.length; i++) {
    h ^= str.charCodeAt(i);
    h = Math.imul(h, 16777619);
  }
  return h;
}

async function copyToClipboard(text, label) {
  try {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text);
      showBanner(`已复制${label}到剪贴板`, "success");
      return;
    }
  } catch (_) {
    // Fallback below
  }
  const ta = document.createElement("textarea");
  ta.value = text;
  ta.style.position = "fixed";
  ta.style.opacity = "0";
  document.body.appendChild(ta);
  ta.select();
  try {
    document.execCommand("copy");
    showBanner(`已复制${label}到剪贴板`, "success");
  } catch (_) {
    showBanner(`复制${label}失败，请手动选中复制`, "error");
  }
  document.body.removeChild(ta);
}

function statusBadge(status) {
  const meta = STATUS_META[status] || { label: status || "未知", cls: "" };
  return el("span", { className: `ho-badge ${meta.cls}`, text: meta.label });
}

function handoverTypeText(t) {
  return t === "transfer" ? "内部转岗" : "员工离职";
}

function storageLabel(mode) {
  if (mode === "pg17") return "PG17 独立库";
  if (mode === "file") return "本地文件存储";
  return "内存运行模式";
}

async function loadOverview() {
  const [health, listRes] = await Promise.all([
    rpc.api("GET", "/healthz"),
    rpc.api("GET", "/plans"),
  ]);
  state.health = health;
  state.plans = Array.isArray(listRes && listRes.plans) ? listRes.plans : [];
  if (health) {
    els.storagePill.textContent = storageLabel(health.storage_mode);
    if (health.high_value_threshold_cents) {
      els.thresholdHint.textContent = `单笔 >= ${formatMoney(health.high_value_threshold_cents, "CNY")} 且逾期将触发高价值风险预警`;
    }
  }
  if (!state.selectedPlanId && state.plans.length > 0) {
    state.selectedPlanId = state.plans[0].plan_id;
  }
}

async function loadPlanDetail(planId) {
  if (!planId) {
    state.planDetail = null;
    return;
  }
  state.selectedPlanId = planId;
  state.planDetail = await rpc.api("GET", `/plans/${encodeURIComponent(planId)}`);
}

async function loadPlaybook(planId, refresh = false) {
  if (!planId) {
    state.playbook = null;
    return;
  }
  state.selectedPlanId = planId;
  state.playbook = await rpc.api("GET", `/plans/${encodeURIComponent(planId)}/playbook`, {
    query: refresh ? { refresh: "1" } : undefined,
  });
}

async function loadAudit(planId) {
  if (!planId) {
    state.audit = null;
    return;
  }
  state.selectedPlanId = planId;
  state.audit = await rpc.api("GET", `/plans/${encodeURIComponent(planId)}/audit`, {
    query: { verify_chain: "true" },
  });
}

async function refreshActiveView() {
  showBanner("");
  try {
    await loadOverview();
    if (state.view === "detail" && state.selectedPlanId) {
      await loadPlanDetail(state.selectedPlanId);
    } else if (state.view === "playbook" && state.selectedPlanId) {
      await loadPlaybook(state.selectedPlanId, false);
    } else if (state.view === "audit" && state.selectedPlanId) {
      await loadAudit(state.selectedPlanId);
    }
    render();
  } catch (err) {
    showBanner(err.message || "加载数据失败", "error");
    render();
  }
}

async function switchView(view, planId) {
  state.view = view;
  if (planId) state.selectedPlanId = planId;
  for (const tab of els.tabs) {
    const active = tab.dataset.view === view;
    tab.classList.toggle("is-active", active);
    tab.setAttribute("aria-selected", String(active));
  }
  await refreshActiveView();
}

function renderPlanSelectorBar(onSelect) {
  const select = el(
    "select",
    {
      className: "ho-select",
      "aria-label": "选择交接计划",
      onChange: (e) => onSelect(e.target.value),
    },
    state.plans.map((p) => {
      const sm = STATUS_META[p.status] ? STATUS_META[p.status].label : p.status;
      return el("option", {
        value: p.plan_id,
        selected: p.plan_id === state.selectedPlanId,
        text: `${p.plan_id} · ${formatEmp(p.from_employee)} → ${formatEmp(p.to_employee)}（${sm}）`,
      });
    })
  );
  return el("div", { className: "ho-toolbar" }, [
    el("div", { className: "ho-filters" }, [
      el("span", { className: "ho-muted", text: "当前交接计划：" }),
      select,
    ]),
  ]);
}

function renderEmptyState(msg) {
  return el("div", { className: "ho-empty" }, [
    el("p", { text: msg }),
    el("button", {
      type: "button",
      className: "ho-btn ho-btn-primary",
      text: "新建员工交接预演",
      onClick: () => openCreateModal(),
    }),
  ]);
}

function renderOverviewView() {
  const st = (state.health && state.health.stats) || {};
  const kpis = [
    { label: "交接计划总数", val: st.total_plans || 0 },
    { label: "预演就绪（可执行）", val: st.draft_plans || 0 },
    { label: "存在阻断风险", val: st.blocked_plans || 0 },
    { label: "已完成原子交接", val: st.executed_plans || 0 },
    { label: "已一键回滚", val: st.rolled_back_plans || 0 },
    { label: "纳管业务资产", val: st.tracked_assets || 0 },
  ];

  const kpiGrid = el(
    "section",
    { className: "ho-kpi-grid" },
    kpis.map((k) =>
      el("div", { className: "ho-kpi" }, [
        el("div", { className: "ho-kpi-label", text: k.label }),
        el("div", { className: "ho-kpi-val", text: String(k.val) }),
      ])
    )
  );

  const statusFilter = el(
    "select",
    {
      className: "ho-select",
      "aria-label": "按状态筛选",
      onChange: (e) => {
        state.filterStatus = e.target.value;
        render();
      },
    },
    [
      { v: "all", t: "全部状态" },
      { v: "draft", t: "预演就绪" },
      { v: "blocked", t: "阻断待修复" },
      { v: "executed", t: "已完成交接" },
      { v: "rolled_back", t: "已一键回滚" },
    ].map((opt) => el("option", { value: opt.v, selected: state.filterStatus === opt.v, text: opt.t }))
  );

  const searchInput = el("input", {
    className: "ho-input",
    type: "search",
    placeholder: "搜索单号、离职人或接任人",
    value: state.filterQuery,
    onInput: (e) => {
      state.filterQuery = e.target.value;
      render();
    },
  });

  const toolbar = el("div", { className: "ho-toolbar" }, [
    el("div", { className: "ho-filters" }, [statusFilter, searchInput]),
    el("span", { className: "ho-muted", text: `共 ${state.plans.length} 份交接计划` }),
  ]);

  const kw = state.filterQuery.trim().toLowerCase();
  const filtered = state.plans.filter((p) => {
    if (state.filterStatus !== "all" && p.status !== state.filterStatus) return false;
    if (!kw) return true;
    const hay = `${p.plan_id} ${formatEmp(p.from_employee)} ${formatEmp(p.to_employee)}`.toLowerCase();
    return hay.includes(kw);
  });

  if (filtered.length === 0) {
    return el("div", null, [
      kpiGrid,
      toolbar,
      renderEmptyState(state.plans.length === 0 ? "还没有员工交接计划，点击下方按钮立即盘点 6 类业务资产并生成预演计划。" : "没有符合当前筛选条件的交接计划。"),
    ]);
  }

  const list = el(
    "div",
    { className: "ho-list" },
    filtered.map((p) => {
      const cardCls = `ho-card${p.blocker_count > 0 ? " has-blocker" : ""}${p.plan_id === state.selectedPlanId ? " is-selected" : ""}`;
      return el("article", { className: cardCls }, [
        el("div", { className: "ho-card-head" }, [
          el("div", { className: "ho-card-title-row" }, [
            el("span", { className: "ho-card-name", text: `${formatEmp(p.from_employee)} → ${formatEmp(p.to_employee)}` }),
            statusBadge(p.status),
            el("span", { className: "ho-badge", text: handoverTypeText(p.handover_type) }),
          ]),
          el("div", { className: "ho-action-group" }, [
            el("button", {
              type: "button",
              className: "ho-btn ho-btn-sm ho-btn-primary",
              text: "盘点与执行",
              onClick: () => switchView("detail", p.plan_id),
            }),
            el("button", {
              type: "button",
              className: "ho-btn ho-btn-sm",
              text: "交接手册",
              onClick: () => switchView("playbook", p.plan_id),
            }),
            el("button", {
              type: "button",
              className: "ho-btn ho-btn-sm",
              text: "审计核验",
              onClick: () => switchView("audit", p.plan_id),
            }),
          ]),
        ]),
        el("div", { className: "ho-meta-line" }, [
          el("span", { className: "ho-mono", text: `计划号：${p.plan_id}` }),
          el("span", { text: `盘点资产：${p.total_assets} 项` }),
          el("span", { text: `阻断风险：${p.blocker_count} 条` }),
          el("span", { text: `重点提醒：${p.warning_count} 条` }),
          el("span", { text: `创建时间：${formatTime(p.created_at)}` }),
        ]),
      ]);
    })
  );

  return el("div", null, [kpiGrid, toolbar, list]);
}

function renderDetailView() {
  if (state.plans.length === 0) {
    return renderEmptyState("暂无交接计划，请先新建交接预演。");
  }
  const selector = renderPlanSelectorBar((pid) => switchView("detail", pid));
  const d = state.planDetail;
  if (!d) {
    return el("div", null, [selector, el("div", { className: "ho-empty", text: "正在加载交接计划详情..." })]);
  }

  const summary = d.summary || {};
  const counts = summary.counts_by_type || {};

  // Action bar: atomic execute or one-click rollback
  const actionControls = [];
  if (d.status === "draft") {
    const noteInput = el("input", {
      className: "ho-input",
      type: "text",
      placeholder: "审批备注（可选，例如：主管已核对确认）",
      value: state.execNote,
      onInput: (e) => {
        state.execNote = e.target.value;
      },
    });
    actionControls.push(noteInput);
    if ((summary.warning_count || 0) > 0) {
      actionControls.push(
        el("label", { className: "ho-check-label" }, [
          el("input", {
            type: "checkbox",
            checked: state.ackWarnings,
            onChange: (e) => {
              state.ackWarnings = e.target.checked;
            },
          }),
          `已确认 ${summary.warning_count} 条提醒事项`,
        ])
      );
    }
    actionControls.push(
      el("button", {
        type: "button",
        className: "ho-btn ho-btn-primary",
        text: "一键原子执行交接",
        onClick: () => executeCurrentPlan(d),
      })
    );
  } else if (d.status === "blocked") {
    actionControls.push(
      el("span", { className: "ho-badge ho-badge-danger", text: `存在 ${summary.blocker_count || 0} 条阻断风险，已拦截执行` }),
      el("button", { type: "button", className: "ho-btn ho-btn-primary", disabled: true, text: "无法执行（需先修复阻断项）" })
    );
  } else if (d.status === "executed") {
    const rec = d.execution || {};
    actionControls.push(
      el("span", { className: "ho-badge ho-badge-ok ho-mono", text: `交接凭证：${(rec.receipt_sha256 || "").slice(0, 16)}…` }),
      el("button", {
        type: "button",
        className: "ho-btn ho-btn-danger",
        text: "误操作一键回滚",
        onClick: () => openRollbackModal(d),
      })
    );
  } else if (d.status === "rolled_back") {
    const rb = d.rollback || {};
    actionControls.push(
      el("span", { className: "ho-badge ho-badge-warn", text: `已于 ${formatTime(rb.rolled_back_at)} 一键回滚（原因：${rb.reason || "-"}）` })
    );
  }

  const headPanel = el("section", { className: "ho-panel" }, [
    el("div", { className: "ho-card-head" }, [
      el("div", { className: "ho-card-title-row" }, [
        el("span", { className: "ho-card-name", text: `${formatEmp(d.from_employee)} → ${formatEmp(d.to_employee)}` }),
        statusBadge(d.status),
        el("span", { className: "ho-badge", text: handoverTypeText(d.handover_type) }),
        d.effective_date ? el("span", { className: "ho-badge", text: `生效日：${d.effective_date}` }) : null,
      ]),
      el("div", { className: "ho-action-group" }, [
        el("button", {
          type: "button",
          className: "ho-btn ho-btn-sm",
          text: "查看《客户交接手册》",
          onClick: () => switchView("playbook", d.plan_id),
        }),
        el("button", {
          type: "button",
          className: "ho-btn ho-btn-sm",
          text: "审计链核验",
          onClick: () => switchView("audit", d.plan_id),
        }),
      ]),
    ]),
    el("div", { className: "ho-meta-line" }, [
      el("span", { className: "ho-mono", text: `计划号：${d.plan_id}` }),
      d.reason ? el("span", { text: `说明：${d.reason}` }) : null,
      el("span", { text: `逾期资产：${summary.overdue_count || 0} 项` }),
      el("span", { text: `高价值资产：${summary.high_value_count || 0} 项` }),
      ...Object.entries(summary.amount_cents_by_currency || {}).map(([cur, cents]) =>
        el("span", { text: `涉及金额(${cur})：${formatMoney(cents, cur)}` })
      ),
    ]),
    el("div", { className: "ho-action-bar" }, [
      el("span", { className: "ho-muted", text: "原子操作区（执行前自动留存不可变快照，误操作可随时原样回滚）" }),
      el("div", { className: "ho-action-group" }, actionControls),
    ]),
  ]);

  // 6-category asset inventory cards
  const catGrid = el(
    "section",
    { className: "ho-cat-grid" },
    ASSET_TYPES.map((t) =>
      el("div", { className: "ho-cat-card" }, [
        el("div", { className: "ho-cat-name", text: t.label }),
        el("div", { className: "ho-cat-count", text: `${counts[t.key] || 0} 项` }),
      ])
    )
  );

  // Risks & high-value warnings
  const risks = Array.isArray(d.risks) ? d.risks : [];
  const riskPanel = el("section", { className: "ho-panel" }, [
    el("div", { className: "ho-card-head" }, [
      el("h3", { className: "ho-section-title", text: `交接风险与高价值预警（${risks.length} 条）` }),
      el("div", { className: "ho-action-group" }, [
        el("span", { className: "ho-badge ho-badge-danger", text: `阻断 ${summary.blocker_count || 0}` }),
        el("span", { className: "ho-badge ho-badge-warn", text: `提醒 ${summary.warning_count || 0}` }),
        el("span", { className: "ho-badge ho-badge-accent", text: `提示 ${summary.info_count || 0}` }),
      ]),
    ]),
    risks.length === 0
      ? el("div", { className: "ho-muted", text: "未检测到风险项，可直接执行原子交接。" })
      : el(
          "div",
          { className: "ho-alerts" },
          risks.map((r) => {
            const sevLabel = r.severity === "blocker" ? "阻断" : r.severity === "warning" ? "提醒" : "提示";
            return el("div", { className: `ho-alert ho-alert-${r.severity || "info"}` }, [
              el("div", { text: `【${sevLabel}】${r.message}` }),
              r.suggestion ? el("div", { className: "ho-alert-sub", text: `处理建议：${r.suggestion}` }) : null,
            ]);
          })
        ),
  ]);

  // Asset transition & live ownership table
  const liveMap = Object.fromEntries((d.live_asset_states || []).map((a) => [a.asset_id, a]));
  const actions = Array.isArray(d.actions) ? d.actions : [];
  const tablePanel = el("section", { className: "ho-panel" }, [
    el("h3", { className: "ho-section-title", text: `6 类资产交接清单与实时归属（共 ${actions.length} 项）` }),
    el("div", { className: "ho-table-wrap" }, [
      el("table", { className: "ho-table" }, [
        el("thead", null, [
          el("tr", null, [
            el("th", { text: "资产类型" }),
            el("th", { text: "资产名称 / 编号" }),
            el("th", { text: "关联客户" }),
            el("th", { className: "num", text: "金额" }),
            el("th", { className: "num", text: "逾期" }),
            el("th", { text: "计划移交" }),
            el("th", { text: "当前实时归属" }),
          ]),
        ]),
        el(
          "tbody",
          null,
          actions.map((act) => {
            const live = liveMap[act.asset_id];
            const liveOwner = live ? live.current_owner_id : act.from_owner_id;
            const overdueTxt = act.overdue_days > 0 ? `逾期 ${act.overdue_days} 天` : "-";
            return el("tr", null, [
              el("td", null, [el("span", { className: "ho-badge", text: ASSET_TYPE_MAP[act.asset_type] || act.asset_type })]),
              el("td", null, [
                el("div", { text: act.title }),
                el("div", { className: "ho-muted ho-mono", text: act.asset_id }),
              ]),
              el("td", { text: act.customer_name || act.customer_id || "-" }),
              el("td", { className: "num", text: formatMoney(act.amount_cents, act.currency) }),
              el("td", {
                className: "num",
                text: overdueTxt,
              }),
              el("td", { text: `${act.from_owner_id || "-"} → ${act.to_owner_id || "未指派"}` }),
              el("td", null, [
                el("span", {
                  className: `ho-badge ${liveOwner === act.to_owner_id ? "ho-badge-ok" : ""}`,
                  text: liveOwner || "-",
                }),
              ]),
            ]);
          })
        ),
      ]),
    ]),
  ]);

  return el("div", null, [selector, headPanel, catGrid, riskPanel, tablePanel]);
}

function renderPlaybookView() {
  if (state.plans.length === 0) {
    return renderEmptyState("暂无交接计划，请先创建预演计划后再汇编《客户交接手册》。");
  }
  const selector = renderPlanSelectorBar((pid) => switchView("playbook", pid));
  const pb = state.playbook;
  if (!pb) {
    return el("div", null, [selector, el("div", { className: "ho-empty", text: "正在汇编《客户交接手册》..." })]);
  }

  const headPanel = el("section", { className: "ho-panel" }, [
    el("div", { className: "ho-card-head" }, [
      el("div", { className: "ho-card-title-row" }, [
        el("h3", { className: "ho-section-title", text: "《客户交接手册》与下周紧迫待办" }),
        el("span", { className: "ho-badge ho-badge-accent", text: `覆盖 ${pb.customer_count || 0} 家客户` }),
        el("span", { className: "ho-badge", text: `引用 ${pb.total_sources_cited || 0} 处原文来源` }),
      ]),
      el("div", { className: "ho-action-group" }, [
        el("button", {
          type: "button",
          className: "ho-btn ho-btn-sm",
          text: "补充客户纪要/承诺",
          onClick: () => openPlaybookEnrichModal(pb),
        }),
        el("button", {
          type: "button",
          className: "ho-btn ho-btn-sm",
          text: "重新汇编",
          onClick: async () => {
            try {
              await loadPlaybook(state.selectedPlanId, true);
              showBanner("已重新汇编最新《客户交接手册》", "success");
              render();
            } catch (err) {
              showBanner(err.message, "error");
            }
          },
        }),
        el("button", {
          type: "button",
          className: "ho-btn ho-btn-sm ho-btn-primary",
          text: "一键复制手册",
          onClick: () => copyToClipboard(pb.markdown || "", "《客户交接手册》"),
        }),
      ]),
    ]),
    el("div", { className: "ho-meta-line" }, [
      el("span", { text: `交出人：${formatEmp(pb.from_employee)}` }),
      el("span", { text: `接任人：${formatEmp(pb.to_employee)}` }),
      el("span", { text: `基准日期：${pb.reference_date || "-"}` }),
      el("span", { className: "ho-mono", text: `摘要校验：${(pb.content_sha256 || "").slice(0, 16)}…` }),
    ]),
  ]);

  const todos = Array.isArray(pb.top_next_week_todos) ? pb.top_next_week_todos : [];
  const todoPanel = el("section", { className: "ho-panel" }, [
    el("h3", { className: "ho-section-title", text: `接任人下周最紧迫 Top 待办清单（${todos.length} 项）` }),
    todos.length === 0
      ? el("div", { className: "ho-muted", text: "暂无高优紧急待办，按常规节奏完成客户对接通知即可。" })
      : el(
          "div",
          { className: "ho-timeline" },
          todos.map((td) => {
            const pCls = td.priority === "P0" ? "ho-badge-danger" : td.priority === "P1" ? "ho-badge-warn" : "ho-badge-accent";
            return el("div", { className: "ho-timeline-item" }, [
              el("div", { className: "ho-card-title-row" }, [
                el("span", { className: `ho-badge ${pCls}`, text: `${td.priority} · #${td.rank}` }),
                el("strong", { text: td.title }),
                td.due_date ? el("span", { className: "ho-badge", text: `截止：${td.due_date}` }) : null,
              ]),
              el("div", { className: "ho-muted", text: `建议动作：${td.action}` }),
              el("div", { className: "ho-meta-line" }, [
                el("span", { text: `客户：${td.customer_name || "通用事项"}` }),
                el("span", { text: `原文来源：${(td.source_refs || []).join("；")}` }),
              ]),
            ]);
          })
        ),
  ]);

  const customers = Array.isArray(pb.customers) ? pb.customers : [];
  const custPanel = el("section", { className: "ho-panel" }, [
    el("h3", { className: "ho-section-title", text: "客户交接优先级排序" }),
    customers.length === 0
      ? el("div", { className: "ho-muted", text: "当前计划尚未关联具体客户档案。" })
      : el("div", { className: "ho-table-wrap" }, [
          el("table", { className: "ho-table" }, [
            el("thead", null, [
              el("tr", null, [
                el("th", { text: "客户名称" }),
                el("th", { text: "风险等级" }),
                el("th", { className: "num", text: "紧急度" }),
                el("th", { className: "num", text: "年合作额" }),
                el("th", { className: "num", text: "逾期应收" }),
                el("th", { className: "num", text: "在途订单 / 承诺" }),
              ]),
            ]),
            el(
              "tbody",
              null,
              customers.map((c) => {
                const rCls = c.risk_level === "高危" ? "ho-badge-danger" : c.risk_level === "关注" ? "ho-badge-warn" : "ho-badge-ok";
                return el("tr", null, [
                  el("td", { text: c.customer_name }),
                  el("td", null, [el("span", { className: `ho-badge ${rCls}`, text: c.risk_level || "稳健" })]),
                  el("td", { className: "num", text: String(c.urgency_score || 0) }),
                  el("td", { className: "num", text: formatMoney(c.annual_value_cents, c.currency) }),
                  el("td", { className: "num", text: formatMoney(c.overdue_receivable_cents, c.currency) }),
                  el("td", { className: "num", text: `${c.active_orders_count || 0} 单 / ${c.open_promises_count || 0} 项` }),
                ]);
              })
            ),
          ]),
        ]),
  ]);

  const mdPanel = el("section", { className: "ho-panel" }, [
    el("div", { className: "ho-card-head" }, [
      el("h3", { className: "ho-section-title", text: "手册全文预览（Markdown）" }),
      el("button", {
        type: "button",
        className: "ho-btn ho-btn-sm",
        text: "复制全文",
        onClick: () => copyToClipboard(pb.markdown || "", "《客户交接手册》全文"),
      }),
    ]),
    el("pre", { className: "ho-pre", text: pb.markdown || "" }),
  ]);

  return el("div", null, [selector, headPanel, todoPanel, custPanel, mdPanel]);
}

function renderAuditView() {
  if (state.plans.length === 0) {
    return renderEmptyState("暂无交接计划，请先创建交接预演计划。");
  }
  const selector = renderPlanSelectorBar((pid) => switchView("audit", pid));
  const au = state.audit;
  if (!au) {
    return el("div", null, [selector, el("div", { className: "ho-empty", text: "正在核验防篡改审计链..." })]);
  }

  const verifyPanel = el("section", { className: "ho-panel" }, [
    el("div", { className: "ho-card-head" }, [
      el("div", { className: "ho-card-title-row" }, [
        el("h3", { className: "ho-section-title", text: "SHA-256 防篡改审计链核验" }),
        el("span", {
          className: `ho-badge ${au.chain_valid ? "ho-badge-ok" : "ho-badge-danger"}`,
          text: au.chain_valid ? "校验通过 · 链条完整可信" : "校验异常 · 疑似被篡改",
        }),
        statusBadge(au.status),
      ]),
      el("div", { className: "ho-action-group" }, [
        el("button", {
          type: "button",
          className: "ho-btn ho-btn-sm",
          text: "重新核验",
          onClick: async () => {
            await loadAudit(state.selectedPlanId);
            showBanner(state.audit && state.audit.chain_valid ? "SHA-256 审计链重新核验通过" : "审计链校验异常", state.audit && state.audit.chain_valid ? "success" : "error");
            render();
          },
        }),
        el("button", {
          type: "button",
          className: "ho-btn ho-btn-sm ho-btn-primary",
          text: "复制审计报告",
          onClick: () => copyToClipboard(au.report_markdown || "", "交接审计报告"),
        }),
      ]),
    ]),
    el("div", { className: "ho-muted", text: au.chain_check_message || "" }),
    au.execution
      ? el("div", { className: "ho-meta-line" }, [
          el("span", { text: `执行单号：${au.execution.execution_id}` }),
          el("span", { text: `执行人：${au.execution.executor}` }),
          el("span", { text: `移交数：${au.execution.transferred_count} 项` }),
          el("span", { className: "ho-mono", text: `交接凭证：${au.execution.receipt_sha256}` }),
        ])
      : null,
    au.rollback
      ? el("div", { className: "ho-meta-line" }, [
          el("span", { text: `回滚单号：${au.rollback.rollback_id}` }),
          el("span", { text: `操作人：${au.rollback.operator}` }),
          el("span", { text: `原因：${au.rollback.reason}` }),
          el("span", { className: "ho-mono", text: `回滚凭证：${au.rollback.receipt_sha256}` }),
        ])
      : null,
  ]);

  const trail = Array.isArray(au.audit_trail) ? au.audit_trail : [];
  const timelinePanel = el("section", { className: "ho-panel" }, [
    el("h3", { className: "ho-section-title", text: `不可变哈希审计时间线（${trail.length} 条记录）` }),
    el(
      "div",
      { className: "ho-timeline" },
      trail.map((evt) =>
        el("div", { className: "ho-timeline-item" }, [
          el("div", { className: "ho-card-title-row" }, [
            el("span", { className: "ho-badge ho-badge-accent", text: `#${evt.seq} · ${evt.event_type}` }),
            el("span", { className: "ho-muted", text: `操作人：${evt.actor}` }),
            el("span", { className: "ho-muted", text: formatTime(evt.timestamp) }),
          ]),
          el("div", { text: evt.summary }),
          el("div", {
            className: "ho-muted ho-mono",
            text: `前序哈希 ${(evt.prev_hash || "").slice(0, 14)} → 当前哈希 ${(evt.event_hash || "").slice(0, 14)}`,
          }),
        ])
      )
    ),
  ]);

  return el("div", null, [selector, verifyPanel, timelinePanel]);
}

function render() {
  els.root.replaceChildren();
  if (state.view === "overview") {
    els.root.appendChild(renderOverviewView());
  } else if (state.view === "detail") {
    els.root.appendChild(renderDetailView());
  } else if (state.view === "playbook") {
    els.root.appendChild(renderPlaybookView());
  } else {
    els.root.appendChild(renderAuditView());
  }
}

// --- Actions ---

async function executeCurrentPlan(plan) {
  try {
    const res = await rpc.api("POST", `/plans/${encodeURIComponent(plan.plan_id)}/execute`, {
      body: {
        executor: state.userId || "hr_admin",
        idempotency_key: `ui-exec-${plan.plan_id}`,
        expected_plan_hash: plan.plan_hash || "",
        note: state.execNote.trim(),
        require_warning_ack: false,
        acknowledge_warnings: state.ackWarnings,
      },
    });
    state.execNote = "";
    state.ackWarnings = false;
    showBanner(`原子交接执行成功！已移交 ${res.execution.transferred_count} 项资产，凭证 ${res.execution.receipt_sha256.slice(0, 16)}…`, "success");
    await refreshActiveView();
  } catch (err) {
    showBanner(err.message || "执行交接失败", "error");
  }
}

function openRollbackModal(plan) {
  els.formRollback.reset();
  els.formRollback.elements.plan_id.value = plan.plan_id;
  els.rollbackTargetDesc.textContent = `计划 ${plan.plan_id}（${formatEmp(plan.from_employee)} → ${formatEmp(plan.to_employee)}）将原子恢复至交接前快照状态，同时完整保留历史审计链。`;
  els.modalRollback.showModal();
}

function openPlaybookEnrichModal(pb) {
  els.formPbEnrich.reset();
  els.formPbEnrich.elements.plan_id.value = state.selectedPlanId;
  if (pb && Array.isArray(pb.customers) && pb.customers.length > 0) {
    els.formPbEnrich.elements.customer_name.value = pb.customers[0].customer_name || "";
  }
  els.modalPbEnrich.showModal();
}

function appendAssetRow(item = {}) {
  const typeSelect = el(
    "select",
    { className: "asset-type", "aria-label": "资产类型" },
    ASSET_TYPES.map((t) => el("option", { value: t.key, selected: (item.type || "customer") === t.key, text: t.label }))
  );
  const titleInput = el("input", { className: "asset-title", type: "text", placeholder: "资产名称", value: item.title || "" });
  const custInput = el("input", { className: "asset-customer", type: "text", placeholder: "关联客户", value: item.customer_name || "" });
  const amountInput = el("input", {
    className: "asset-amount",
    type: "number",
    min: "0",
    step: "100",
    placeholder: "金额(元)",
    value: item.amount_yuan !== undefined ? String(item.amount_yuan) : "",
  });
  const overdueInput = el("input", {
    className: "asset-overdue",
    type: "number",
    min: "0",
    step: "1",
    placeholder: "逾期天",
    value: item.overdue_days !== undefined ? String(item.overdue_days) : "",
  });
  const assigneeInput = el("input", {
    className: "asset-assignee",
    type: "text",
    placeholder: "单独接任人",
    value: item.assignee_id || "",
  });
  const row = el("div", { className: "ho-asset-row" }, [
    typeSelect,
    titleInput,
    custInput,
    amountInput,
    overdueInput,
    assigneeInput,
    el("button", {
      type: "button",
      className: "ho-btn ho-btn-sm ho-btn-danger",
      text: "删",
      onClick: () => row.remove(),
    }),
  ]);
  row.dataset.assetId = item.id || "";
  els.createAssetsList.appendChild(row);
}

function fillDemoPlan() {
  const f = els.formCreate.elements;
  f.handover_type.value = "offboarding";
  f.from_employee.value = "林敏 (emp_lin)";
  f.to_employee.value = "陈浩 (emp_chen)";
  f.reason.value = "核心海外销售离职全量交接";
  f.from_department.value = "海外销售部";
  f.to_department.value = "海外销售部";
  f.effective_date.value = new Date().toISOString().slice(0, 10);
  f.fallback_approval.value = "mgr_zhou";
  els.createAssetsList.replaceChildren();
  const demoAssets = [
    { id: "cust_huasheng", type: "customer", title: "华晟精密贸易有限公司", customer_name: "华晟精密贸易有限公司", amount_yuan: 180000 },
    { id: "ord_2026_088", type: "order", title: "PO-2026-088 电机总成订单", customer_name: "华晟精密贸易有限公司", amount_yuan: 68000, overdue_days: 12 },
    { id: "ar_2026_055", type: "receivable", title: "INV-2026-055 尾款", customer_name: "华晟精密贸易有限公司", amount_yuan: 52000, overdue_days: 15 },
    { id: "portal_huasheng", type: "reconciliation_page", title: "华晟月度外部对账页", customer_name: "华晟精密贸易有限公司" },
    { id: "apr_901", type: "approval", title: "华晟临时授信延期审批", customer_name: "华晟精密贸易有限公司" },
    { id: "bot_eu_quote", type: "ai_assistant", title: "欧洲客户报价跟进助手", customer_name: "" },
  ];
  for (const a of demoAssets) appendAssetRow(a);
  els.createL2Details.open = true;
}

function openCreateModal() {
  els.formCreate.reset();
  els.createAssetsList.replaceChildren();
  appendAssetRow({ type: "customer", title: "重点客户档案", customer_name: "重点客户", amount_yuan: 120000 });
  els.createL2Details.open = false;
  els.modalCreate.showModal();
}

function collectAssetsFromModal() {
  const rows = Array.from(els.createAssetsList.querySelectorAll(".ho-asset-row"));
  const out = [];
  rows.forEach((row, idx) => {
    const type = row.querySelector(".asset-type").value;
    const title = row.querySelector(".asset-title").value.trim();
    const customerName = row.querySelector(".asset-customer").value.trim();
    const amountYuan = Number(row.querySelector(".asset-amount").value || 0);
    const overdueDays = Math.max(0, Math.floor(Number(row.querySelector(".asset-overdue").value || 0)));
    const assigneeId = row.querySelector(".asset-assignee").value.trim();
    if (!title) return;
    const id = row.dataset.assetId || `${type.slice(0, 4)}_${Date.now().toString(36)}_${idx + 1}`;
    const item = {
      id,
      type,
      title,
      customer_name: customerName,
      amount_cents: Math.round(Math.max(0, amountYuan) * 100),
      currency: "CNY",
      overdue_days: overdueDays,
      status: overdueDays > 0 ? "overdue" : type === "approval" ? "pending" : "active",
    };
    if (assigneeId) item.assignee_id = assigneeId;
    out.push(item);
  });
  return out;
}

// --- Event Bindings ---

for (const tab of els.tabs) {
  tab.addEventListener("click", () => switchView(tab.dataset.view));
}

els.btnRefresh.addEventListener("click", () => refreshActiveView());
els.btnOpenCreate.addEventListener("click", () => openCreateModal());
els.btnFillDemo.addEventListener("click", () => fillDemoPlan());
els.btnAddAssetRow.addEventListener("click", () => appendAssetRow({ type: "order" }));

document.querySelectorAll("[data-close-dialog]").forEach((btn) => {
  btn.addEventListener("click", () => {
    const dlg = document.getElementById(btn.dataset.closeDialog);
    if (dlg && dlg.open) dlg.close();
  });
});

els.formCreate.addEventListener("submit", async (e) => {
  e.preventDefault();
  const f = els.formCreate.elements;
  const fromEmp = parseEmpInput(f.from_employee.value, f.from_department.value);
  const toEmp = parseEmpInput(f.to_employee.value, f.to_department.value);
  const assets = collectAssetsFromModal();
  if (assets.length === 0) {
    showBanner("请至少填写一条业务资产，或点击「填入 6 类资产演示」快速生成", "error");
    els.createL2Details.open = true;
    return;
  }
  const payload = {
    handover_type: f.handover_type.value,
    reason: f.reason.value.trim(),
    effective_date: f.effective_date.value.trim(),
    created_by: state.userId || "hr_admin",
    from_employee: fromEmp,
    to_employee: toEmp,
    assets,
  };
  const fallbackApr = f.fallback_approval.value.trim();
  if (fallbackApr) {
    payload.fallback_assignees = { approval: fallbackApr };
  }
  try {
    const created = await rpc.api("POST", "/plans", { body: payload });
    els.modalCreate.close();
    showBanner(
      `已生成交接预演计划 ${created.plan_id}：盘点 ${created.summary.total_assets} 项资产（阻断 ${created.summary.blocker_count}，提醒 ${created.summary.warning_count}）`,
      created.summary.blocker_count > 0 ? "error" : "success"
    );
    await switchView("detail", created.plan_id);
  } catch (err) {
    showBanner(err.message || "生成交接预演失败", "error");
  }
});

els.formRollback.addEventListener("submit", async (e) => {
  e.preventDefault();
  const planId = els.formRollback.elements.plan_id.value;
  const reason = els.formRollback.elements.reason.value.trim();
  try {
    const res = await rpc.api("POST", `/plans/${encodeURIComponent(planId)}/rollback`, {
      body: {
        operator: state.userId || "hr_admin",
        reason,
        idempotency_key: `ui-rb-${planId}`,
      },
    });
    els.modalRollback.close();
    showBanner(`已完成一键原子回滚！已恢复 ${res.rollback.restored_count} 项资产，回滚凭证 ${res.rollback.receipt_sha256.slice(0, 16)}…`, "success");
    await refreshActiveView();
  } catch (err) {
    showBanner(err.message || "一键回滚失败", "error");
  }
});

els.formPbEnrich.addEventListener("submit", async (e) => {
  e.preventDefault();
  const f = els.formPbEnrich.elements;
  const planId = f.plan_id.value;
  const custName = f.customer_name.value.trim();
  const payload = {
    customers: [
      {
        customer_name: custName,
        contact_name: f.contact_name.value.trim(),
        health_status: f.health_status.value,
      },
    ],
  };
  const summary = f.interaction_summary.value.trim();
  if (summary) {
    payload.interactions = [
      {
        source_type: "meeting",
        customer_name: custName,
        summary,
        source_ref: f.source_ref.value.trim() || "交接补充纪要",
        sentiment: f.health_status.value === "at_risk" ? "negative" : "neutral",
      },
    ];
  }
  const promiseDesc = f.promise_desc.value.trim();
  if (promiseDesc) {
    payload.promises = [
      {
        customer_name: custName,
        description: promiseDesc,
        due_date: f.promise_due.value.trim(),
        severity: "high",
        status: "open",
        source_ref: f.source_ref.value.trim() || "交接补充承诺",
      },
    ];
  }
  try {
    state.playbook = await rpc.api("POST", `/plans/${encodeURIComponent(planId)}/playbook`, { body: payload });
    els.modalPbEnrich.close();
    showBanner("已将补充信息纳入并重新汇编《客户交接手册》", "success");
    render();
  } catch (err) {
    showBanner(err.message || "重新汇编手册失败", "error");
  }
});

async function boot() {
  await rpc.syncTheme();
  const ctx = await rpc.getContext();
  if (ctx && ctx.user && ctx.user.id) {
    state.userId = ctx.user.id;
  }
  await refreshActiveView();
}

boot();
