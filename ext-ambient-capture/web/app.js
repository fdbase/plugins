import { HostRPCClient } from "./rpc.js";

const rpc = new HostRPCClient();

const SOURCE_LABELS = {
  email: "询盘/订单邮件",
  voice_transcript: "口述语音转文字",
  ocr_text: "单据拍照识别",
  chat_forward: "聊天记录转发",
};

const FIELD_LABELS = {
  customer_name: "客户名称",
  contact_name: "联系人",
  contact_phone: "联系电话",
  contact_email: "联系邮箱",
  delivery_date: "交货日期",
  currency: "结算币种",
  stated_total: "原文总价",
  items: "商品明细",
};

const SAMPLE_VOICE =
  "刚跟深圳星辰贸易的陈总通完电话，手机13912345678，邮箱chen@xingchen.com。\n" +
  "他们要订300台智能台灯单价128元，还有150个无线充电底座单价65.5元，\n" +
  "交货日期2026年5月20日，总金额48225元，成本这边台灯是95元底座是40元。";

const state = {
  view: "pending",
  currentUser: "",
  stats: { pending: 0, confirmed: 0, rejected: 0 },
  drafts: [],
  filters: { source_type: "", customer: "" },
  weeklyFilter: { week: "", owner: "" },
  weeklyReport: null,
  activeDocText: "",
  activeQuoteDraftId: "",
  activeQuoteLang: "bilingual",
  editItems: [],
};

const elViewRoot = document.getElementById("view-root");
const elBanner = document.getElementById("status-banner");
const elStoragePill = document.getElementById("storage-pill");

function esc(val) {
  return String(val ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}

function showBanner(msg, kind = "") {
  elBanner.textContent = msg;
  elBanner.classList.remove("is-error", "is-success", "is-hidden");
  if (!msg) {
    elBanner.classList.add("is-hidden");
    return;
  }
  if (kind === "error") elBanner.classList.add("is-error");
  if (kind === "success") elBanner.classList.add("is-success");
}

function currencySymbol(code) {
  switch ((code || "CNY").toUpperCase()) {
    case "USD":
      return "$";
    case "EUR":
      return "€";
    case "GBP":
      return "£";
    case "HKD":
      return "HK$";
    case "JPY":
      return "JP¥";
    default:
      return "¥";
  }
}

function formatMoney(currency, cents) {
  const n = Number(cents || 0);
  const neg = n < 0;
  const abs = Math.abs(n) / 100;
  const formatted = abs.toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  return `${neg ? "-" : ""}${currencySymbol(currency)}${formatted}`;
}

function parseYuanToCents(raw) {
  const s = String(raw ?? "").trim().replace(/,/g, "");
  if (!s) return 0;
  const m = s.match(/^(-?)(\d+)(?:\.(\d+))?$/);
  if (!m) return 0;
  const neg = m[1] === "-";
  const whole = Number(m[2]);
  const fracStr = (m[3] || "").padEnd(2, "0").slice(0, 2);
  const frac = Number(fracStr || "0");
  const total = whole * 100 + frac;
  return neg ? -total : total;
}

function formatCentsInput(cents) {
  return (Number(cents || 0) / 100).toFixed(2);
}

function formatShortTime(ts) {
  if (!ts) return "-";
  return String(ts).replace("T", " ").slice(0, 16);
}

async function copyText(text, okMsg) {
  if (!text) return;
  try {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text);
    } else {
      const ta = document.createElement("textarea");
      ta.value = text;
      ta.style.position = "fixed";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.select();
      document.execCommand("copy");
      document.body.removeChild(ta);
    }
    showBanner(okMsg || "已复制到剪贴板", "success");
  } catch (_) {
    showBanner("复制失败，请手动选中文本复制", "error");
  }
}

async function init() {
  bindGlobalEvents();
  try {
    await rpc.syncTheme();
    const ctx = await rpc.getContext();
    state.currentUser = ctx?.userName || ctx?.userId || "";
    const health = await rpc.api("GET", "/healthz").catch(() => null);
    if (health) {
      elStoragePill.textContent = health.storage_mode === "pg17" ? "已连接独立库" : "本地模式";
    }
    await refreshActiveView();
  } catch (err) {
    showBanner(err.message || "初始化录单工作台失败", "error");
  }
}

async function refreshActiveView() {
  try {
    if (state.view === "pending" || state.view === "confirmed") {
      const data = await rpc.api("GET", "/drafts", {
        query: {
          status: state.view,
          source_type: state.filters.source_type,
          customer: state.filters.customer,
          limit: 100,
        },
      });
      state.drafts = data?.drafts || [];
      state.stats = {
        pending: data?.pending || 0,
        confirmed: data?.confirmed || 0,
        rejected: data?.rejected || 0,
      };
      if (state.view === "pending") {
        renderPendingView();
      } else {
        renderConfirmedView();
      }
    } else if (state.view === "weekly") {
      const rep = await rpc.api("GET", "/reports/weekly", {
        query: {
          week: state.weeklyFilter.week,
          owner: state.weeklyFilter.owner,
        },
      });
      state.weeklyReport = rep;
      renderWeeklyView();
    }
  } catch (err) {
    showBanner(err.message || "加载数据失败，请重试", "error");
  }
}

function renderStatsStrip() {
  return `
    <section class="cap-kpi-grid" aria-label="单据统计">
      <div class="cap-kpi">
        <div class="cap-kpi-label">待确认草稿</div>
        <div class="cap-kpi-val">${esc(state.stats.pending)}</div>
      </div>
      <div class="cap-kpi">
        <div class="cap-kpi-label">已确认单据</div>
        <div class="cap-kpi-val">${esc(state.stats.confirmed)}</div>
      </div>
      <div class="cap-kpi">
        <div class="cap-kpi-label">已驳回草稿</div>
        <div class="cap-kpi-val">${esc(state.stats.rejected)}</div>
      </div>
    </section>`;
}

function renderFilterBar() {
  const st = state.filters.source_type;
  return `
    <div class="cap-toolbar">
      <div class="cap-filters">
        <select id="filter-source" class="cap-select" aria-label="按来源筛选">
          <option value=""${st === "" ? " selected" : ""}>全部来源</option>
          <option value="email"${st === "email" ? " selected" : ""}>询盘/订单邮件</option>
          <option value="voice_transcript"${st === "voice_transcript" ? " selected" : ""}>口述语音转文字</option>
          <option value="ocr_text"${st === "ocr_text" ? " selected" : ""}>单据拍照识别</option>
          <option value="chat_forward"${st === "chat_forward" ? " selected" : ""}>聊天记录转发</option>
        </select>
        <input id="filter-customer" class="cap-input" type="search" placeholder="按客户名称搜索" value="${esc(state.filters.customer)}">
        <button type="button" id="btn-apply-filter" class="cap-btn">筛选</button>
      </div>
      <span class="cap-muted">当前显示 ${esc(state.drafts.length)} 条</span>
    </div>`;
}

function renderItemsTable(draft) {
  const items = Array.isArray(draft.items) ? draft.items : [];
  if (!items.length) {
    return `<p class="cap-muted">暂未识别到商品明细，请点击「修改草稿」手动补充。</p>`;
  }
  const rows = items
    .map(
      (it) => `<tr>
        <td>${esc(it.name || "未命名")}</td>
        <td>${esc(it.sku || "-")}</td>
        <td class="num">${esc(it.quantity)} ${esc(it.unit || "件")}</td>
        <td class="num">${esc(formatMoney(draft.currency, it.unit_price_cents))}</td>
        <td class="num">${esc(formatMoney(draft.currency, it.subtotal_cents))}</td>
        <td class="num">${esc(it.margin_pct || "-")}</td>
      </tr>`,
    )
    .join("");
  return `
    <div class="cap-table-wrap">
      <table class="cap-table">
        <thead>
          <tr>
            <th>品名</th>
            <th>型号</th>
            <th class="num">数量</th>
            <th class="num">单价</th>
            <th class="num">小计</th>
            <th class="num">毛利率</th>
          </tr>
        </thead>
        <tbody>${rows}</tbody>
      </table>
    </div>`;
}

function renderEvidenceSection(draft) {
  const evMap = draft.field_evidence && typeof draft.field_evidence === "object" ? draft.field_evidence : {};
  const entries = Object.entries(evMap);
  const rows = entries.length
    ? entries
        .map(([key, ev]) => {
          const pct = Math.round(Number(ev.confidence || 0) * 100);
          const lineLabel = ev.source_line ? `第 ${esc(ev.source_line)} 行` : "原文匹配";
          return `<div class="cap-evidence-item">
            <strong>${esc(FIELD_LABELS[key] || key)}</strong>
            <span class="cap-badge">${esc(ev.value || "-")}</span>
            <span class="cap-badge cap-badge-accent">${esc(lineLabel)} · 把握度 ${esc(pct)}%</span>
            <span class="cap-evidence-excerpt">「${esc(ev.excerpt || "")}」</span>
          </div>`;
        })
        .join("")
    : `<p class="cap-muted">暂无逐字段原文定位记录。</p>`;

  return `
    <details class="cap-details">
      <summary>展开查看原文摘录与行号证据（${esc(entries.length)} 项定位）</summary>
      <div class="cap-evidence-list">${rows}</div>
      <pre class="cap-raw-box">${esc(draft.raw_text || "")}</pre>
    </details>`;
}

function renderPendingView() {
  let listHTML = "";
  if (!state.drafts.length) {
    listHTML = `
      <div class="cap-empty">
        <p>目前没有待确认的订单草稿。</p>
        <button type="button" class="cap-btn cap-btn-primary" data-open-ingest="1">立即快速录单</button>
      </div>`;
  } else {
    listHTML = `<div class="cap-list">${state.drafts.map(renderPendingCard).join("")}</div>`;
  }
  elViewRoot.innerHTML = `${renderStatsStrip()}${renderFilterBar()}${listHTML}`;
  bindFilterEvents();
}

function renderPendingCard(d) {
  const alerts = Array.isArray(d.alerts) ? d.alerts : [];
  const blocking = Number(d.blocking_alerts || 0);
  const warnings = alerts.length - blocking;
  const confPct = Math.round(Number(d.overall_confidence || 0) * 100);
  const cardCls = blocking > 0 ? "has-error" : warnings > 0 ? "has-warn" : "";

  let statusBadge = `<span class="cap-badge cap-badge-ok">核对通过</span>`;
  if (blocking > 0) {
    statusBadge = `<span class="cap-badge cap-badge-danger">需处理 ${esc(blocking)} 项红线</span>`;
  } else if (warnings > 0) {
    statusBadge = `<span class="cap-badge cap-badge-warn">提醒 ${esc(warnings)} 项</span>`;
  }

  const alertsHTML = alerts.length
    ? `<div class="cap-alerts">${alerts
        .map(
          (a) =>
            `<div class="cap-alert ${a.severity === "error" ? "cap-alert-error" : "cap-alert-warning"}">${esc(a.message_zh || a.message_en || "")}</div>`,
        )
        .join("")}</div>`
    : "";

  const canForce = blocking > 0 && Boolean((d.customer_name || "").trim()) && Array.isArray(d.items) && d.items.length > 0;
  const forceControl = canForce
    ? `<label class="cap-force-check"><input type="checkbox" data-force-id="${esc(d.id)}">我已人工核实，允许强制确认</label>`
    : "";

  return `
    <article class="cap-card ${cardCls}">
      <div class="cap-card-head">
        <div>
          <div class="cap-card-title-row">
            <span class="cap-card-customer">${esc(d.customer_name || "待补充客户名称")}</span>
            <span class="cap-badge cap-badge-accent">${esc(SOURCE_LABELS[d.source_type] || d.source_type)}</span>
            <span class="cap-badge">识别把握度 ${esc(confPct)}%</span>
            ${statusBadge}
          </div>
          <div class="cap-meta-line">
            <span>单号：${esc(d.quote_no)}</span>
            <span>跟单人：${esc(d.owner || "默认")}</span>
            <span>联系人：${esc([d.contact_name, d.contact_phone, d.contact_email].filter(Boolean).join(" / ") || "待补充")}</span>
            <span>交期：${esc(d.delivery_date || "待确认")}</span>
            ${d.margin_pct ? `<span>整单毛利：${esc(d.margin_pct)}</span>` : ""}
          </div>
        </div>
        <div class="cap-card-amount">${esc(d.total_display || formatMoney(d.currency, d.total_cents))}</div>
      </div>
      ${alertsHTML}
      ${renderItemsTable(d)}
      ${renderEvidenceSection(d)}
      <div class="cap-card-actions">
        <div class="cap-action-group">
          <button type="button" class="cap-btn" data-edit-draft="${esc(d.id)}">修改草稿</button>
          <button type="button" class="cap-btn" data-view-quote="${esc(d.id)}">预览报价单</button>
          <button type="button" class="cap-btn cap-btn-danger" data-reject-draft="${esc(d.id)}">驳回</button>
        </div>
        <div class="cap-action-group">
          ${forceControl}
          <button type="button" class="cap-btn cap-btn-primary" data-confirm-draft="${esc(d.id)}">一键确认入库</button>
        </div>
      </div>
    </article>`;
}

function renderConfirmedView() {
  let listHTML = "";
  if (!state.drafts.length) {
    listHTML = `
      <div class="cap-empty">
        <p>还没有已确认的单据。确认草稿后，中英文报价单和待对账明细会自动出现在这里。</p>
      </div>`;
  } else {
    listHTML = `<div class="cap-list">${state.drafts.map(renderConfirmedCard).join("")}</div>`;
  }
  elViewRoot.innerHTML = `${renderStatsStrip()}${renderFilterBar()}${listHTML}`;
  bindFilterEvents();
}

function renderConfirmedCard(d) {
  return `
    <article class="cap-card">
      <div class="cap-card-head">
        <div>
          <div class="cap-card-title-row">
            <span class="cap-card-customer">${esc(d.customer_name)}</span>
            <span class="cap-badge cap-badge-ok">已确认 · 待对账</span>
            <span class="cap-badge cap-badge-accent">${esc(SOURCE_LABELS[d.source_type] || d.source_type)}</span>
          </div>
          <div class="cap-meta-line">
            <span>报价单号：${esc(d.quote_no)}</span>
            <span>跟单人：${esc(d.owner)}</span>
            <span>确认人：${esc(d.confirmed_by || d.owner)}</span>
            <span>确认时间：${esc(formatShortTime(d.confirmed_at))}</span>
            <span>交期：${esc(d.delivery_date || "另行确认")}</span>
            ${d.margin_pct ? `<span>整单毛利：${esc(d.margin_pct)}</span>` : ""}
          </div>
        </div>
        <div class="cap-card-amount">${esc(d.total_display || formatMoney(d.currency, d.total_cents))}</div>
      </div>
      ${renderItemsTable(d)}
      <div class="cap-card-actions">
        <span class="cap-muted">${d.notes ? `备注：${esc(d.notes)}` : "已生成中英文报价单、待对账明细并自动计入本周周报"}</span>
        <div class="cap-action-group">
          <button type="button" class="cap-btn" data-view-recon="${esc(d.id)}">待对账汇总</button>
          <button type="button" class="cap-btn cap-btn-primary" data-view-quote="${esc(d.id)}">查看/复制中英文报价单</button>
        </div>
      </div>
    </article>`;
}

function renderWeeklyView() {
  const rep = state.weeklyReport;
  const toolbar = `
    <div class="cap-toolbar">
      <div class="cap-filters">
        <input id="weekly-week" class="cap-input" type="text" placeholder="周次如 2026-W20（留空看本周）" value="${esc(state.weeklyFilter.week)}">
        <input id="weekly-owner" class="cap-input" type="text" placeholder="业务员（留空看全团队）" value="${esc(state.weeklyFilter.owner)}">
        <button type="button" id="btn-load-weekly" class="cap-btn">查询周报</button>
      </div>
      <button type="button" id="btn-copy-weekly" class="cap-btn cap-btn-primary">一键复制周报</button>
    </div>`;

  if (!rep) {
    elViewRoot.innerHTML = `${toolbar}<div class="cap-empty"><p>正在加载周报数据…</p></div>`;
    bindWeeklyEvents();
    return;
  }

  const currencyCards = (rep.totals || [])
    .map(
      (t) => `
        <div class="cap-kpi">
          <div class="cap-kpi-label">${esc(t.currency)} 成交总额（${esc(t.order_count)} 单）</div>
          <div class="cap-kpi-val">${esc(t.total_display)}</div>
        </div>`,
    )
    .join("");

  const kpis = `
    <section class="cap-kpi-grid">
      <div class="cap-kpi">
        <div class="cap-kpi-label">统计周期</div>
        <div class="cap-kpi-val">${esc(rep.week)}</div>
      </div>
      <div class="cap-kpi">
        <div class="cap-kpi-label">已确认订单</div>
        <div class="cap-kpi-val">${esc(rep.confirmed_count)}</div>
      </div>
      <div class="cap-kpi">
        <div class="cap-kpi-label">待确认草稿</div>
        <div class="cap-kpi-val">${esc(rep.pending_count)}</div>
      </div>
      ${currencyCards}
    </section>`;

  const topProducts = Array.isArray(rep.top_products) ? rep.top_products : [];
  const productsHTML = topProducts.length
    ? `<div class="cap-panel">
        <h3 class="cap-section-title">热销商品排行</h3>
        <div class="cap-table-wrap">
          <table class="cap-table">
            <thead>
              <tr><th>商品名称</th><th>型号</th><th class="num">成交数量</th><th class="num">成交金额</th></tr>
            </thead>
            <tbody>
              ${topProducts
                .map(
                  (p) => `<tr>
                    <td>${esc(p.name)}</td>
                    <td>${esc(p.sku || "-")}</td>
                    <td class="num">${esc(p.total_quantity)} ${esc(p.unit || "件")}</td>
                    <td class="num">${esc(p.revenue_display)}</td>
                  </tr>`,
                )
                .join("")}
            </tbody>
          </table>
        </div>
      </div>`
    : "";

  const orders = Array.isArray(rep.orders) ? rep.orders : [];
  const ordersHTML = orders.length
    ? `<div class="cap-panel">
        <h3 class="cap-section-title">本周已确认单据明细（${esc(rep.week_start)} 至 ${esc(rep.week_end)}）</h3>
        <div class="cap-table-wrap">
          <table class="cap-table">
            <thead>
              <tr><th>报价单号</th><th>客户</th><th>业务员</th><th>来源</th><th class="num">金额</th><th>交期</th></tr>
            </thead>
            <tbody>
              ${orders
                .map(
                  (o) => `<tr>
                    <td>${esc(o.quote_no)}</td>
                    <td>${esc(o.customer_name)}</td>
                    <td>${esc(o.owner)}</td>
                    <td>${esc(SOURCE_LABELS[o.source_type] || o.source_type)}</td>
                    <td class="num">${esc(o.total_display)}</td>
                    <td>${esc(o.delivery_date || "-")}</td>
                  </tr>`,
                )
                .join("")}
            </tbody>
          </table>
        </div>
      </div>`
    : `<div class="cap-empty"><p>该周期内暂无已确认单据。</p></div>`;

  const rawReport = `
    <div class="cap-panel">
      <h3 class="cap-section-title">可转发周报全文</h3>
      <pre class="cap-pre">${esc(rep.markdown || "")}</pre>
    </div>`;

  elViewRoot.innerHTML = `${toolbar}${kpis}${productsHTML}${ordersHTML}${rawReport}`;
  bindWeeklyEvents();
}

function bindFilterEvents() {
  const sel = document.getElementById("filter-source");
  const inp = document.getElementById("filter-customer");
  const btn = document.getElementById("btn-apply-filter");
  const run = () => {
    state.filters.source_type = sel ? sel.value : "";
    state.filters.customer = inp ? inp.value.trim() : "";
    refreshActiveView();
  };
  if (sel) sel.onchange = run;
  if (btn) btn.onclick = run;
  if (inp) {
    inp.onkeydown = (e) => {
      if (e.key === "Enter") {
        e.preventDefault();
        run();
      }
    };
  }
}

function bindWeeklyEvents() {
  const wk = document.getElementById("weekly-week");
  const ow = document.getElementById("weekly-owner");
  const btn = document.getElementById("btn-load-weekly");
  const copyBtn = document.getElementById("btn-copy-weekly");
  if (btn) {
    btn.onclick = () => {
      state.weeklyFilter.week = wk ? wk.value.trim() : "";
      state.weeklyFilter.owner = ow ? ow.value.trim() : "";
      refreshActiveView();
    };
  }
  if (copyBtn) {
    copyBtn.onclick = () => {
      const md = state.weeklyReport?.markdown || "";
      copyText(md, "工作周报已复制，可直接粘贴发送");
    };
  }
}

function openDialog(id) {
  const dlg = document.getElementById(id);
  if (dlg && typeof dlg.showModal === "function") dlg.showModal();
}

function closeDialog(id) {
  const dlg = document.getElementById(id);
  if (dlg && typeof dlg.close === "function") dlg.close();
}

function renderEditItemRows() {
  const wrap = document.getElementById("edit-items-list");
  if (!wrap) return;
  if (!state.editItems.length) {
    state.editItems.push({ name: "", sku: "", quantity: 1, unit: "件", unit_price_cents: 0 });
  }
  wrap.innerHTML = state.editItems
    .map(
      (it, idx) => `
      <div class="cap-edit-item-row" data-item-idx="${idx}">
        <input type="text" data-k="name" placeholder="品名" value="${esc(it.name || "")}" required>
        <input type="text" data-k="sku" placeholder="型号" value="${esc(it.sku || "")}">
        <input type="number" data-k="quantity" min="1" step="1" placeholder="数量" value="${esc(it.quantity || 1)}" required>
        <input type="text" data-k="unit" placeholder="单位" value="${esc(it.unit || "件")}">
        <input type="text" data-k="unit_price" placeholder="单价" value="${esc(formatCentsInput(it.unit_price_cents))}" required>
        <button type="button" class="cap-btn cap-btn-sm" data-rm-item="${idx}">删</button>
      </div>`,
    )
    .join("");
}

function collectEditItems() {
  const rows = document.querySelectorAll("#edit-items-list .cap-edit-item-row");
  const out = [];
  rows.forEach((row) => {
    const get = (k) => row.querySelector(`[data-k="${k}"]`)?.value ?? "";
    const name = get("name").trim();
    const qty = parseInt(get("quantity"), 10) || 0;
    const priceCents = parseYuanToCents(get("unit_price"));
    if (!name && qty <= 0 && priceCents <= 0) return;
    out.push({
      name,
      sku: get("sku").trim(),
      quantity: qty,
      unit: get("unit").trim() || "件",
      unit_price_cents: priceCents,
    });
  });
  return out;
}

function openEditModal(draftId) {
  const d = state.drafts.find((x) => x.id === draftId);
  if (!d) return;
  const form = document.getElementById("form-edit");
  form.elements.draft_id.value = d.id;
  form.elements.customer_name.value = d.customer_name || "";
  form.elements.delivery_date.value = d.delivery_date || "";
  form.elements.contact_name.value = d.contact_name || "";
  form.elements.contact_phone.value = d.contact_phone || "";
  form.elements.contact_email.value = d.contact_email || "";
  form.elements.currency.value = d.currency || "CNY";
  form.elements.owner.value = d.owner || "";
  form.elements.notes.value = d.notes || "";
  state.editItems = (d.items || []).map((it) => ({ ...it }));
  renderEditItemRows();
  openDialog("modal-edit");
}

async function openQuoteModal(draftId, lang = "bilingual") {
  state.activeQuoteDraftId = draftId;
  state.activeQuoteLang = lang;
  try {
    const q = await rpc.api("GET", `/drafts/${encodeURIComponent(draftId)}/quote`, {
      query: { lang },
    });
    state.activeDocText = q?.markdown || "";
    document.getElementById("modal-doc-title").textContent = `报价确认单 · ${q?.quote_no || ""}`;
    document.getElementById("doc-toolbar").innerHTML = `
      <div class="cap-action-group">
        <button type="button" class="cap-btn cap-btn-sm ${lang === "bilingual" ? "cap-btn-primary" : ""}" data-quote-lang="bilingual">中英双语</button>
        <button type="button" class="cap-btn cap-btn-sm ${lang === "zh-CN" ? "cap-btn-primary" : ""}" data-quote-lang="zh-CN">仅中文</button>
        <button type="button" class="cap-btn cap-btn-sm ${lang === "en" ? "cap-btn-primary" : ""}" data-quote-lang="en">仅英文</button>
      </div>
      <span class="cap-muted">有效期至：${esc(q?.valid_until || "-")}</span>`;
    document.getElementById("doc-body").innerHTML = `<pre class="cap-pre">${esc(q?.markdown || "")}</pre>`;
    openDialog("modal-doc");
  } catch (err) {
    showBanner(err.message || "生成报价单失败", "error");
  }
}

function openReconModal(draftId) {
  const d = state.drafts.find((x) => x.id === draftId);
  const rec = d?.artifacts?.reconciliation;
  if (!rec) {
    showBanner("该单据暂无对账记录", "error");
    return;
  }
  const summaryLines = [
    `对账编号：${rec.reconciliation_id}`,
    `报价单号：${rec.quote_no}`,
    `客户名称：${rec.customer_name}`,
    `跟单人：${rec.owner}`,
    `结算币种：${rec.currency}`,
    `订单总额：${rec.total_display}`,
    rec.margin_pct ? `参考毛利率：${rec.margin_pct}` : "",
    "",
    ...(rec.lines || []).map(
      (ln) => `${ln.line_no}. ${ln.name}${ln.sku ? ` (${ln.sku})` : ""} × ${ln.quantity}${ln.unit} @ ${ln.unit_price_display} = ${ln.subtotal_display}`,
    ),
  ]
    .filter(Boolean)
    .join("\n");

  state.activeDocText = summaryLines;
  document.getElementById("modal-doc-title").textContent = `待对账汇总 · ${rec.quote_no}`;
  document.getElementById("doc-toolbar").innerHTML = `
    <span class="cap-badge cap-badge-ok">待财务对账</span>
    <span class="cap-muted">总额：${esc(rec.total_display)}${rec.margin_pct ? ` · 毛利率 ${esc(rec.margin_pct)}` : ""}</span>`;

  const rows = (rec.lines || [])
    .map(
      (ln) => `<tr>
        <td>${esc(ln.line_no)}</td>
        <td>${esc(ln.name)}</td>
        <td>${esc(ln.sku || "-")}</td>
        <td class="num">${esc(ln.quantity)} ${esc(ln.unit)}</td>
        <td class="num">${esc(ln.unit_price_display)}</td>
        <td class="num">${esc(ln.subtotal_display)}</td>
      </tr>`,
    )
    .join("");
  document.getElementById("doc-body").innerHTML = `
    <div class="cap-table-wrap">
      <table class="cap-table">
        <thead><tr><th>#</th><th>品名</th><th>型号</th><th class="num">数量</th><th class="num">单价</th><th class="num">小计</th></tr></thead>
        <tbody>${rows}</tbody>
      </table>
    </div>`;
  openDialog("modal-doc");
}

function parseCostCatalogText(raw) {
  const out = {};
  for (const line of String(raw || "").split(/\r?\n/)) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    const idx = trimmed.indexOf("=");
    if (idx <= 0) continue;
    const key = trimmed.slice(0, idx).trim();
    const cents = parseYuanToCents(trimmed.slice(idx + 1).trim());
    if (key && cents > 0) out[key] = cents;
  }
  return Object.keys(out).length ? out : undefined;
}

function bindGlobalEvents() {
  document.querySelectorAll(".cap-tab").forEach((btn) => {
    btn.addEventListener("click", () => {
      const next = btn.dataset.view;
      if (!next || next === state.view) return;
      state.view = next;
      document.querySelectorAll(".cap-tab").forEach((t) => {
        const active = t.dataset.view === next;
        t.classList.toggle("is-active", active);
        t.setAttribute("aria-selected", String(active));
      });
      showBanner("");
      refreshActiveView();
    });
  });

  document.getElementById("btn-refresh").addEventListener("click", () => {
    showBanner("");
    refreshActiveView();
  });

  const openIngest = () => {
    const form = document.getElementById("form-ingest");
    if (form && !form.elements.owner.value && state.currentUser) {
      form.elements.owner.value = state.currentUser;
    }
    openDialog("modal-ingest");
  };
  document.getElementById("btn-open-ingest").addEventListener("click", openIngest);

  document.getElementById("btn-fill-sample").addEventListener("click", () => {
    const form = document.getElementById("form-ingest");
    form.elements.source_type.value = "voice_transcript";
    form.elements.raw_text.value = SAMPLE_VOICE;
    if (!form.elements.owner.value) form.elements.owner.value = state.currentUser || "李明";
    form.elements.default_currency.value = "CNY";
  });

  document.querySelectorAll("[data-close-dialog]").forEach((btn) => {
    btn.addEventListener("click", () => closeDialog(btn.dataset.closeDialog));
  });

  document.getElementById("btn-add-edit-item").addEventListener("click", () => {
    state.editItems = collectEditItems();
    state.editItems.push({ name: "", sku: "", quantity: 1, unit: "件", unit_price_cents: 0 });
    renderEditItemRows();
  });

  document.getElementById("edit-items-list").addEventListener("click", (e) => {
    const rmBtn = e.target.closest("[data-rm-item]");
    if (!rmBtn) return;
    state.editItems = collectEditItems();
    const idx = Number(rmBtn.dataset.rmItem);
    state.editItems.splice(idx, 1);
    renderEditItemRows();
  });

  document.getElementById("btn-copy-doc").addEventListener("click", () => {
    copyText(state.activeDocText, "内容已复制，可直接发送给客户或财务");
  });

  document.getElementById("doc-toolbar").addEventListener("click", (e) => {
    const langBtn = e.target.closest("[data-quote-lang]");
    if (!langBtn || !state.activeQuoteDraftId) return;
    openQuoteModal(state.activeQuoteDraftId, langBtn.dataset.quoteLang);
  });

  document.getElementById("form-ingest").addEventListener("submit", async (e) => {
    e.preventDefault();
    const f = e.target;
    const payload = {
      source_type: f.elements.source_type.value,
      raw_text: f.elements.raw_text.value,
      owner: f.elements.owner.value.trim(),
      default_currency: f.elements.default_currency.value,
      source_ref: f.elements.source_ref.value.trim(),
      notes: f.elements.notes.value.trim(),
    };
    const minM = f.elements.min_margin_pct.value.trim();
    if (minM !== "") payload.min_margin_pct = Number(minM);
    const catalog = parseCostCatalogText(f.elements.cost_catalog_text.value);
    if (catalog) payload.cost_catalog = catalog;

    try {
      const out = await rpc.api("POST", "/ingest", { body: payload });
      closeDialog("modal-ingest");
      f.reset();
      state.view = "pending";
      document.querySelectorAll(".cap-tab").forEach((t) => {
        const active = t.dataset.view === "pending";
        t.classList.toggle("is-active", active);
        t.setAttribute("aria-selected", String(active));
      });
      const d = out?.draft;
      showBanner(`已生成草稿 ${d?.quote_no || ""}（识别 ${d?.items?.length || 0} 项商品，合计 ${d?.total_display || ""}）`, "success");
      await refreshActiveView();
    } catch (err) {
      showBanner(err.message || "识别录单失败", "error");
    }
  });

  document.getElementById("form-edit").addEventListener("submit", async (e) => {
    e.preventDefault();
    const f = e.target;
    const id = f.elements.draft_id.value;
    const items = collectEditItems();
    const patch = {
      customer_name: f.elements.customer_name.value.trim(),
      contact_name: f.elements.contact_name.value.trim(),
      contact_phone: f.elements.contact_phone.value.trim(),
      contact_email: f.elements.contact_email.value.trim(),
      delivery_date: f.elements.delivery_date.value.trim(),
      currency: f.elements.currency.value,
      owner: f.elements.owner.value.trim(),
      notes: f.elements.notes.value.trim(),
      items,
      stated_total_cents: 0,
    };
    try {
      const updated = await rpc.api("PATCH", `/drafts/${encodeURIComponent(id)}`, { body: patch });
      closeDialog("modal-edit");
      showBanner(`草稿 ${updated?.quote_no || id} 已保存并完成重新检查`, "success");
      await refreshActiveView();
    } catch (err) {
      showBanner(err.message || "保存修改失败", "error");
    }
  });

  document.getElementById("form-reject").addEventListener("submit", async (e) => {
    e.preventDefault();
    const f = e.target;
    const id = f.elements.draft_id.value;
    const reason = f.elements.reason.value.trim();
    try {
      await rpc.api("POST", `/drafts/${encodeURIComponent(id)}/reject`, {
        body: { reason, rejected_by: state.currentUser },
      });
      closeDialog("modal-reject");
      f.reset();
      showBanner("草稿已驳回", "success");
      await refreshActiveView();
    } catch (err) {
      showBanner(err.message || "驳回失败", "error");
    }
  });

  elViewRoot.addEventListener("click", async (e) => {
    if (e.target.closest("[data-open-ingest]")) {
      openIngest();
      return;
    }
    const editBtn = e.target.closest("[data-edit-draft]");
    if (editBtn) {
      openEditModal(editBtn.dataset.editDraft);
      return;
    }
    const quoteBtn = e.target.closest("[data-view-quote]");
    if (quoteBtn) {
      openQuoteModal(quoteBtn.dataset.viewQuote, "bilingual");
      return;
    }
    const reconBtn = e.target.closest("[data-view-recon]");
    if (reconBtn) {
      openReconModal(reconBtn.dataset.viewRecon);
      return;
    }
    const rejectBtn = e.target.closest("[data-reject-draft]");
    if (rejectBtn) {
      const id = rejectBtn.dataset.rejectDraft;
      const d = state.drafts.find((x) => x.id === id);
      const form = document.getElementById("form-reject");
      form.elements.draft_id.value = id;
      document.getElementById("reject-target-label").textContent = `单号：${d?.quote_no || id} · 客户：${d?.customer_name || "待补充"}`;
      openDialog("modal-reject");
      return;
    }
    const confirmBtn = e.target.closest("[data-confirm-draft]");
    if (confirmBtn) {
      const id = confirmBtn.dataset.confirmDraft;
      const forceBox = confirmBtn.closest(".cap-card")?.querySelector("[data-force-id]");
      const force = Boolean(forceBox && forceBox.checked);
      try {
        const res = await rpc.api("POST", `/drafts/${encodeURIComponent(id)}/confirm`, {
          body: { confirmed_by: state.currentUser, force, language: "bilingual" },
        });
        showBanner(`单据 ${res?.draft?.quote_no || id} 已确认入库，报价单与待对账明细已自动生成`, "success");
        await refreshActiveView();
      } catch (err) {
        showBanner(err.message || "确认入库失败", "error");
      }
    }
  });
}

init();
