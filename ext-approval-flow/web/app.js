import { HostRPCClient } from "./rpc.js";

const rpc = new HostRPCClient();

const state = {
  view: "inbox", // inbox | all | templates
  listScope: "all", // all | submitted (inside 'all' tab)
  statusFilter: "all",
  searchQuery: "",
  currentUser: "",
  templates: [],
  requests: [],
  summary: {
    pending_my_action: 0,
    submitted_by_me: 0,
    total_pending: 0,
    total_approved: 0,
    total_rejected: 0,
    total_returned: 0,
    overdue_count: 0,
    audit_verified: true,
  },
  selectedRequestId: "",
  selectedDetail: null,
};

const STATUS_LABELS = {
  pending: "审批中",
  approved: "已通过",
  rejected: "已驳回",
  returned: "已退回修改",
  cancelled: "已撤回",
};

const STAGE_STATUS_LABELS = {
  waiting: "等待中",
  active: "当前审批中",
  approved: "已通过",
  rejected: "已驳回",
  returned: "已退回",
  cancelled: "已终止",
};

const MODE_LABELS = {
  serial: "逐级审批",
  all: "全员会签",
  any: "任一或签",
};

const ACTION_LABELS = {
  submit: "发起审批",
  approve: "同意",
  reject: "驳回",
  return: "退回修改",
  delegate: "转交他人",
  cancel: "发起人撤回",
  remind: "超时催办",
  resubmit: "修改再提交",
};

const CATEGORY_LABELS = {
  discount: "折扣与毛利特批",
  procurement: "采购付款",
  contract: "合同用印",
  expense: "费用报销",
  leave: "请假人事",
  high_risk: "高危操作",
  general: "通用审批",
};

const URGENCY_LABELS = {
  normal: "普通",
  high: "紧急",
  urgent: "特急",
};

function el(tag, attrs = {}, children = []) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "className") {
      node.className = v;
    } else if (k === "text") {
      node.textContent = String(v);
    } else if (k.startsWith("on") && typeof v === "function") {
      node.addEventListener(k.slice(2).toLowerCase(), v);
    } else if (k === "dataset" && typeof v === "object") {
      for (const [dk, dv] of Object.entries(v)) node.dataset[dk] = String(dv);
    } else {
      node.setAttribute(k, String(v));
    }
  }
  for (const child of children) {
    if (child === null || child === undefined || child === false) continue;
    node.appendChild(typeof child === "string" ? document.createTextNode(child) : child);
  }
  return node;
}

function clearNode(node) {
  while (node.firstChild) node.removeChild(node.firstChild);
}

function showBanner(msg, kind = "info") {
  const b = document.getElementById("status-banner");
  b.textContent = msg;
  b.className = "af-banner";
  if (kind === "error") b.classList.add("is-error");
  if (kind === "success") b.classList.add("is-success");
}

function hideBanner() {
  const b = document.getElementById("status-banner");
  b.className = "af-banner is-hidden";
  b.textContent = "";
}

function formatMoney(cents, currency = "CNY") {
  const n = Number(cents || 0) / 100;
  const prefix = currency === "CNY" ? "¥" : `${currency} `;
  return `${prefix}${n.toLocaleString("zh-CN", { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`;
}

function formatMargin(bps) {
  if (bps === null || bps === undefined) return "—";
  return `${(Number(bps) / 100).toFixed(2)}%`;
}

function formatTime(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  return d.toLocaleString("zh-CN", { hour12: false });
}

function parseYuanToCents(raw) {
  const cleaned = String(raw || "").replace(/[,，\s¥]/g, "");
  if (!cleaned) return 0;
  const num = Number(cleaned);
  if (!Number.isFinite(num) || num < 0) {
    throw new Error("请输入有效的非负金额数字");
  }
  return Math.round(num * 100);
}

function parsePercentToBps(raw) {
  const cleaned = String(raw || "").replace(/[%\s]/g, "");
  if (!cleaned) return undefined;
  const num = Number(cleaned);
  if (!Number.isFinite(num)) {
    throw new Error("请输入有效的毛利率百分比数字");
  }
  return Math.round(num * 100);
}

function describeCondition(c) {
  if (c.field === "amount_cents") {
    return `金额 ${c.op} ${formatMoney(c.value_int, "CNY")}`;
  }
  if (c.field === "margin_bps") {
    return `毛利率 ${c.op} ${formatMargin(c.value_int)}`;
  }
  const map = { category: "分类", department: "部门", urgency: "紧急度" };
  const val = c.op === "in" ? (c.value_list || []).join("/") : c.value_str;
  return `${map[c.field] || c.field} ${c.op} ${val}`;
}

function badgeForStatus(status) {
  const clsMap = {
    pending: "af-badge-pending",
    approved: "af-badge-approved",
    rejected: "af-badge-rejected",
    returned: "af-badge-returned",
    cancelled: "",
  };
  return el("span", {
    className: `af-badge ${clsMap[status] || ""}`.trim(),
    text: STATUS_LABELS[status] || status,
  });
}

async function loadTemplates() {
  const res = await rpc.api("GET", "/templates");
  state.templates = res.templates || [];
  const sel = document.getElementById("submit-template-select");
  clearNode(sel);
  for (const tpl of state.templates) {
    if (!tpl.active) continue;
    sel.appendChild(el("option", { value: tpl.template_id, text: `${tpl.name}（${CATEGORY_LABELS[tpl.category] || tpl.category}）` }));
  }
}

async function loadRequests() {
  const scope = state.view === "inbox" ? "inbox" : state.listScope;
  const query = { scope };
  if (state.view === "all" && state.statusFilter && state.statusFilter !== "all") {
    query.status = state.statusFilter;
  }
  if (state.searchQuery.trim()) {
    query.q = state.searchQuery.trim();
  }
  const res = await rpc.api("GET", "/requests", { query });
  state.requests = res.requests || [];
  state.summary = res.summary || state.summary;
  if (res.actor) state.currentUser = res.actor;

  if (state.selectedRequestId) {
    const stillVisible = state.requests.some((r) => r.request_id === state.selectedRequestId);
    if (stillVisible) {
      await loadDetail(state.selectedRequestId, false);
    } else if (state.requests.length > 0) {
      await loadDetail(state.requests[0].request_id, false);
    } else {
      state.selectedRequestId = "";
      state.selectedDetail = null;
    }
  } else if (state.requests.length > 0) {
    await loadDetail(state.requests[0].request_id, false);
  } else {
    state.selectedDetail = null;
  }
}

async function loadDetail(requestId, shouldRender = true) {
  if (!requestId) return;
  state.selectedRequestId = requestId;
  try {
    state.selectedDetail = await rpc.api("GET", `/requests/${encodeURIComponent(requestId)}`);
  } catch (err) {
    showBanner(err.message, "error");
    state.selectedDetail = null;
  }
  if (shouldRender) render();
}

async function refreshAll() {
  hideBanner();
  try {
    await loadTemplates();
    await loadRequests();
  } catch (err) {
    showBanner(err.message || "加载审批数据失败", "error");
  }
  render();
}

function renderKPIStrip() {
  const s = state.summary;
  const auditCard = el("div", { className: `af-kpi ${s.audit_verified ? "af-kpi-ok" : "af-kpi-danger"}` }, [
    el("div", { className: "af-kpi-label", text: "防篡改审计校验" }),
    el("div", { className: "af-kpi-val", text: s.audit_verified ? "校验通过" : "发现异常" }),
  ]);
  return el("section", { className: "af-kpi-grid", "aria-label": "审批总览" }, [
    el("div", { className: "af-kpi" }, [
      el("div", { className: "af-kpi-label", text: "待我审批" }),
      el("div", { className: "af-kpi-val", text: s.pending_my_action || 0 }),
    ]),
    el("div", { className: "af-kpi" }, [
      el("div", { className: "af-kpi-label", text: "全员审批中" }),
      el("div", { className: "af-kpi-val", text: s.total_pending || 0 }),
    ]),
    el("div", { className: `af-kpi ${(s.overdue_count || 0) > 0 ? "af-kpi-warn" : ""}`.trim() }, [
      el("div", { className: "af-kpi-label", text: "已超时待催办" }),
      el("div", { className: "af-kpi-val", text: s.overdue_count || 0 }),
    ]),
    el("div", { className: "af-kpi af-kpi-ok" }, [
      el("div", { className: "af-kpi-label", text: "已通过归档" }),
      el("div", { className: "af-kpi-val", text: s.total_approved || 0 }),
    ]),
    auditCard,
  ]);
}

function isMyPendingTurn(req) {
  if (!req || req.status !== "pending" || !state.currentUser) return false;
  const pending = req.pending_approvers || [];
  return pending.some((u) => u.toLowerCase() === state.currentUser.toLowerCase());
}

function isMySubmitted(req) {
  if (!req || !state.currentUser) return false;
  return String(req.applicant || "").toLowerCase() === state.currentUser.toLowerCase();
}

function renderRequestRow(req) {
  const selected = req.request_id === state.selectedRequestId;
  const badges = [badgeForStatus(req.status)];
  if (req.sla_overdue) {
    badges.push(el("span", { className: "af-badge af-badge-overdue", text: "已超时" }));
  }
  if (req.urgency && req.urgency !== "normal") {
    badges.push(el("span", { className: "af-badge af-badge-warn", text: URGENCY_LABELS[req.urgency] || req.urgency }));
  }

  const actions = [];
  if (isMyPendingTurn(req)) {
    actions.push(
      el("button", {
        type: "button",
        className: "af-btn af-btn-sm af-btn-success",
        text: "同意",
        onClick: (ev) => {
          ev.stopPropagation();
          openDecisionModal(req, "approve");
        },
      }),
      el("button", {
        type: "button",
        className: "af-btn af-btn-sm af-btn-danger",
        text: "驳回",
        onClick: (ev) => {
          ev.stopPropagation();
          openDecisionModal(req, "reject");
        },
      }),
    );
  } else if (req.status === "returned" && isMySubmitted(req)) {
    actions.push(
      el("button", {
        type: "button",
        className: "af-btn af-btn-sm af-btn-primary",
        text: "修改再提交",
        onClick: (ev) => {
          ev.stopPropagation();
          openResubmitModal(req);
        },
      }),
    );
  }

  const stageSummary =
    req.stages && req.stages[req.current_stage_index]
      ? `当前节点：${req.stages[req.current_stage_index].name}`
      : "";

  return el(
    "article",
    {
      className: `af-row-card ${selected ? "is-selected" : ""}`.trim(),
      onClick: () => loadDetail(req.request_id, true),
    },
    [
      el("div", { className: "af-row-main" }, [
        el("div", { className: "af-row-title-line" }, [
          el("span", { className: "af-row-title", text: req.title }),
          ...badges,
        ]),
        el("div", { className: "af-row-meta" }, [
          el("span", { text: `${req.request_no} · ${req.template_name}` }),
          el("span", { text: `金额 ${formatMoney(req.amount_cents, req.currency)}` }),
          req.margin_bps !== null && req.margin_bps !== undefined
            ? el("span", { text: `毛利率 ${formatMargin(req.margin_bps)}` })
            : null,
          el("span", { text: `发起人 ${req.applicant}` }),
          stageSummary ? el("span", { text: stageSummary }) : null,
        ]),
      ]),
      actions.length > 0 ? el("div", { className: "af-row-actions" }, actions) : null,
    ],
  );
}

function renderDetailPane() {
  if (!state.selectedDetail || !state.selectedDetail.request) {
    return el("aside", { className: "af-card" }, [
      el("div", { className: "af-empty", text: "点击左侧任意审批单，查看审批节点进度、一键处理与防篡改留痕记录。" }),
    ]);
  }
  const { request: req, audit_trail: trail = [], audit_verification: ver = {} } = state.selectedDetail;
  const actionButtons = [];

  if (isMyPendingTurn(req)) {
    actionButtons.push(
      el("button", { type: "button", className: "af-btn af-btn-success", text: "同意通过", onClick: () => openDecisionModal(req, "approve") }),
      el("button", { type: "button", className: "af-btn af-btn-danger", text: "驳回", onClick: () => openDecisionModal(req, "reject") }),
      el("button", { type: "button", className: "af-btn af-btn-warn", text: "退回修改", onClick: () => openDecisionModal(req, "return") }),
      el("button", { type: "button", className: "af-btn", text: "转交他人", onClick: () => openDecisionModal(req, "delegate") }),
    );
  }
  if (req.status === "pending") {
    actionButtons.push(
      el("button", { type: "button", className: "af-btn", text: "催办当前审批人", onClick: () => runQuickRemind(req) }),
    );
  }
  if (req.status === "returned" && isMySubmitted(req)) {
    actionButtons.push(
      el("button", { type: "button", className: "af-btn af-btn-primary", text: "修改再提交", onClick: () => openResubmitModal(req) }),
    );
  }
  if ((req.status === "pending" || req.status === "returned") && isMySubmitted(req)) {
    actionButtons.push(
      el("button", { type: "button", className: "af-btn af-btn-danger", text: "撤回申请", onClick: () => openDecisionModal(req, "cancel") }),
    );
  }

  const stageNodes = (req.stages || []).map((st, idx) => {
    const isAct = st.status === "active";
    const voteLines = (st.votes || []).map((v) =>
      el("div", {
        className: "af-row-meta",
        text: `${v.approver} · ${ACTION_LABELS[v.decision] || v.decision} · ${formatTime(v.acted_at)}${v.comment ? ` · 「${v.comment}」` : ""}`,
      }),
    );
    const delegLines = (st.delegations || []).map((d) =>
      el("div", {
        className: "af-row-meta",
        text: `转交：${d.from_user} → ${d.to_user} · ${formatTime(d.delegated_at)}${d.comment ? ` · 「${d.comment}」` : ""}`,
      }),
    );
    return el("div", { className: `af-stage-item ${isAct ? "is-active" : ""}`.trim() }, [
      el("div", { className: "af-stage-head" }, [
        el("strong", { text: `第 ${idx + 1} 级 · ${st.name}` }),
        el("span", { className: "af-badge", text: `${MODE_LABELS[st.mode] || st.mode} · ${STAGE_STATUS_LABELS[st.status] || st.status}` }),
      ]),
      el("div", { className: "af-row-meta" }, [
        el("span", { text: `审批人：${(st.approvers || []).join("、")}` }),
        st.cc && st.cc.length > 0 ? el("span", { text: `抄送：${st.cc.join("、")}` }) : null,
        st.due_at ? el("span", { text: `截止：${formatTime(st.due_at)}` }) : null,
        st.reminder_count > 0 ? el("span", { text: `已催办 ${st.reminder_count} 次` }) : null,
      ]),
      ...delegLines,
      ...voteLines,
    ]);
  });

  const auditNodes = trail.map((e) =>
    el("div", { className: "af-audit-item" }, [
      el("div", {
        text: `#${e.seq} ${e.actor} · ${ACTION_LABELS[e.action] || e.action}${e.target_user ? ` → ${e.target_user}` : ""} · ${formatTime(e.created_at)}`,
      }),
      e.comment ? el("div", { className: "af-muted", text: `意见：${e.comment}` }) : null,
      el("div", { className: "af-mono af-muted", text: `存证指纹：${String(e.entry_hash || "").slice(0, 24)}…` }),
    ]),
  );

  return el("aside", { className: "af-card af-stack" }, [
    el("div", { className: "af-section-title" }, [
      el("span", { text: req.title }),
      badgeForStatus(req.status),
    ]),
    el("div", { className: "af-kv-grid" }, [
      el("div", { className: "af-kv" }, [el("div", { className: "af-kv-k", text: "审批单号" }), el("div", { className: "af-kv-v", text: req.request_no })]),
      el("div", { className: "af-kv" }, [el("div", { className: "af-kv-k", text: "涉及金额" }), el("div", { className: "af-kv-v", text: formatMoney(req.amount_cents, req.currency) })]),
      el("div", { className: "af-kv" }, [el("div", { className: "af-kv-k", text: "预估毛利率" }), el("div", { className: "af-kv-v", text: formatMargin(req.margin_bps) })]),
      el("div", { className: "af-kv" }, [el("div", { className: "af-kv-k", text: "发起人 / 部门" }), el("div", { className: "af-kv-v", text: `${req.applicant}${req.department ? ` · ${req.department}` : ""}` })]),
    ]),
    req.summary ? el("p", { className: "af-muted", text: `申请说明：${req.summary}` }) : null,
    req.attachments && req.attachments.length > 0
      ? el("p", { className: "af-muted", text: `附件：${req.attachments.join("、")}` })
      : null,
    actionButtons.length > 0 ? el("div", { className: "af-row-actions" }, actionButtons) : null,
    el("div", {}, [
      el("h3", { className: "af-section-title", text: "审批节点进度" }),
      el("div", { className: "af-stage-list" }, stageNodes),
    ]),
    el("div", {}, [
      el("div", { className: "af-section-title" }, [
        el("span", { text: "防篡改审计轨迹" }),
        el("span", {
          className: `af-badge ${ver.verified ? "af-badge-approved" : "af-badge-rejected"}`,
          text: ver.verified ? "校验完整" : "链异常",
        }),
      ]),
      el("div", { className: "af-stack" }, auditNodes),
    ]),
  ]);
}

function renderToolbar() {
  if (state.view === "inbox") {
    return el("div", { className: "af-toolbar" }, [
      el("span", { className: "af-muted", text: `当前审批账号：${state.currentUser || "当前成员"} · 仅展示需要您立即处理的审批单` }),
      el("div", { className: "af-filter-right" }, [
        el("input", {
          className: "af-input",
          type: "search",
          placeholder: "搜索单号、标题或发起人",
          value: state.searchQuery,
          onInput: (ev) => {
            state.searchQuery = ev.target.value;
            loadRequests().then(render);
          },
        }),
      ]),
    ]);
  }

  return el("div", { className: "af-toolbar" }, [
    el("div", { className: "af-seg" }, [
      el("button", {
        type: "button",
        className: `af-seg-btn ${state.listScope === "submitted" ? "is-active" : ""}`.trim(),
        text: "我发起的",
        onClick: () => {
          state.listScope = "submitted";
          loadRequests().then(render);
        },
      }),
      el("button", {
        type: "button",
        className: `af-seg-btn ${state.listScope === "all" ? "is-active" : ""}`.trim(),
        text: "全部审批",
        onClick: () => {
          state.listScope = "all";
          loadRequests().then(render);
        },
      }),
    ]),
    el("div", { className: "af-filter-right" }, [
      el(
        "select",
        {
          className: "af-select",
          value: state.statusFilter,
          onChange: (ev) => {
            state.statusFilter = ev.target.value;
            loadRequests().then(render);
          },
        },
        [
          el("option", { value: "all", text: "全部状态", selected: state.statusFilter === "all" }),
          el("option", { value: "pending", text: "审批中", selected: state.statusFilter === "pending" }),
          el("option", { value: "approved", text: "已通过", selected: state.statusFilter === "approved" }),
          el("option", { value: "returned", text: "已退回修改", selected: state.statusFilter === "returned" }),
          el("option", { value: "rejected", text: "已驳回", selected: state.statusFilter === "rejected" }),
          el("option", { value: "cancelled", text: "已撤回", selected: state.statusFilter === "cancelled" }),
        ],
      ),
      el("input", {
        className: "af-input",
        type: "search",
        placeholder: "搜索标题、单号或部门",
        value: state.searchQuery,
        onInput: (ev) => {
          state.searchQuery = ev.target.value;
          loadRequests().then(render);
        },
      }),
    ]),
  ]);
}

function renderTemplatesView() {
  const cards = state.templates.map((tpl) => {
    const stageBadges = (tpl.stages || []).map((st, idx) => {
      const condText =
        st.conditions && st.conditions.length > 0
          ? `（条件：${st.conditions.map(describeCondition).join(" 且 ")}）`
          : "（必经）";
      return el("div", { className: "af-audit-item" }, [
        el("strong", { text: `第 ${idx + 1} 级：${st.name} ${condText}` }),
        el("div", {
          className: "af-row-meta",
          text: `${MODE_LABELS[st.mode] || st.mode} · 审批人：${(st.approvers || []).join("、")} · 时限 ${st.sla_hours} 小时`,
        }),
      ]);
    });
    return el("article", { className: "af-card af-stack" }, [
      el("div", { className: "af-section-title" }, [
        el("span", { text: tpl.name }),
        el("div", { className: "af-row-actions" }, [
          el("span", { className: "af-badge", text: CATEGORY_LABELS[tpl.category] || tpl.category }),
          el("span", { className: "af-badge", text: tpl.allow_self_approve ? "允许自批" : "禁止自批" }),
          el("button", {
            type: "button",
            className: "af-btn af-btn-sm af-btn-primary",
            text: "用此模板发起",
            onClick: () => openNewRequestModal(tpl.template_id),
          }),
        ]),
      ]),
      tpl.description ? el("p", { className: "af-muted", text: tpl.description }) : null,
      el("div", { className: "af-stack" }, stageBadges),
    ]);
  });

  return el("div", { className: "af-stack" }, [
    el("div", { className: "af-toolbar" }, [
      el("span", { className: "af-muted", text: `共 ${state.templates.length} 套审批流程模板，已预置常用企业场景，可随时自定义新增。` }),
      el("button", {
        type: "button",
        className: "af-btn af-btn-primary",
        text: "新建流程模板",
        onClick: () => document.getElementById("modal-template").showModal(),
      }),
    ]),
    ...cards,
  ]);
}

function render() {
  const root = document.getElementById("view-root");
  clearNode(root);
  root.appendChild(renderKPIStrip());

  if (state.view === "templates") {
    root.appendChild(renderTemplatesView());
    return;
  }

  root.appendChild(renderToolbar());
  const listNode =
    state.requests.length > 0
      ? el("div", { className: "af-list" }, state.requests.map(renderRequestRow))
      : el("div", {
          className: "af-empty",
          text: state.view === "inbox" ? "当前没有待您审批的单据，点击右上角「发起审批」可立即体验流程。" : "暂无符合条件的审批记录。",
        });

  root.appendChild(el("div", { className: "af-split" }, [listNode, renderDetailPane()]));
}

function openNewRequestModal(presetTemplateId) {
  const form = document.getElementById("form-new-request");
  form.reset();
  if (presetTemplateId) {
    document.getElementById("submit-template-select").value = presetTemplateId;
  }
  document.getElementById("modal-new-request").showModal();
}

function openDecisionModal(req, action) {
  const form = document.getElementById("form-decision");
  form.reset();
  form.elements.request_id.value = req.request_id;
  form.elements.action.value = action;
  const titleMap = {
    approve: "同意审批",
    reject: "驳回审批",
    return: "退回申请人修改",
    delegate: "转交他人审批",
    cancel: "撤回审批申请",
  };
  document.getElementById("modal-decision-title").textContent = titleMap[action] || "处理审批";
  document.getElementById("decision-target-label").textContent = `${req.request_no} · ${req.title}（${formatMoney(req.amount_cents, req.currency)}）`;
  const delWrap = document.getElementById("decision-delegate-wrap");
  if (action === "delegate") {
    delWrap.classList.remove("is-hidden");
    form.elements.delegate_to.required = true;
  } else {
    delWrap.classList.add("is-hidden");
    form.elements.delegate_to.required = false;
  }
  document.getElementById("modal-decision").showModal();
}

function openResubmitModal(req) {
  const form = document.getElementById("form-resubmit");
  form.elements.request_id.value = req.request_id;
  form.elements.title.value = req.title || "";
  form.elements.amount_yuan.value = (Number(req.amount_cents || 0) / 100).toFixed(2);
  form.elements.margin_percent.value = req.margin_bps !== null && req.margin_bps !== undefined ? (Number(req.margin_bps) / 100).toFixed(2) : "";
  form.elements.summary.value = req.summary || "";
  document.getElementById("modal-resubmit").showModal();
}

async function runQuickRemind(req) {
  try {
    await rpc.api("POST", `/requests/${encodeURIComponent(req.request_id)}/decide`, {
      body: { action: "remind", comment: "工作台发起催办提醒" },
    });
    showBanner(`已向 ${req.request_no} 的当前审批人发送催办记录。`, "success");
    await refreshAll();
  } catch (err) {
    showBanner(err.message, "error");
  }
}

async function openAuditVerificationModal(autoRemind = false) {
  const body = document.getElementById("audit-modal-body");
  clearNode(body);
  body.appendChild(el("p", { className: "af-muted", text: "正在核验全量审批留痕账本与超时单据…" }));
  const dlg = document.getElementById("modal-audit");
  if (!dlg.open) dlg.showModal();
  try {
    const rep = autoRemind
      ? await rpc.api("POST", "/audit/verify", { body: { auto_remind: true } })
      : await rpc.api("GET", "/audit/verify");
    clearNode(body);
    const ver = rep.audit_verification || {};
    body.appendChild(
      el("p", {
        className: ver.verified ? "af-safe-note" : "af-danger-note",
        text: ver.verified
          ? `防篡改审计校验通过：${ver.message}`
          : `警告：${ver.message}`,
      }),
    );
    body.appendChild(
      el("div", { className: "af-kv-grid" }, [
        el("div", { className: "af-kv" }, [el("div", { className: "af-kv-k", text: "已核验记录数" }), el("div", { className: "af-kv-v", text: `${ver.checked_entries || 0} / ${ver.total_entries || 0}` })]),
        el("div", { className: "af-kv" }, [el("div", { className: "af-kv-k", text: "当前超时审批单" }), el("div", { className: "af-kv-v", text: rep.overdue_count || 0 })]),
        el("div", { className: "af-kv" }, [el("div", { className: "af-kv-k", text: "本次自动催办" }), el("div", { className: "af-kv-v", text: rep.reminded_count || 0 })]),
      ]),
    );
    if (ver.head_hash) {
      body.appendChild(el("div", { className: "af-mono af-muted", text: `最新链头指纹：${ver.head_hash}` }));
    }
    const items = rep.overdue_items || [];
    if (items.length === 0) {
      body.appendChild(el("p", { className: "af-muted", text: "当前没有超过处理时限的待审批单据。" }));
    } else {
      for (const it of items) {
        body.appendChild(
          el("div", { className: "af-audit-item" }, [
            el("strong", { text: `${it.request_no} · ${it.title}（已超时 ${it.overdue_minutes} 分钟）` }),
            el("div", {
              className: "af-row-meta",
              text: `当前节点：${it.current_stage_name} · 待办审批人：${(it.pending_approvers || []).join("、")} · 已催办 ${it.reminder_count} 次`,
            }),
          ]),
        );
      }
    }
    if (autoRemind) await refreshAll();
  } catch (err) {
    clearNode(body);
    body.appendChild(el("p", { className: "af-danger-note", text: err.message }));
  }
}

function bindEvents() {
  document.querySelectorAll(".af-tab").forEach((btn) => {
    btn.addEventListener("click", async () => {
      document.querySelectorAll(".af-tab").forEach((b) => {
        const active = b === btn;
        b.classList.toggle("is-active", active);
        b.setAttribute("aria-selected", String(active));
      });
      state.view = btn.dataset.view;
      await refreshAll();
    });
  });

  document.querySelectorAll("[data-close-dialog]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const dlg = document.getElementById(btn.dataset.closeDialog);
      if (dlg && dlg.open) dlg.close();
    });
  });

  document.getElementById("btn-refresh").addEventListener("click", refreshAll);
  document.getElementById("btn-new-request").addEventListener("click", () => openNewRequestModal(""));
  document.getElementById("btn-verify-audit").addEventListener("click", () => openAuditVerificationModal(false));
  document.getElementById("btn-auto-remind-overdue").addEventListener("click", () => openAuditVerificationModal(true));

  document.getElementById("form-new-request").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    const form = ev.currentTarget;
    try {
      const amountCents = parseYuanToCents(form.elements.amount_yuan.value);
      const marginBps = parsePercentToBps(form.elements.margin_percent.value);
      const attachRaw = String(form.elements.attachments.value || "");
      const attachments = attachRaw
        .split(/[,，]/)
        .map((s) => s.trim())
        .filter(Boolean);
      const payload = {
        template_id: form.elements.template_id.value,
        title: form.elements.title.value.trim(),
        amount_cents: amountCents,
        summary: form.elements.summary.value.trim(),
        currency: form.elements.currency.value || "CNY",
        department: form.elements.department.value.trim(),
        urgency: form.elements.urgency.value || "normal",
        attachments,
      };
      if (marginBps !== undefined) payload.margin_bps = marginBps;

      const res = await rpc.api("POST", "/requests", { body: payload });
      document.getElementById("modal-new-request").close();
      state.selectedRequestId = res.request.request_id;
      state.view = "all";
      state.listScope = "submitted";
      document.querySelectorAll(".af-tab").forEach((b) => {
        const active = b.dataset.view === "all";
        b.classList.toggle("is-active", active);
        b.setAttribute("aria-selected", String(active));
      });
      showBanner(`已提交审批单 ${res.request.request_no}，共匹配 ${res.request.stages.length} 个审批节点。`, "success");
      await refreshAll();
    } catch (err) {
      showBanner(err.message, "error");
    }
  });

  document.getElementById("form-decision").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    const form = ev.currentTarget;
    const reqId = form.elements.request_id.value;
    const action = form.elements.action.value;
    try {
      await rpc.api("POST", `/requests/${encodeURIComponent(reqId)}/decide`, {
        body: {
          action,
          comment: form.elements.comment.value.trim(),
          delegate_to: form.elements.delegate_to.value.trim(),
        },
      });
      document.getElementById("modal-decision").close();
      showBanner(`已完成「${ACTION_LABELS[action] || action}」操作，并写入防篡改审计记录。`, "success");
      await refreshAll();
    } catch (err) {
      showBanner(err.message, "error");
    }
  });

  document.getElementById("form-resubmit").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    const form = ev.currentTarget;
    const reqId = form.elements.request_id.value;
    try {
      const payload = {
        action: "resubmit",
        title: form.elements.title.value.trim(),
        amount_cents: parseYuanToCents(form.elements.amount_yuan.value),
        summary: form.elements.summary.value.trim(),
        comment: "申请人修改后重新提交",
      };
      const marginBps = parsePercentToBps(form.elements.margin_percent.value);
      if (marginBps !== undefined) payload.margin_bps = marginBps;
      await rpc.api("POST", `/requests/${encodeURIComponent(reqId)}/resubmit`, { body: payload });
      document.getElementById("modal-resubmit").close();
      showBanner("已修改并重新发起审批流程。", "success");
      await refreshAll();
    } catch (err) {
      showBanner(err.message, "error");
    }
  });

  document.getElementById("form-template").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    const form = ev.currentTarget;
    try {
      const s1Approvers = form.elements.stage1_approvers.value
        .split(/[,，]/)
        .map((s) => s.trim())
        .filter(Boolean);
      const stages = [
        {
          stage_id: "stage_1",
          name: "一级审批",
          mode: form.elements.stage1_mode.value || "serial",
          approvers: s1Approvers,
          sla_hours: Number(form.elements.stage1_sla.value || 24),
        },
      ];
      const s2Approvers = form.elements.stage2_approvers.value
        .split(/[,，]/)
        .map((s) => s.trim())
        .filter(Boolean);
      const s2RawThreshold = form.elements.stage2_threshold_yuan.value.trim();
      if (s2Approvers.length > 0) {
        const stage2 = {
          stage_id: "stage_2",
          name: s2RawThreshold ? `大额加签（满 ${s2RawThreshold} 元）` : "二级终审",
          mode: s2Approvers.length > 1 ? "all" : "serial",
          approvers: s2Approvers,
          sla_hours: 48,
        };
        if (s2RawThreshold) {
          stage2.conditions = [
            { field: "amount_cents", op: ">=", value_int: parseYuanToCents(s2RawThreshold) },
          ];
        }
        stages.push(stage2);
      }

      await rpc.api("POST", "/templates", {
        body: {
          name: form.elements.name.value.trim(),
          code: form.elements.code.value.trim(),
          category: form.elements.category.value,
          description: form.elements.description.value.trim(),
          allow_self_approve: false,
          stages,
        },
      });
      document.getElementById("modal-template").close();
      form.reset();
      showBanner("已保存审批流程模板。", "success");
      await refreshAll();
    } catch (err) {
      showBanner(err.message, "error");
    }
  });
}

async function boot() {
  bindEvents();
  await rpc.syncTheme();
  const ctx = await rpc.getContext();
  if (ctx && ctx.userId) state.currentUser = ctx.userId;
  await refreshAll();
}

boot();
