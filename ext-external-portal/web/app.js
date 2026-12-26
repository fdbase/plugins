import { HostRPCClient, buildPublicPortalURL } from "./rpc.js";

const rpc = new HostRPCClient();

const STATUS_LABELS = {
  active: "待确认",
  disputed: "有争议",
  signed: "已签认",
  revoked: "已撤销",
  expired: "已过期",
};

const STATUS_CLASSES = {
  active: "pt-badge-active",
  disputed: "pt-badge-disputed",
  signed: "pt-badge-signed",
  revoked: "pt-badge-revoked",
  expired: "pt-badge-revoked",
};

const DOC_TYPE_LABELS = {
  monthly_statement: "月结对账单",
  quotation: "报价单",
  purchase_order: "采购单",
  delivery_note: "发货单",
};

const ROLE_LABELS = {
  customer: "客户",
  supplier: "供应商",
};

const state = {
  view: "portals",
  statusFilter: "all",
  roleFilter: "all",
  query: "",
  disputeStatusFilter: "open",
  summary: { total: 0, active: 0, disputed: 0, signed: 0, revoked: 0, expired: 0, open_disputes: 0 },
  portals: [],
  disputes: [],
  selectedPortalId: "",
  selectedPortal: null,
  linkCache: new Map(),
  lastProofText: "",
  lastCreatedId: "",
};

const elViewRoot = document.getElementById("view-root");
const elBanner = document.getElementById("status-banner");
const elModalNew = document.getElementById("modal-new-portal");
const elModalShare = document.getElementById("modal-share-result");
const elModalRevoke = document.getElementById("modal-revoke");
const elModalResolve = document.getElementById("modal-resolve");
const elModalProof = document.getElementById("modal-proof");

// Pure DOM builder: structurally prevents XSS via textContent-only node construction.
function h(tag, props, ...children) {
  const node = document.createElement(tag);
  if (props) {
    for (const [k, v] of Object.entries(props)) {
      if (v === undefined || v === null || v === false) continue;
      if (k === "className") {
        node.className = v;
      } else if (k === "onClick") {
        node.addEventListener("click", v);
      } else if (k === "onChange") {
        node.addEventListener("change", v);
      } else if (k === "onInput") {
        node.addEventListener("input", v);
      } else if (k === "onSubmit") {
        node.addEventListener("submit", v);
      } else if (k === "value" && (tag === "input" || tag === "select" || tag === "textarea")) {
        node.value = String(v);
      } else if (k === "selected" && tag === "option") {
        node.selected = Boolean(v);
      } else if (k === "disabled") {
        node.disabled = Boolean(v);
      } else {
        node.setAttribute(k, String(v));
      }
    }
  }
  for (const child of children.flat()) {
    if (child === undefined || child === null || child === false) continue;
    if (child instanceof Node) {
      node.appendChild(child);
    } else {
      node.appendChild(document.createTextNode(String(child)));
    }
  }
  return node;
}

function clearNode(node) {
  while (node.firstChild) node.removeChild(node.firstChild);
}

function showBanner(msg, kind = "info") {
  elBanner.textContent = msg || "";
  elBanner.classList.toggle("is-hidden", !msg);
  elBanner.classList.toggle("is-error", kind === "error");
  elBanner.classList.toggle("is-success", kind === "success");
}

function fmtTime(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  const pad = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

function badge(text, cls = "") {
  return h("span", { className: cls ? `pt-badge ${cls}` : "pt-badge" }, text);
}

function copyText(text, okMsg) {
  if (!text) return;
  if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
    navigator.clipboard.writeText(text).then(
      () => showBanner(okMsg, "success"),
      () => fallbackCopy(text, okMsg)
    );
  } else {
    fallbackCopy(text, okMsg);
  }
}

function fallbackCopy(text, okMsg) {
  const ta = document.createElement("textarea");
  ta.value = text;
  ta.style.position = "fixed";
  ta.style.opacity = "0";
  document.body.appendChild(ta);
  ta.select();
  try {
    document.execCommand("copy");
    showBanner(okMsg, "success");
  } catch (_) {
    showBanner("请手动选中链接进行复制", "info");
  }
  document.body.removeChild(ta);
}

function switchTab(view) {
  state.view = view;
  for (const btn of document.querySelectorAll(".pt-tab")) {
    const active = btn.getAttribute("data-view") === view;
    btn.classList.toggle("is-active", active);
    btn.setAttribute("aria-selected", active ? "true" : "false");
  }
  refreshActiveView();
}

async function loadInitial() {
  try {
    await rpc.syncTheme();
    await rpc.getContext();
    await refreshActiveView();
  } catch (err) {
    showBanner(err.message || "加载对账工作台失败", "error");
  }
}

async function refreshActiveView() {
  try {
    if (state.view === "portals") {
      const data = await rpc.api("GET", "/portals", {
        query: {
          status: state.statusFilter === "all" ? "" : state.statusFilter,
          role: state.roleFilter === "all" ? "" : state.roleFilter,
          q: state.query,
        },
      });
      state.portals = Array.isArray(data?.portals) ? data.portals : [];
      state.summary = data?.summary || state.summary;
      if (!state.selectedPortalId && state.portals.length > 0) {
        state.selectedPortalId = state.portals[0].portal_id;
      }
      renderPortalsView();
    } else if (state.view === "disputes") {
      const data = await rpc.api("GET", "/disputes", {
        query: { status: state.disputeStatusFilter },
      });
      state.disputes = Array.isArray(data?.disputes) ? data.disputes : [];
      renderDisputesView();
    } else if (state.view === "detail") {
      if (state.portals.length === 0) {
        const listData = await rpc.api("GET", "/portals");
        state.portals = Array.isArray(listData?.portals) ? listData.portals : [];
        state.summary = listData?.summary || state.summary;
      }
      if (!state.selectedPortalId && state.portals.length > 0) {
        state.selectedPortalId = state.portals[0].portal_id;
      }
      if (state.selectedPortalId) {
        state.selectedPortal = await rpc.api("GET", `/portals/${encodeURIComponent(state.selectedPortalId)}`);
      } else {
        state.selectedPortal = null;
      }
      renderDetailView();
    }
  } catch (err) {
    showBanner(err.message || "刷新数据失败", "error");
  }
}

function renderKPIStrip() {
  const s = state.summary;
  const inactive = (s.revoked || 0) + (s.expired || 0);
  return h(
    "section",
    { className: "pt-kpi-grid", "aria-label": "对账状态统计" },
    h("div", { className: "pt-kpi" }, h("div", { className: "pt-kpi-label" }, "累计发出对账页"), h("div", { className: "pt-kpi-val" }, s.total || 0)),
    h("div", { className: "pt-kpi" }, h("div", { className: "pt-kpi-label" }, "待对方核对"), h("div", { className: "pt-kpi-val" }, s.active || 0)),
    h("div", { className: "pt-kpi pt-kpi-warn" }, h("div", { className: "pt-kpi-label" }, "争议待处理"), h("div", { className: "pt-kpi-val" }, s.open_disputes || 0)),
    h("div", { className: "pt-kpi pt-kpi-ok" }, h("div", { className: "pt-kpi-label" }, "已电子签认"), h("div", { className: "pt-kpi-val" }, s.signed || 0)),
    h("div", { className: "pt-kpi" }, h("div", { className: "pt-kpi-label" }, "已撤销 / 已过期"), h("div", { className: "pt-kpi-val" }, inactive))
  );
}

function renderPortalsView() {
  clearNode(elViewRoot);
  elViewRoot.appendChild(renderKPIStrip());

  const filters = [
    ["all", "全部"],
    ["active", "待确认"],
    ["disputed", "有争议"],
    ["signed", "已签认"],
    ["inactive", "已失效"],
  ];

  const seg = h(
    "div",
    { className: "pt-seg", role: "group", "aria-label": "按状态筛选" },
    filters.map(([key, label]) =>
      h(
        "button",
        {
          type: "button",
          className: `pt-seg-btn${state.statusFilter === key ? " is-active" : ""}`,
          onClick: () => {
            state.statusFilter = key;
            refreshActiveView();
          },
        },
        label
      )
    )
  );

  const roleSel = h(
    "select",
    {
      className: "pt-select",
      "aria-label": "按对方身份筛选",
      onChange: (ev) => {
        state.roleFilter = ev.target.value;
        refreshActiveView();
      },
    },
    h("option", { value: "all", selected: state.roleFilter === "all" }, "全部对象"),
    h("option", { value: "customer", selected: state.roleFilter === "customer" }, "仅客户"),
    h("option", { value: "supplier", selected: state.roleFilter === "supplier" }, "仅供应商")
  );

  const searchInput = h("input", {
    type: "search",
    className: "pt-input",
    placeholder: "搜索单号、标题或对方公司...",
    value: state.query,
    onChange: (ev) => {
      state.query = ev.target.value.trim();
      refreshActiveView();
    },
  });

  elViewRoot.appendChild(
    h("div", { className: "pt-toolbar" }, seg, h("div", { className: "pt-filter-right" }, roleSel, searchInput))
  );

  if (state.portals.length === 0) {
    elViewRoot.appendChild(
      h(
        "div",
        { className: "pt-empty" },
        h("p", null, "当前筛选条件下暂无免登录对账页。"),
        h(
          "button",
          {
            type: "button",
            className: "pt-btn pt-btn-primary",
            onClick: () => elModalNew.showModal(),
          },
          "立即发一个对账链接"
        )
      )
    );
    return;
  }

  const list = h(
    "div",
    { className: "pt-list" },
    state.portals.map((rec) => renderPortalRow(rec))
  );
  elViewRoot.appendChild(list);
}

function renderPortalRow(rec) {
  const stLabel = STATUS_LABELS[rec.status] || rec.status;
  const stClass = STATUS_CLASSES[rec.status] || "";
  const roleLabel = ROLE_LABELS[rec.partner_role] || "客户";
  const docLabel = DOC_TYPE_LABELS[rec.doc_type] || rec.doc_type;
  const amountText = rec.total_amount ? `${rec.currency ? rec.currency + " " : ""}${rec.total_amount}` : "未填金额";
  const openDisputes = (rec.disputes || []).filter((d) => d.status === "open").length;
  const strippedCount = (rec.stripped_fields || []).length;
  const cachedURL = state.linkCache.get(rec.portal_id);

  const actions = [
    h(
      "button",
      {
        type: "button",
        className: "pt-btn pt-btn-sm",
        onClick: () => {
          state.selectedPortalId = rec.portal_id;
          switchTab("detail");
        },
      },
      "查看详情"
    ),
  ];
  if (cachedURL && rec.status !== "revoked" && rec.status !== "expired") {
    actions.push(
      h(
        "button",
        {
          type: "button",
          className: "pt-btn pt-btn-sm",
          onClick: () => copyText(cachedURL, `已复制单据 ${rec.doc_no} 的免登录对账链接`),
        },
        "复制链接"
      )
    );
  }
  if (rec.signoff) {
    actions.push(
      h(
        "button",
        {
          type: "button",
          className: "pt-btn pt-btn-sm",
          onClick: () => openProofModal(rec.portal_id, false),
        },
        "查看存证"
      )
    );
  }
  if (rec.status !== "revoked") {
    actions.push(
      h(
        "button",
        {
          type: "button",
          className: "pt-btn pt-btn-sm pt-btn-danger",
          onClick: () => openRevokeModal(rec),
        },
        "撤销链接"
      )
    );
  }

  return h(
    "article",
    { className: "pt-row-card" },
    h(
      "div",
      { className: "pt-row-main" },
      h(
        "div",
        { className: "pt-row-title-line" },
        h("span", { className: "pt-row-title" }, `${rec.doc_no} · ${rec.title || rec.doc_no}`),
        badge(stLabel, stClass),
        badge(`${roleLabel}：${rec.partner_name}`),
        badge(docLabel),
        openDisputes > 0 ? badge(`${openDisputes} 条争议待处理`, "pt-badge-disputed") : null
      ),
      h(
        "div",
        { className: "pt-row-meta" },
        h("span", null, `总额：${amountText}`),
        h("span", null, `已查看 ${rec.access_count || 0} 次`),
        h("span", null, `有效期至 ${fmtTime(rec.expires_at)}`),
        strippedCount > 0 ? h("span", null, `已自动隐藏 ${strippedCount} 项敏感字段`) : null
      )
    ),
    h("div", { className: "pt-row-actions" }, actions)
  );
}

function renderDisputesView() {
  clearNode(elViewRoot);
  const seg = h(
    "div",
    { className: "pt-seg", role: "group", "aria-label": "按争议状态筛选" },
    [
      ["open", "待处理"],
      ["resolved", "已解决"],
      ["all", "全部争议"],
    ].map(([k, label]) =>
      h(
        "button",
        {
          type: "button",
          className: `pt-seg-btn${state.disputeStatusFilter === k ? " is-active" : ""}`,
          onClick: () => {
            state.disputeStatusFilter = k;
            refreshActiveView();
          },
        },
        label
      )
    )
  );
  elViewRoot.appendChild(h("div", { className: "pt-toolbar" }, seg));

  if (state.disputes.length === 0) {
    elViewRoot.appendChild(h("div", { className: "pt-empty" }, "当前没有需要处理的争议记录。"));
    return;
  }

  const list = h(
    "div",
    { className: "pt-list" },
    state.disputes.map((item) => {
      const d = item.dispute;
      const isOpen = d.status === "open";
      return h(
        "article",
        { className: "pt-row-card" },
        h(
          "div",
          { className: "pt-row-main" },
          h(
            "div",
            { className: "pt-row-title-line" },
            h("span", { className: "pt-row-title" }, `${item.doc_no} · 行号 ${d.line_id}`),
            badge(isOpen ? "待处理" : "已解决", isOpen ? "pt-badge-disputed" : "pt-badge-signed"),
            badge(`${ROLE_LABELS[item.partner_role] || "客户"}：${item.partner_name}`)
          ),
          h("div", null, d.reason),
          d.expected_value ? h("div", { className: "pt-muted" }, `对方期望值：${d.expected_value}`) : null,
          d.resolution_note ? h("div", { className: "pt-muted" }, `处理结论：${d.resolution_note}（${d.resolved_by || "内部"}）`) : null,
          h("div", { className: "pt-row-meta" }, h("span", null, `提出人：${d.author}`), h("span", null, `时间：${fmtTime(d.created_at)}`))
        ),
        h(
          "div",
          { className: "pt-row-actions" },
          h(
            "button",
            {
              type: "button",
              className: "pt-btn pt-btn-sm",
              onClick: () => {
                state.selectedPortalId = item.portal_id;
                switchTab("detail");
              },
            },
            "进入单据"
          ),
          isOpen
            ? h(
                "button",
                {
                  type: "button",
                  className: "pt-btn pt-btn-sm pt-btn-primary",
                  onClick: () => openResolveModal(item.portal_id, item.doc_no, d),
                },
                "标记已解决"
              )
            : null
        )
      );
    })
  );
  elViewRoot.appendChild(list);
}

function renderDetailView() {
  clearNode(elViewRoot);
  if (!state.selectedPortal) {
    elViewRoot.appendChild(h("div", { className: "pt-empty" }, "请先在「发出的对账页」中选择一张单据，或点击右上角「发对账链接」。"));
    return;
  }
  const rec = state.selectedPortal;
  const stLabel = STATUS_LABELS[rec.status] || rec.status;
  const stClass = STATUS_CLASSES[rec.status] || "";
  const cachedURL = state.linkCache.get(rec.portal_id);

  // Selector bar to switch between portals quickly
  const selector = h(
    "select",
    {
      className: "pt-select",
      "aria-label": "切换查看的对账单据",
      onChange: (ev) => {
        state.selectedPortalId = ev.target.value;
        refreshActiveView();
      },
    },
    state.portals.map((p) =>
      h("option", { value: p.portal_id, selected: p.portal_id === rec.portal_id }, `${p.doc_no} · ${p.partner_name}`)
    )
  );

  const topActions = h(
    "div",
    { className: "pt-filter-right" },
    cachedURL && rec.status !== "revoked" && rec.status !== "expired"
      ? h("button", { type: "button", className: "pt-btn pt-btn-sm", onClick: () => copyText(cachedURL, "已复制安全对账链接") }, "复制安全链接")
      : null,
    h(
      "button",
      {
        type: "button",
        className: "pt-btn pt-btn-sm",
        onClick: () => openProofModal(rec.portal_id, !rec.signoff),
      },
      rec.signoff ? "查看签认存证" : "预览存证摘要"
    ),
    rec.status !== "revoked"
      ? h("button", { type: "button", className: "pt-btn pt-btn-sm pt-btn-danger", onClick: () => openRevokeModal(rec) }, "撤销链接")
      : null
  );

  elViewRoot.appendChild(h("div", { className: "pt-toolbar" }, selector, topActions));

  // Left column: external-visible doc, stripped audit, disputes, external comments
  const leftStack = h("div", { className: "pt-stack" });

  // Summary card
  leftStack.appendChild(
    h(
      "section",
      { className: "pt-card" },
      h("h2", { className: "pt-section-title" }, h("span", null, `${rec.title || rec.doc_no}`), badge(stLabel, stClass)),
      h(
        "div",
        { className: "pt-kv-grid" },
        kvItem("单据编号", rec.doc_no),
        kvItem("单据类型", DOC_TYPE_LABELS[rec.doc_type] || rec.doc_type),
        kvItem("对账对象", `${ROLE_LABELS[rec.partner_role] || "客户"} · ${rec.partner_name}`),
        kvItem("单据总金额", rec.total_amount ? `${rec.currency ? rec.currency + " " : ""}${rec.total_amount}` : "—"),
        kvItem("外部查看次数", `${rec.access_count || 0} 次`),
        kvItem("链接有效期至", fmtTime(rec.expires_at))
      )
    )
  );

  // Stripped confidential fields audit card
  const stripped = rec.stripped_fields || [];
  leftStack.appendChild(
    h(
      "section",
      { className: "pt-card" },
      h("h2", { className: "pt-section-title" }, "敏感成本字段自动隐藏清单"),
      h(
        "p",
        { className: "pt-safe-note" },
        stripped.length > 0
          ? `已从对外单据中自动彻底移除 ${stripped.length} 项内部成本、毛利或底价字段，客户页面中物理不存在这些数据。`
          : "本单据已开启默认成本/底价/毛利字段物理隐藏保护，本次未检出需要移除的敏感字段。"
      ),
      stripped.length > 0
        ? h("div", { className: "pt-chip-list" }, stripped.map((f) => badge(f)))
        : null
    )
  );

  // External-visible line items table
  leftStack.appendChild(renderLineItemsCard(rec.sanitized_lines || []));

  // Disputes card
  const disputes = rec.disputes || [];
  leftStack.appendChild(
    h(
      "section",
      { className: "pt-card" },
      h("h2", { className: "pt-section-title" }, `逐行争议记录（${disputes.length}）`),
      disputes.length === 0
        ? h("p", { className: "pt-muted" }, "客户或供应商暂未提交明细争议。")
        : disputes.map((d) =>
            h(
              "div",
              { className: "pt-note-item" },
              h(
                "div",
                { className: "pt-note-meta" },
                `行号：${d.line_id} · 提出人：${d.author} · ${d.status === "open" ? "待处理" : "已解决"} · ${fmtTime(d.created_at)}`
              ),
              h("div", null, d.reason),
              d.expected_value ? h("div", { className: "pt-muted" }, `期望核对值：${d.expected_value}`) : null,
              d.resolution_note ? h("div", { className: "pt-muted" }, `处理结论：${d.resolution_note}`) : null,
              d.status === "open"
                ? h(
                    "div",
                    { style: "margin-top:8px" },
                    h(
                      "button",
                      {
                        type: "button",
                        className: "pt-btn pt-btn-sm pt-btn-primary",
                        onClick: () => openResolveModal(rec.portal_id, rec.doc_no, d),
                      },
                      "标记已解决"
                    )
                  )
                : null
            )
          )
    )
  );

  // External comments & receipts card
  const comments = rec.external_comments || [];
  leftStack.appendChild(
    h(
      "section",
      { className: "pt-card" },
      h("h2", { className: "pt-section-title" }, `外部留言与付款回执（${comments.length}）`),
      comments.length === 0
        ? h("p", { className: "pt-muted" }, "对方暂未提交外部留言或付款/签收回执。")
        : comments.map((c) =>
            h(
              "div",
              { className: "pt-note-item" },
              h(
                "div",
                { className: "pt-note-meta" },
                `${c.author} · ${c.kind === "receipt" ? "回执说明" : "外部留言"} · ${fmtTime(c.created_at)}${c.receipt_ref ? ` · 回执号：${c.receipt_ref}` : ""}`
              ),
              h("div", null, c.message)
            )
          )
    )
  );

  // Right column: strictly isolated internal whispers + signoff certificate
  const rightStack = h("div", { className: "pt-stack" });

  // Internal whispers zone (clearly marked internal-only)
  const whispers = rec.internal_whispers || [];
  const whisperInput = h("textarea", {
    rows: 3,
    required: "true",
    placeholder: "记录内部让利底线、审批结论或跟进备忘（客户绝对不可见）...",
  });
  const whisperAuthor = h("input", {
    type: "text",
    className: "pt-input",
    placeholder: "备注人姓名（选填）",
  });
  const whisperForm = h(
    "form",
    {
      className: "pt-whisper-form",
      onSubmit: async (ev) => {
        ev.preventDefault();
        const message = whisperInput.value.trim();
        if (!message) return;
        try {
          await rpc.api("POST", `/portals/${encodeURIComponent(rec.portal_id)}/whispers`, {
            body: { author: whisperAuthor.value.trim(), message },
          });
          whisperInput.value = "";
          showBanner("已保存内部私语（仅内部同事可见）", "success");
          await refreshActiveView();
        } catch (err) {
          showBanner(err.message || "保存内部私语失败", "error");
        }
      },
    },
    whisperAuthor,
    whisperInput,
    h("button", { type: "submit", className: "pt-btn pt-btn-primary" }, "添加内部私语")
  );

  rightStack.appendChild(
    h(
      "section",
      { className: "pt-whisper-zone", "aria-label": "内部私语隔离区" },
      h("h2", { className: "pt-section-title" }, "内部私语 · 客户不可见", badge("仅内部可见", "pt-badge-disputed")),
      h("p", { className: "pt-whisper-warn" }, "防误发保护：本区内容独立隔离存储，不会出现在客户打开的对账页或导出的签认存证中。"),
      whispers.length === 0
        ? h("p", { className: "pt-muted" }, "暂无内部私语，可在下方添加仅供内部团队参考的备忘。")
        : whispers.map((w) =>
            h(
              "div",
              { className: "pt-note-item" },
              h("div", { className: "pt-note-meta" }, `${w.author} · 仅内部可见 · ${fmtTime(w.created_at)}`),
              h("div", null, w.message)
            )
          ),
      whisperForm
    )
  );

  // Signoff summary card
  rightStack.appendChild(
    h(
      "section",
      { className: "pt-card" },
      h("h2", { className: "pt-section-title" }, "电子签认存证"),
      rec.signoff
        ? h(
            "div",
            { className: "pt-stack" },
            h("p", { className: "pt-safe-note" }, "对方已完成电子签认，单据已锁定防篡改。"),
            kvItem("签认人", `${rec.signoff.signer_name}${rec.signoff.signer_title ? `（${rec.signoff.signer_title}）` : ""}`),
            kvItem("签认时间", fmtTime(rec.signoff.signed_at)),
            kvItem("签认声明", rec.signoff.statement),
            h(
              "button",
              {
                type: "button",
                className: "pt-btn pt-btn-primary",
                onClick: () => openProofModal(rec.portal_id, false),
              },
              "核验完整电子签认存证"
            )
          )
        : h("p", { className: "pt-muted" }, "对方尚未完成电子签认。签认后系统将自动固化时间、来源记录与防篡改指纹并锁定单据。")
    )
  );

  elViewRoot.appendChild(h("div", { className: "pt-detail-grid" }, leftStack, rightStack));
}

function kvItem(label, value) {
  return h("div", { className: "pt-kv" }, h("div", { className: "pt-kv-k" }, label), h("div", { className: "pt-kv-v" }, value || "—"));
}

function renderLineItemsCard(lines) {
  const card = h("section", { className: "pt-card" }, h("h2", { className: "pt-section-title" }, `对外可见单据明细（${lines.length} 行）`));
  if (!lines || lines.length === 0) {
    card.appendChild(h("p", { className: "pt-muted" }, "暂无明细行数据。"));
    return card;
  }
  const colOrder = ["line_id", "sku", "name", "description", "spec", "qty", "quantity", "unit", "unit_price", "amount", "remark"];
  const colLabels = {
    line_id: "行号",
    sku: "编码",
    name: "名称",
    description: "说明",
    spec: "规格",
    qty: "数量",
    quantity: "数量",
    unit: "单位",
    unit_price: "单价",
    amount: "金额",
    remark: "备注",
  };
  const present = new Set();
  for (const row of lines) {
    for (const k of Object.keys(row || {})) present.add(k);
  }
  const cols = colOrder.filter((c) => present.has(c));
  for (const k of Array.from(present).sort()) {
    if (!cols.includes(k)) cols.push(k);
  }
  const table = h(
    "table",
    { className: "pt-table" },
    h("thead", null, h("tr", null, cols.map((c) => h("th", null, colLabels[c] || c)))),
    h(
      "tbody",
      null,
      lines.map((row) =>
        h(
          "tr",
          null,
          cols.map((c) => {
            const v = row[c];
            const txt = v === undefined || v === null ? "" : typeof v === "object" ? JSON.stringify(v) : String(v);
            return h("td", null, txt);
          })
        )
      )
    )
  );
  card.appendChild(h("div", { className: "pt-table-wrap" }, table));
  return card;
}

function openRevokeModal(rec) {
  const form = document.getElementById("form-revoke");
  form.elements.portal_id.value = rec.portal_id;
  form.elements.reason.value = "";
  document.getElementById("revoke-target-label").textContent = `确认撤销「${rec.doc_no} · ${rec.partner_name}」的免登录链接？撤销后外部访客将无法继续打开，内部历史记录与签认存证仍会保留。`;
  elModalRevoke.showModal();
}

function openResolveModal(portalID, docNo, dispute) {
  const form = document.getElementById("form-resolve");
  form.elements.portal_id.value = portalID;
  form.elements.dispute_id.value = dispute.id;
  form.elements.note.value = "";
  document.getElementById("resolve-target-label").textContent = `单据 ${docNo} · 行号 ${dispute.line_id}（${dispute.author}：${dispute.reason}）`;
  elModalResolve.showModal();
}

async function openProofModal(portalID, allowUnsigned) {
  try {
    const bundle = await rpc.api("GET", `/portals/${encodeURIComponent(portalID)}/proof`, {
      query: allowUnsigned ? { allow_unsigned: "true" } : undefined,
    });
    const body = document.getElementById("proof-body");
    clearNode(body);

    const statusBanner = h(
      "p",
      { className: bundle.verified ? "pt-safe-note" : "pt-banner is-error", style: "margin:0" },
      bundle.verified ? "防篡改存证核验通过：单据内容指纹与电子签认校验完全一致。" : `当前状态：${bundle.signoff ? "存证校验未通过" : "对方尚未完成电子签认（草稿预览）"}`
    );
    body.appendChild(statusBanner);

    const grid = h(
      "div",
      { className: "pt-kv-grid" },
      kvItem("单据编号", bundle.doc_no),
      kvItem("对账对象", bundle.partner_name),
      kvItem("单据金额", bundle.total_amount ? `${bundle.currency ? bundle.currency + " " : ""}${bundle.total_amount}` : "—"),
      kvItem("导出时间", fmtTime(bundle.exported_at))
    );
    body.appendChild(grid);

    if (bundle.signoff) {
      body.appendChild(
        h(
          "div",
          { className: "pt-kv-grid" },
          kvItem("签认人", `${bundle.signoff.signer_name}${bundle.signoff.signer_title ? `（${bundle.signoff.signer_title}）` : ""}`),
          kvItem("签认时间", fmtTime(bundle.signoff.signed_at)),
          kvItem("来源网络地址", bundle.signoff.source_ip || "—"),
          kvItem("签认确认语", bundle.signoff.statement || "—")
        )
      );
    }

    body.appendChild(
      h(
        "div",
        { className: "pt-kv" },
        h("div", { className: "pt-kv-k" }, "单据防篡改内容指纹"),
        h("div", { className: "pt-mono" }, bundle.content_hash || "—")
      )
    );

    if (bundle.signoff && bundle.signoff.proof_sha256) {
      body.appendChild(
        h(
          "div",
          { className: "pt-kv" },
          h("div", { className: "pt-kv-k" }, "签认存证校验码"),
          h("div", { className: "pt-mono" }, bundle.signoff.proof_sha256)
        )
      );
    }

    state.lastProofText = [
      `电子签认存证摘要`,
      `单据编号：${bundle.doc_no}`,
      `对账对象：${bundle.partner_name}`,
      `核验状态：${bundle.verified ? "校验通过" : "未签认"}`,
      bundle.signoff ? `签认人：${bundle.signoff.signer_name}` : "",
      bundle.signoff ? `签认时间：${fmtTime(bundle.signoff.signed_at)}` : "",
      `单据指纹：${bundle.content_hash}`,
    ]
      .filter(Boolean)
      .join("\n");

    elModalProof.showModal();
  } catch (err) {
    showBanner(err.message || "获取电子签认存证失败", "error");
  }
}

function parseLineItemsText(raw) {
  const lines = String(raw || "")
    .split(/\r?\n/)
    .map((s) => s.trim())
    .filter(Boolean);
  return lines.map((line, idx) => {
    const parts = line.split(/[,，\t]/).map((s) => s.trim());
    const item = { line_id: `L${idx + 1}`, name: parts[0] || `明细 ${idx + 1}` };
    if (parts[1]) item.qty = parts[1];
    if (parts[2]) item.unit_price = parts[2];
    if (parts[3]) item.amount = parts[3];
    return item;
  });
}

function bindGlobalEvents() {
  for (const btn of document.querySelectorAll(".pt-tab")) {
    btn.addEventListener("click", () => switchTab(btn.getAttribute("data-view")));
  }
  for (const btn of document.querySelectorAll("[data-close-dialog]")) {
    btn.addEventListener("click", () => {
      const dlg = document.getElementById(btn.getAttribute("data-close-dialog"));
      if (dlg && dlg.open) dlg.close();
    });
  }
  document.getElementById("btn-refresh").addEventListener("click", () => {
    showBanner("");
    refreshActiveView();
  });
  document.getElementById("btn-new-portal").addEventListener("click", () => {
    document.getElementById("form-new-portal").reset();
    elModalNew.showModal();
  });
  document.getElementById("btn-copy-share-url").addEventListener("click", () => {
    copyText(document.getElementById("share-result-url").value, "安全对账链接已复制到剪贴板");
  });
  document.getElementById("btn-open-created-detail").addEventListener("click", () => {
    if (elModalShare.open) elModalShare.close();
    if (state.lastCreatedId) {
      state.selectedPortalId = state.lastCreatedId;
      switchTab("detail");
    }
  });
  document.getElementById("btn-copy-proof").addEventListener("click", () => {
    copyText(state.lastProofText, "签认存证摘要已复制");
  });

  document.getElementById("form-new-portal").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    const fd = new FormData(ev.target);
    const ttlDays = Math.max(1, Math.min(365, parseInt(String(fd.get("ttl_days") || "7"), 10) || 7));
    const extraStrip = String(fd.get("extra_strip_fields") || "")
      .split(/[,，]/)
      .map((s) => s.trim())
      .filter(Boolean);
    const payload = {
      doc_no: String(fd.get("doc_no") || "").trim(),
      partner_name: String(fd.get("partner_name") || "").trim(),
      partner_role: String(fd.get("partner_role") || "customer"),
      ttl_hours: ttlDays * 24,
      doc_type: String(fd.get("doc_type") || "monthly_statement"),
      title: String(fd.get("title") || "").trim(),
      issuer_name: String(fd.get("issuer_name") || "").trim(),
      currency: String(fd.get("currency") || "CNY"),
      total_amount: String(fd.get("total_amount") || "").trim(),
      line_items: parseLineItemsText(fd.get("line_items_text")),
      extra_strip_fields: extraStrip,
    };
    try {
      const created = await rpc.api("POST", "/portals", { body: payload });
      if (elModalNew.open) elModalNew.close();
      state.lastCreatedId = created.portal_id;
      const shareURL = buildPublicPortalURL(created.portal_url, created.public_path, created.token);
      if (shareURL) {
        state.linkCache.set(created.portal_id, shareURL);
      }
      document.getElementById("share-result-meta").textContent = `单据 ${created.doc_no}（${created.partner_name}）的专属免登录链接有效期至 ${fmtTime(created.expires_at)}。`;
      document.getElementById("share-result-url").value = shareURL || "";
      const strippedCount = Array.isArray(created.stripped_fields) ? created.stripped_fields.length : 0;
      document.getElementById("share-result-stripped").textContent =
        strippedCount > 0
          ? `安全提示：已自动彻底隐藏 ${strippedCount} 项成本/毛利等内部敏感字段。`
          : "安全提示：已启用成本、底价、毛利自动隐藏保护，内部私语与外部完全隔离。";
      elModalShare.showModal();
      await refreshActiveView();
    } catch (err) {
      showBanner(err.message || "生成对账链接失败", "error");
    }
  });

  document.getElementById("form-revoke").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    const fd = new FormData(ev.target);
    const portalID = String(fd.get("portal_id") || "");
    const reason = String(fd.get("reason") || "").trim();
    try {
      await rpc.api("POST", `/portals/${encodeURIComponent(portalID)}/revoke`, { body: { reason } });
      if (elModalRevoke.open) elModalRevoke.close();
      showBanner("链接已立即撤销，外部访客将无法继续打开", "success");
      await refreshActiveView();
    } catch (err) {
      showBanner(err.message || "撤销链接失败", "error");
    }
  });

  document.getElementById("form-resolve").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    const fd = new FormData(ev.target);
    const portalID = String(fd.get("portal_id") || "");
    const disputeID = String(fd.get("dispute_id") || "");
    const note = String(fd.get("note") || "").trim();
    try {
      await rpc.api("POST", `/portals/${encodeURIComponent(portalID)}/disputes/${encodeURIComponent(disputeID)}/resolve`, {
        body: { note },
      });
      if (elModalResolve.open) elModalResolve.close();
      showBanner("争议已标记为已解决", "success");
      await refreshActiveView();
    } catch (err) {
      showBanner(err.message || "处理争议失败", "error");
    }
  });
}

bindGlobalEvents();
loadInitial();
