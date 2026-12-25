import { HostRPCClient } from "./rpc.js";

const rpc = new HostRPCClient();

const state = {
  view: "simulate",
  baselines: [],
  activeBaselineId: "",
  simulation: null,
  cashStress: null,
  sensitivity: null,
  comparison: null,
  snapshots: [],
  config: null,
  scenarioName: "当前推演方案",
  shock: defaultShock(),
  comparePool: [],
  simTimer: null,
};

function defaultShock() {
  return {
    price_change_bps: 0,
    volume_change_bps: 0,
    material_cost_shock_bps: 0,
    freight_surge_bps: 0,
    fx_swing_bps: 0,
    fixed_cost_delta: "0",
    payment_terms_shift_days: 0,
    ap_terms_shift_days: 0,
    inventory_burst: "0",
    inventory_burst_week: 1,
  };
}

function el(tag, attrs = {}, children = []) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") node.className = v;
    else if (k === "text") node.textContent = String(v);
    else if (k.startsWith("on") && typeof v === "function") node.addEventListener(k.slice(2), v);
    else node.setAttribute(k, String(v));
  }
  const list = Array.isArray(children) ? children : [children];
  for (const ch of list) {
    if (ch === null || ch === undefined || ch === false) continue;
    if (typeof ch === "string" || typeof ch === "number") {
      node.appendChild(document.createTextNode(String(ch)));
    } else {
      node.appendChild(ch);
    }
  }
  return node;
}

function showBanner(msg, isError = false) {
  const b = document.getElementById("status-banner");
  if (!b) return;
  if (!msg) {
    b.className = "sb-banner is-hidden";
    b.textContent = "";
    return;
  }
  b.textContent = msg;
  b.className = isError ? "sb-banner is-error" : "sb-banner";
}

function clearNode(node) {
  while (node.firstChild) node.removeChild(node.firstChild);
}

function fmtPctFromBps(bps) {
  const n = Number(bps) || 0;
  const sign = n > 0 ? "+" : "";
  return `${sign}${(n / 100).toFixed(1)}%`;
}

function badgeClass(color) {
  if (color === "red") return "sb-badge sb-badge-red";
  if (color === "yellow") return "sb-badge sb-badge-yellow";
  return "sb-badge sb-badge-green";
}

function activeBaseline() {
  return state.baselines.find((b) => b.id === state.activeBaselineId) || null;
}

function renderBaselineSelect() {
  const sel = document.getElementById("baseline-select");
  if (!sel) return;
  clearNode(sel);
  if (state.baselines.length === 0) {
    sel.appendChild(el("option", { value: "", text: "暂无经营基线" }));
    return;
  }
  for (const b of state.baselines) {
    const opt = el("option", { value: b.id, text: b.name });
    if (b.id === state.activeBaselineId) opt.selected = true;
    sel.appendChild(opt);
  }
}

async function loadInitialData() {
  try {
    await rpc.syncTheme();
    const [cfg, baseRes, compRes] = await Promise.all([
      rpc.api("GET", "/config"),
      rpc.api("GET", "/baselines", { query: { limit: 30 } }),
      rpc.api("GET", "/comparisons", { query: { limit: 10 } }),
    ]);
    state.config = cfg;
    state.baselines = (baseRes && baseRes.baselines) || [];
    if (state.baselines.length > 0) {
      state.activeBaselineId = state.baselines[0].id;
      await refreshActiveBaselineData();
    }
    if (compRes && compRes.comparisons && compRes.comparisons.length > 0 && !state.comparison) {
      try {
        state.comparison = await rpc.api("GET", `/comparisons/${compRes.comparisons[0].id}`);
      } catch (_) {
        // ignore missing latest comparison
      }
    }
    renderBaselineSelect();
    renderView();
  } catch (err) {
    showBanner(err.message || "初始化沙盘失败", true);
    renderView();
  }
}

async function refreshActiveBaselineData() {
  if (!state.activeBaselineId) {
    state.simulation = null;
    state.cashStress = null;
    state.sensitivity = null;
    state.snapshots = [];
    return;
  }
  const [simRes, snapRes] = await Promise.all([
    rpc.api("POST", "/simulate", {
      body: {
        baseline_id: state.activeBaselineId,
        scenario_name: state.scenarioName,
        shock: buildShockPayload(),
      },
    }),
    rpc.api("GET", "/snapshots", { query: { baseline_id: state.activeBaselineId, limit: 30 } }),
  ]);
  state.simulation = simRes ? simRes.result : null;
  state.snapshots = (snapRes && snapRes.snapshots) || [];
  if (state.view === "cashflow") {
    state.cashStress = await rpc.api("POST", "/cashflow-stress", {
      body: {
        baseline_id: state.activeBaselineId,
        scenario_name: state.scenarioName,
        shock: buildShockPayload(),
      },
    });
  }
  if (state.view === "sensitivity") {
    state.sensitivity = await rpc.api("POST", "/sensitivity", {
      body: {
        baseline_id: state.activeBaselineId,
        shock: buildShockPayload(),
      },
    });
  }
}

function buildShockPayload() {
  return {
    price_change_bps: Number(state.shock.price_change_bps) || 0,
    volume_change_bps: Number(state.shock.volume_change_bps) || 0,
    material_cost_shock_bps: Number(state.shock.material_cost_shock_bps) || 0,
    freight_surge_bps: Number(state.shock.freight_surge_bps) || 0,
    fx_swing_bps: Number(state.shock.fx_swing_bps) || 0,
    fixed_cost_delta: String(state.shock.fixed_cost_delta || "0"),
    payment_terms_shift_days: Number(state.shock.payment_terms_shift_days) || 0,
    ap_terms_shift_days: Number(state.shock.ap_terms_shift_days) || 0,
    inventory_burst: String(state.shock.inventory_burst || "0"),
    inventory_burst_week: Number(state.shock.inventory_burst_week) || 1,
  };
}

function scheduleSimulate() {
  if (state.simTimer) clearTimeout(state.simTimer);
  state.simTimer = setTimeout(async () => {
    if (!state.activeBaselineId) return;
    try {
      const res = await rpc.api("POST", "/simulate", {
        body: {
          baseline_id: state.activeBaselineId,
          scenario_name: state.scenarioName,
          shock: buildShockPayload(),
        },
      });
      state.simulation = res ? res.result : null;
      showBanner("");
      renderView();
    } catch (err) {
      showBanner(err.message || "推演测算失败", true);
    }
  }, 160);
}

async function runDemo() {
  try {
    showBanner("正在载入示例企业基线与三套对比方案...");
    const data = await rpc.api("POST", "/demo", { body: {} });
    const baseRes = await rpc.api("GET", "/baselines", { query: { limit: 30 } });
    state.baselines = (baseRes && baseRes.baselines) || [];
    if (data && data.baseline) {
      state.activeBaselineId = data.baseline.id;
    }
    if (data && data.comparison) {
      state.comparison = data.comparison;
      state.comparePool = data.comparison.items.map((it) => ({
        name: it.scenario_name,
        shock: it.detail.shock,
      }));
    }
    state.shock = defaultShock();
    await refreshActiveBaselineData();
    renderBaselineSelect();
    showBanner("示例企业已载入：拖动滑块即可实时推演调价、销量、成本与账期变化。");
    renderView();
  } catch (err) {
    showBanner(err.message || "载入示例失败", true);
  }
}

async function saveCurrentSnapshot() {
  if (!state.activeBaselineId) return;
  try {
    const res = await rpc.api("POST", "/simulate", {
      body: {
        baseline_id: state.activeBaselineId,
        scenario_name: state.scenarioName || "未命名方案",
        shock: buildShockPayload(),
        save_snapshot: true,
      },
    });
    state.simulation = res ? res.result : null;
    const snapRes = await rpc.api("GET", "/snapshots", { query: { baseline_id: state.activeBaselineId, limit: 30 } });
    state.snapshots = (snapRes && snapRes.snapshots) || [];
    showBanner(`已保存不可变快照「${state.scenarioName}」`);
    renderView();
  } catch (err) {
    showBanner(err.message || "保存快照失败", true);
  }
}

function addCurrentToComparePool() {
  if (state.comparePool.length >= 5) {
    showBanner("对比池最多支持 5 个方案，请先在「多方案对比」移除旧方案", true);
    return;
  }
  const name = (state.scenarioName || "").trim() || `备选方案 ${state.comparePool.length + 1}`;
  state.comparePool.push({
    name,
    shock: buildShockPayload(),
  });
  showBanner(`已将「${name}」加入多方案对比池（当前 ${state.comparePool.length}/5 个）`);
  renderView();
}

async function runComparison() {
  if (!state.activeBaselineId) return;
  if (state.comparePool.length < 2) {
    showBanner("请至少在对比池加入 2 个方案再发起横向对比", true);
    return;
  }
  try {
    const comp = await rpc.api("POST", "/compare", {
      body: {
        baseline_id: state.activeBaselineId,
        scenarios: state.comparePool,
        save_comparison: true,
      },
    });
    state.comparison = comp;
    showBanner(`对比完成：综合推荐「${comp.recommended_name}」`);
    renderView();
  } catch (err) {
    showBanner(err.message || "方案对比失败", true);
  }
}

async function copyMarkdownBrief(useComparison = false) {
  if (!state.activeBaselineId) return;
  try {
    const body = {
      baseline_id: state.activeBaselineId,
      format: "markdown",
    };
    if (useComparison && state.comparison && state.comparison.id) {
      body.comparison_id = state.comparison.id;
    } else if (useComparison && state.comparePool.length >= 2) {
      body.scenarios = state.comparePool;
    } else {
      body.scenario_name = state.scenarioName;
      body.shock = buildShockPayload();
    }
    const res = await rpc.api("POST", "/export", { body });
    const text = (res && res.markdown) || "";
    if (!text) {
      showBanner("未生成可复制的简报内容", true);
      return;
    }
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text);
      showBanner("已复制 Markdown 决策简报到剪贴板，可直接粘贴到群聊或文档。");
    } else {
      showBanner("当前环境不支持自动复制，请使用下方表格查看结果。");
    }
  } catch (err) {
    showBanner(err.message || "导出简报失败", true);
  }
}

async function downloadCSV(useComparison = false) {
  if (!state.activeBaselineId) return;
  try {
    const body = {
      baseline_id: state.activeBaselineId,
      format: "csv",
    };
    if (useComparison && state.comparison && state.comparison.id) {
      body.comparison_id = state.comparison.id;
    } else {
      body.scenario_name = state.scenarioName;
      body.shock = buildShockPayload();
    }
    const res = await rpc.api("POST", "/export", { body });
    const csvText = (res && res.csv) || "";
    if (!csvText) return;
    const blob = new Blob(["\uFEFF" + csvText], { type: "text/csv;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = "经营模拟沙盘简报.csv";
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(url);
    showBanner("已导出精确小数 CSV 表格。");
  } catch (err) {
    showBanner(err.message || "导出 CSV 失败", true);
  }
}

function renderEmptyState() {
  return el("section", { class: "sb-empty" }, [
    el("h2", { text: "在做调价、扩招或备货决定前，先跑一轮沙盘推演" }),
    el("p", {
      class: "sb-muted",
      text: "录入一次企业当前营收、成本、现金与账期，即可实时测算预计净利、盈亏平衡线与未来 12 周现金断流风险。",
    }),
    el("div", { class: "sb-empty-actions" }, [
      el("button", { class: "sb-btn sb-btn-primary", type: "button", text: "载入示例企业快速体验", onclick: runDemo }),
      el("button", {
        class: "sb-btn",
        type: "button",
        text: "录入我的经营基线",
        onclick: () => openDialog("modal-baseline"),
      }),
    ]),
  ]);
}

function renderSimulateView() {
  const sim = state.simulation;
  if (!sim) return renderEmptyState();

  const frag = document.createDocumentFragment();

  // 1. Verdict Hero Banner
  const v = sim.verdict;
  const hero = el("section", { class: `sb-hero is-${v.color}` }, [
    el("div", {}, [
      el("h2", { class: "sb-hero-title", text: v.headline }),
      el("p", {
        class: "sb-hero-sub",
        text: `${sim.company_name} · ${sim.baseline_name}（${sim.period_label}口径）｜最大利润敏感因子：${sim.sensitivity.most_sensitive_label || "销售定价"}`,
      }),
    ]),
    el("div", { class: "sb-actions" }, [
      el("span", { class: badgeClass(v.color), text: v.label }),
      el("button", {
        class: "sb-btn sb-btn-sm",
        type: "button",
        text: "复制决策简报",
        onclick: () => copyMarkdownBrief(false),
      }),
      el("button", {
        class: "sb-btn sb-btn-sm",
        type: "button",
        text: "导出表格",
        onclick: () => downloadCSV(false),
      }),
    ]),
  ]);
  frag.appendChild(hero);

  // 2. Four Live KPI Cards
  const cf = sim.cashflow_12w;
  const cashTone = cf.cash_out_week > 0 ? "is-red" : cf.min_cash_cents < cf.safety_buffer_cents ? "is-yellow" : "is-green";
  const profitTone = sim.projected_net_profit_cents < 0 ? "is-red" : v.color === "yellow" ? "is-yellow" : "is-green";
  const kpiGrid = el("section", { class: "sb-kpi-grid" }, [
    kpiCard("预计净利", sim.projected_net_profit_display, `较基线 ${sim.delta_profit_display}`, profitTone),
    kpiCard("预计净利率", sim.projected_net_margin_pct, `边际贡献率 ${sim.contribution_margin_pct}（变化 ${sim.delta_margin_display}）`, profitTone),
    kpiCard(
      "盈亏平衡线",
      sim.break_even.revenue_display,
      sim.break_even.reachable ? `需销量 ${sim.break_even.volume_units} 件｜安全边际 ${sim.break_even.safety_margin_pct}` : sim.break_even.note,
      sim.break_even.reachable ? "" : "is-red",
    ),
    kpiCard(
      "12 周最低现金槽位",
      cf.min_cash_display,
      cf.cash_out_week > 0 ? `警报：第 ${cf.cash_out_week} 周现金断流` : `出现在第 ${cf.min_cash_week} 周｜安全垫 ${cf.safety_buffer_display}`,
      cashTone,
    ),
  ]);
  frag.appendChild(kpiGrid);

  // 3. Interactive What-If Controls (L0 <= 4 core sliders + l2-disclosure for full shocks)
  const leverCard = el("section", { class: "sb-card" }, [
    el("div", { class: "sb-card-head" }, [
      el("h3", { class: "sb-card-title", text: "核心经营假设调节" }),
      el("div", { class: "sb-actions" }, [
        el("input", {
          class: "sb-input",
          type: "text",
          value: state.scenarioName,
          placeholder: "给当前方案起个名字",
          oninput: (e) => {
            state.scenarioName = e.target.value;
          },
        }),
        el("button", {
          class: "sb-btn sb-btn-sm",
          type: "button",
          text: "重置参数",
          onclick: () => {
            state.shock = defaultShock();
            scheduleSimulate();
            renderView();
          },
        }),
        el("button", {
          class: "sb-btn sb-btn-sm",
          type: "button",
          text: "加入对比池",
          onclick: addCurrentToComparePool,
        }),
        el("button", {
          class: "sb-btn sb-btn-sm sb-btn-primary",
          type: "button",
          text: "保存命名快照",
          onclick: saveCurrentSnapshot,
        }),
      ]),
    ]),
    el("div", { class: "sb-lever-grid" }, [
      sliderControl("销售调价幅度", state.shock.price_change_bps, -3000, 3000, 100, fmtPctFromBps, (val) => {
        state.shock.price_change_bps = val;
        scheduleSimulate();
      }),
      sliderControl("订单销量变化", state.shock.volume_change_bps, -6000, 6000, 200, fmtPctFromBps, (val) => {
        state.shock.volume_change_bps = val;
        scheduleSimulate();
      }),
      sliderControl("原材料成本波动", state.shock.material_cost_shock_bps, -2500, 3500, 100, fmtPctFromBps, (val) => {
        state.shock.material_cost_shock_bps = val;
        scheduleSimulate();
      }),
      sliderControl("客户回款账期变化", state.shock.payment_terms_shift_days, -30, 60, 5, (d) => `${d > 0 ? "+" : ""}${d} 天`, (val) => {
        state.shock.payment_terms_shift_days = val;
        scheduleSimulate();
      }),
    ]),
    el("details", { class: "l2-disclosure" }, [
      el("summary", { text: "展开高级推演项：海运运费、汇率波动、扩招固定费用与集中备货" }),
      el("div", { class: "sb-lever-grid" }, [
        sliderControl("海运与物流涨跌", state.shock.freight_surge_bps, -3000, 8000, 250, fmtPctFromBps, (val) => {
          state.shock.freight_surge_bps = val;
          scheduleSimulate();
        }),
        sliderControl("汇率不利波动", state.shock.fx_swing_bps, -1000, 1000, 50, fmtPctFromBps, (val) => {
          state.shock.fx_swing_bps = val;
          scheduleSimulate();
        }),
        textControl("固定开销增减（元，扩招填正数）", state.shock.fixed_cost_delta, (val) => {
          state.shock.fixed_cost_delta = val;
          scheduleSimulate();
        }),
        textControl("一次性集中备货金额（元）", state.shock.inventory_burst, (val) => {
          state.shock.inventory_burst = val;
          scheduleSimulate();
        }),
      ]),
    ]),
  ]);
  frag.appendChild(leverCard);

  // 4. Two-Column P&L Breakdown + Verdict Guidance
  const pnlRows = [
    ["预计含退货营收", sim.projected_gross_revenue_display],
    ["减：退货与客户返点", sim.projected_returns_rebates_display],
    ["预计净营收", sim.projected_revenue_display],
    ["减：采购与制造成本", sim.projected_unit_cost_display],
    ["减：海运与物流费用", sim.projected_freight_cost_display],
    ["减：汇率波动影响", sim.projected_fx_impact_display],
    ["边际贡献额", `${sim.contribution_margin_display}（${sim.contribution_margin_pct}）`],
    ["减：固定开销（房租工资等）", sim.projected_fixed_overhead_display],
    ["预计最终净利", `${sim.projected_net_profit_display}（${sim.projected_net_margin_pct}）`],
  ];
  const pnlTable = el("table", { class: "sb-table" }, [
    el("tbody", {}, pnlRows.map(([k, val]) => el("tr", {}, [el("td", { text: k }), el("td", { class: "sb-num", text: val })]))),
  ]);

  const twoCol = el("div", { class: "sb-grid-2" }, [
    el("section", { class: "sb-card" }, [
      el("div", { class: "sb-card-head" }, [el("h3", { class: "sb-card-title", text: `${sim.period_label}损益穿透明细` })]),
      el("div", { class: "sb-table-wrap" }, [pnlTable]),
    ]),
    el("section", { class: "sb-card" }, [
      el("div", { class: "sb-card-head" }, [el("h3", { class: "sb-card-title", text: "风险判断依据与行动建议" })]),
      el("p", { class: "sb-muted", text: "核心判断依据：" }),
      el("ul", { class: "sb-list" }, (v.reasons || []).map((r) => el("li", { text: r }))),
      el("p", { class: "sb-muted", text: "落地建议：" }),
      el("ul", { class: "sb-list" }, (v.recommendations || []).map((r) => el("li", { text: r }))),
    ]),
  ]);
  frag.appendChild(twoCol);

  return frag;
}

function renderCashflowView() {
  if (!state.simulation) return renderEmptyState();
  const cf = (state.cashStress && state.cashStress.cashflow_12w) || state.simulation.cashflow_12w;
  const frag = document.createDocumentFragment();

  frag.appendChild(
    el("section", { class: "sb-kpi-grid" }, [
      kpiCard("期初账面现金", cf.starting_cash_display, `应收 ${cf.effective_ar_days} 天 / 应付 ${cf.effective_ap_days} 天`, ""),
      kpiCard(
        "12 周最低现金槽位",
        cf.min_cash_display,
        cf.cash_out_week > 0 ? `第 ${cf.cash_out_week} 周出现现金断流` : `低谷出现在第 ${cf.min_cash_week} 周`,
        cf.cash_out_week > 0 ? "is-red" : cf.min_cash_cents < cf.safety_buffer_cents ? "is-yellow" : "is-green",
      ),
      kpiCard("第 12 周期末现金", cf.ending_cash_display, `安全现金垫 ${cf.safety_buffer_display}`, ""),
      kpiCard(
        "授信兜底状态",
        cf.credit_breach_week > 0 ? `第 ${cf.credit_breach_week} 周穿底` : "授信安全",
        cf.cash_out_week > 0 ? "账面现金已为负，需启用授信或压缩备货" : "未来 12 周无需透支银行授信",
        cf.credit_breach_week > 0 ? "is-red" : "is-green",
      ),
    ]),
  );

  // 12-week cash runway bar chart
  const maxAbs = Math.max(
    1,
    ...cf.weeks.map((w) => Math.abs(w.ending_cash_cents)),
    Math.abs(cf.starting_cash_cents),
  );
  const bars = el(
    "div",
    { class: "sb-bar-list" },
    cf.weeks.map((w) => {
      const pct = Math.min(100, Math.max(4, Math.round((Math.abs(w.ending_cash_cents) / maxAbs) * 100)));
      const tone = w.status === "cash_out" ? "is-red" : w.status === "tight" ? "is-yellow" : "is-green";
      const label = w.status === "cash_out" ? "断流" : w.status === "tight" ? "偏紧" : "安全";
      return el("div", { class: "sb-bar-row" }, [
        el("div", { class: "sb-bar-meta" }, [
          el("span", { text: `第 ${w.week} 周` }),
          el("span", { text: `${w.ending_cash_display}（${label}）` }),
        ]),
        el("div", { class: "sb-bar-track" }, [
          el("div", { class: `sb-bar-fill ${tone}`, style: `width:${pct}%` }),
        ]),
      ]);
    }),
  );

  const table = el("table", { class: "sb-table" }, [
    el("thead", {}, [
      el("tr", {}, [
        el("th", { text: "周次" }),
        el("th", { class: "sb-num", text: "本周流入" }),
        el("th", { class: "sb-num", text: "本周流出" }),
        el("th", { class: "sb-num", text: "净现金流" }),
        el("th", { class: "sb-num", text: "期末现金" }),
        el("th", { text: "状态" }),
      ]),
    ]),
    el(
      "tbody",
      {},
      cf.weeks.map((w) => {
        const tone = w.status === "cash_out" ? "red" : w.status === "tight" ? "yellow" : "green";
        const statusText = w.status === "cash_out" ? "现金断流" : w.status === "tight" ? "现金偏紧" : "安全";
        return el("tr", {}, [
          el("td", { text: `第 ${w.week} 周` }),
          el("td", { class: "sb-num", text: formatCentsClient(w.cash_in_cents, state.simulation.currency) }),
          el("td", { class: "sb-num", text: formatCentsClient(w.cash_out_cents, state.simulation.currency) }),
          el("td", { class: "sb-num", text: formatCentsClient(w.net_cash_flow_cents, state.simulation.currency, true) }),
          el("td", { class: "sb-num", text: w.ending_cash_display }),
          el("td", {}, [el("span", { class: badgeClass(tone), text: statusText })]),
        ]);
      }),
    ),
  ]);

  frag.appendChild(
    el("div", { class: "sb-grid-2" }, [
      el("section", { class: "sb-card" }, [
        el("div", { class: "sb-card-head" }, [el("h3", { class: "sb-card-title", text: "12 周现金跑道趋势" })]),
        bars,
      ]),
      el("section", { class: "sb-card" }, [
        el("div", { class: "sb-card-head" }, [el("h3", { class: "sb-card-title", text: "逐周资金收支明细" })]),
        el("div", { class: "sb-table-wrap" }, [table]),
      ]),
    ]),
  );

  if (state.cashStress && state.cashStress.stress_tests && state.cashStress.stress_tests.length > 0) {
    frag.appendChild(
      el("section", { class: "sb-card" }, [
        el("div", { class: "sb-card-head" }, [el("h3", { class: "sb-card-title", text: "三项极端情况抗压测试" })]),
        el(
          "div",
          { class: "sb-kpi-grid" },
          state.cashStress.stress_tests.map((st) =>
            kpiCard(
              st.name,
              st.min_cash_display,
              st.cash_out_week > 0 ? `第 ${st.cash_out_week} 周断流｜${st.description}` : `未断流（低谷第 ${st.min_cash_week} 周）｜${st.description}`,
              `is-${st.verdict_color}`,
            ),
          ),
        ),
      ]),
    );
  }
  return frag;
}

function renderCompareView() {
  if (!state.activeBaselineId) return renderEmptyState();
  const frag = document.createDocumentFragment();

  // Compare Pool Controls
  const poolCard = el("section", { class: "sb-card" }, [
    el("div", { class: "sb-card-head" }, [
      el("h3", { class: "sb-card-title", text: `待对比方案池（${state.comparePool.length}/5）` }),
      el("div", { class: "sb-actions" }, [
        el("button", { class: "sb-btn sb-btn-sm", type: "button", text: "把当前参数加入对比池", onclick: addCurrentToComparePool }),
        el("button", {
          class: "sb-btn sb-btn-sm",
          type: "button",
          text: "清空对比池",
          onclick: () => {
            state.comparePool = [];
            renderView();
          },
        }),
        el("button", { class: "sb-btn sb-btn-sm sb-btn-primary", type: "button", text: "开始多方案横向对比", onclick: runComparison }),
      ]),
    ]),
    state.comparePool.length === 0
      ? el("p", { class: "sb-muted", text: "可在推演工作台调好参数后点击「加入对比池」，或点击下方历史快照加入对比（需 2 至 5 个方案）。" })
      : el(
          "div",
          { class: "sb-actions" },
          state.comparePool.map((c, idx) =>
            el("span", { class: "sb-badge" }, [
              `${idx + 1}. ${c.name} `,
              el("button", {
                class: "sb-icon-btn",
                type: "button",
                text: "×",
                onclick: () => {
                  state.comparePool.splice(idx, 1);
                  renderView();
                },
              }),
            ]),
          ),
        ),
  ]);
  frag.appendChild(poolCard);

  // Comparison Result Table
  if (state.comparison && state.comparison.items && state.comparison.items.length > 0) {
    const comp = state.comparison;
    frag.appendChild(
      el("section", { class: "sb-hero is-green" }, [
        el("div", {}, [
          el("h2", { class: "sb-hero-title", text: `推荐方案：${comp.recommended_name}` }),
          el("p", { class: "sb-hero-sub", text: comp.recommendation_note }),
        ]),
        el("div", { class: "sb-actions" }, [
          el("button", { class: "sb-btn sb-btn-sm", type: "button", text: "复制对比简报", onclick: () => copyMarkdownBrief(true) }),
          el("button", { class: "sb-btn sb-btn-sm", type: "button", text: "导出对比表格", onclick: () => downloadCSV(true) }),
        ]),
      ]),
    );

    const tbl = el("table", { class: "sb-table" }, [
      el("thead", {}, [
        el("tr", {}, [
          el("th", { text: "综合排名" }),
          el("th", { text: "方案名称" }),
          el("th", { class: "sb-num", text: "预计净营收" }),
          el("th", { class: "sb-num", text: "预计净利" }),
          el("th", { class: "sb-num", text: "较基线净利差" }),
          el("th", { class: "sb-num", text: "净利率" }),
          el("th", { class: "sb-num", text: "盈亏平衡变化" }),
          el("th", { class: "sb-num", text: "12 周最低现金" }),
          el("th", { text: "结论" }),
        ]),
      ]),
      el(
        "tbody",
        {},
        comp.items.map((it) =>
          el("tr", {}, [
            el("td", { text: `#${it.rank}` }),
            el("td", { text: it.scenario_name }),
            el("td", { class: "sb-num", text: it.projected_revenue_display }),
            el("td", { class: "sb-num", text: it.projected_profit_display }),
            el("td", { class: "sb-num", text: it.delta_profit_display }),
            el("td", { class: "sb-num", text: it.projected_margin_pct }),
            el("td", { class: "sb-num", text: it.break_even_delta_display }),
            el("td", { class: "sb-num", text: it.cash_out_week > 0 ? `${it.min_cash_display}（第${it.cash_out_week}周断流）` : it.min_cash_display }),
            el("td", {}, [el("span", { class: badgeClass(it.verdict_color), text: it.verdict_label })]),
          ]),
        ),
      ),
    ]);
    frag.appendChild(
      el("section", { class: "sb-card" }, [
        el("div", { class: "sb-card-head" }, [el("h3", { class: "sb-card-title", text: comp.title })]),
        el("div", { class: "sb-table-wrap" }, [tbl]),
      ]),
    );
  }

  // Saved Named Snapshots List
  const snapCard = el("section", { class: "sb-card" }, [
    el("div", { class: "sb-card-head" }, [el("h3", { class: "sb-card-title", text: "已保存的命名快照" })]),
    state.snapshots.length === 0
      ? el("p", { class: "sb-muted", text: "当前基线还没有保存过命名快照，在推演工作台点击「保存命名快照」即可固化记录。" })
      : el("div", { class: "sb-table-wrap" }, [
          el("table", { class: "sb-table" }, [
            el("thead", {}, [
              el("tr", {}, [
                el("th", { text: "方案名称" }),
                el("th", { class: "sb-num", text: "预计净利" }),
                el("th", { class: "sb-num", text: "净利率" }),
                el("th", { class: "sb-num", text: "12 周最低现金" }),
                el("th", { text: "结论" }),
                el("th", { text: "操作" }),
              ]),
            ]),
            el(
              "tbody",
              {},
              state.snapshots.map((sn) =>
                el("tr", {}, [
                  el("td", { text: sn.scenario_name }),
                  el("td", { class: "sb-num", text: sn.projected_profit_display }),
                  el("td", { class: "sb-num", text: sn.projected_margin_pct }),
                  el("td", { class: "sb-num", text: sn.min_cash_display }),
                  el("td", {}, [el("span", { class: badgeClass(sn.verdict_color), text: sn.verdict_label })]),
                  el("td", {}, [
                    el("button", {
                      class: "sb-btn sb-btn-sm",
                      type: "button",
                      text: "载入推演",
                      onclick: async () => {
                        const detail = await rpc.api("GET", `/snapshots/${sn.id}`);
                        if (detail && detail.shock) {
                          state.scenarioName = detail.scenario_name;
                          state.shock = {
                            price_change_bps: detail.shock.price_change_bps || 0,
                            volume_change_bps: detail.shock.volume_change_bps || 0,
                            material_cost_shock_bps: detail.shock.material_cost_shock_bps || 0,
                            freight_surge_bps: detail.shock.freight_surge_bps || 0,
                            fx_swing_bps: detail.shock.fx_swing_bps || 0,
                            fixed_cost_delta: centsToInputStr(detail.shock.fixed_cost_delta_cents || 0),
                            payment_terms_shift_days: detail.shock.payment_terms_shift_days || 0,
                            ap_terms_shift_days: detail.shock.ap_terms_shift_days || 0,
                            inventory_burst: centsToInputStr(detail.shock.inventory_burst_cents || 0),
                            inventory_burst_week: detail.shock.inventory_burst_week || 1,
                          };
                          state.simulation = detail.result;
                          switchView("simulate");
                        }
                      },
                    }),
                  ]),
                ]),
              ),
            ),
          ]),
        ]),
  ]);
  frag.appendChild(snapCard);

  return frag;
}

function renderSensitivityView() {
  const frag = document.createDocumentFragment();
  if (state.sensitivity) {
    const sg = state.sensitivity;
    const maxSpread = Math.max(1, ...sg.factors.map((f) => f.impact_spread_cents));
    frag.appendChild(
      el("section", { class: "sb-card" }, [
        el("div", { class: "sb-card-head" }, [
          el("h3", { class: "sb-card-title", text: `利润敏感度排行（头号杠杆：${sg.most_sensitive_label}）` }),
        ]),
        el(
          "div",
          { class: "sb-bar-list" },
          sg.factors.map((f) => {
            const pct = Math.min(100, Math.max(6, Math.round((f.impact_spread_cents / maxSpread) * 100)));
            return el("div", { class: "sb-bar-row" }, [
              el("div", { class: "sb-bar-meta" }, [
                el("span", { text: `${f.label}（${f.down_label} ↔ ${f.up_label}）` }),
                el("span", { text: `净利波动幅度 ${f.impact_spread_display}` }),
              ]),
              el("div", { class: "sb-bar-track" }, [el("div", { class: "sb-bar-fill", style: `width:${pct}%` })]),
            ]);
          }),
        ),
      ]),
    );

    // 2D Price x Volume Matrix
    if (sg.matrix && sg.matrix.length > 0) {
      const mTbl = el("table", { class: "sb-table" }, [
        el("thead", {}, [
          el("tr", {}, [
            el("th", { text: "调价 \\ 销量" }),
            ...sg.volume_steps_bps.map((v) => el("th", { class: "sb-num", text: `销量 ${fmtPctFromBps(v)}` })),
          ]),
        ]),
        el(
          "tbody",
          {},
          sg.matrix.map((row, rIdx) =>
            el("tr", {}, [
              el("td", { text: `调价 ${fmtPctFromBps(sg.price_steps_bps[rIdx])}` }),
              ...row.map((cell) =>
                el("td", {
                  class: `sb-num sb-cell-${cell.verdict_color}`,
                  text: `${cell.net_profit_display}（${cell.net_margin_pct}）`,
                }),
              ),
            ]),
          ),
        ),
      ]);
      frag.appendChild(
        el("section", { class: "sb-card" }, [
          el("div", { class: "sb-card-head" }, [el("h3", { class: "sb-card-title", text: "调价 × 销量 二维盈亏安全矩阵" })]),
          el("div", { class: "sb-table-wrap" }, [mTbl]),
        ]),
      );
    }
  }

  // Guardrail Settings Card
  const cfg = state.config || { default_currency: "CNY", healthy_margin_bps: 1200, caution_margin_bps: 500, min_cash_buffer_weeks: 4 };
  const form = el("form", {
    class: "sb-form",
    onsubmit: async (e) => {
      e.preventDefault();
      const fd = new FormData(form);
      const healthyPct = Math.round(Number(fd.get("healthy_margin_pct") || 12) * 100);
      const cautionPct = Math.round(Number(fd.get("caution_margin_pct") || 5) * 100);
      const bufWeeks = Number(fd.get("min_cash_buffer_weeks") || 4);
      const cur = String(fd.get("default_currency") || "CNY");
      try {
        state.config = await rpc.api("PUT", "/config", {
          body: {
            default_currency: cur,
            healthy_margin_bps: healthyPct,
            caution_margin_bps: cautionPct,
            min_cash_buffer_weeks: bufWeeks,
          },
        });
        await refreshActiveBaselineData();
        showBanner("风险判定警戒线已保存生效。");
        renderView();
      } catch (err) {
        showBanner(err.message || "保存设置失败", true);
      }
    },
  }, [
    el("div", { class: "sb-field-row" }, [
      el("label", { class: "sb-field" }, [
        el("span", { text: "默认结算币种" }),
        el("input", { name: "default_currency", type: "text", value: cfg.default_currency || "CNY" }),
      ]),
      el("label", { class: "sb-field" }, [
        el("span", { text: "稳健净利率门槛（%）" }),
        el("input", { name: "healthy_margin_pct", type: "number", step: "0.5", min: "0", max: "100", value: String((cfg.healthy_margin_bps || 1200) / 100) }),
      ]),
      el("label", { class: "sb-field" }, [
        el("span", { text: "谨慎微调底线（%）" }),
        el("input", { name: "caution_margin_pct", type: "number", step: "0.5", min: "0", max: "100", value: String((cfg.caution_margin_bps || 500) / 100) }),
      ]),
      el("label", { class: "sb-field" }, [
        el("span", { text: "安全现金垫周数" }),
        el("input", { name: "min_cash_buffer_weeks", type: "number", min: "1", max: "26", value: String(cfg.min_cash_buffer_weeks || 4) }),
      ]),
    ]),
    el("div", { class: "sb-dialog-foot" }, [
      el("button", { class: "sb-btn sb-btn-primary", type: "submit", text: "保存警戒线设置" }),
    ]),
  ]);

  frag.appendChild(
    el("section", { class: "sb-card" }, [
      el("div", { class: "sb-card-head" }, [el("h3", { class: "sb-card-title", text: "风险判定警戒线设置" })]),
      form,
    ]),
  );

  return frag;
}

function kpiCard(label, val, sub, toneClass) {
  return el("div", { class: `sb-kpi ${toneClass || ""}`.trim() }, [
    el("div", { class: "sb-kpi-label", text: label }),
    el("div", { class: "sb-kpi-val", text: val }),
    el("div", { class: "sb-kpi-sub", text: sub }),
  ]);
}

function sliderControl(label, value, min, max, step, fmtFn, onChange) {
  const valNode = el("span", { class: "sb-lever-val", text: fmtFn(value) });
  const input = el("input", {
    class: "sb-range",
    type: "range",
    min,
    max,
    step,
    value,
    oninput: (e) => {
      const num = Number(e.target.value);
      valNode.textContent = fmtFn(num);
      onChange(num);
    },
  });
  return el("label", { class: "sb-lever" }, [
    el("div", { class: "sb-lever-head" }, [el("span", { text: label }), valNode]),
    input,
  ]);
}

function textControl(label, value, onChange) {
  return el("label", { class: "sb-lever" }, [
    el("div", { class: "sb-lever-head" }, [el("span", { text: label })]),
    el("input", {
      class: "sb-input",
      type: "text",
      inputmode: "decimal",
      value: value || "0",
      oninput: (e) => onChange(e.target.value),
    }),
  ]);
}

function centsToInputStr(cents) {
  const n = Number(cents) || 0;
  return (n / 100).toFixed(2);
}

function formatCentsClient(cents, currency, signed = false) {
  const n = Number(cents) || 0;
  const neg = n < 0;
  const abs = Math.abs(n);
  const whole = Math.floor(abs / 100).toLocaleString("en-US");
  const frac = String(abs % 100).padStart(2, "0");
  const sym = currency === "USD" ? "$" : currency === "EUR" ? "€" : currency === "GBP" ? "£" : "¥";
  const sign = neg ? "-" : signed && n > 0 ? "+" : "";
  return `${sign}${sym}${whole}.${frac}`;
}

function renderView() {
  const root = document.getElementById("view-root");
  if (!root) return;
  clearNode(root);
  if (state.view === "simulate") root.appendChild(renderSimulateView());
  else if (state.view === "cashflow") root.appendChild(renderCashflowView());
  else if (state.view === "compare") root.appendChild(renderCompareView());
  else root.appendChild(renderSensitivityView());
}

async function switchView(nextView) {
  state.view = nextView;
  for (const btn of document.querySelectorAll(".sb-tab")) {
    const active = btn.getAttribute("data-view") === nextView;
    btn.classList.toggle("is-active", active);
    btn.setAttribute("aria-selected", active ? "true" : "false");
  }
  if (state.activeBaselineId) {
    try {
      await refreshActiveBaselineData();
    } catch (err) {
      showBanner(err.message || "刷新视图失败", true);
    }
  }
  renderView();
}

function openDialog(id) {
  const d = document.getElementById(id);
  if (d && typeof d.showModal === "function") d.showModal();
}

function closeDialog(id) {
  const d = document.getElementById(id);
  if (d && typeof d.close === "function") d.close();
}

function bindEvents() {
  for (const btn of document.querySelectorAll(".sb-tab")) {
    btn.addEventListener("click", () => switchView(btn.getAttribute("data-view")));
  }
  const sel = document.getElementById("baseline-select");
  if (sel) {
    sel.addEventListener("change", async (e) => {
      state.activeBaselineId = e.target.value;
      state.shock = defaultShock();
      await refreshActiveBaselineData();
      renderView();
    });
  }
  const btnDemo = document.getElementById("btn-demo");
  if (btnDemo) btnDemo.addEventListener("click", runDemo);

  const btnNew = document.getElementById("btn-new-baseline");
  if (btnNew) btnNew.addEventListener("click", () => openDialog("modal-baseline"));

  for (const btn of document.querySelectorAll("[data-close-dialog]")) {
    btn.addEventListener("click", () => closeDialog(btn.getAttribute("data-close-dialog")));
  }

  const formBase = document.getElementById("form-baseline");
  if (formBase) {
    formBase.addEventListener("submit", async (e) => {
      e.preventDefault();
      const fd = new FormData(formBase);
      const payload = {
        name: String(fd.get("name") || "").trim(),
        company_name: String(fd.get("company_name") || "").trim(),
        period_type: String(fd.get("period_type") || "monthly"),
        currency: String(fd.get("currency") || "CNY"),
        volume_units: Number(fd.get("volume_units") || 1000),
        revenue: String(fd.get("revenue") || "0").trim(),
        unit_cost: String(fd.get("unit_cost") || "0").trim(),
        freight_cost: String(fd.get("freight_cost") || "0").trim(),
        returns_rebates: String(fd.get("returns_rebates") || "0").trim(),
        fixed_overhead: String(fd.get("fixed_overhead") || "0").trim(),
        fx_exposure: String(fd.get("fx_exposure") || "0").trim(),
        ar_days: Number(fd.get("ar_days") || 30),
        ap_days: Number(fd.get("ap_days") || 30),
        starting_cash: String(fd.get("starting_cash") || "0").trim(),
        credit_limit: String(fd.get("credit_limit") || "0").trim(),
      };
      try {
        const created = await rpc.api("POST", "/baselines", { body: payload });
        const baseRes = await rpc.api("GET", "/baselines", { query: { limit: 30 } });
        state.baselines = (baseRes && baseRes.baselines) || [];
        if (created && created.baseline) {
          state.activeBaselineId = created.baseline.id;
        }
        state.shock = defaultShock();
        closeDialog("modal-baseline");
        formBase.reset();
        await refreshActiveBaselineData();
        renderBaselineSelect();
        showBanner("新经营基线已保存，可以开始调节参数推演。");
        renderView();
      } catch (err) {
        showBanner(err.message || "保存经营基线失败", true);
      }
    });
  }
}

bindEvents();
loadInitialData();
