import { HostRPCClient } from "./rpc.js";

const SVG_NS = "http://www.w3.org/2000/svg";
const FONT_STACK = '-apple-system, BlinkMacSystemFont, "PingFang SC", "Noto Sans SC", "Microsoft YaHei", "Segoe UI", sans-serif';

const SAMPLE_MERMAID = `flowchart LR
  subgraph Host["L1 宿主底座"]
    Shell["SandboxedSlotIframe"]
    RPC["MessageChannel RPC"]
    Shell --> RPC
  end
  subgraph Sidecar["L2 ext-whiteboard"]
    Wire(("ext/wire v2"))
    Engine{双模画布引擎}
    SVG["矢量 SVG 导出"]
    ToneIR["Mobile Tone IR"]
    RPC -->|api_proxy| Wire
    Wire --> Engine
    Engine --> SVG
    Engine -.->|mobile| ToneIR
  end`;

function createDemoExcalidraw() {
  return clientMermaidToExcalidraw(SAMPLE_MERMAID, 1);
}

function createDemoSpatial() {
  return {
    schema: "fdb.board/v1",
    id: "demo-canvas",
    title: "Q4 产品发布空间画布",
    space: "product",
    rel_path: "boards/q4-launch.fdbboard.json",
    viewport: { x: 0, y: 0, zoom: 1 },
    frames: [
      { id: "frm_spec", title: "产品方案与真源", x: 40, y: 36, w: 340, h: 310, color_token: "accent" },
      { id: "frm_review", title: "评审汇报与交付", x: 440, y: 36, w: 340, h: 310, color_token: "success" },
    ],
    nodes: [
      {
        id: "node_doc_prd",
        kind: "doc_ref",
        title: "Q4 双模白板架构方案",
        content: "Excalidraw 自由草图 + 空间画布双模架构，纯 Apache-2.0。",
        x: 64,
        y: 86,
        w: 292,
        h: 106,
        frame_id: "frm_spec",
        target_uri: "fdb://product/vfs/file/docs/whiteboard-prd.fdbdoc.md#block:blk_01",
      },
      {
        id: "node_tbl_ms",
        kind: "table_ref",
        title: "发布里程碑多维表",
        content: "P0 门禁：Mermaid 自动布局、安全 SVG 快照与 Tone IR。",
        x: 64,
        y: 214,
        w: 292,
        h: 106,
        frame_id: "frm_spec",
        target_uri: "fdb://product/tables/view/tbl_q4_milestones",
      },
      {
        id: "node_slide_deck",
        kind: "slide_ref",
        title: "Q4 经营评审 Deck",
        content: "AI-Native 声明式卡片流汇报，直接嵌入活数据。",
        x: 464,
        y: 86,
        w: 292,
        h: 106,
        frame_id: "frm_review",
        target_uri: "fdb://product/vfs/file/decks/q4-review.fdbslides.json#card:card_01",
      },
      {
        id: "node_note_sec",
        kind: "note",
        title: "离线安全备忘",
        content: "全离线 egressDomains=[]，严禁外链 CDN 与直连网络，100% 走宿主安全总线。",
        x: 464,
        y: 214,
        w: 292,
        h: 106,
        frame_id: "frm_review",
      },
    ],
    edges: [
      { id: "edge_1", from: "node_doc_prd", to: "node_slide_deck", label: "提炼汇报", style: "solid", arrow_end: true },
      { id: "edge_2", from: "node_tbl_ms", to: "node_slide_deck", label: "进度数据", style: "dashed", arrow_end: true },
      { id: "edge_3", from: "node_doc_prd", to: "node_note_sec", label: "合规约束", style: "solid", arrow_end: true },
    ],
  };
}

function themeColors() {
  const cs = getComputedStyle(document.documentElement);
  const pick = (name, fb) => (cs.getPropertyValue(name) || "").trim() || fb;
  return {
    bg: pick("--wb-bg", "rgb(250, 250, 250)"),
    surface: pick("--wb-surface", "rgb(255, 255, 255)"),
    subtle: pick("--wb-subtle", "rgb(244, 244, 245)"),
    border: pick("--wb-border-strong", "rgb(212, 212, 216)"),
    ink: pick("--wb-ink", "rgb(24, 24, 27)"),
    inkSec: pick("--wb-ink-sec", "rgb(82, 82, 91)"),
    accent: pick("--wb-accent", "rgb(37, 99, 235)"),
    accentSoft: pick("--wb-accent-soft", "rgba(37, 99, 235, 0.1)"),
    success: pick("--wb-success", "rgb(22, 163, 74)"),
    warning: pick("--wb-warning", "rgb(217, 119, 6)"),
  };
}

function svgEl(tag, attrs = {}) {
  const el = document.createElementNS(SVG_NS, tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v !== undefined && v !== null) el.setAttribute(k, String(v));
  }
  return el;
}

const rpc = new HostRPCClient();
const state = {
  mode: "excalidraw",
  tool: "select",
  spTool: "select",
  roughness: 1,
  zoom: 1,
  panX: 0,
  panY: 0,
  spaceHeld: false,
  selectedId: null,
  connectFromId: null,
  exDoc: createDemoExcalidraw(),
  spBoard: createDemoSpatial(),
  undoStack: [],
  redoStack: [],
  drag: null,
  seq: 1,
};

const dom = {
  stage: document.getElementById("wb-stage"),
  svg: document.getElementById("wb-svg"),
  spLayer: document.getElementById("wb-spatial-layer"),
  tbEx: document.getElementById("toolbar-excalidraw"),
  tbSp: document.getElementById("toolbar-spatial"),
  btnStyle: document.getElementById("btn-style-toggle"),
  btnMermaid: document.getElementById("btn-mermaid-open"),
  btnAddSp: document.getElementById("btn-add-spatial"),
  btnTheme: document.getElementById("btn-theme-toggle"),
  btnZoomReset: document.getElementById("btn-zoom-reset"),
  connBadge: document.getElementById("wb-conn-badge"),
  toast: document.getElementById("wb-toast"),
  status: document.getElementById("wb-status-text"),
  counts: document.getElementById("wb-counts-text"),
  dlgMermaid: document.getElementById("dlg-mermaid"),
  inputMermaid: document.getElementById("input-mermaid"),
  dlgSpatial: document.getElementById("dlg-spatial"),
};

let toastTimer = null;
function showToast(msg) {
  dom.toast.textContent = msg;
  dom.toast.classList.remove("is-hidden");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => dom.toast.classList.add("is-hidden"), 2600);
}

function nextId(prefix) {
  state.seq += 1;
  return `${prefix}_${Date.now().toString(36)}_${state.seq}`;
}

function pushUndo() {
  state.undoStack.push(JSON.stringify(state.exDoc));
  if (state.undoStack.length > 40) state.undoStack.shift();
  state.redoStack = [];
}

function screenToWorld(clientX, clientY) {
  const rect = dom.stage.getBoundingClientRect();
  return {
    x: (clientX - rect.left - state.panX) / state.zoom,
    y: (clientY - rect.top - state.panY) / state.zoom,
  };
}

function setMode(mode) {
  state.mode = mode;
  state.selectedId = null;
  state.connectFromId = null;
  document.querySelectorAll(".wb-seg-btn").forEach((b) => {
    const active = b.dataset.mode === mode;
    b.classList.toggle("is-active", active);
    b.setAttribute("aria-selected", active ? "true" : "false");
  });
  const isEx = mode === "excalidraw";
  dom.tbEx.classList.toggle("is-hidden", !isEx);
  dom.tbSp.classList.toggle("is-hidden", isEx);
  dom.btnStyle.classList.toggle("is-hidden", !isEx);
  dom.btnMermaid.classList.toggle("is-hidden", !isEx);
  dom.btnAddSp.classList.toggle("is-hidden", isEx);
  dom.spLayer.classList.toggle("is-hidden", isEx);
  render();
}

function render() {
  dom.btnZoomReset.textContent = `${Math.round(state.zoom * 100)}%`;
  if (state.mode === "excalidraw") {
    renderExcalidraw();
  } else {
    renderSpatial();
  }
}

function renderExcalidraw() {
  const pal = themeColors();
  const root = dom.svg;
  root.replaceChildren();

  const defs = svgEl("defs");
  const marker = svgEl("marker", {
    id: "ui-arrow",
    viewBox: "0 0 10 10",
    refX: 9,
    refY: 5,
    markerWidth: 7,
    markerHeight: 7,
    orient: "auto-start-reverse",
  });
  marker.appendChild(svgEl("path", { d: "M 0 1.5 L 10 5 L 0 8.5 z", fill: pal.inkSec }));
  defs.appendChild(marker);
  root.appendChild(defs);

  const vp = svgEl("g", { transform: `translate(${state.panX} ${state.panY}) scale(${state.zoom})` });
  root.appendChild(vp);

  const elements = (state.exDoc.elements || []).filter((e) => !e.isDeleted);
  const byId = new Map(elements.map((e) => [e.id, e]));

  const drawOrder = [
    ...elements.filter((e) => e.type === "frame"),
    ...elements.filter((e) => e.type !== "frame" && e.type !== "text"),
    ...elements.filter((e) => e.type === "text"),
  ];

  for (const el of drawOrder) {
    const g = svgEl("g", { "data-el-id": el.id });
    const isSel = el.id === state.selectedId;
    const stroke = isSel ? pal.accent : pal.ink;
    const sw = el.strokeWidth || 2;
    const dash = el.strokeStyle === "dashed" ? "8 5" : undefined;

    if (el.type === "frame") {
      g.appendChild(svgEl("rect", {
        x: el.x, y: el.y, width: Math.max(20, el.width), height: Math.max(20, el.height),
        rx: 10, fill: pal.subtle, "fill-opacity": 0.6, stroke: isSel ? pal.accent : pal.border,
        "stroke-width": 1.5, "stroke-dasharray": "6 4",
      }));
      const lbl = svgEl("text", {
        x: el.x + 12, y: el.y + 20, "font-family": FONT_STACK, "font-size": 12, "font-weight": 600, fill: pal.inkSec,
      });
      lbl.textContent = el.name || el.id;
      g.appendChild(lbl);
    } else if (el.type === "rectangle") {
      const rx = el.roundness && el.roundness.type ? 10 : 2;
      g.appendChild(svgEl("rect", {
        x: el.x, y: el.y, width: Math.max(4, el.width), height: Math.max(4, el.height),
        rx, fill: pal.surface, stroke, "stroke-width": sw, "stroke-dasharray": dash,
      }));
      if (state.roughness > 0) {
        g.appendChild(svgEl("rect", {
          x: el.x + 1.4, y: el.y - 1.2, width: Math.max(4, el.width), height: Math.max(4, el.height),
          rx, fill: "none", stroke, "stroke-width": Math.max(1, sw * 0.6), opacity: 0.45,
        }));
      }
    } else if (el.type === "diamond") {
      const cx = el.x + el.width / 2;
      const cy = el.y + el.height / 2;
      const pts = `${cx},${el.y} ${el.x + el.width},${cy} ${cx},${el.y + el.height} ${el.x},${cy}`;
      g.appendChild(svgEl("polygon", {
        points: pts, fill: pal.surface, stroke, "stroke-width": sw, "stroke-linejoin": "round",
      }));
    } else if (el.type === "ellipse") {
      g.appendChild(svgEl("ellipse", {
        cx: el.x + el.width / 2, cy: el.y + el.height / 2,
        rx: Math.max(2, Math.abs(el.width) / 2), ry: Math.max(2, Math.abs(el.height) / 2),
        fill: pal.surface, stroke, "stroke-width": sw,
      }));
    } else if (el.type === "arrow" || el.type === "line") {
      const pts = (el.points && el.points.length >= 2) ? el.points : [[0, 0], [el.width, el.height]];
      const pStr = pts.map((p) => `${el.x + p[0]},${el.y + p[1]}`).join(" ");
      g.appendChild(svgEl("polyline", {
        points: pStr, fill: "none", stroke: isSel ? pal.accent : pal.inkSec, "stroke-width": sw,
        "stroke-dasharray": dash, "stroke-linecap": "round",
        "marker-end": el.type === "arrow" ? "url(#ui-arrow)" : undefined,
      }));
    } else if (el.type === "freedraw" && el.points && el.points.length > 0) {
      const d = el.points.map((p, i) => `${i === 0 ? "M" : "L"} ${el.x + p[0]} ${el.y + p[1]}`).join(" ");
      g.appendChild(svgEl("path", {
        d, fill: "none", stroke, "stroke-width": sw, "stroke-linecap": "round", "stroke-linejoin": "round",
      }));
    } else if (el.type === "text") {
      const lines = String(el.text || "").split("\n");
      const fs = Math.max(12, el.fontSize || 14);
      let tx = el.x;
      let ty = el.y + fs;
      let anchor = "start";
      const parent = el.containerId ? byId.get(el.containerId) : null;
      if (parent && parent.type !== "arrow" && parent.type !== "line") {
        anchor = "middle";
        tx = parent.x + parent.width / 2;
        ty = parent.y + (parent.height - lines.length * fs * 1.3) / 2 + fs * 0.9;
      } else if (el.textAlign === "center") {
        anchor = "middle";
        tx = el.x + (el.width || 0) / 2;
        ty = el.y + (el.height || fs) / 2 + fs * 0.35;
      }
      const t = svgEl("text", {
        x: tx, y: ty, "text-anchor": anchor, "font-family": FONT_STACK, "font-size": fs, fill: pal.ink,
      });
      lines.forEach((ln, idx) => {
        const sp = svgEl("tspan", { x: tx, dy: idx === 0 ? 0 : fs * 1.3 });
        sp.textContent = ln;
        t.appendChild(sp);
      });
      g.appendChild(t);
    }

    if (el.link && el.link.startsWith("fdb://")) {
      const badge = svgEl("text", {
        x: el.x + Math.max(20, el.width) - 6, y: el.y + 14, "text-anchor": "end",
        "font-family": FONT_STACK, "font-size": 12, fill: pal.accent,
      });
      badge.textContent = "fdb://";
      g.appendChild(badge);
    }

    vp.appendChild(g);
  }

  dom.counts.textContent = `${elements.length} 图元 · ${state.roughness > 0 ? "手绘感" : "矢量风"}`;
}

function renderSpatial() {
  const pal = themeColors();
  const b = state.spBoard;

  // Render SVG edges underneath cards.
  const root = dom.svg;
  root.replaceChildren();
  const defs = svgEl("defs");
  const marker = svgEl("marker", {
    id: "sp-ui-arrow", viewBox: "0 0 10 10", refX: 9, refY: 5, markerWidth: 7, markerHeight: 7, orient: "auto-start-reverse",
  });
  marker.appendChild(svgEl("path", { d: "M 0 1.5 L 10 5 L 0 8.5 z", fill: pal.inkSec }));
  defs.appendChild(marker);
  root.appendChild(defs);

  const vp = svgEl("g", { transform: `translate(${state.panX} ${state.panY}) scale(${state.zoom})` });
  root.appendChild(vp);

  const nodeMap = new Map(b.nodes.map((n) => [n.id, n]));
  for (const e of b.edges) {
    const f = nodeMap.get(e.from);
    const t = nodeMap.get(e.to);
    if (!f || !t) continue;
    let sx = f.x + f.w;
    const sy = f.y + f.h / 2;
    let ex = t.x;
    const ey = t.y + t.h / 2;
    if (t.x + t.w < f.x) {
      sx = f.x;
      ex = t.x + t.w;
    }
    const ctrl = Math.max(44, Math.abs(ex - sx) * 0.45);
    const c1 = ex >= sx ? sx + ctrl : sx - ctrl;
    const c2 = ex >= sx ? ex - ctrl : ex + ctrl;
    vp.appendChild(svgEl("path", {
      d: `M ${sx} ${sy} C ${c1} ${sy}, ${c2} ${ey}, ${ex} ${ey}`,
      fill: "none",
      stroke: pal.inkSec,
      "stroke-width": e.style === "thick" ? 3 : 1.8,
      "stroke-dasharray": e.style === "dashed" ? "6 4" : undefined,
      "marker-end": e.arrow_end ? "url(#sp-ui-arrow)" : undefined,
    }));
    if (e.label) {
      const mx = (sx + ex) / 2;
      const my = (sy + ey) / 2;
      const txt = svgEl("text", {
        x: mx, y: my - 6, "text-anchor": "middle", "font-family": FONT_STACK, "font-size": 12, fill: pal.inkSec,
      });
      txt.textContent = e.label;
      vp.appendChild(txt);
    }
  }

  // Render DOM frames and cards via pure DOM APIs.
  dom.spLayer.style.transform = `translate(${state.panX}px, ${state.panY}px) scale(${state.zoom})`;
  dom.spLayer.replaceChildren();

  for (const fr of b.frames) {
    const box = document.createElement("div");
    box.className = "wb-sp-frame";
    box.dataset.frameId = fr.id;
    box.style.left = `${fr.x}px`;
    box.style.top = `${fr.y}px`;
    box.style.width = `${fr.w}px`;
    box.style.height = `${fr.h}px`;

    const head = document.createElement("div");
    head.className = "wb-sp-frame-head";
    const tSpan = document.createElement("span");
    tSpan.textContent = fr.title;
    const aSpan = document.createElement("span");
    aSpan.className = "wb-sp-anchor";
    aSpan.textContent = `#frame:${fr.id}`;
    head.append(tSpan, aSpan);
    box.appendChild(head);

    box.addEventListener("pointerdown", (ev) => onSpatialPointerDown(ev, "frame", fr));
    dom.spLayer.appendChild(box);
  }

  for (const nd of b.nodes) {
    const card = document.createElement("div");
    card.className = "wb-sp-card";
    if (nd.id === state.selectedId || nd.id === state.connectFromId) card.classList.add("is-selected");
    card.dataset.nodeId = nd.id;
    card.style.left = `${nd.x}px`;
    card.style.top = `${nd.y}px`;
    card.style.width = `${nd.w}px`;
    card.style.height = `${nd.h}px`;

    const top = document.createElement("div");
    top.className = "wb-sp-card-top";
    const kindBadge = document.createElement("span");
    kindBadge.className = `wb-sp-kind kind-${nd.kind}`;
    kindBadge.textContent = kindLabel(nd.kind);
    top.appendChild(kindBadge);

    const title = document.createElement("div");
    title.className = "wb-sp-title";
    title.textContent = nd.title;
    top.appendChild(title);
    card.appendChild(top);

    if (nd.content) {
      const body = document.createElement("div");
      body.className = "wb-sp-body";
      body.textContent = nd.content;
      card.appendChild(body);
    }

    if (nd.target_uri) {
      const row = document.createElement("div");
      row.className = "wb-sp-uri-row";
      const uriEl = document.createElement("span");
      uriEl.className = "wb-sp-uri";
      uriEl.textContent = nd.target_uri;
      const openBtn = document.createElement("button");
      openBtn.type = "button";
      openBtn.className = "wb-sp-open";
      openBtn.textContent = "打开";
      openBtn.addEventListener("click", (ev) => {
        ev.stopPropagation();
        openFDBResource(nd.target_uri, nd.title);
      });
      row.append(uriEl, openBtn);
      card.appendChild(row);
    }

    card.addEventListener("pointerdown", (ev) => onSpatialPointerDown(ev, "node", nd));
    card.addEventListener("dblclick", () => {
      if (nd.target_uri) openFDBResource(nd.target_uri, nd.title);
    });
    dom.spLayer.appendChild(card);
  }

  dom.counts.textContent = `${b.frames.length} 分组 · ${b.nodes.length} 节点 · ${b.edges.length} 连线`;
}

function kindLabel(k) {
  switch (k) {
    case "doc_ref": return "文档";
    case "table_ref": return "多维表";
    case "slide_ref": return "演示";
    case "entity": return "本体";
    default: return "便签";
  }
}

async function openFDBResource(uri, title) {
  if (rpc.isConnected()) {
    try {
      await rpc.openResourceDrawer(uri, title || uri);
      showToast(`已唤起宿主抽屉: ${title || uri}`);
      return;
    } catch (err) {
      showToast(`打开失败: ${err.message}`);
      return;
    }
  }
  showToast(`独立预览模式 · 目标资源: ${uri}`);
}

function onSpatialPointerDown(ev, kind, item) {
  if (ev.target && ev.target.tagName === "BUTTON") return;
  ev.stopPropagation();
  if (state.spTool === "pan" || state.spaceHeld) {
    state.drag = { type: "pan", startX: ev.clientX, startY: ev.clientY, origPanX: state.panX, origPanY: state.panY };
    return;
  }
  if (state.spTool === "connect" && kind === "node") {
    if (!state.connectFromId) {
      state.connectFromId = item.id;
      showToast(`已选起点「${item.title}」，再点击目标卡片完成连线`);
      renderSpatial();
    } else if (state.connectFromId !== item.id) {
      state.spBoard.edges.push({
        id: nextId("edge"),
        from: state.connectFromId,
        to: item.id,
        label: "关联",
        style: "solid",
        arrow_end: true,
      });
      state.connectFromId = null;
      showToast("已创建卡片连线");
      renderSpatial();
    } else {
      state.connectFromId = null;
      renderSpatial();
    }
    return;
  }

  state.selectedId = item.id;
  const pt = screenToWorld(ev.clientX, ev.clientY);
  const childNodes = kind === "frame"
    ? state.spBoard.nodes.filter((n) => n.frame_id === item.id).map((n) => ({ node: n, ox: n.x, oy: n.y }))
    : [];
  state.drag = {
    type: "sp-move",
    item,
    startX: pt.x,
    startY: pt.y,
    origX: item.x,
    origY: item.y,
    childNodes,
  };
  renderSpatial();
}

// Stage pointer interactions (pan, Excalidraw draw/select/move).
dom.stage.addEventListener("pointerdown", (ev) => {
  const pt = screenToWorld(ev.clientX, ev.clientY);
  const isPan = state.spaceHeld || ev.button === 1 ||
    (state.mode === "excalidraw" && state.tool === "pan") ||
    (state.mode === "spatial" && state.spTool === "pan");
  if (isPan) {
    state.drag = { type: "pan", startX: ev.clientX, startY: ev.clientY, origPanX: state.panX, origPanY: state.panY };
    return;
  }
  if (state.mode !== "excalidraw") {
    state.selectedId = null;
    state.connectFromId = null;
    renderSpatial();
    return;
  }

  if (state.tool === "select") {
    const hitEl = findExElementAt(pt.x, pt.y);
    state.selectedId = hitEl ? hitEl.id : null;
    if (hitEl) {
      pushUndo();
      const boundTexts = state.exDoc.elements
        .filter((e) => e.containerId === hitEl.id)
        .map((e) => ({ el: e, ox: e.x, oy: e.y }));
      state.drag = {
        type: "ex-move",
        el: hitEl,
        startX: pt.x,
        startY: pt.y,
        origX: hitEl.x,
        origY: hitEl.y,
        boundTexts,
      };
    }
    renderExcalidraw();
    return;
  }

  if (state.tool === "text") {
    const txt = window.prompt("输入文本内容:", "新建标注");
    if (txt && txt.trim()) {
      pushUndo();
      const id = nextId("txt");
      state.exDoc.elements.push({
        id, type: "text", x: Math.round(pt.x), y: Math.round(pt.y),
        width: Math.max(80, txt.length * 14), height: 26, angle: 0,
        strokeWidth: 2, strokeStyle: "solid", roughness: 0, opacity: 100,
        text: txt.trim(), originalText: txt.trim(), fontSize: 15, textAlign: "left",
      });
      state.selectedId = id;
      renderExcalidraw();
    }
    return;
  }

  pushUndo();
  const id = nextId(state.tool);
  const el = {
    id,
    type: state.tool,
    x: Math.round(pt.x),
    y: Math.round(pt.y),
    width: 1,
    height: 1,
    angle: 0,
    strokeWidth: 2,
    strokeStyle: state.tool === "frame" ? "dashed" : "solid",
    roughness: state.tool === "frame" ? 0 : state.roughness,
    opacity: 100,
    name: state.tool === "frame" ? "新建分组" : undefined,
    points: (state.tool === "arrow" || state.tool === "line" || state.tool === "freedraw") ? [[0, 0]] : undefined,
    endArrowhead: state.tool === "arrow" ? "arrow" : undefined,
  };
  state.exDoc.elements.push(el);
  state.selectedId = id;
  state.drag = { type: "ex-draw", el, startX: pt.x, startY: pt.y };
  renderExcalidraw();
});

window.addEventListener("pointermove", (ev) => {
  if (!state.drag) return;
  const d = state.drag;
  if (d.type === "pan") {
    state.panX = d.origPanX + (ev.clientX - d.startX);
    state.panY = d.origPanY + (ev.clientY - d.startY);
    render();
    return;
  }
  const pt = screenToWorld(ev.clientX, ev.clientY);
  if (d.type === "sp-move") {
    const dx = Math.round(pt.x - d.startX);
    const dy = Math.round(pt.y - d.startY);
    d.item.x = d.origX + dx;
    d.item.y = d.origY + dy;
    for (const c of d.childNodes) {
      c.node.x = c.ox + dx;
      c.node.y = c.oy + dy;
    }
    renderSpatial();
    return;
  }
  if (d.type === "ex-move") {
    const dx = Math.round(pt.x - d.startX);
    const dy = Math.round(pt.y - d.startY);
    d.el.x = d.origX + dx;
    d.el.y = d.origY + dy;
    for (const bt of d.boundTexts) {
      bt.el.x = bt.ox + dx;
      bt.el.y = bt.oy + dy;
    }
    renderExcalidraw();
    return;
  }
  if (d.type === "ex-draw") {
    const dx = Math.round(pt.x - d.startX);
    const dy = Math.round(pt.y - d.startY);
    if (d.el.type === "freedraw") {
      d.el.points.push([dx, dy]);
      d.el.width = Math.max(d.el.width, Math.abs(dx));
      d.el.height = Math.max(d.el.height, Math.abs(dy));
    } else if (d.el.type === "arrow" || d.el.type === "line") {
      d.el.points = [[0, 0], [dx, dy]];
      d.el.width = Math.abs(dx);
      d.el.height = Math.abs(dy);
    } else {
      d.el.x = Math.round(Math.min(d.startX, pt.x));
      d.el.y = Math.round(Math.min(d.startY, pt.y));
      d.el.width = Math.max(8, Math.abs(dx));
      d.el.height = Math.max(8, Math.abs(dy));
    }
    renderExcalidraw();
  }
});

window.addEventListener("pointerup", () => {
  state.drag = null;
});

dom.stage.addEventListener("dblclick", (ev) => {
  if (state.mode !== "excalidraw") return;
  const pt = screenToWorld(ev.clientX, ev.clientY);
  const hit = findExElementAt(pt.x, pt.y);
  if (!hit) return;
  if (hit.link && hit.link.startsWith("fdb://")) {
    openFDBResource(hit.link, hit.name || hit.text || hit.id);
    return;
  }
  if (hit.type === "text") {
    const next = window.prompt("编辑文本:", hit.text || "");
    if (next !== null) {
      pushUndo();
      hit.text = next;
      hit.originalText = next;
      renderExcalidraw();
    }
  }
});

dom.stage.addEventListener("wheel", (ev) => {
  ev.preventDefault();
  const delta = ev.deltaY < 0 ? 1.1 : 0.9;
  state.zoom = Math.max(0.25, Math.min(3.5, state.zoom * delta));
  render();
}, { passive: false });

window.addEventListener("keydown", (ev) => {
  if (ev.code === "Space" && document.activeElement === dom.stage) {
    state.spaceHeld = true;
  }
});
window.addEventListener("keyup", (ev) => {
  if (ev.code === "Space") state.spaceHeld = false;
});

function findExElementAt(wx, wy) {
  const els = state.exDoc.elements || [];
  for (let i = els.length - 1; i >= 0; i -= 1) {
    const e = els[i];
    if (e.isDeleted) continue;
    const w = Math.max(16, e.width || 16);
    const h = Math.max(16, e.height || 16);
    if (wx >= e.x - 6 && wx <= e.x + w + 6 && wy >= e.y - 6 && wy <= e.y + h + 6) {
      return e;
    }
  }
  return null;
}

// Lightweight client-side Mermaid flowchart parser for 100% offline standalone mode.
function clientMermaidToExcalidraw(src, roughness) {
  const lines = String(src || "").replace(/\r\n/g, "\n").split("\n");
  let dir = "TD";
  const nodes = new Map();
  const nodeOrder = [];
  const edges = [];
  const subgraphs = new Map();
  const subOrder = [];
  const stack = [];

  const ensureNode = (raw, subId) => {
    const tok = raw.trim();
    if (!tok) return null;
    const m = tok.match(/^([A-Za-z0-9_-]+)\s*(\(\(|\(\[|\[|\(|\{)?([\s\S]*?)(\)\)|\]\)|\]|\)|\})?$/);
    const id = m ? m[1] : tok.replace(/[^A-Za-z0-9_-]/g, "");
    if (!id) return null;
    const open = (m && m[2]) || "";
    let label = (m && m[3]) ? m[3].trim().replace(/^["']|["']$/g, "").replace(/<br\s*\/?>/gi, "\n") : "";
    let shape = "rectangle";
    if (open === "{") shape = "diamond";
    else if (open === "((") shape = "ellipse";
    else if (open === "(" || open === "([") shape = "round";

    if (!nodes.has(id)) {
      nodes.set(id, { id, label: label || id, shape, subId, layer: 0, x: 0, y: 0, w: 150, h: 56 });
      nodeOrder.push(id);
    } else if (label) {
      const n = nodes.get(id);
      n.label = label;
      n.shape = shape;
    }
    if (subId && subgraphs.has(subId)) {
      const sg = subgraphs.get(subId);
      if (!sg.members.includes(id)) sg.members.push(id);
    }
    return id;
  };

  for (const raw of lines) {
    const line = raw.replace(/%%.*$/, "").trim();
    if (!line) continue;
    const low = line.toLowerCase();
    if (low.startsWith("flowchart") || low.startsWith("graph")) {
      const parts = line.split(/\s+/);
      if (parts[1]) dir = parts[1].toUpperCase();
      continue;
    }
    if (low.startsWith("subgraph")) {
      const rest = line.slice(8).trim();
      const sm = rest.match(/^([A-Za-z0-9_-]+)\s*\[(.+)\]$/);
      const sid = sm ? sm[1] : `sg_${subOrder.length + 1}`;
      const title = (sm ? sm[2] : rest || sid).replace(/^["']|["']$/g, "");
      if (!subgraphs.has(sid)) {
        subgraphs.set(sid, { id: sid, title, members: [] });
        subOrder.push(sid);
      }
      stack.push(sid);
      continue;
    }
    if (low === "end") {
      stack.pop();
      continue;
    }
    const curSub = stack.length ? stack[stack.length - 1] : "";
    const edgeRe = /^(.+?)\s*(-->|-\.->|==>|---)\s*(?:\|([^|]+)\|)?\s*(.+)$/;
    const em = line.match(edgeRe);
    if (em) {
      const from = ensureNode(em[1], curSub);
      const to = ensureNode(em[4], curSub);
      if (from && to) {
        edges.push({
          from,
          to,
          label: (em[3] || "").trim(),
          style: em[2] === "-.->" ? "dashed" : em[2] === "==>" ? "thick" : "solid",
          arrow: em[2] !== "---",
        });
      }
    } else {
      ensureNode(line, curSub);
    }
  }

  // Topological layer assignment (cycle-safe bounded relax).
  for (let pass = 0; pass < nodeOrder.length; pass += 1) {
    let changed = false;
    for (const e of edges) {
      const f = nodes.get(e.from);
      const t = nodes.get(e.to);
      if (f && t && t.layer <= f.layer && f.layer < nodeOrder.length) {
        t.layer = f.layer + 1;
        changed = true;
      }
    }
    if (!changed) break;
  }

  const layers = [];
  for (const id of nodeOrder) {
    const n = nodes.get(id);
    if (!layers[n.layer]) layers[n.layer] = [];
    layers[n.layer].push(n);
  }
  const isLR = dir === "LR" || dir === "RL";
  layers.forEach((arr, li) => {
    if (!arr) return;
    arr.forEach((n, idx) => {
      n.w = Math.max(132, Math.min(240, n.label.length * 12 + 44));
      n.h = n.shape === "diamond" ? 84 : 58;
      if (isLR) {
        n.x = 70 + li * 235;
        n.y = 80 + idx * 116;
      } else {
        n.x = 80 + idx * 210;
        n.y = 70 + li * 136;
      }
    });
  });

  const elements = [];
  for (const sid of subOrder) {
    const sg = subgraphs.get(sid);
    const mems = sg.members.map((id) => nodes.get(id)).filter(Boolean);
    if (!mems.length) continue;
    const minX = Math.min(...mems.map((n) => n.x)) - 24;
    const minY = Math.min(...mems.map((n) => n.y)) - 38;
    const maxX = Math.max(...mems.map((n) => n.x + n.w)) + 24;
    const maxY = Math.max(...mems.map((n) => n.y + n.h)) + 24;
    elements.push({
      id: `frm_${sid}`, type: "frame", name: sg.title, x: minX, y: minY,
      width: maxX - minX, height: maxY - minY, strokeWidth: 1.5, strokeStyle: "dashed", roughness: 0, opacity: 100,
    });
  }
  for (const id of nodeOrder) {
    const n = nodes.get(id);
    const exType = n.shape === "round" ? "rectangle" : n.shape;
    elements.push({
      id: `node_${id}`, type: exType, x: n.x, y: n.y, width: n.w, height: n.h,
      strokeWidth: 2, strokeStyle: "solid", roughness, opacity: 100,
      roundness: n.shape === "round" ? { type: 3 } : undefined,
      frameId: n.subId ? `frm_${n.subId}` : undefined,
    });
    elements.push({
      id: `txt_${id}`, type: "text", x: n.x + 8, y: n.y + n.h / 2 - 10, width: n.w - 16, height: 22,
      text: n.label, originalText: n.label, fontSize: 14, textAlign: "center", containerId: `node_${id}`, roughness: 0, opacity: 100,
    });
  }
  edges.forEach((e, i) => {
    const f = nodes.get(e.from);
    const t = nodes.get(e.to);
    if (!f || !t) return;
    const sx = isLR ? f.x + f.w : f.x + f.w / 2;
    const sy = isLR ? f.y + f.h / 2 : f.y + f.h;
    const ex = isLR ? t.x : t.x + t.w / 2;
    const ey = isLR ? t.y + t.h / 2 : t.y;
    const dx = ex - sx;
    const dy = ey - sy;
    elements.push({
      id: `edge_${i + 1}`, type: e.arrow ? "arrow" : "line", x: sx, y: sy,
      width: Math.abs(dx), height: Math.abs(dy), points: [[0, 0], [dx, dy]],
      strokeWidth: e.style === "thick" ? 3 : 2, strokeStyle: e.style === "dashed" ? "dashed" : "solid",
      roughness, opacity: 100, endArrowhead: e.arrow ? "arrow" : undefined,
    });
    if (e.label) {
      elements.push({
        id: `elbl_${i + 1}`, type: "text", x: sx + dx / 2 - 44, y: sy + dy / 2 - 16,
        width: 88, height: 20, text: e.label, originalText: e.label, fontSize: 12, textAlign: "center", roughness: 0, opacity: 100,
      });
    }
  });
  return { type: "excalidraw", version: 2, source: "fdbase-ext-whiteboard", elements };
}

function downloadBlob(filename, content, mime) {
  const blob = new Blob([content], { type: mime });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

async function exportSVG() {
  if (rpc.isConnected()) {
    try {
      const payload = state.mode === "excalidraw" ? state.exDoc : state.spBoard;
      const res = await rpc.api("POST", "/export-svg", { body: { board: payload } });
      if (res && res.svg) {
        downloadBlob(`whiteboard-${state.mode}.svg`, res.svg, "image/svg+xml;charset=utf-8");
        showToast("已通过服务端导出安全矢量 SVG");
        return;
      }
    } catch (err) {
      showToast(`服务端导出回退本地: ${err.message}`);
    }
  }
  const clone = dom.svg.cloneNode(true);
  clone.setAttribute("xmlns", SVG_NS);
  clone.setAttribute("width", "1100");
  clone.setAttribute("height", "680");
  const xml = new XMLSerializer().serializeToString(clone);
  downloadBlob(`whiteboard-${state.mode}.svg`, xml, "image/svg+xml;charset=utf-8");
  showToast("已导出矢量 .svg 快照");
}

function exportJSON() {
  if (state.mode === "excalidraw") {
    downloadBlob("sketch.excalidraw", JSON.stringify(state.exDoc, null, 2), "application/json");
    showToast("已导出 .excalidraw 文件");
  } else {
    downloadBlob("canvas.fdbboard.json", JSON.stringify(state.spBoard, null, 2), "application/json");
    showToast("已导出 .fdbboard.json 文件");
  }
}

// Bind UI controls.
document.querySelectorAll(".wb-seg-btn").forEach((btn) => {
  btn.addEventListener("click", () => setMode(btn.dataset.mode));
});
document.querySelectorAll("[data-tool]").forEach((btn) => {
  btn.addEventListener("click", () => {
    state.tool = btn.dataset.tool;
    document.querySelectorAll("[data-tool]").forEach((b) => b.classList.toggle("is-active", b === btn));
  });
});
document.querySelectorAll("[data-sp-tool]").forEach((btn) => {
  btn.addEventListener("click", () => {
    state.spTool = btn.dataset.spTool;
    state.connectFromId = null;
    document.querySelectorAll("[data-sp-tool]").forEach((b) => b.classList.toggle("is-active", b === btn));
  });
});
document.querySelectorAll("[data-close]").forEach((btn) => {
  btn.addEventListener("click", () => document.getElementById(btn.dataset.close).close());
});

dom.btnStyle.addEventListener("click", () => {
  state.roughness = state.roughness > 0 ? 0 : 1;
  dom.btnStyle.textContent = state.roughness > 0 ? "风格: 手绘感" : "风格: 矢量风";
  for (const el of state.exDoc.elements || []) {
    if (el.type !== "frame" && el.type !== "text") el.roughness = state.roughness;
  }
  renderExcalidraw();
});

document.getElementById("btn-undo").addEventListener("click", () => {
  if (!state.undoStack.length) return;
  state.redoStack.push(JSON.stringify(state.exDoc));
  state.exDoc = JSON.parse(state.undoStack.pop());
  renderExcalidraw();
});
document.getElementById("btn-redo").addEventListener("click", () => {
  if (!state.redoStack.length) return;
  state.undoStack.push(JSON.stringify(state.exDoc));
  state.exDoc = JSON.parse(state.redoStack.pop());
  renderExcalidraw();
});
document.getElementById("btn-clear").addEventListener("click", () => {
  pushUndo();
  state.exDoc = { type: "excalidraw", version: 2, source: "fdbase-ext-whiteboard", elements: [] };
  state.selectedId = null;
  renderExcalidraw();
});
document.getElementById("btn-sp-reset").addEventListener("click", () => {
  state.spBoard = createDemoSpatial();
  state.panX = 0;
  state.panY = 0;
  state.zoom = 1;
  renderSpatial();
  showToast("已恢复空间画布示例");
});

document.getElementById("btn-zoom-in").addEventListener("click", () => {
  state.zoom = Math.min(3.5, state.zoom * 1.15);
  render();
});
document.getElementById("btn-zoom-out").addEventListener("click", () => {
  state.zoom = Math.max(0.25, state.zoom / 1.15);
  render();
});
dom.btnZoomReset.addEventListener("click", () => {
  state.zoom = 1;
  state.panX = 0;
  state.panY = 0;
  render();
});

dom.btnMermaid.addEventListener("click", () => {
  if (!dom.inputMermaid.value.trim()) dom.inputMermaid.value = SAMPLE_MERMAID;
  dom.dlgMermaid.showModal();
});
document.getElementById("form-mermaid").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const src = dom.inputMermaid.value.trim();
  if (!src) return;
  pushUndo();
  if (rpc.isConnected()) {
    try {
      const res = await rpc.api("POST", "/from-mermaid", { body: { mermaid: src, roughness: state.roughness } });
      if (res && res.excalidraw) {
        state.exDoc = res.excalidraw;
        dom.dlgMermaid.close();
        renderExcalidraw();
        showToast(`已生成 ${res.excalidraw.elements.length} 个可编辑图元`);
        return;
      }
    } catch (err) {
      showToast(`服务端转换失败，回退本地: ${err.message}`);
    }
  }
  state.exDoc = clientMermaidToExcalidraw(src, state.roughness);
  dom.dlgMermaid.close();
  renderExcalidraw();
  showToast(`已生成 ${state.exDoc.elements.length} 个可编辑图元`);
});

dom.btnAddSp.addEventListener("click", () => dom.dlgSpatial.showModal());
document.getElementById("form-spatial").addEventListener("submit", (ev) => {
  ev.preventDefault();
  const kind = document.getElementById("sp-kind").value;
  const title = document.getElementById("sp-title").value.trim();
  const content = document.getElementById("sp-content").value.trim();
  const uri = document.getElementById("sp-uri").value.trim();
  if (!title) return;
  if (kind === "frame") {
    state.spBoard.frames.push({
      id: nextId("frm"), title, x: 100 + state.spBoard.frames.length * 40, y: 80, w: 340, h: 260,
    });
  } else {
    if ((kind === "doc_ref" || kind === "table_ref" || kind === "slide_ref") && !uri.startsWith("fdb://")) {
      showToast("引用卡片必须填写以 fdb:// 开头的规范资源 URI");
      return;
    }
    state.spBoard.nodes.push({
      id: nextId("node"),
      kind,
      title,
      content,
      x: 120 + (state.spBoard.nodes.length % 3) * 48,
      y: 120 + (state.spBoard.nodes.length % 3) * 36,
      w: 292,
      h: 106,
      target_uri: uri || undefined,
    });
  }
  document.getElementById("form-spatial").reset();
  dom.dlgSpatial.close();
  renderSpatial();
  showToast("已添加到空间画布");
});

document.getElementById("btn-export-svg").addEventListener("click", exportSVG);
document.getElementById("btn-export-json").addEventListener("click", exportJSON);
dom.btnTheme.addEventListener("click", () => {
  const root = document.documentElement;
  const next = root.getAttribute("data-theme") === "dark" ? "light" : "dark";
  root.setAttribute("data-theme", next);
  dom.btnTheme.textContent = next === "dark" ? "深色" : "浅色";
  render();
});

// Bootstrap: attempt host MessageChannel handshake, fall back cleanly to offline standalone demos.
async function init() {
  render();
  try {
    await rpc.waitForPort(350);
    dom.connBadge.textContent = "已连接宿主";
    await rpc.syncTheme();
    rpc.themeListeners.push(() => render());
    const ctx = await rpc.getContext();
    if (ctx && typeof ctx.resourceUri === "string" && ctx.resourceUri.endsWith(".fdbboard.json")) {
      setMode("spatial");
    }
    render();
  } catch {
    dom.connBadge.textContent = "离线示例";
  }
}

init();
