import { HostRPCClient } from "./rpc.js";

const rpc = new HostRPCClient();

const SIGNAL_META = {
  red: { label: "红灯 · 需立即止血", badge: "ck-badge-red", cls: "is-red" },
  yellow: { label: "黄灯 · 存在隐性风险", badge: "ck-badge-yellow", cls: "is-yellow" },
  green: { label: "绿灯 · 经营稳健", badge: "ck-badge-green", cls: "is-green" },
};

const SEV_META = {
  critical: { label: "红灯高危", badge: "ck-badge-red", cls: "is-critical" },
  high: { label: "橙灯预警", badge: "ck-badge-yellow", cls: "is-high" },
  medium: { label: "黄灯关注", badge: "ck-badge-yellow", cls: "" },
};

const TOOL_LABELS = {
  "cockpit.profit_breakdown": "真实毛利穿透核算",
  "cockpit.receivables_aging": "逾期应收账龄分析",
  "cockpit.stagnant_inventory": "呆滞库存与延期扫描",
  "cockpit.anomaly_alerts": "低毛利与反常放行风控",
  "cockpit.morning_brief": "老板 60 秒晨报",
};

const state = {
  view: "brief",
  profitDim: "customer",
  brief: null,
  briefs: [],
  activeBriefId: "",
  config: null,
  history: [],
};

const elBriefSelect = document.getElementById("brief-select");
const elViewRoot = document.getElementById("view-root");
const elBanner = document.getElementById("status-banner");
const elModalQuick = document.getElementById("modal-quick-run");
const elFormQuick = document.getElementById("form-quick-run");

function esc(str) {
  return String(str ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}

function showBanner(msg, isError = false) {
  elBanner.textContent = msg;
  elBanner.classList.toggle("is-error", isError);
  elBanner.classList.toggle("is-hidden", !msg);
}

function signalBadge(sig) {
  const m = SIGNAL_META[sig] || SIGNAL_META.green;
  return `<span class="ck-badge ${m.badge}">${esc(m.label)}</span>`;
}

function riskBadge(level) {
  if (level === "critical" || level === "red") {
    return `<span class="ck-badge ck-badge-red">高危</span>`;
  }
  if (level === "high" || level === "medium" || level === "yellow") {
    return `<span class="ck-badge ck-badge-yellow">需盯防</span>`;
  }
  return `<span class="ck-badge ck-badge-green">正常</span>`;
}

function formatBpsAsPctInput(bps) {
  const n = Number.isFinite(Number(bps)) ? Math.round(Number(bps)) : 1500;
  const whole = Math.floor(Math.abs(n) / 100);
  const frac = Math.abs(n) % 100;
  return `${n < 0 ? "-" : ""}${whole}.${String(frac).padStart(2, "0")}`;
}

function parsePctInputToBps(raw) {
  const s = String(raw ?? "").trim().replace(/%$/, "");
  if (!/^\d+(\.\d{1,2})?$/.test(s)) return null;
  const [whole, frac = ""] = s.split(".");
  const padded = (frac + "00").slice(0, 2);
  const bps = Number(whole) * 100 + Number(padded);
  if (bps < 0 || bps > 10000) return null;
  return bps;
}

function buildSampleLedgerPayload() {
  const today = new Date().toISOString().slice(0, 10);
  return {
    as_of_date: today,
    company_name: "星核工贸制造有限公司（示例账本）",
    period_label: "近 30 天经营全穿透",
    currency: state.config?.default_currency || "CNY",
    orders: [
      {
        order_id: "SO-2026-1001",
        order_date: "2026-12-01",
        customer_id: "C-ALPHA",
        customer_name: "阿尔法外贸公司",
        sku: "MTR-400",
        product_name: "400W 工业无刷电机",
        salesperson_id: "S-LIN",
        salesperson_name: "林伟",
        gross_revenue: "100000.00",
        procurement_cost: "68000.00",
        freight_cost: "16000.00",
        return_refund: "8000.00",
        customer_rebate: "5000.00",
        fx_loss: "4500.00",
        misc_cost: "2000.00",
        shipped: true,
        approved_by: "销售经理李四",
        release_override_reason: "老客户口头承诺下周回款",
      },
      {
        order_id: "SO-2026-1002",
        order_date: "2026-12-05",
        customer_id: "C-BETA",
        customer_name: "贝塔机电设备厂",
        sku: "MTR-400",
        product_name: "400W 工业无刷电机",
        salesperson_id: "S-LIN",
        salesperson_name: "林伟",
        gross_revenue: "220000.00",
        procurement_cost: "138000.00",
        freight_cost: "11000.00",
        customer_rebate: "4000.00",
        fx_loss: "-1800.00",
        misc_cost: "2800.00",
      },
      {
        order_id: "SO-2026-1003",
        order_date: "2026-12-09",
        customer_id: "C-ALPHA",
        customer_name: "阿尔法外贸公司",
        sku: "CTL-200",
        product_name: "智能伺服控制器",
        salesperson_id: "S-CHEN",
        salesperson_name: "陈敏",
        gross_revenue: "65000.00",
        procurement_cost: "56000.00",
        freight_cost: "9800.00",
        customer_rebate: "2500.00",
      },
      {
        order_id: "SO-2026-1004",
        order_date: "2026-12-12",
        customer_id: "C-GAMMA",
        customer_name: "华东精密装备",
        sku: "CTL-200",
        product_name: "智能伺服控制器",
        salesperson_id: "S-CHEN",
        salesperson_name: "陈敏",
        gross_revenue: "120000.00",
        procurement_cost: "89000.00",
        freight_cost: "11500.00",
        customer_rebate: "6000.00",
        misc_cost: "2000.00",
      },
    ],
    customer_credits: [
      {
        customer_id: "C-ALPHA",
        customer_name: "阿尔法外贸公司",
        credit_limit: "150000.00",
        current_ar_balance: "135000.00",
        overdue_90_plus: "48000.00",
      },
    ],
    invoices: [
      {
        invoice_id: "INV-2026-081",
        order_id: "SO-2026-081",
        customer_id: "C-ALPHA",
        customer_name: "阿尔法外贸公司",
        due_date: "2026-09-05",
        outstanding: "48000.00",
      },
      {
        invoice_id: "INV-2026-094",
        order_id: "SO-2026-094",
        customer_id: "C-ALPHA",
        customer_name: "阿尔法外贸公司",
        due_date: "2026-10-18",
        outstanding: "87000.00",
      },
      {
        invoice_id: "INV-2026-108",
        order_id: "SO-2026-108",
        customer_id: "C-GAMMA",
        customer_name: "华东精密装备",
        due_date: "2026-12-01",
        outstanding: "62000.00",
      },
      {
        invoice_id: "INV-2026-119",
        order_id: "SO-2026-119",
        customer_id: "C-BETA",
        customer_name: "贝塔机电设备厂",
        due_date: "2027-01-18",
        outstanding: "95000.00",
      },
    ],
    inventory: [
      {
        sku: "SKU-OLD-01",
        product_name: "老款铝合金外壳",
        warehouse: "宁波一仓",
        quantity: 320,
        unit_cost: "185.00",
        days_since_movement: 145,
      },
      {
        sku: "SKU-DEAD-09",
        product_name: "停产一代驱动主板",
        warehouse: "宁波二仓",
        quantity: 45,
        stock_value: "78500.00",
        days_since_movement: 390,
      },
      {
        sku: "MTR-400",
        product_name: "400W 工业无刷电机",
        warehouse: "宁波一仓",
        quantity: 120,
        unit_cost: "420.00",
        days_since_movement: 18,
      },
    ],
    deliveries: [
      {
        order_id: "DO-2026-88",
        customer_id: "C-BETA",
        customer_name: "贝塔机电设备厂",
        product_name: "400W 工业无刷电机",
        order_value: "110000.00",
        promised_date: "2026-12-16",
        status: "in_transit",
      },
      {
        order_id: "DO-2026-92",
        customer_id: "C-GAMMA",
        customer_name: "华东精密装备",
        product_name: "智能伺服控制器",
        order_value: "65000.00",
        promised_date: "2026-12-30",
        status: "customs_hold",
      },
    ],
  };
}

async function loadInitial() {
  try {
    await rpc.syncTheme();
    await rpc.getContext();
    await refreshCoreData();
    renderActiveView();
  } catch (err) {
    showBanner(err.message || "初始化老板真实毛利驾驶舱失败", true);
    renderActiveView();
  }
}

async function refreshCoreData() {
  const [cfg, briefsData, histData] = await Promise.all([
    rpc.api("GET", "/config"),
    rpc.api("GET", "/briefs", { query: { limit: "20" } }),
    rpc.api("GET", "/history", { query: { limit: "30" } }),
  ]);
  state.config = cfg;
  state.briefs = briefsData?.briefs || [];
  state.history = histData?.records || [];
  renderBriefSelector();

  if (state.briefs.length > 0) {
    if (!state.activeBriefId || !state.briefs.some((b) => b.id === state.activeBriefId)) {
      state.activeBriefId = state.briefs[0].id;
    }
    state.brief = await rpc.api("GET", `/briefs/${encodeURIComponent(state.activeBriefId)}`);
  } else {
    state.activeBriefId = "";
    state.brief = null;
  }
}

function renderBriefSelector() {
  if (!state.briefs.length) {
    elBriefSelect.innerHTML = `<option value="">暂无历史晨报</option>`;
    return;
  }
  elBriefSelect.innerHTML = state.briefs
    .map((b) => {
      const tag = b.health_signal === "red" ? "红灯" : b.health_signal === "yellow" ? "黄灯" : "绿灯";
      const label = `${b.as_of_date} · ${b.company_name || "本公司"}（${tag}）`;
      return `<option value="${esc(b.id)}"${b.id === state.activeBriefId ? " selected" : ""}>${esc(label)}</option>`;
    })
    .join("");
}

function renderActiveView() {
  document.querySelectorAll(".ck-tab").forEach((btn) => {
    const active = btn.dataset.view === state.view;
    btn.classList.toggle("is-active", active);
    btn.setAttribute("aria-selected", active ? "true" : "false");
  });

  if (state.view === "settings") {
    renderSettingsView();
    return;
  }
  if (!state.brief) {
    renderEmptyState();
    return;
  }
  switch (state.view) {
    case "brief":
      renderBriefView();
      break;
    case "profit":
      renderProfitView();
      break;
    case "ar-inv":
      renderReceivablesInventoryView();
      break;
  }
}

function renderEmptyState() {
  elViewRoot.innerHTML = `
    <section class="ck-empty">
      <h2>还没有生成今日老板经营晨报</h2>
      <p class="ck-muted">录入任意一笔订单收款与成本，或先加载一套真实工贸示例账本，60 秒看清真实到手毛利、逾期账款、呆滞库存与超额放行风险。</p>
      <div class="ck-empty-actions">
        <button type="button" class="ck-btn ck-btn-primary" data-action="run-demo">一键体验示例账本</button>
        <button type="button" class="ck-btn" data-action="open-quick-run">快速录单核算</button>
      </div>
    </section>
  `;
}

function renderBarChart(chart) {
  const points = chart?.points || [];
  if (!points.length) return `<p class="ck-muted">暂无分布数据</p>`;
  const maxAbs = Math.max(1, ...points.map((p) => Math.abs(Number(p.value) || 0)));
  return `<div class="ck-bar-list">${points
    .map((pt) => {
      const val = Number(pt.value) || 0;
      const pct = Math.max(4, Math.min(100, Math.round((Math.abs(val) * 100) / maxAbs)));
      const fillCls = pt.status === "red" || val < 0 ? "is-red" : pt.status === "yellow" ? "is-yellow" : pt.status === "green" ? "is-green" : "";
      return `<div class="ck-bar-row">
        <div class="ck-bar-meta">
          <span>${esc(pt.label)}</span>
          <strong class="ck-num">${esc(pt.value_display)}</strong>
        </div>
        <div class="ck-bar-track"><div class="ck-bar-fill ${fillCls}" style="width:${pct}%"></div></div>
      </div>`;
    })
    .join("")}</div>`;
}

function renderDeclarativeTable(table) {
  const cols = table?.columns || [];
  const rows = table?.rows || [];
  if (!rows.length) return `<p class="ck-muted">当前无异常明细记录</p>`;
  const head = cols
    .map((c) => `<th class="${c.align === "right" ? "ck-num" : c.align === "center" ? "ck-center" : ""}">${esc(c.label)}</th>`)
    .join("");
  const body = rows
    .map((r) => {
      const tds = cols
        .map((c) => {
          const raw = r[c.key];
          if (c.key === "status" || c.key === "risk_level") {
            return `<td class="ck-center">${riskBadge(raw)}</td>`;
          }
          const cls = c.align === "right" ? "ck-num" : c.align === "center" ? "ck-center" : "";
          return `<td class="${cls}">${esc(raw ?? "-")}</td>`;
        })
        .join("");
      return `<tr>${tds}</tr>`;
    })
    .join("");
  return `<div class="ck-table-wrap"><table class="ck-table"><thead><tr>${head}</tr></thead><tbody>${body}</tbody></table></div>`;
}

// 1. Morning Brief View
function renderBriefView() {
  const b = state.brief;
  const dash = b.dashboard || {};
  const sigMeta = SIGNAL_META[b.health_signal] || SIGNAL_META.green;
  const kpis = dash.kpi_cards || [];
  const charts = dash.charts || [];
  const tables = dash.tables || [];
  const actions = b.top_action_items || [];

  elViewRoot.innerHTML = `
    <section class="ck-hero ${sigMeta.cls}">
      <div>
        <div style="display:flex;align-items:center;gap:8px;flex-wrap:wrap;margin-bottom:6px">
          ${signalBadge(b.health_signal)}
          <span class="ck-muted">${esc(b.company_name)} · ${esc(b.period_label)} · 基准日 ${esc(b.as_of_date)}</span>
        </div>
        <h2 class="ck-hero-title">${esc(b.headline)}</h2>
      </div>
      <div class="ck-header-right">
        <button type="button" class="ck-btn ck-btn-sm" data-action="copy-brief">复制 60 秒晨报全文</button>
      </div>
    </section>

    <section class="ck-kpi-grid">
      ${kpis
        .map(
          (k) => `<article class="ck-kpi ${k.status === "red" ? "is-red" : k.status === "yellow" ? "is-yellow" : ""}">
            <div class="ck-kpi-label">
              <span>${esc(k.label)}</span>
              ${riskBadge(k.status)}
            </div>
            <div class="ck-kpi-val">${esc(k.value_display)}</div>
            <div class="ck-kpi-sub">${esc(k.subtitle || "")}</div>
          </article>`,
        )
        .join("")}
    </section>

    <section class="ck-card">
      <div class="ck-card-head">
        <h3 class="ck-card-title">建议老板今日优先拍板事项</h3>
        <span class="ck-muted">按风险紧迫度自动排序</span>
      </div>
      <ol class="ck-action-list">
        ${actions.map((act) => `<li>${esc(act)}</li>`).join("")}
      </ol>
    </section>

    <section class="ck-grid-2">
      ${charts
        .map(
          (ch) => `<article class="ck-card" style="margin-bottom:0">
            <div class="ck-card-head">
              <h3 class="ck-card-title">${esc(ch.title)}</h3>
              <span class="ck-muted">${esc(ch.unit || b.currency)}</span>
            </div>
            ${renderBarChart(ch)}
          </article>`,
        )
        .join("")}
    </section>

    ${tables
      .map(
        (tb) => `<section class="ck-card">
          <div class="ck-card-head">
            <h3 class="ck-card-title">${esc(tb.title)}</h3>
            <span class="ck-muted">共 ${(tb.rows || []).length} 条</span>
          </div>
          ${renderDeclarativeTable(tb)}
        </section>`,
      )
      .join("")}
  `;
}

// 2. Profit & Risk Alerts View
function renderProfitView() {
  const profit = state.brief?.sections?.profit;
  const alerts = state.brief?.sections?.alerts;

  const dims = [
    { key: "customer", label: "按客户" },
    { key: "product", label: "按产品" },
    { key: "salesperson", label: "按业务员" },
    { key: "order", label: "按单笔订单" },
  ];

  let tableHTML = `<p class="ck-muted">本次晨报未包含订单毛利数据，请点击右上角「快速录单核算」补充订单。</p>`;
  if (profit) {
    if (state.profitDim === "order") {
      const orders = profit.by_order || [];
      tableHTML = `<div class="ck-table-wrap"><table class="ck-table">
        <thead><tr>
          <th>订单号</th><th>客户</th><th>产品</th><th>业务员</th>
          <th class="ck-num">净收入</th><th class="ck-num">真实净毛利</th><th class="ck-num">真实毛利率</th>
          <th>主要失血点</th><th class="ck-center">状态</th>
        </tr></thead>
        <tbody>${orders
          .map(
            (o) => `<tr>
              <td><strong>${esc(o.order_id)}</strong></td>
              <td>${esc(o.customer_name)}</td>
              <td>${esc(o.product_name)}</td>
              <td>${esc(o.salesperson_name)}</td>
              <td class="ck-num">${esc(o.net_revenue_display)}</td>
              <td class="ck-num"><strong>${esc(o.true_net_profit_display)}</strong></td>
              <td class="ck-num">${esc(o.true_margin_pct)}</td>
              <td>${esc(o.primary_cost_driver)}</td>
              <td class="ck-center">${riskBadge(o.status)}</td>
            </tr>`,
          )
          .join("")}</tbody>
      </table></div>`;
    } else {
      const list =
        state.profitDim === "customer"
          ? profit.by_customer || []
          : state.profitDim === "product"
            ? profit.by_product || []
            : profit.by_salesperson || [];
      const dimLabel = dims.find((d) => d.key === state.profitDim)?.label.replace("按", "") || "维度";
      tableHTML = `<div class="ck-table-wrap"><table class="ck-table">
        <thead><tr>
          <th>${esc(dimLabel)}</th><th class="ck-num">订单数</th><th class="ck-num">亏损单</th>
          <th class="ck-num">净收入</th><th class="ck-num">真实净毛利</th><th class="ck-num">真实毛利率</th>
          <th class="ck-center">健康灯</th>
        </tr></thead>
        <tbody>${list
          .map(
            (d) => `<tr>
              <td><strong>${esc(d.name)}</strong></td>
              <td class="ck-num">${esc(d.order_count)}</td>
              <td class="ck-num">${esc(d.loss_order_count)}</td>
              <td class="ck-num">${esc(d.net_revenue_display)}</td>
              <td class="ck-num"><strong>${esc(d.true_net_profit_display)}</strong></td>
              <td class="ck-num">${esc(d.true_margin_pct)}</td>
              <td class="ck-center">${riskBadge(d.status)}</td>
            </tr>`,
          )
          .join("")}</tbody>
      </table></div>`;
    }
  }

  const alertItems = alerts?.alerts || [];
  const alertsHTML = alertItems.length
    ? `<div class="ck-alert-list">${alertItems
        .map((a) => {
          const sm = SEV_META[a.severity] || SEV_META.medium;
          return `<article class="ck-alert-item ${sm.cls}">
            <div class="ck-alert-head">
              <div style="display:flex;align-items:center;gap:8px;flex-wrap:wrap">
                <span class="ck-badge ${sm.badge}">${esc(sm.label)}</span>
                <strong>${esc(a.title)}</strong>
              </div>
              <span class="ck-num"><strong>影响金额：${esc(a.impact_display)}</strong></span>
            </div>
            <p style="margin:0 0 6px">${esc(a.summary)}</p>
            <div class="ck-muted">关联单号：${esc((a.order_ids || []).join("、") || "-")} · 建议动作：${esc(a.suggested_action)}</div>
          </article>`;
        })
        .join("")}</div>`
    : `<p class="ck-muted">当前无亏损、低毛利或超额放行风控告警。</p>`;

  elViewRoot.innerHTML = `
    <section class="ck-card">
      <div class="ck-card-head">
        <div>
          <h3 class="ck-card-title">真实毛利四维穿透</h3>
          <div class="ck-muted">按分精确扣除采购制造、海运物流、退货退款、返点、汇率损益与杂费${profit ? ` · 警戒线 ${esc(profit.low_margin_threshold_pct)}` : ""}</div>
        </div>
        <div class="ck-seg" role="tablist" aria-label="毛利汇总维度">
          ${dims
            .map(
              (d) => `<button type="button" class="ck-seg-btn ${state.profitDim === d.key ? "is-active" : ""}" data-profit-dim="${d.key}">${d.label}</button>`,
            )
            .join("")}
        </div>
      </div>
      ${tableHTML}
    </section>

    <section class="ck-card">
      <div class="ck-card-head">
        <h3 class="ck-card-title">低毛利与反常放行风控告警</h3>
        <span class="ck-muted">共 ${alertItems.length} 条</span>
      </div>
      ${alertsHTML}
    </section>
  `;
}

// 3. Receivables & Inventory View
function renderReceivablesInventoryView() {
  const ar = state.brief?.sections?.receivables;
  const inv = state.brief?.sections?.inventory;

  const agingHTML = ar
    ? renderBarChart({
        points: (ar.buckets || []).map((bk) => ({
          label: `${bk.label}（${bk.invoice_count} 笔 · ${bk.share_pct}）`,
          value: bk.amount_cents,
          value_display: bk.amount_display,
          status: bk.risk_level === "critical" || bk.risk_level === "high" ? "red" : bk.risk_level === "normal" ? "green" : "yellow",
        })),
      })
    : `<p class="ck-muted">本次晨报未包含应收账款数据。</p>`;

  const topCustHTML =
    ar && (ar.top_risk_customers || []).length
      ? `<div class="ck-table-wrap"><table class="ck-table">
          <thead><tr>
            <th>客户名称</th><th class="ck-num">逾期总额</th><th class="ck-num">高危逾期</th>
            <th class="ck-num">最长逾期(天)</th><th>涉及单据</th><th class="ck-center">风险等级</th>
          </tr></thead>
          <tbody>${ar.top_risk_customers
            .map(
              (c) => `<tr>
                <td><strong>${esc(c.customer_name)}</strong></td>
                <td class="ck-num"><strong>${esc(c.total_overdue_display)}</strong></td>
                <td class="ck-num">${esc(c.high_risk_overdue_display)}</td>
                <td class="ck-num">${esc(c.max_overdue_days)}</td>
                <td>${esc((c.overdue_invoice_ids || []).join("、"))}</td>
                <td class="ck-center">${riskBadge(c.risk_level)}</td>
              </tr>`,
            )
            .join("")}</tbody>
        </table></div>`
      : `<p class="ck-muted">暂无高危逾期客户。</p>`;

  const stagItems = inv?.stagnant_items || [];
  const stagHTML = stagItems.length
    ? `<div class="ck-table-wrap"><table class="ck-table">
        <thead><tr>
          <th>物料编码</th><th>品名</th><th>仓库</th><th class="ck-num">库存数</th>
          <th class="ck-num">未动销(天)</th><th class="ck-num">占用资金</th><th>处置建议</th>
        </tr></thead>
        <tbody>${stagItems
          .map(
            (s) => `<tr>
              <td><strong>${esc(s.sku)}</strong></td>
              <td>${esc(s.product_name)}</td>
              <td>${esc(s.warehouse || "-")}</td>
              <td class="ck-num">${esc(s.quantity)}</td>
              <td class="ck-num">${esc(s.days_idle)}</td>
              <td class="ck-num"><strong>${esc(s.stock_value_display)}</strong></td>
              <td>${esc(s.suggested_action)}</td>
            </tr>`,
          )
          .join("")}</tbody>
      </table></div>`
    : `<p class="ck-muted">当前无超过呆滞警戒天数的积压物料。</p>`;

  const deliveries = [...(inv?.delayed_deliveries || []), ...(inv?.at_risk_deliveries || [])];
  const delHTML = deliveries.length
    ? `<div class="ck-table-wrap"><table class="ck-table">
        <thead><tr>
          <th>订单号</th><th>客户</th><th>产品</th><th class="ck-num">订单金额</th>
          <th>约定交期</th><th class="ck-center">风险类型</th><th>原因说明</th>
        </tr></thead>
        <tbody>${deliveries
          .map(
            (d) => `<tr>
              <td><strong>${esc(d.order_id)}</strong></td>
              <td>${esc(d.customer_name)}</td>
              <td>${esc(d.product_name || d.sku || "-")}</td>
              <td class="ck-num">${esc(d.order_value_display)}</td>
              <td>${esc(d.promised_date)}</td>
              <td class="ck-center">${d.risk_category === "delayed" ? `<span class="ck-badge ck-badge-red">已延期 ${esc(d.overdue_days)} 天</span>` : `<span class="ck-badge ck-badge-yellow">临期高风险</span>`}</td>
              <td>${esc(d.reason)}</td>
            </tr>`,
          )
          .join("")}</tbody>
      </table></div>`
    : `<p class="ck-muted">当前无延期或临期高风险交付单。</p>`;

  elViewRoot.innerHTML = `
    <section class="ck-grid-2">
      <article class="ck-card" style="margin-bottom:0">
        <div class="ck-card-head">
          <h3 class="ck-card-title">应收账款五档账龄分布</h3>
          <span class="ck-muted">${ar ? `总未收 ${esc(ar.total_receivables_display)} · 逾期占比 ${esc(ar.overdue_rate_pct)}` : ""}</span>
        </div>
        ${agingHTML}
      </article>
      <article class="ck-card" style="margin-bottom:0">
        <div class="ck-card-head">
          <h3 class="ck-card-title">高危逾期客户 Top 榜</h3>
          <span class="ck-muted">${ar ? `超 ${esc(ar.high_risk_overdue_days)} 天列为高危` : ""}</span>
        </div>
        ${topCustHTML}
      </article>
    </section>

    <section class="ck-card">
      <div class="ck-card-head">
        <h3 class="ck-card-title">呆滞库存压款清单</h3>
        <span class="ck-muted">${inv ? `呆滞压款 ${esc(inv.inventory_summary?.stagnant_value_display || "¥0.00")}（占比 ${esc(inv.inventory_summary?.stagnant_share_pct || "0.00%")}）` : ""}</span>
      </div>
      ${stagHTML}
    </section>

    <section class="ck-card">
      <div class="ck-card-head">
        <h3 class="ck-card-title">延期与临期高风险交付单</h3>
        <span class="ck-muted">共 ${deliveries.length} 单</span>
      </div>
      ${delHTML}
    </section>
  `;
}

// 4. Settings & History View (L0 <= 4 fields + l2-disclosure)
function renderSettingsView() {
  const cfg = state.config || {
    default_currency: "CNY",
    low_margin_threshold_bps: 1500,
    stagnant_days_threshold: 90,
    high_risk_overdue_days: 60,
    consecutive_loss_min_orders: 2,
    max_history_records: 200,
  };
  const currencies = [
    { code: "CNY", label: "人民币（CNY）" },
    { code: "USD", label: "美元（USD）" },
    { code: "EUR", label: "欧元（EUR）" },
    { code: "GBP", label: "英镑（GBP）" },
  ];

  elViewRoot.innerHTML = `
    <section class="ck-card">
      <div class="ck-card-head">
        <h3 class="ck-card-title">经营红黄灯警戒线设置</h3>
        <span class="ck-muted">保存后立即对下一次核算与晨报生效</span>
      </div>
      <form id="form-settings" class="ck-form" style="padding:0">
        <div class="ck-field-row">
          <label class="ck-field">
            <span>默认结算币种</span>
            <select name="default_currency">
              ${currencies.map((c) => `<option value="${c.code}"${cfg.default_currency === c.code ? " selected" : ""}>${c.label}</option>`).join("")}
            </select>
          </label>
          <label class="ck-field">
            <span>低毛利警戒线（%）</span>
            <input name="low_margin_pct" type="text" inputmode="decimal" required value="${esc(formatBpsAsPctInput(cfg.low_margin_threshold_bps))}" placeholder="15.00">
          </label>
        </div>
        <div class="ck-field-row">
          <label class="ck-field">
            <span>呆滞库存判定天数（天）</span>
            <input name="stagnant_days_threshold" type="number" min="7" max="1095" required value="${esc(cfg.stagnant_days_threshold)}">
          </label>
          <label class="ck-field">
            <span>高危逾期天数警戒线（天）</span>
            <input name="high_risk_overdue_days" type="number" min="1" max="365" required value="${esc(cfg.high_risk_overdue_days)}">
          </label>
        </div>
        <details class="l2-disclosure">
          <summary>更多高级警戒规则（连续亏损单数、历史记录上限）</summary>
          <div class="ck-l2-body">
            <div class="ck-field-row">
              <label class="ck-field">
                <span>连续亏损客户触发单数（2–20 单）</span>
                <input name="consecutive_loss_min_orders" type="number" min="2" max="20" value="${esc(cfg.consecutive_loss_min_orders)}">
              </label>
              <label class="ck-field">
                <span>近期分析记录保留条数（10–5000 条）</span>
                <input name="max_history_records" type="number" min="10" max="5000" value="${esc(cfg.max_history_records)}">
              </label>
            </div>
          </div>
        </details>
        <div class="ck-dialog-foot">
          <button type="submit" class="ck-btn ck-btn-primary">保存警戒线</button>
        </div>
      </form>
    </section>

    <section class="ck-card">
      <div class="ck-card-head">
        <h3 class="ck-card-title">近期经营核算记录</h3>
        <span class="ck-muted">最近 ${state.history.length} 条</span>
      </div>
      ${
        state.history.length
          ? `<div class="ck-table-wrap"><table class="ck-table">
              <thead><tr><th>分析项目</th><th>基准日</th><th class="ck-center">结果信号</th><th>摘要结论</th></tr></thead>
              <tbody>${state.history
                .map(
                  (h) => `<tr>
                    <td><strong>${esc(TOOL_LABELS[h.tool_name] || h.tool_name)}</strong></td>
                    <td>${esc(h.as_of_date || "-")}</td>
                    <td class="ck-center">${riskBadge(h.health_signal)}</td>
                    <td>${esc(h.summary)}</td>
                  </tr>`,
                )
                .join("")}</tbody>
            </table></div>`
          : `<p class="ck-muted">暂无历史核算记录。</p>`
      }
    </section>
  `;
}

async function runSampleLedger() {
  showBanner("正在用示例账本核算真实毛利、应收账龄、呆滞库存与风控告警...");
  try {
    const res = await rpc.api("POST", "/morning-brief", { body: buildSampleLedgerPayload() });
    state.brief = res;
    state.activeBriefId = "";
    await refreshCoreData();
    state.view = "brief";
    showBanner("示例账本晨报已生成，已为你标红亏损单、超期欠款与超额放行风险。");
    renderActiveView();
  } catch (err) {
    showBanner(err.message || "生成示例晨报失败", true);
  }
}

async function submitQuickEntry(form) {
  const fd = new FormData(form);
  const company = String(fd.get("company_name") || "").trim() || "本公司";
  const customer = String(fd.get("customer_name") || "").trim();
  const gross = String(fd.get("gross_revenue") || "").trim();
  const proc = String(fd.get("procurement_cost") || "").trim();
  if (!customer || !gross || !proc) {
    showBanner("请填写客户名称、订单收款金额和采购成本", true);
    return;
  }

  const today = new Date().toISOString().slice(0, 10);
  const orderId = String(fd.get("order_id") || "").trim() || `SO-${Date.now().toString().slice(-6)}`;
  const order = {
    order_id: orderId,
    order_date: today,
    customer_name: customer,
    product_name: String(fd.get("product_name") || "").trim() || "主营产品",
    salesperson_name: String(fd.get("salesperson_name") || "").trim() || "默认业务员",
    gross_revenue: gross,
    procurement_cost: proc,
  };
  for (const key of ["freight_cost", "return_refund", "customer_rebate", "fx_loss", "misc_cost"]) {
    const val = String(fd.get(key) || "").trim();
    if (val) order[key] = val;
  }

  const payload = {
    as_of_date: today,
    company_name: company,
    currency: state.config?.default_currency || "CNY",
    orders: [order],
  };

  const outAmt = String(fd.get("invoice_outstanding") || "").trim();
  const dueDate = String(fd.get("invoice_due_date") || "").trim();
  if (outAmt && dueDate) {
    payload.invoices = [
      {
        invoice_id: `INV-${orderId}`,
        order_id: orderId,
        customer_name: customer,
        due_date: dueDate,
        outstanding: outAmt,
      },
    ];
  }

  const stockVal = String(fd.get("stock_value") || "").trim();
  const stockDays = Number(fd.get("stock_days_idle"));
  if (stockVal) {
    payload.inventory = [
      {
        sku: `SKU-${orderId}`,
        product_name: String(fd.get("stock_product") || "").trim() || "积压物料",
        quantity: 1,
        stock_value: stockVal,
        days_since_movement: Number.isFinite(stockDays) && stockDays >= 0 ? Math.round(stockDays) : 120,
      },
    ];
  }

  showBanner("正在按分精确核算真实毛利并生成晨报...");
  try {
    await rpc.api("POST", "/morning-brief", { body: payload });
    elModalQuick.close();
    form.reset();
    state.activeBriefId = "";
    await refreshCoreData();
    state.view = "brief";
    showBanner(`订单 ${orderId} 真实毛利与晨报已生成。`);
    renderActiveView();
  } catch (err) {
    showBanner(err.message || "核算失败，请检查输入的金额或日期", true);
  }
}

async function submitSettings(form) {
  const fd = new FormData(form);
  const bps = parsePctInputToBps(fd.get("low_margin_pct"));
  if (bps === null) {
    showBanner("低毛利警戒线请填写 0 到 100 之间的百分比（最多两位小数）", true);
    return;
  }
  const patch = {
    default_currency: String(fd.get("default_currency") || "CNY"),
    low_margin_threshold_bps: bps,
    stagnant_days_threshold: Number(fd.get("stagnant_days_threshold")),
    high_risk_overdue_days: Number(fd.get("high_risk_overdue_days")),
    consecutive_loss_min_orders: Number(fd.get("consecutive_loss_min_orders")),
    max_history_records: Number(fd.get("max_history_records")),
  };
  try {
    state.config = await rpc.api("POST", "/config", { body: patch });
    showBanner("经营警戒线已保存，后续核算将按新标准亮灯预警。");
    renderSettingsView();
  } catch (err) {
    showBanner(err.message || "保存警戒线失败", true);
  }
}

// Event bindings
document.querySelectorAll(".ck-tab").forEach((btn) => {
  btn.addEventListener("click", () => {
    state.view = btn.dataset.view;
    renderActiveView();
  });
});

document.getElementById("btn-demo-brief").addEventListener("click", runSampleLedger);
document.getElementById("btn-quick-run").addEventListener("click", () => elModalQuick.showModal());

elBriefSelect.addEventListener("change", async () => {
  const id = elBriefSelect.value;
  if (!id) return;
  try {
    state.activeBriefId = id;
    state.brief = await rpc.api("GET", `/briefs/${encodeURIComponent(id)}`);
    renderActiveView();
  } catch (err) {
    showBanner(err.message || "切换历史晨报失败", true);
  }
});

document.querySelectorAll("[data-close-dialog]").forEach((btn) => {
  btn.addEventListener("click", () => {
    const dlg = document.getElementById(btn.dataset.closeDialog);
    if (dlg) dlg.close();
  });
});

elFormQuick.addEventListener("submit", (e) => {
  e.preventDefault();
  submitQuickEntry(elFormQuick);
});

elViewRoot.addEventListener("click", async (e) => {
  const dimBtn = e.target.closest("[data-profit-dim]");
  if (dimBtn) {
    state.profitDim = dimBtn.dataset.profitDim;
    renderProfitView();
    return;
  }
  const actionBtn = e.target.closest("[data-action]");
  if (!actionBtn) return;
  const action = actionBtn.dataset.action;
  if (action === "run-demo") {
    await runSampleLedger();
  } else if (action === "open-quick-run") {
    elModalQuick.showModal();
  } else if (action === "copy-brief" && state.brief?.markdown_brief) {
    try {
      await navigator.clipboard.writeText(state.brief.markdown_brief);
      showBanner("60 秒老板晨报已复制到剪贴板，可直接发给管理层群。");
    } catch {
      showBanner("当前浏览器限制自动复制，请手动选中晨报内容复制。", true);
    }
  }
});

elViewRoot.addEventListener("submit", (e) => {
  if (e.target && e.target.id === "form-settings") {
    e.preventDefault();
    submitSettings(e.target);
  }
});

loadInitial();
