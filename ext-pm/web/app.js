import { HostRPCClient } from "./rpc.js";

const rpc = new HostRPCClient();

const STATUS_LABELS = {
  backlog: "待排期",
  todo: "待办",
  in_progress: "进行中",
  in_review: "待验收",
  blocked: "阻塞中",
  done: "已完成",
  cancelled: "已取消",
};

const BOARD_COLUMNS = ["todo", "in_progress", "in_review", "blocked", "done"];

const state = {
  view: "my-work",
  myWorkTab: "focus",
  spaceSlug: "",
  boards: [],
  activeBoardId: "",
  items: [],
  cycles: [],
  milestones: [],
  timeline: null,
  myWork: { focus_items: [], pending_intake: [], pending_approvals: [] },
  portfolio: null,
};

const elBoardSelect = document.getElementById("board-select");
const elModalBoardSelect = document.getElementById("modal-board-select");
const elViewRoot = document.getElementById("view-root");
const elBanner = document.getElementById("status-banner");

function showBanner(msg, isError = false) {
  elBanner.textContent = msg;
  elBanner.classList.toggle("is-error", isError);
  elBanner.classList.toggle("is-hidden", !msg);
}

function esc(str) {
  return String(str ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;");
}

function renderEvidenceChips(uris) {
  if (!Array.isArray(uris) || uris.length === 0) return "";
  return uris
    .slice(0, 2)
    .map((u, idx) => {
      const label = u.includes("/meetings/") ? "会议依据" : u.includes("/tables/") ? "台账依据" : `关联依据 ${idx + 1}`;
      return `<button type="button" class="pm-evidence-btn" data-open-uri="${esc(u)}" data-open-title="${esc(label)}">${esc(label)}</button>`;
    })
    .join("");
}

async function loadInitial() {
  try {
    await rpc.syncTheme();
    const ctx = await rpc.getContext();
    state.spaceSlug = ctx?.spaceSlug || "";
    await refreshBoards();
    await refreshActiveView();
  } catch (err) {
    showBanner(err.message || "初始化项目管理工作台失败", true);
  }
}

async function refreshBoards() {
  const data = await rpc.api("GET", "/boards", { query: state.spaceSlug ? { space_id: state.spaceSlug } : undefined });
  state.boards = data?.boards || [];
  if (!state.activeBoardId || !state.boards.some((b) => b.id === state.activeBoardId)) {
    state.activeBoardId = state.boards[0]?.id || "";
  }
  const opts = state.boards.length
    ? state.boards.map((b) => `<option value="${esc(b.id)}"${b.id === state.activeBoardId ? " selected" : ""}>${esc(b.name)}</option>`).join("")
    : `<option value="">暂无项目板</option>`;
  elBoardSelect.innerHTML = opts;
  elModalBoardSelect.innerHTML = opts;
}

async function refreshActiveView() {
  showBanner("");
  try {
    switch (state.view) {
      case "my-work":
        state.myWork = await rpc.api("GET", "/my-work");
        renderMyWork();
        break;
      case "list":
      case "board":
        if (state.activeBoardId) {
          const data = await rpc.api("GET", "/items", { query: { board_id: state.activeBoardId } });
          state.items = data?.items || [];
        } else {
          state.items = [];
        }
        state.view === "list" ? renderList() : renderBoard();
        break;
      case "timeline":
        if (state.activeBoardId) {
          state.timeline = await rpc.api("GET", `/boards/${state.activeBoardId}/timeline`);
        } else {
          state.timeline = null;
        }
        renderTimeline();
        break;
      case "cycles":
        if (state.activeBoardId) {
          const [cData, mData] = await Promise.all([
            rpc.api("GET", `/boards/${state.activeBoardId}/cycles`),
            rpc.api("GET", `/boards/${state.activeBoardId}/milestones`),
          ]);
          state.cycles = cData?.cycles || [];
          state.milestones = mData?.milestones || [];
        } else {
          state.cycles = [];
          state.milestones = [];
        }
        renderCycles();
        break;
      case "portfolio":
        state.portfolio = await rpc.api("GET", "/portfolio");
        renderPortfolio();
        break;
    }
  } catch (err) {
    showBanner(err.message || "加载数据失败，请重试", true);
  }
}

// 1. My Work View
function renderMyWork() {
  const { focus_items = [], pending_intake = [], pending_approvals = [] } = state.myWork || {};
  let bodyHTML = "";
  if (state.myWorkTab === "focus") {
    bodyHTML = focus_items.length
      ? `<div class="pm-list">${focus_items
          .map(
            (it) => `<div class="pm-row ${it.status_category === "blocked" ? "is-blocked" : ""}">
              <div class="pm-row-main">
                <button type="button" class="pm-btn pm-btn-sm" data-quick-done="${esc(it.id)}" data-ver="${it.version}">完成</button>
                <strong>${esc(it.title)}</strong>
                ${renderEvidenceChips(it.linked_uris)}
              </div>
              <div class="pm-row-meta">
                <span class="pm-badge">${esc(STATUS_LABELS[it.status_category] || it.status_category)}</span>
                <span>${esc(it.priority)}</span>
                <span>${esc(it.due_date || "未设截止日")}</span>
              </div>
            </div>`,
          )
          .join("")}</div>`
      : `<p class="pm-muted">今天没有待处理任务，点击右上角「新建任务」开始规划。</p>`;
  } else if (state.myWorkTab === "intake") {
    bodyHTML = pending_intake.length
      ? `<div class="pm-list">${pending_intake
          .map((inItem) => {
            const dup = (inItem.duplicate_candidates || [])[0];
            return `<div class="pm-row">
              <div class="pm-row-main">
                <div>
                  <strong>${esc(inItem.proposed_title)}</strong>
                  <div class="pm-muted">来源：${esc(inItem.source_type)}${dup ? ` · 疑似与「${esc(dup.title)}」重复` : ""}</div>
                </div>
                ${inItem.source_uri ? renderEvidenceChips([inItem.source_uri]) : ""}
              </div>
              <div class="pm-row-meta">
                <button type="button" class="pm-btn pm-btn-sm pm-btn-primary" data-intake-accept="${esc(inItem.id)}">采纳转正</button>
                ${dup ? `<button type="button" class="pm-btn pm-btn-sm" data-intake-merge="${esc(inItem.id)}" data-target-id="${esc(dup.item_id)}">合并到相似项</button>` : ""}
                <button type="button" class="pm-btn pm-btn-sm" data-intake-dismiss="${esc(inItem.id)}">忽略</button>
              </div>
            </div>`;
          })
          .join("")}</div>`
      : `<p class="pm-muted">AI 待审草稿箱已清空，会议纪要与速记行动项会先汇总到这里等你确认。</p>`;
  } else {
    bodyHTML = pending_approvals.length
      ? `<div class="pm-list">${pending_approvals
          .map(
            (ap) => `<div class="pm-row">
              <div class="pm-row-main">
                <div>
                  <strong>${esc(ap.summary || "排期变更审批")}</strong>
                  <div class="pm-muted">审批单状态：待审批 · 发起人：${esc(ap.requested_by || "系统")}</div>
                </div>
              </div>
              <div class="pm-row-meta"><span class="pm-badge pm-badge-warn">等待拍板</span></div>
            </div>`,
          )
          .join("")}</div>`
      : `<p class="pm-muted">当前没有等待审批的调期或高危变更。</p>`;
  }

  elViewRoot.innerHTML = `
    <div class="pm-section-bar">
      <div class="pm-seg" role="tablist">
        <button class="pm-seg-btn ${state.myWorkTab === "focus" ? "is-active" : ""}" data-mywork-tab="focus">今日聚焦 (${focus_items.length})</button>
        <button class="pm-seg-btn ${state.myWorkTab === "intake" ? "is-active" : ""}" data-mywork-tab="intake">待确认草稿 (${pending_intake.length})</button>
        <button class="pm-seg-btn ${state.myWorkTab === "approvals" ? "is-active" : ""}" data-mywork-tab="approvals">等我拍板 (${pending_approvals.length})</button>
      </div>
    </div>
    ${bodyHTML}
  `;
}

// 2. List View (WBS Hierarchy + Inline Enter Create)
function renderList() {
  if (!state.activeBoardId) {
    elViewRoot.innerHTML = `<p class="pm-muted">请先创建一个项目板。</p>`;
    return;
  }
  const byParent = new Map();
  for (const it of state.items) {
    const pid = it.parent_id || "";
    if (!byParent.has(pid)) byParent.set(pid, []);
    byParent.get(pid).push(it);
  }
  const rows = [];
  const walk = (parentId, depth) => {
    for (const it of byParent.get(parentId) || []) {
      const subProg = it.subtask_total > 0 ? `<span class="pm-badge">子任务 ${it.subtask_done}/${it.subtask_total}</span>` : "";
      rows.push(`
        <div class="pm-row ${it.status_category === "blocked" ? "is-blocked" : ""}" style="margin-left:${depth * 20}px">
          <div class="pm-row-main">
            <strong>${esc(it.title)}</strong>
            ${subProg}
            ${renderEvidenceChips(it.linked_uris)}
          </div>
          <div class="pm-row-meta">
            <span class="pm-badge">${esc(STATUS_LABELS[it.status_category] || it.status_category)}</span>
            <span>${esc(it.assignee_id || "未指派")}</span>
            <span>${esc(it.due_date || "无截止日")}</span>
          </div>
        </div>
      `);
      walk(it.id, depth + 1);
    }
  };
  walk("", 0);

  elViewRoot.innerHTML = `
    <form id="inline-quick-create" class="pm-quick-add">
      <input id="inline-title" class="pm-input" type="text" placeholder="输入任务标题后按回车快速新建…" aria-label="行内快速新建任务">
      <button type="submit" class="pm-btn">回车添加</button>
    </form>
    <div class="pm-list">${rows.length ? rows.join("") : `<p class="pm-muted">该项目板暂无任务。</p>`}</div>
  `;
}

// 3. Board View (Native HTML5 DnD + Keyboard Accessible Move)
function renderBoard() {
  if (!state.activeBoardId) {
    elViewRoot.innerHTML = `<p class="pm-muted">请先创建一个项目板。</p>`;
    return;
  }
  const colsHTML = BOARD_COLUMNS.map((col, colIdx) => {
    const colItems = state.items.filter((i) => i.status_category === col || (col === "todo" && i.status_category === "backlog"));
    const cards = colItems
      .map(
        (it) => `<article class="pm-card ${it.status_category === "blocked" ? "is-blocked" : ""}"
          draggable="true" tabindex="0"
          data-card-id="${esc(it.id)}" data-card-ver="${it.version}" data-col-idx="${colIdx}"
          aria-label="${esc(it.title)}，当前列 ${esc(STATUS_LABELS[col])}，按左右方向键移列">
          <div class="pm-card-title">${esc(it.title)}</div>
          <div class="pm-card-foot">
            <span>${esc(it.priority)} · ${esc(it.assignee_id || "未指派")}</span>
            <span>${esc(it.due_date || "")}</span>
          </div>
          <div class="pm-card-foot" style="margin-top:6px">
            ${renderEvidenceChips(it.linked_uris)}
            <div>
              ${colIdx > 0 ? `<button type="button" class="pm-btn pm-btn-sm" data-move-id="${esc(it.id)}" data-move-ver="${it.version}" data-move-to="${BOARD_COLUMNS[colIdx - 1]}" aria-label="左移">←</button>` : ""}
              ${colIdx < BOARD_COLUMNS.length - 1 ? `<button type="button" class="pm-btn pm-btn-sm" data-move-id="${esc(it.id)}" data-move-ver="${it.version}" data-move-to="${BOARD_COLUMNS[colIdx + 1]}" aria-label="右移">→</button>` : ""}
            </div>
          </div>
        </article>`,
      )
      .join("");
    return `<section class="pm-col" data-drop-status="${col}" aria-label="${esc(STATUS_LABELS[col])}">
      <div class="pm-col-head"><span>${esc(STATUS_LABELS[col])}</span><span>${colItems.length}</span></div>
      ${cards}
    </section>`;
  }).join("");

  elViewRoot.innerHTML = `<div class="pm-board-grid">${colsHTML}</div>`;
  wireBoardDragAndKeyboard();
}

function wireBoardDragAndKeyboard() {
  let dragged = null;
  elViewRoot.querySelectorAll("[data-card-id]").forEach((card) => {
    card.addEventListener("dragstart", () => {
      dragged = { id: card.dataset.cardId, ver: Number(card.dataset.cardVer) };
    });
    card.addEventListener("keydown", async (e) => {
      const idx = Number(card.dataset.colIdx);
      if (e.key === "ArrowLeft" && idx > 0) {
        e.preventDefault();
        await transitionItem(card.dataset.cardId, BOARD_COLUMNS[idx - 1], Number(card.dataset.cardVer));
      } else if (e.key === "ArrowRight" && idx < BOARD_COLUMNS.length - 1) {
        e.preventDefault();
        await transitionItem(card.dataset.cardId, BOARD_COLUMNS[idx + 1], Number(card.dataset.cardVer));
      }
    });
  });
  elViewRoot.querySelectorAll("[data-drop-status]").forEach((col) => {
    col.addEventListener("dragover", (e) => {
      e.preventDefault();
      col.classList.add("is-drop-target");
    });
    col.addEventListener("dragleave", () => col.classList.remove("is-drop-target"));
    col.addEventListener("drop", async (e) => {
      e.preventDefault();
      col.classList.remove("is-drop-target");
      if (dragged) {
        await transitionItem(dragged.id, col.dataset.dropStatus, dragged.ver);
        dragged = null;
      }
    });
  });
}

// 4. Timeline / Lightweight Custom SVG Gantt View
function renderTimeline() {
  if (!state.timeline) {
    elViewRoot.innerHTML = `<p class="pm-muted">请先选择项目板查看时间线。</p>`;
    return;
  }
  const { items = [], milestones = [], dependencies = [], critical_path_ids = [], latest_risk } = state.timeline;
  const cpSet = new Set(critical_path_ids || []);
  const rowH = 34;
  const labelW = 220;
  const chartW = 540;
  const allDates = [];
  for (const it of items) {
    if (it.start_date) allDates.push(Date.parse(it.start_date));
    if (it.due_date) allDates.push(Date.parse(it.due_date));
  }
  for (const ms of milestones) {
    if (ms.target_date) allDates.push(Date.parse(ms.target_date));
  }
  const nowMs = Date.now();
  const minMs = allDates.length ? Math.min(...allDates) - 2 * 86400000 : nowMs - 3 * 86400000;
  const maxMs = allDates.length ? Math.max(...allDates) + 4 * 86400000 : nowMs + 14 * 86400000;
  const span = Math.max(maxMs - minMs, 7 * 86400000);
  const toX = (dateStr, fallbackMs) => {
    const t = dateStr ? Date.parse(dateStr) : fallbackMs;
    return labelW + Math.round(((t - minMs) / span) * chartW);
  };

  const posMap = new Map();
  let y = 30;
  const svgParts = [];

  for (const ms of milestones) {
    const cx = toX(ms.target_date, nowMs);
    const cy = y + 12;
    svgParts.push(`<text x="8" y="${cy + 4}" fill="currentColor">◆ ${esc(ms.title)}</text>`);
    svgParts.push(`<polygon points="${cx},${cy - 8} ${cx + 8},${cy} ${cx},${cy + 8} ${cx - 8},${cy}" fill="var(--pm-accent)" />`);
    y += rowH;
  }

  for (const it of items) {
    const x1 = toX(it.start_date || it.due_date, nowMs);
    const x2 = Math.max(x1 + 26, toX(it.due_date || it.start_date, nowMs + 3 * 86400000));
    const cy = y + 12;
    posMap.set(it.id, { x1, x2, cy });
    const barFill = cpSet.has(it.id) ? "var(--pm-danger)" : "var(--pm-accent)";
    svgParts.push(`<text x="8" y="${cy + 4}" fill="currentColor">${esc(it.title.slice(0, 18))}</text>`);
    svgParts.push(`<rect x="${x1}" y="${y + 3}" width="${x2 - x1}" height="18" rx="4" fill="${barFill}" opacity="0.88" />`);
    y += rowH;
  }

  for (const dep of dependencies) {
    if (dep.relation !== "blocks") continue;
    const from = posMap.get(dep.from_item_id);
    const to = posMap.get(dep.to_item_id);
    if (!from || !to) continue;
    const midX = Math.max(from.x2 + 10, Math.min(to.x1 - 10, (from.x2 + to.x1) / 2));
    svgParts.push(`<path d="M ${from.x2} ${from.cy} L ${midX} ${from.cy} L ${midX} ${to.cy} L ${to.x1} ${to.cy}" fill="none" stroke="var(--pm-ink-muted)" stroke-width="1.5" />`);
  }

  const totalH = Math.max(y + 24, 140);
  const firstCandidate = items.find((i) => i.status_category !== "done") || items[0];

  elViewRoot.innerHTML = `
    <div class="pm-section-bar">
      <span class="pm-muted">${latest_risk ? esc(latest_risk.summary) : "实心条表示任务工期，菱形表示里程碑，红条为关键路径。"}</span>
      <div class="pm-header-right">
        <button type="button" class="pm-btn" id="btn-risk-scan">风险扫描</button>
        ${firstCandidate ? `<button type="button" class="pm-btn pm-btn-primary" data-propose-reschedule="work_item" data-target-id="${esc(firstCandidate.id)}" data-target-title="${esc(firstCandidate.title)}">AI 生成调期提案</button>` : ""}
      </div>
    </div>
    <div class="pm-gantt-wrap">
      <svg class="pm-gantt-svg" viewBox="0 0 ${labelW + chartW + 30} ${totalH}" role="img" aria-label="项目甘特时间线">
        <line x1="${labelW}" y1="0" x2="${labelW}" y2="${totalH}" stroke="var(--pm-border)" />
        ${svgParts.join("")}
      </svg>
    </div>
  `;
}

// 5. Cycles & Milestones View
function renderCycles() {
  if (!state.activeBoardId) {
    elViewRoot.innerHTML = `<p class="pm-muted">请先选择项目板。</p>`;
    return;
  }
  const cycHTML = state.cycles.length
    ? state.cycles
        .map(
          (c) => `<div class="pm-row">
            <div class="pm-row-main">
              <div><strong>${esc(c.name)}</strong><div class="pm-muted">${esc(c.start_date)} ~ ${esc(c.end_date)}</div></div>
            </div>
            <div class="pm-row-meta">
              <div class="pm-progress-track"><div class="pm-progress-fill" style="width:${Math.min(100, c.progress_pct || 0)}%"></div></div>
              <span>${Math.round(c.progress_pct || 0)}%</span>
              ${c.status === "active" ? `<button type="button" class="pm-btn pm-btn-sm" data-complete-cycle="${esc(c.id)}">结项并顺延</button>` : `<span class="pm-badge">${esc(c.status)}</span>`}
            </div>
          </div>`,
        )
        .join("")
    : `<p class="pm-muted">暂无迭代周期。</p>`;

  const msHTML = state.milestones.length
    ? state.milestones
        .map(
          (m) => `<div class="pm-row ${m.status === "at_risk" || m.status === "delayed" ? "is-overdue" : ""}">
            <div class="pm-row-main">
              <strong>◆ ${esc(m.title)}</strong>
              ${m.status === "at_risk" || m.status === "delayed" ? `<span class="pm-badge pm-badge-warn">存在延期风险</span>` : ""}
            </div>
            <div class="pm-row-meta">
              <span>目标日 ${esc(m.target_date)}</span>
              <span>${Math.round(m.progress_pct || 0)}%</span>
              <button type="button" class="pm-btn pm-btn-sm" data-propose-reschedule="milestone" data-target-id="${esc(m.id)}" data-target-title="${esc(m.title)}">申请调期</button>
            </div>
          </div>`,
        )
        .join("")
    : `<p class="pm-muted">暂无里程碑节点。</p>`;

  elViewRoot.innerHTML = `
    <div class="pm-section-bar">
      <strong>迭代周期</strong>
      <button type="button" class="pm-btn" id="btn-export-ics">导出 .ics 日历</button>
    </div>
    <div class="pm-list" style="margin-bottom:20px">${cycHTML}</div>
    <div class="pm-section-bar"><strong>里程碑</strong></div>
    <div class="pm-list">${msHTML}</div>
  `;
}

// 6. Portfolio View
function renderPortfolio() {
  const pf = state.portfolio;
  if (!pf) {
    elViewRoot.innerHTML = `<p class="pm-muted">暂无组织项目总览数据。</p>`;
    return;
  }
  const boardRows = (pf.boards || [])
    .map(
      (b) => `<div class="pm-row ${b.health === "blocked" ? "is-blocked" : b.health === "at_risk" ? "is-overdue" : ""}">
        <div class="pm-row-main">
          <strong>${esc(b.name)}</strong>
          ${b.health === "blocked" ? `<span class="pm-badge pm-badge-danger">存在阻塞</span>` : b.health === "at_risk" ? `<span class="pm-badge pm-badge-warn">需关注逾期</span>` : ""}
        </div>
        <div class="pm-row-meta">
          <span>待完成 ${b.open_items}</span>
          <div class="pm-progress-track"><div class="pm-progress-fill" style="width:${Math.min(100, b.progress_pct || 0)}%"></div></div>
          <span>${Math.round(b.progress_pct || 0)}%</span>
        </div>
      </div>`,
    )
    .join("");

  elViewRoot.innerHTML = `
    <div class="pm-kpi-grid">
      <div class="pm-kpi"><div class="pm-kpi-label">项目总数</div><div class="pm-kpi-val">${pf.total_boards}</div></div>
      <div class="pm-kpi"><div class="pm-kpi-label">进行中任务</div><div class="pm-kpi-val">${pf.active_items}</div></div>
      <div class="pm-kpi"><div class="pm-kpi-label">阻塞项</div><div class="pm-kpi-val">${pf.blocked_items}</div></div>
      <div class="pm-kpi"><div class="pm-kpi-label">平均进度</div><div class="pm-kpi-val">${Math.round(pf.avg_progress_pct || 0)}%</div></div>
    </div>
    <div class="pm-list">${boardRows || `<p class="pm-muted">暂无项目板。</p>`}</div>
  `;
}

async function transitionItem(itemId, toStatus, expectedVersion) {
  try {
    await rpc.api("POST", `/items/${itemId}/transition`, {
      body: { status_category: toStatus, expected_version: expectedVersion },
    });
    await refreshActiveView();
  } catch (err) {
    showBanner(err.message, true);
  }
}

// Event Delegation
document.querySelectorAll(".pm-tab").forEach((btn) => {
  btn.addEventListener("click", () => {
    state.view = btn.dataset.view;
    document.querySelectorAll(".pm-tab").forEach((t) => {
      const active = t === btn;
      t.classList.toggle("is-active", active);
      t.setAttribute("aria-selected", active ? "true" : "false");
    });
    refreshActiveView();
  });
});

elBoardSelect.addEventListener("change", () => {
  state.activeBoardId = elBoardSelect.value;
  refreshActiveView();
});

document.getElementById("btn-new-item").addEventListener("click", () => {
  if (state.activeBoardId) elModalBoardSelect.value = state.activeBoardId;
  document.getElementById("modal-new-item").showModal();
});

document.getElementById("btn-new-board").addEventListener("click", () => {
  document.getElementById("modal-new-board").showModal();
});

document.querySelectorAll("[data-close-dialog]").forEach((btn) => {
  btn.addEventListener("click", () => document.getElementById(btn.dataset.closeDialog).close());
});

document.getElementById("form-new-item").addEventListener("submit", async (e) => {
  e.preventDefault();
  const fd = new FormData(e.target);
  const body = {
    board_id: fd.get("board_id"),
    title: fd.get("title"),
    assignee_id: fd.get("assignee_id") || "",
    due_date: fd.get("due_date") || "",
    priority: fd.get("priority") || "P2",
    kind: fd.get("kind") || "task",
    start_date: fd.get("start_date") || "",
    parent_id: fd.get("parent_id") || "",
  };
  const linked = String(fd.get("linked_uri") || "").trim();
  if (linked) body.linked_uris = [linked];
  try {
    await rpc.api("POST", "/items", { body });
    document.getElementById("modal-new-item").close();
    e.target.reset();
    await refreshActiveView();
  } catch (err) {
    showBanner(err.message, true);
  }
});

document.getElementById("form-new-board").addEventListener("submit", async (e) => {
  e.preventDefault();
  const fd = new FormData(e.target);
  try {
    const b = await rpc.api("POST", "/boards", {
      body: {
        space_id: state.spaceSlug,
        name: fd.get("name"),
        key_prefix: fd.get("key_prefix"),
        visibility: fd.get("visibility"),
      },
    });
    state.activeBoardId = b.id;
    document.getElementById("modal-new-board").close();
    e.target.reset();
    await refreshBoards();
    await refreshActiveView();
  } catch (err) {
    showBanner(err.message, true);
  }
});

document.getElementById("form-reschedule").addEventListener("submit", async (e) => {
  e.preventDefault();
  const fd = new FormData(e.target);
  try {
    const rec = await rpc.api("POST", "/reschedule/propose", {
      body: {
        target_type: fd.get("target_type"),
        target_id: fd.get("target_id"),
        new_due_date: fd.get("new_due_date"),
        reason: fd.get("reason"),
      },
    });
    document.getElementById("modal-reschedule").close();
    e.target.reset();
    showBanner(`已提交调期审批（审批单：${rec.approval_id}），批准后自动生效。`);
    await refreshActiveView();
  } catch (err) {
    showBanner(err.message, true);
  }
});

elViewRoot.addEventListener("click", async (e) => {
  const target = e.target.closest("button");
  if (!target) return;
  try {
    if (target.dataset.myworkTab) {
      state.myWorkTab = target.dataset.myworkTab;
      renderMyWork();
    } else if (target.dataset.quickDone) {
      await transitionItem(target.dataset.quickDone, "done", Number(target.dataset.ver));
    } else if (target.dataset.moveId) {
      await transitionItem(target.dataset.moveId, target.dataset.moveTo, Number(target.dataset.moveVer));
    } else if (target.dataset.openUri) {
      await rpc.openResourceDrawer(target.dataset.openUri, target.dataset.openTitle);
    } else if (target.dataset.intakeAccept) {
      await rpc.api("POST", `/intake/${target.dataset.intakeAccept}/accept`, { body: {} });
      await refreshActiveView();
    } else if (target.dataset.intakeMerge) {
      await rpc.api("POST", `/intake/${target.dataset.intakeMerge}/merge`, { body: { target_item_id: target.dataset.targetId } });
      await refreshActiveView();
    } else if (target.dataset.intakeDismiss) {
      await rpc.api("POST", `/intake/${target.dataset.intakeDismiss}/dismiss`, { body: {} });
      await refreshActiveView();
    } else if (target.id === "btn-risk-scan" && state.activeBoardId) {
      const snap = await rpc.api("POST", `/boards/${state.activeBoardId}/risk-scan`, { body: {} });
      showBanner(snap.summary || "已完成风险扫描");
      await refreshActiveView();
    } else if (target.dataset.proposeReschedule) {
      const dlg = document.getElementById("modal-reschedule");
      dlg.querySelector('input[name="target_type"]').value = target.dataset.proposeReschedule;
      dlg.querySelector('input[name="target_id"]').value = target.dataset.targetId;
      document.getElementById("reschedule-target-label").textContent = `调期对象：${target.dataset.targetTitle}`;
      dlg.showModal();
    } else if (target.dataset.completeCycle) {
      await rpc.api("POST", `/cycles/${target.dataset.completeCycle}/complete`, { body: {} });
      await refreshActiveView();
    } else if (target.id === "btn-export-ics" && state.activeBoardId) {
      const ics = await rpc.api("GET", `/boards/${state.activeBoardId}/calendar.ics`);
      showBanner(`已生成标准日历数据（${String(ics || "").length} 字节），可订阅同步。`);
    }
  } catch (err) {
    showBanner(err.message, true);
  }
});

elViewRoot.addEventListener("submit", async (e) => {
  if (e.target.id !== "inline-quick-create") return;
  e.preventDefault();
  const input = document.getElementById("inline-title");
  const title = input.value.trim();
  if (!title || !state.activeBoardId) return;
  try {
    await rpc.api("POST", "/items", { body: { board_id: state.activeBoardId, title } });
    input.value = "";
    await refreshActiveView();
  } catch (err) {
    showBanner(err.message, true);
  }
});

loadInitial();
