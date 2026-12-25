import { HostRPCClient } from "./rpc.js";
import { resolveWhiteboardMountAdapter } from "./adapter.js";

const SVG_NS = "http://www.w3.org/2000/svg";
const FONT_STACK = '-apple-system, BlinkMacSystemFont, "PingFang SC", "Noto Sans SC", "Microsoft YaHei", "Segoe UI", sans-serif';
const GRID_STEP = 20;

const SAMPLE_MERMAID = `flowchart LR
  subgraph Host["L1 宿主底座"]
    Shell["SandboxedSlotIframe"]
    RPC["MessageChannel RPC"]
    Shell --> RPC
  end
  subgraph Sidecar["L2 ext-whiteboard"]
    Wire(("ext/wire v2"))
    Engine{双模画布引擎}
    SVG["矢量 SVG / PNG"]
    ToneIR["Mobile Tone IR"]
    RPC -->|api_proxy| Wire
    Wire --> Engine
    Engine --> SVG
    Engine -.->|mobile| ToneIR
  end`;

const QUICK_NODE_TEMPLATES = {
  note: { title: "空间便签", content: "记录关键决策、待办或会议纪要。" },
  doc_ref: { title: "关联文档卡片", content: "双击打开宿主文档抽屉进行阅读与批注。", uri: "fdb://product/vfs/file/docs/spec.fdbdoc.md#block:blk_01" },
  table_ref: { title: "关联多维表", content: "实时跟踪结构化记录与里程碑状态。", uri: "fdb://product/tables/view/tbl_milestones" },
  slide_ref: { title: "关联演示文稿", content: "引用汇报卡片与关键业务指标。", uri: "fdb://product/vfs/file/decks/review.fdbslides.json#card:card_01" },
  entity: { title: "本体实体节点", content: "关联知识图谱中的核心业务实体。", uri: "fdb://product/ontology/entity/ent_core_01" },
};

const SHORTCUT_TOOLS = {
  v: "select",
  h: "pan",
  r: "rectangle",
  d: "diamond",
  o: "ellipse",
  a: "arrow",
  l: "line",
  p: "freedraw",
  t: "text",
  f: "frame",
};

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
      { id: "frm_spec", title: "产品方案与真源", x: 180, y: 36, w: 340, h: 310, color_token: "accent" },
      { id: "frm_review", title: "评审汇报与交付", x: 580, y: 36, w: 340, h: 310, color_token: "success" },
    ],
    nodes: [
      {
        id: "node_doc_prd", kind: "doc_ref", title: "Q4 双模白板架构方案",
        content: "Excalidraw 自由草图 + XYFlow 空间画布双模架构，纯 Apache-2.0。",
        x: 204, y: 86, w: 292, h: 106, frame_id: "frm_spec",
        target_uri: "fdb://product/vfs/file/docs/whiteboard-prd.fdbdoc.md#block:blk_01",
      },
      {
        id: "node_tbl_ms", kind: "table_ref", title: "发布里程碑多维表",
        content: "P0 门禁：Mermaid 自动布局、安全 SVG/PNG 导出与 Tone IR。",
        x: 204, y: 214, w: 292, h: 106, frame_id: "frm_spec",
        target_uri: "fdb://product/tables/view/tbl_q4_milestones",
      },
      {
        id: "node_slide_deck", kind: "slide_ref", title: "Q4 经营评审 Deck",
        content: "AI-Native 声明式卡片流汇报，直接嵌入活数据。",
        x: 604, y: 86, w: 292, h: 106, frame_id: "frm_review",
        target_uri: "fdb://product/vfs/file/decks/q4-review.fdbslides.json#card:card_01",
      },
      {
        id: "node_ent_release", kind: "entity", title: "本体实体 · Release v2",
        content: "关联版本发布本体与上下游依赖对象，双击查看详情。",
        x: 604, y: 214, w: 292, h: 106, frame_id: "frm_review",
        target_uri: "fdb://product/ontology/entity/ent_release_v2",
      },
    ],
    edges: [
      { id: "edge_1", from: "node_doc_prd", to: "node_slide_deck", label: "提炼汇报", style: "solid", arrow_end: true },
      { id: "edge_2", from: "node_tbl_ms", to: "node_slide_deck", label: "进度数据", style: "dashed", arrow_end: true },
      { id: "edge_3", from: "node_doc_prd", to: "node_ent_release", label: "版本绑定", style: "solid", arrow_end: true },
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
    accentSoft: pick("--wb-accent-soft", "rgba(37, 99, 235, 0.14)"),
    success: pick("--wb-success", "rgb(22, 163, 74)"),
    warning: pick("--wb-warning", "rgb(217, 119, 6)"),
    ai: pick("--wb-ai", "rgb(124, 58, 237)"),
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
const mountAdapter = resolveWhiteboardMountAdapter();

const state = {
  mode: "excalidraw",
  tool: "select",
  spTool: "select",
  strokeWidth: 2,
  strokeStyle: "solid",
  fillOpacity: 100,
  roughness: 1,
  snapToGrid: true,
  zoom: 1,
  panX: 0,
  panY: 0,
  spaceHeld: false,
  selectedIds: new Set(),
  spSelectedId: null,
  connectFromId: null,
  marquee: null,
  liveLink: null,
  exDoc: createDemoExcalidraw(),
  spBoard: createDemoSpatial(),
  undoStack: [],
  redoStack: [],
  drag: null,
  minimapBox: null,
  seq: 1,
};

const dom = {
  stage: document.getElementById("wb-stage"),
  extMount: document.getElementById("wb-external-mount"),
  svg: document.getElementById("wb-svg"),
  spLayer: document.getElementById("wb-spatial-layer"),
  tbEx: document.getElementById("toolbar-excalidraw"),
  tbSp: document.getElementById("toolbar-spatial"),
  inspector: document.getElementById("wb-inspector"),
  inspCount: document.getElementById("wb-insp-sel-count"),
  rngFillOpacity: document.getElementById("rng-fill-opacity"),
  valFillOpacity: document.getElementById("val-fill-opacity"),
  rngRoughness: document.getElementById("rng-roughness"),
  valRoughness: document.getElementById("val-roughness"),
  quickPalette: document.getElementById("wb-quick-palette"),
  minimapWrap: document.getElementById("wb-minimap-wrap"),
  minimap: document.getElementById("wb-minimap"),
  minimapZoom: document.getElementById("wb-minimap-zoom"),
  btnSnap: document.getElementById("btn-snap-toggle"),
  btnMermaid: document.getElementById("btn-mermaid-open"),
  btnAddSp: document.getElementById("btn-add-spatial"),
  btnTheme: document.getElementById("btn-theme-toggle"),
  btnZoomReset: document.getElementById("btn-zoom-reset"),
  connBadge: document.getElementById("wb-conn-badge"),
  adapterBadge: document.getElementById("wb-adapter-badge"),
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

function snap(v) {
  return state.snapToGrid ? Math.round(v / GRID_STEP) * GRID_STEP : Math.round(v);
}

function pushUndo() {
  state.undoStack.push(JSON.stringify(state.exDoc));
  if (state.undoStack.length > 50) state.undoStack.shift();
  state.redoStack = [];
}

function screenToWorld(clientX, clientY) {
  const rect = dom.stage.getBoundingClientRect();
  return {
    x: (clientX - rect.left - state.panX) / state.zoom,
    y: (clientY - rect.top - state.panY) / state.zoom,
  };
}

function strokeDashFor(style) {
  if (style === "dashed") return "8 5";
  if (style === "dotted") return "2 5";
  return undefined;
}

function setExTool(toolName) {
  state.tool = toolName;
  document.querySelectorAll("[data-tool]").forEach((b) => b.classList.toggle("is-active", b.dataset.tool === toolName));
}

function setMode(mode) {
  state.mode = mode;
  state.selectedIds.clear();
  state.spSelectedId = null;
  state.connectFromId = null;
  state.marquee = null;
  state.liveLink = null;
  document.querySelectorAll(".wb-seg-btn").forEach((b) => {
    const active = b.dataset.mode === mode;
    b.classList.toggle("is-active", active);
    b.setAttribute("aria-selected", active ? "true" : "false");
  });
  const isEx = mode === "excalidraw";
  const externalActive = mountAdapter.kind !== "builtin-dual" && mountAdapter.supportsMode(mode);
  dom.extMount.classList.toggle("is-hidden", !externalActive);
  dom.svg.classList.toggle("is-hidden", externalActive);
  dom.tbEx.classList.toggle("is-hidden", !isEx);
  dom.tbSp.classList.toggle("is-hidden", isEx);
  dom.btnMermaid.classList.toggle("is-hidden", !isEx);
  dom.btnAddSp.classList.toggle("is-hidden", isEx);
  dom.inspector.classList.toggle("is-hidden", !isEx || externalActive);
  dom.quickPalette.classList.toggle("is-hidden", isEx || externalActive);
  dom.minimapWrap.classList.toggle("is-hidden", isEx || externalActive);
  dom.spLayer.classList.toggle("is-hidden", isEx || externalActive);
  mountAdapter.setMode(mode);
  syncInspector();
  render();
}

function syncStageGrid() {
  const step = Math.max(8, GRID_STEP * state.zoom);
  dom.stage.style.backgroundSize = `${step}px ${step}px`;
  dom.stage.style.backgroundPosition = `${state.panX}px ${state.panY}px`;
}

function syncInspector() {
  const selected = (state.exDoc.elements || []).filter((e) => !e.isDeleted && state.selectedIds.has(e.id));
  dom.inspCount.textContent = selected.length ? `已选 ${selected.length} 项` : "默认";
  const ref = selected[0] || null;
  const sw = ref ? (ref.strokeWidth || 2) : state.strokeWidth;
  const ss = ref ? (ref.strokeStyle || "solid") : state.strokeStyle;
  const fo = ref && typeof ref.fillOpacity === "number" ? ref.fillOpacity : state.fillOpacity;
  const rg = ref && typeof ref.roughness === "number" ? ref.roughness : state.roughness;

  document.querySelectorAll("[data-sw]").forEach((b) => b.classList.toggle("is-active", Number(b.dataset.sw) === sw));
  document.querySelectorAll("[data-ss]").forEach((b) => b.classList.toggle("is-active", b.dataset.ss === ss));
  dom.rngFillOpacity.value = String(fo);
  dom.valFillOpacity.textContent = `${fo}%`;
  dom.rngRoughness.value = String(rg);
  dom.valRoughness.textContent = String(rg);
}

function applyInspectorProp(key, val) {
  state[key] = val;
  const selected = (state.exDoc.elements || []).filter((e) => !e.isDeleted && state.selectedIds.has(e.id));
  if (selected.length) {
    pushUndo();
    for (const el of selected) {
      if (key === "roughness" && (el.type === "frame" || el.type === "text")) continue;
      el[key] = val;
    }
  }
  syncInspector();
  renderExcalidraw();
}

function render() {
  dom.btnZoomReset.textContent = `${Math.round(state.zoom * 100)}%`;
  dom.minimapZoom.textContent = `${Math.round(state.zoom * 100)}%`;
  syncStageGrid();
  if (state.mode === "excalidraw") renderExcalidraw();
  else renderSpatial();
}

function elementBounds(el) {
  if ((el.type === "arrow" || el.type === "line" || el.type === "freedraw") && Array.isArray(el.points) && el.points.length) {
    const xs = el.points.map((p) => el.x + p[0]);
    const ys = el.points.map((p) => el.y + p[1]);
    const minX = Math.min(...xs);
    const minY = Math.min(...ys);
    return { x: minX, y: minY, w: Math.max(12, Math.max(...xs) - minX), h: Math.max(12, Math.max(...ys) - minY) };
  }
  return { x: el.x, y: el.y, w: Math.max(16, el.width || 16), h: Math.max(16, el.height || 16) };
}

function renderExcalidraw() {
  const pal = themeColors();
  const root = dom.svg;
  root.replaceChildren();

  const defs = svgEl("defs");
  const marker = svgEl("marker", {
    id: "ui-arrow", viewBox: "0 0 10 10", refX: 9, refY: 5, markerWidth: 7, markerHeight: 7, orient: "auto-start-reverse",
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
    const isSel = state.selectedIds.has(el.id);
    const stroke = isSel ? pal.accent : pal.ink;
    const sw = el.strokeWidth || 2;
    const dash = strokeDashFor(el.strokeStyle);
    const fillOp = typeof el.fillOpacity === "number" ? el.fillOpacity / 100 : 1;
    const rough = typeof el.roughness === "number" ? el.roughness : state.roughness;

    if (el.type === "frame") {
      g.appendChild(svgEl("rect", {
        x: el.x, y: el.y, width: Math.max(20, el.width), height: Math.max(20, el.height),
        rx: 10, fill: pal.subtle, "fill-opacity": Math.min(0.8, fillOp * 0.65), stroke: isSel ? pal.accent : pal.border,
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
        rx, fill: pal.surface, "fill-opacity": fillOp, stroke, "stroke-width": sw, "stroke-dasharray": dash,
      }));
      for (let k = 1; k <= rough; k += 1) {
        const j = k * 1.1;
        g.appendChild(svgEl("rect", {
          x: el.x + j, y: el.y - j * 0.8, width: Math.max(4, el.width), height: Math.max(4, el.height),
          rx, fill: "none", stroke, "stroke-width": Math.max(0.8, sw * 0.55), opacity: 0.42,
        }));
      }
    } else if (el.type === "diamond") {
      const cx = el.x + el.width / 2;
      const cy = el.y + el.height / 2;
      const pts = `${cx},${el.y} ${el.x + el.width},${cy} ${cx},${el.y + el.height} ${el.x},${cy}`;
      g.appendChild(svgEl("polygon", {
        points: pts, fill: pal.surface, "fill-opacity": fillOp, stroke, "stroke-width": sw,
        "stroke-dasharray": dash, "stroke-linejoin": "round",
      }));
      if (rough > 0) {
        const j = rough * 1.2;
        const pts2 = `${cx + j},${el.y - j} ${el.x + el.width + j},${cy} ${cx - j},${el.y + el.height + j} ${el.x - j},${cy}`;
        g.appendChild(svgEl("polygon", {
          points: pts2, fill: "none", stroke, "stroke-width": Math.max(0.8, sw * 0.5), opacity: 0.4,
        }));
      }
    } else if (el.type === "ellipse") {
      g.appendChild(svgEl("ellipse", {
        cx: el.x + el.width / 2, cy: el.y + el.height / 2,
        rx: Math.max(2, Math.abs(el.width) / 2), ry: Math.max(2, Math.abs(el.height) / 2),
        fill: pal.surface, "fill-opacity": fillOp, stroke, "stroke-width": sw, "stroke-dasharray": dash,
      }));
      if (rough > 0) {
        g.appendChild(svgEl("ellipse", {
          cx: el.x + el.width / 2 + rough, cy: el.y + el.height / 2 - rough * 0.7,
          rx: Math.max(2, Math.abs(el.width) / 2), ry: Math.max(2, Math.abs(el.height) / 2),
          fill: "none", stroke, "stroke-width": Math.max(0.8, sw * 0.5), opacity: 0.4,
        }));
      }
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
        d, fill: "none", stroke, "stroke-width": sw, "stroke-dasharray": dash, "stroke-linecap": "round", "stroke-linejoin": "round",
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

    if (isSel) {
      const bb = elementBounds(el);
      g.appendChild(svgEl("rect", {
        x: bb.x - 4, y: bb.y - 4, width: bb.w + 8, height: bb.h + 8,
        rx: 4, fill: "none", stroke: pal.accent, "stroke-width": 1.2, "stroke-dasharray": "4 3",
      }));
    }
    vp.appendChild(g);
  }

  // Render marquee box when multi-selecting.
  if (state.marquee) {
    const mx = Math.min(state.marquee.x1, state.marquee.x2);
    const my = Math.min(state.marquee.y1, state.marquee.y2);
    const mw = Math.abs(state.marquee.x2 - state.marquee.x1);
    const mh = Math.abs(state.marquee.y2 - state.marquee.y1);
    vp.appendChild(svgEl("rect", {
      x: mx, y: my, width: mw, height: mh,
      fill: pal.accentSoft, stroke: pal.accent, "stroke-width": 1.4, "stroke-dasharray": "5 3",
    }));
  }

  dom.counts.textContent = `${elements.length} 图元 · 已选 ${state.selectedIds.size} · 粗糙度 ${state.roughness}`;
}

function renderSpatial() {
  const pal = themeColors();
  const b = state.spBoard;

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
    if (t.x + t.w < f.x) { sx = f.x; ex = t.x + t.w; }
    const ctrl = Math.max(44, Math.abs(ex - sx) * 0.45);
    const c1 = ex >= sx ? sx + ctrl : sx - ctrl;
    const c2 = ex >= sx ? ex - ctrl : ex + ctrl;
    vp.appendChild(svgEl("path", {
      d: `M ${sx} ${sy} C ${c1} ${sy}, ${c2} ${ey}, ${ex} ${ey}`,
      fill: "none", stroke: pal.inkSec, "stroke-width": e.style === "thick" ? 3 : 1.8,
      "stroke-dasharray": e.style === "dashed" ? "6 4" : undefined,
      "marker-end": e.arrow_end ? "url(#sp-ui-arrow)" : undefined,
    }));
    if (e.label) {
      const txt = svgEl("text", {
        x: (sx + ex) / 2, y: (sy + ey) / 2 - 6, "text-anchor": "middle", "font-family": FONT_STACK, "font-size": 12, fill: pal.inkSec,
      });
      txt.textContent = e.label;
      vp.appendChild(txt);
    }
  }

  // Live drag-connect Bezier preview from port handle.
  if (state.liveLink) {
    const { sx, sy, ex, ey } = state.liveLink;
    const ctrl = Math.max(40, Math.abs(ex - sx) * 0.45);
    vp.appendChild(svgEl("path", {
      d: `M ${sx} ${sy} C ${sx + ctrl} ${sy}, ${ex - ctrl} ${ey}, ${ex} ${ey}`,
      fill: "none", stroke: pal.accent, "stroke-width": 2.2, "stroke-dasharray": "5 4",
      "marker-end": "url(#sp-ui-arrow)",
    }));
  }

  dom.spLayer.style.transform = `translate(${state.panX}px, ${state.panY}px) scale(${state.zoom})`;
  dom.spLayer.replaceChildren();

  for (const fr of b.frames) {
    const box = document.createElement("div");
    box.className = `wb-sp-frame${fr.id === state.spSelectedId ? " is-selected" : ""}`;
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
    if (nd.id === state.spSelectedId || nd.id === state.connectFromId) card.classList.add("is-selected");
    card.dataset.nodeId = nd.id;
    card.style.left = `${nd.x}px`;
    card.style.top = `${nd.y}px`;
    card.style.width = `${nd.w}px`;
    card.style.height = `${nd.h}px`;

    const portIn = document.createElement("span");
    portIn.className = "wb-port wb-port-in";
    portIn.title = "输入端口（拖拽连线）";
    portIn.dataset.portNode = nd.id;
    portIn.dataset.portSide = "in";
    portIn.addEventListener("pointerdown", (ev) => startPortDrag(ev, nd, "in"));

    const portOut = document.createElement("span");
    portOut.className = "wb-port wb-port-out";
    portOut.title = "输出端口（拖拽连线）";
    portOut.dataset.portNode = nd.id;
    portOut.dataset.portSide = "out";
    portOut.addEventListener("pointerdown", (ev) => startPortDrag(ev, nd, "out"));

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
    card.append(portIn, portOut, top);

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
      else {
        const next = window.prompt("编辑便签内容:", nd.content || nd.title);
        if (next !== null) {
          nd.content = next;
          renderSpatial();
        }
      }
    });
    dom.spLayer.appendChild(card);
  }

  renderMinimap(pal);
  dom.counts.textContent = `${b.frames.length} 分组 · ${b.nodes.length} 节点 · ${b.edges.length} 连线`;
}

function renderMinimap(pal) {
  const mm = dom.minimap;
  mm.replaceChildren();
  const b = state.spBoard;
  const mw = 196;
  const mh = 124;
  const rect = dom.stage.getBoundingClientRect();
  const viewW = (rect.width || 960) / state.zoom;
  const viewH = (rect.height || 600) / state.zoom;
  const viewX = -state.panX / state.zoom;
  const viewY = -state.panY / state.zoom;

  const xs = [viewX, viewX + viewW];
  const ys = [viewY, viewY + viewH];
  for (const fr of b.frames) { xs.push(fr.x, fr.x + fr.w); ys.push(fr.y, fr.y + fr.h); }
  for (const nd of b.nodes) { xs.push(nd.x, nd.x + nd.w); ys.push(nd.y, nd.y + nd.h); }

  const minX = Math.min(...xs) - 80;
  const minY = Math.min(...ys) - 80;
  const spanX = Math.max(400, Math.max(...xs) + 80 - minX);
  const spanY = Math.max(260, Math.max(...ys) + 80 - minY);
  const scale = Math.min((mw - 12) / spanX, (mh - 12) / spanY);
  const ox = (mw - spanX * scale) / 2 - minX * scale;
  const oy = (mh - spanY * scale) / 2 - minY * scale;
  state.minimapBox = { scale, ox, oy };

  const nodeColor = (kind) => (
    kind === "doc_ref" ? pal.accent
      : kind === "table_ref" ? pal.success
        : kind === "slide_ref" ? pal.warning
          : kind === "entity" ? pal.ai
            : pal.inkSec
  );

  for (const fr of b.frames) {
    mm.appendChild(svgEl("rect", {
      x: fr.x * scale + ox, y: fr.y * scale + oy,
      width: Math.max(4, fr.w * scale), height: Math.max(4, fr.h * scale),
      rx: 2, fill: pal.subtle, stroke: pal.border, "stroke-width": 1,
    }));
  }
  const nMap = new Map(b.nodes.map((n) => [n.id, n]));
  for (const e of b.edges) {
    const f = nMap.get(e.from);
    const t = nMap.get(e.to);
    if (!f || !t) continue;
    mm.appendChild(svgEl("line", {
      x1: (f.x + f.w / 2) * scale + ox, y1: (f.y + f.h / 2) * scale + oy,
      x2: (t.x + t.w / 2) * scale + ox, y2: (t.y + t.h / 2) * scale + oy,
      stroke: pal.border, "stroke-width": 1,
    }));
  }
  for (const nd of b.nodes) {
    mm.appendChild(svgEl("rect", {
      x: nd.x * scale + ox, y: nd.y * scale + oy,
      width: Math.max(6, nd.w * scale), height: Math.max(4, nd.h * scale),
      rx: 2, fill: nodeColor(nd.kind), opacity: 0.85,
    }));
  }
  mm.appendChild(svgEl("rect", {
    x: viewX * scale + ox, y: viewY * scale + oy,
    width: Math.max(10, viewW * scale), height: Math.max(8, viewH * scale),
    fill: pal.accentSoft, stroke: pal.accent, "stroke-width": 1.2,
  }));
}

function panToMinimapEvent(ev) {
  if (!state.minimapBox) return;
  const mmRect = dom.minimap.getBoundingClientRect();
  const stRect = dom.stage.getBoundingClientRect();
  const wx = (ev.clientX - mmRect.left - state.minimapBox.ox) / state.minimapBox.scale;
  const wy = (ev.clientY - mmRect.top - state.minimapBox.oy) / state.minimapBox.scale;
  state.panX = stRect.width / 2 - wx * state.zoom;
  state.panY = stRect.height / 2 - wy * state.zoom;
  renderSpatial();
}

function fitView() {
  if (mountAdapter.kind !== "builtin-dual" && mountAdapter.supportsMode(state.mode)) {
    mountAdapter.fitView();
    return;
  }
  const rect = dom.stage.getBoundingClientRect();
  const vw = rect.width || 960;
  const vh = rect.height || 600;
  const boxes = [];
  if (state.mode === "excalidraw") {
    for (const el of (state.exDoc.elements || []).filter((e) => !e.isDeleted)) {
      boxes.push(elementBounds(el));
    }
  } else {
    for (const fr of state.spBoard.frames) boxes.push({ x: fr.x, y: fr.y, w: fr.w, h: fr.h });
    for (const nd of state.spBoard.nodes) boxes.push({ x: nd.x, y: nd.y, w: nd.w, h: nd.h });
  }
  if (!boxes.length) {
    state.zoom = 1;
    state.panX = 0;
    state.panY = 0;
    render();
    return;
  }
  const minX = Math.min(...boxes.map((b) => b.x));
  const minY = Math.min(...boxes.map((b) => b.y));
  const maxX = Math.max(...boxes.map((b) => b.x + b.w));
  const maxY = Math.max(...boxes.map((b) => b.y + b.h));
  const bw = Math.max(120, maxX - minX);
  const bh = Math.max(120, maxY - minY);
  const pad = 72;
  state.zoom = Math.max(0.3, Math.min(2, Math.min((vw - pad * 2) / bw, (vh - pad * 2) / bh)));
  state.panX = vw / 2 - (minX + bw / 2) * state.zoom;
  state.panY = vh / 2 - (minY + bh / 2) * state.zoom;
  render();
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

function startPortDrag(ev, node, side) {
  ev.stopPropagation();
  const sx = side === "in" ? node.x : node.x + node.w;
  const sy = node.y + node.h / 2;
  state.liveLink = { fromId: node.id, side, sx, sy, ex: sx, ey: sy };
  state.drag = { type: "sp-port", fromId: node.id };
  renderSpatial();
}

function onSpatialPointerDown(ev, kind, item) {
  if (ev.target && (ev.target.tagName === "BUTTON" || ev.target.classList.contains("wb-port"))) return;
  ev.stopPropagation();
  if (state.spTool === "pan" || state.spaceHeld) {
    state.drag = { type: "pan", startX: ev.clientX, startY: ev.clientY, origPanX: state.panX, origPanY: state.panY };
    return;
  }
  if (state.spTool === "connect" && kind === "node") {
    if (!state.connectFromId) {
      state.connectFromId = item.id;
      showToast(`已选起点「${item.title}」，点击目标卡片完成连线`);
      renderSpatial();
    } else if (state.connectFromId !== item.id) {
      state.spBoard.edges.push({
        id: nextId("edge"), from: state.connectFromId, to: item.id, label: "关联", style: "solid", arrow_end: true,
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

  state.spSelectedId = item.id;
  const pt = screenToWorld(ev.clientX, ev.clientY);
  const childNodes = kind === "frame"
    ? state.spBoard.nodes.filter((n) => n.frame_id === item.id).map((n) => ({ node: n, ox: n.x, oy: n.y }))
    : [];
  state.drag = { type: "sp-move", item, startX: pt.x, startY: pt.y, origX: item.x, origY: item.y, childNodes };
  renderSpatial();
}

function deleteSelectedExElements() {
  if (!state.selectedIds.size) return;
  pushUndo();
  const toDel = new Set(state.selectedIds);
  for (const el of state.exDoc.elements || []) {
    if (el.containerId && toDel.has(el.containerId)) toDel.add(el.id);
  }
  state.exDoc.elements = (state.exDoc.elements || []).filter((e) => !toDel.has(e.id));
  state.selectedIds.clear();
  syncInspector();
  renderExcalidraw();
}

function deleteSelectedSpatialItem() {
  if (!state.spSelectedId) return;
  const id = state.spSelectedId;
  state.spBoard.nodes = state.spBoard.nodes.filter((n) => n.id !== id);
  state.spBoard.frames = state.spBoard.frames.filter((f) => f.id !== id);
  state.spBoard.edges = state.spBoard.edges.filter((e) => e.from !== id && e.to !== id);
  state.spSelectedId = null;
  renderSpatial();
}

function quickCreateSpatial(kind) {
  const rect = dom.stage.getBoundingClientRect();
  const cx = snap(((rect.width || 900) / 2 - state.panX) / state.zoom - 140 + (state.seq % 4) * 20);
  const cy = snap(((rect.height || 540) / 2 - state.panY) / state.zoom - 54 + (state.seq % 4) * 20);
  if (kind === "frame") {
    const id = nextId("frm");
    state.spBoard.frames.push({ id, title: `新建分组 ${state.spBoard.frames.length + 1}`, x: cx, y: cy, w: 340, h: 240, color_token: "accent" });
    state.spSelectedId = id;
  } else {
    const tpl = QUICK_NODE_TEMPLATES[kind] || QUICK_NODE_TEMPLATES.note;
    const id = nextId("node");
    state.spBoard.nodes.push({
      id, kind, title: tpl.title, content: tpl.content, x: cx, y: cy, w: 292, h: 106, target_uri: tpl.uri,
    });
    state.spSelectedId = id;
  }
  renderSpatial();
  showToast(`已创建 ${kind === "frame" ? "分组 Frame" : kindLabel(kind)}`);
}

// Minimap pointer interaction
dom.minimap.addEventListener("pointerdown", (ev) => {
  ev.stopPropagation();
  state.drag = { type: "minimap" };
  panToMinimapEvent(ev);
});

// Stage pointer interactions
dom.stage.addEventListener("pointerdown", (ev) => {
  if (ev.target.closest("#wb-inspector") || ev.target.closest("#wb-quick-palette") || ev.target.closest("#wb-minimap-wrap")) return;
  const pt = screenToWorld(ev.clientX, ev.clientY);
  const isPan = state.spaceHeld || ev.button === 1 ||
    (state.mode === "excalidraw" && state.tool === "pan") ||
    (state.mode === "spatial" && state.spTool === "pan");
  if (isPan) {
    state.drag = { type: "pan", startX: ev.clientX, startY: ev.clientY, origPanX: state.panX, origPanY: state.panY };
    return;
  }
  if (state.mode !== "excalidraw") {
    state.spSelectedId = null;
    state.connectFromId = null;
    renderSpatial();
    return;
  }

  if (state.tool === "select") {
    const hitEl = findExElementAt(pt.x, pt.y);
    if (hitEl) {
      if (ev.shiftKey) {
        if (state.selectedIds.has(hitEl.id)) state.selectedIds.delete(hitEl.id);
        else state.selectedIds.add(hitEl.id);
      } else if (!state.selectedIds.has(hitEl.id)) {
        state.selectedIds = new Set([hitEl.id]);
      }
      pushUndo();
      const moveSet = new Set(state.selectedIds);
      for (const e of state.exDoc.elements || []) {
        if (e.containerId && moveSet.has(e.containerId)) moveSet.add(e.id);
      }
      const moving = (state.exDoc.elements || [])
        .filter((e) => !e.isDeleted && moveSet.has(e.id))
        .map((e) => ({ el: e, ox: e.x, oy: e.y }));
      state.drag = { type: "ex-move", startX: pt.x, startY: pt.y, moving };
    } else {
      if (!ev.shiftKey) state.selectedIds.clear();
      state.marquee = { x1: pt.x, y1: pt.y, x2: pt.x, y2: pt.y };
      state.drag = { type: "ex-marquee" };
    }
    syncInspector();
    renderExcalidraw();
    return;
  }

  if (state.tool === "text") {
    const txt = window.prompt("输入文本内容:", "新建标注");
    if (txt && txt.trim()) {
      pushUndo();
      const id = nextId("txt");
      state.exDoc.elements.push({
        id, type: "text", x: snap(pt.x), y: snap(pt.y),
        width: Math.max(80, txt.length * 14), height: 26, angle: 0,
        strokeWidth: state.strokeWidth, strokeStyle: "solid", roughness: 0, fillOpacity: 100, opacity: 100,
        text: txt.trim(), originalText: txt.trim(), fontSize: 15, textAlign: "left",
      });
      state.selectedIds = new Set([id]);
      syncInspector();
      renderExcalidraw();
    }
    return;
  }

  pushUndo();
  const id = nextId(state.tool);
  const sx = snap(pt.x);
  const sy = snap(pt.y);
  const el = {
    id, type: state.tool, x: sx, y: sy, width: 1, height: 1, angle: 0,
    strokeWidth: state.strokeWidth,
    strokeStyle: state.tool === "frame" ? "dashed" : state.strokeStyle,
    roughness: state.tool === "frame" ? 0 : state.roughness,
    fillOpacity: state.fillOpacity,
    opacity: 100,
    name: state.tool === "frame" ? "新建分组" : undefined,
    points: (state.tool === "arrow" || state.tool === "line" || state.tool === "freedraw") ? [[0, 0]] : undefined,
    endArrowhead: state.tool === "arrow" ? "arrow" : undefined,
  };
  state.exDoc.elements.push(el);
  state.selectedIds = new Set([id]);
  state.drag = { type: "ex-draw", el, startX: sx, startY: sy };
  syncInspector();
  renderExcalidraw();
});

window.addEventListener("pointermove", (ev) => {
  if (!state.drag) return;
  const d = state.drag;
  if (d.type === "minimap") {
    panToMinimapEvent(ev);
    return;
  }
  if (d.type === "pan") {
    state.panX = d.origPanX + (ev.clientX - d.startX);
    state.panY = d.origPanY + (ev.clientY - d.startY);
    render();
    return;
  }
  const pt = screenToWorld(ev.clientX, ev.clientY);
  if (d.type === "sp-port" && state.liveLink) {
    state.liveLink.ex = pt.x;
    state.liveLink.ey = pt.y;
    renderSpatial();
    return;
  }
  if (d.type === "sp-move") {
    const dx = snap(d.origX + (pt.x - d.startX)) - d.origX;
    const dy = snap(d.origY + (pt.y - d.startY)) - d.origY;
    d.item.x = d.origX + dx;
    d.item.y = d.origY + dy;
    for (const c of d.childNodes) {
      c.node.x = c.ox + dx;
      c.node.y = c.oy + dy;
    }
    renderSpatial();
    return;
  }
  if (d.type === "ex-marquee" && state.marquee) {
    state.marquee.x2 = pt.x;
    state.marquee.y2 = pt.y;
    renderExcalidraw();
    return;
  }
  if (d.type === "ex-move") {
    const rawDx = pt.x - d.startX;
    const rawDy = pt.y - d.startY;
    const dx = state.snapToGrid ? Math.round(rawDx / GRID_STEP) * GRID_STEP : Math.round(rawDx);
    const dy = state.snapToGrid ? Math.round(rawDy / GRID_STEP) * GRID_STEP : Math.round(rawDy);
    for (const m of d.moving) {
      m.el.x = m.ox + dx;
      m.el.y = m.oy + dy;
    }
    renderExcalidraw();
    return;
  }
  if (d.type === "ex-draw") {
    const curX = d.el.type === "freedraw" ? Math.round(pt.x) : snap(pt.x);
    const curY = d.el.type === "freedraw" ? Math.round(pt.y) : snap(pt.y);
    const dx = curX - d.startX;
    const dy = curY - d.startY;
    if (d.el.type === "freedraw") {
      d.el.points.push([dx, dy]);
      d.el.width = Math.max(d.el.width, Math.abs(dx));
      d.el.height = Math.max(d.el.height, Math.abs(dy));
    } else if (d.el.type === "arrow" || d.el.type === "line") {
      d.el.points = [[0, 0], [dx, dy]];
      d.el.width = Math.abs(dx);
      d.el.height = Math.abs(dy);
    } else {
      d.el.x = Math.min(d.startX, curX);
      d.el.y = Math.min(d.startY, curY);
      d.el.width = Math.max(8, Math.abs(dx));
      d.el.height = Math.max(8, Math.abs(dy));
    }
    renderExcalidraw();
  }
});

window.addEventListener("pointerup", (ev) => {
  if (!state.drag) return;
  const d = state.drag;
  state.drag = null;

  if (d.type === "ex-marquee" && state.marquee) {
    const mx1 = Math.min(state.marquee.x1, state.marquee.x2);
    const my1 = Math.min(state.marquee.y1, state.marquee.y2);
    const mx2 = Math.max(state.marquee.x1, state.marquee.x2);
    const my2 = Math.max(state.marquee.y1, state.marquee.y2);
    if (mx2 - mx1 > 4 || my2 - my1 > 4) {
      for (const el of (state.exDoc.elements || []).filter((e) => !e.isDeleted && !e.containerId)) {
        const bb = elementBounds(el);
        const overlaps = !(bb.x + bb.w < mx1 || bb.x > mx2 || bb.y + bb.h < my1 || bb.y > my2);
        if (overlaps) state.selectedIds.add(el.id);
      }
    }
    state.marquee = null;
    syncInspector();
    renderExcalidraw();
    return;
  }

  if (d.type === "sp-port" && state.liveLink) {
    const fromId = state.liveLink.fromId;
    state.liveLink = null;
    const under = document.elementFromPoint(ev.clientX, ev.clientY);
    const targetCard = under && under.closest ? under.closest("[data-node-id]") : null;
    const toId = targetCard ? targetCard.dataset.nodeId : "";
    if (toId && toId !== fromId) {
      state.spBoard.edges.push({
        id: nextId("edge"), from: fromId, to: toId, label: "关联", style: "solid", arrow_end: true,
      });
      showToast("已通过端口锚点创建连线");
    }
    renderSpatial();
  }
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
  if (dom.dlgMermaid.open || dom.dlgSpatial.open) return;
  const tag = document.activeElement && document.activeElement.tagName;
  if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return;

  if (ev.code === "Space") {
    state.spaceHeld = true;
    return;
  }
  const mod = ev.metaKey || ev.ctrlKey;
  const k = ev.key.toLowerCase();
  if (mod && k === "z" && !ev.shiftKey) {
    ev.preventDefault();
    undoAction();
    return;
  }
  if ((mod && k === "y") || (mod && k === "z" && ev.shiftKey)) {
    ev.preventDefault();
    redoAction();
    return;
  }
  if (ev.key === "Delete" || ev.key === "Backspace") {
    ev.preventDefault();
    if (state.mode === "excalidraw") deleteSelectedExElements();
    else deleteSelectedSpatialItem();
    return;
  }
  if (!mod && !ev.altKey && state.mode === "excalidraw" && SHORTCUT_TOOLS[k]) {
    ev.preventDefault();
    setExTool(SHORTCUT_TOOLS[k]);
  }
});

window.addEventListener("keyup", (ev) => {
  if (ev.code === "Space") state.spaceHeld = false;
});

function undoAction() {
  if (!state.undoStack.length) return;
  state.redoStack.push(JSON.stringify(state.exDoc));
  state.exDoc = JSON.parse(state.undoStack.pop());
  state.selectedIds.clear();
  syncInspector();
  renderExcalidraw();
}

function redoAction() {
  if (!state.redoStack.length) return;
  state.undoStack.push(JSON.stringify(state.exDoc));
  state.exDoc = JSON.parse(state.redoStack.pop());
  state.selectedIds.clear();
  syncInspector();
  renderExcalidraw();
}

function findExElementAt(wx, wy) {
  const els = state.exDoc.elements || [];
  for (let i = els.length - 1; i >= 0; i -= 1) {
    const e = els[i];
    if (e.isDeleted) continue;
    const bb = elementBounds(e);
    if (wx >= bb.x - 6 && wx <= bb.x + bb.w + 6 && wy >= bb.y - 6 && wy <= bb.y + bb.h + 6) return e;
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
    const label = (m && m[3]) ? m[3].trim().replace(/^["']|["']$/g, "").replace(/<br\s*\/?>/gi, "\n") : "";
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
    if (low === "end") { stack.pop(); continue; }
    const curSub = stack.length ? stack[stack.length - 1] : "";
    const em = line.match(/^(.+?)\s*(-->|-\.->|==>|---)\s*(?:\|([^|]+)\|)?\s*(.+)$/);
    if (em) {
      const from = ensureNode(em[1], curSub);
      const to = ensureNode(em[4], curSub);
      if (from && to) {
        edges.push({
          from, to, label: (em[3] || "").trim(),
          style: em[2] === "-.->" ? "dashed" : em[2] === "==>" ? "thick" : "solid",
          arrow: em[2] !== "---",
        });
      }
    } else {
      ensureNode(line, curSub);
    }
  }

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
      n.x = isLR ? 60 + li * 230 : 80 + idx * 210;
      n.y = isLR ? 80 + idx * 116 : 70 + li * 136;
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
      width: maxX - minX, height: maxY - minY, strokeWidth: 1.5, strokeStyle: "dashed", roughness: 0, fillOpacity: 100, opacity: 100,
    });
  }
  for (const id of nodeOrder) {
    const n = nodes.get(id);
    elements.push({
      id: `node_${id}`, type: n.shape === "round" ? "rectangle" : n.shape, x: n.x, y: n.y, width: n.w, height: n.h,
      strokeWidth: 2, strokeStyle: "solid", roughness, fillOpacity: 100, opacity: 100,
      roundness: n.shape === "round" ? { type: 3 } : undefined,
      frameId: n.subId ? `frm_${n.subId}` : undefined,
    });
    elements.push({
      id: `txt_${id}`, type: "text", x: n.x + 8, y: n.y + n.h / 2 - 10, width: n.w - 16, height: 22,
      text: n.label, originalText: n.label, fontSize: 14, textAlign: "center", containerId: `node_${id}`, roughness: 0, fillOpacity: 100, opacity: 100,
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
      roughness, fillOpacity: 100, opacity: 100, endArrowhead: e.arrow ? "arrow" : undefined,
    });
    if (e.label) {
      elements.push({
        id: `elbl_${i + 1}`, type: "text", x: sx + dx / 2 - 44, y: sy + dy / 2 - 16,
        width: 88, height: 20, text: e.label, originalText: e.label, fontSize: 12, textAlign: "center", roughness: 0, fillOpacity: 100, opacity: 100,
      });
    }
  });
  return { type: "excalidraw", version: 2, source: "fdbase-ext-whiteboard", elements };
}

function downloadDataURL(filename, dataUrl) {
  const a = document.createElement("a");
  a.href = dataUrl;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
}

function downloadBlob(filename, content, mime) {
  const blob = new Blob([content], { type: mime });
  const url = URL.createObjectURL(blob);
  downloadDataURL(filename, url);
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

// Pure offline 2D Canvas PNG export via canvas.toDataURL (never tainted in opaque sandboxed iframes).
function exportPNG() {
  const pal = themeColors();
  const canvas = document.createElement("canvas");
  const boxes = [];
  if (state.mode === "excalidraw") {
    for (const el of (state.exDoc.elements || []).filter((e) => !e.isDeleted)) boxes.push(elementBounds(el));
  } else {
    for (const fr of state.spBoard.frames) boxes.push({ x: fr.x, y: fr.y, w: fr.w, h: fr.h });
    for (const nd of state.spBoard.nodes) boxes.push({ x: nd.x, y: nd.y, w: nd.w, h: nd.h });
  }
  const pad = 40;
  const minX = boxes.length ? Math.min(...boxes.map((b) => b.x)) - pad : 0;
  const minY = boxes.length ? Math.min(...boxes.map((b) => b.y)) - pad : 0;
  const maxX = boxes.length ? Math.max(...boxes.map((b) => b.x + b.w)) + pad : 960;
  const maxY = boxes.length ? Math.max(...boxes.map((b) => b.y + b.h)) + pad : 540;
  const w = Math.max(320, Math.min(2800, Math.ceil(maxX - minX)));
  const h = Math.max(240, Math.min(2200, Math.ceil(maxY - minY)));
  const dpr = 2;
  canvas.width = w * dpr;
  canvas.height = h * dpr;
  const ctx = canvas.getContext("2d");
  ctx.scale(dpr, dpr);
  ctx.fillStyle = pal.bg;
  ctx.fillRect(0, 0, w, h);
  ctx.translate(-minX, -minY);

  if (state.mode === "excalidraw") {
    const els = (state.exDoc.elements || []).filter((e) => !e.isDeleted);
    const byId = new Map(els.map((e) => [e.id, e]));
    for (const el of els) {
      ctx.save();
      ctx.lineWidth = el.strokeWidth || 2;
      ctx.strokeStyle = el.type === "frame" ? pal.border : pal.ink;
      ctx.setLineDash(el.strokeStyle === "dashed" ? [8, 5] : el.strokeStyle === "dotted" ? [2, 5] : []);
      const fAlpha = typeof el.fillOpacity === "number" ? el.fillOpacity / 100 : 1;
      if (el.type === "frame" || el.type === "rectangle") {
        ctx.fillStyle = el.type === "frame" ? pal.subtle : pal.surface;
        ctx.globalAlpha = el.type === "frame" ? 0.65 : fAlpha;
        ctx.fillRect(el.x, el.y, el.width, el.height);
        ctx.globalAlpha = 1;
        ctx.strokeRect(el.x, el.y, el.width, el.height);
        if (el.type === "frame" && el.name) {
          ctx.fillStyle = pal.inkSec;
          ctx.font = `600 12px ${FONT_STACK}`;
          ctx.fillText(el.name, el.x + 10, el.y + 18);
        }
      } else if (el.type === "diamond") {
        const cx = el.x + el.width / 2;
        const cy = el.y + el.height / 2;
        ctx.beginPath();
        ctx.moveTo(cx, el.y);
        ctx.lineTo(el.x + el.width, cy);
        ctx.lineTo(cx, el.y + el.height);
        ctx.lineTo(el.x, cy);
        ctx.closePath();
        ctx.fillStyle = pal.surface;
        ctx.globalAlpha = fAlpha;
        ctx.fill();
        ctx.globalAlpha = 1;
        ctx.stroke();
      } else if (el.type === "ellipse") {
        ctx.beginPath();
        ctx.ellipse(el.x + el.width / 2, el.y + el.height / 2, Math.abs(el.width) / 2, Math.abs(el.height) / 2, 0, 0, Math.PI * 2);
        ctx.fillStyle = pal.surface;
        ctx.globalAlpha = fAlpha;
        ctx.fill();
        ctx.globalAlpha = 1;
        ctx.stroke();
      } else if (el.type === "arrow" || el.type === "line" || el.type === "freedraw") {
        const pts = (el.points && el.points.length >= 2) ? el.points : [[0, 0], [el.width, el.height]];
        ctx.strokeStyle = el.type === "freedraw" ? pal.ink : pal.inkSec;
        ctx.beginPath();
        pts.forEach((p, idx) => (idx === 0 ? ctx.moveTo(el.x + p[0], el.y + p[1]) : ctx.lineTo(el.x + p[0], el.y + p[1])));
        ctx.stroke();
      } else if (el.type === "text") {
        const fs = Math.max(12, el.fontSize || 14);
        ctx.fillStyle = pal.ink;
        ctx.font = `${fs}px ${FONT_STACK}`;
        const parent = el.containerId ? byId.get(el.containerId) : null;
        ctx.textAlign = parent || el.textAlign === "center" ? "center" : "left";
        const tx = parent ? parent.x + parent.width / 2 : (el.textAlign === "center" ? el.x + (el.width || 0) / 2 : el.x);
        const ty = parent ? parent.y + parent.height / 2 + fs * 0.35 : el.y + fs;
        ctx.fillText(String(el.text || ""), tx, ty);
      }
      ctx.restore();
    }
  } else {
    const nMap = new Map(state.spBoard.nodes.map((n) => [n.id, n]));
    for (const fr of state.spBoard.frames) {
      ctx.save();
      ctx.fillStyle = pal.subtle;
      ctx.strokeStyle = pal.border;
      ctx.setLineDash([6, 4]);
      ctx.fillRect(fr.x, fr.y, fr.w, fr.h);
      ctx.strokeRect(fr.x, fr.y, fr.w, fr.h);
      ctx.fillStyle = pal.inkSec;
      ctx.font = `600 12px ${FONT_STACK}`;
      ctx.fillText(fr.title, fr.x + 10, fr.y + 20);
      ctx.restore();
    }
    for (const e of state.spBoard.edges) {
      const f = nMap.get(e.from);
      const t = nMap.get(e.to);
      if (!f || !t) continue;
      ctx.save();
      ctx.strokeStyle = pal.inkSec;
      ctx.lineWidth = 1.8;
      if (e.style === "dashed") ctx.setLineDash([6, 4]);
      ctx.beginPath();
      ctx.moveTo(f.x + f.w, f.y + f.h / 2);
      ctx.lineTo(t.x, t.y + t.h / 2);
      ctx.stroke();
      ctx.restore();
    }
    for (const nd of state.spBoard.nodes) {
      ctx.save();
      ctx.fillStyle = pal.surface;
      ctx.strokeStyle = pal.border;
      ctx.lineWidth = 1.5;
      ctx.fillRect(nd.x, nd.y, nd.w, nd.h);
      ctx.strokeRect(nd.x, nd.y, nd.w, nd.h);
      ctx.fillStyle = pal.ink;
      ctx.font = `600 13px ${FONT_STACK}`;
      ctx.fillText(nd.title, nd.x + 12, nd.y + 26, nd.w - 24);
      if (nd.content) {
        ctx.fillStyle = pal.inkSec;
        ctx.font = `12px ${FONT_STACK}`;
        ctx.fillText(nd.content, nd.x + 12, nd.y + 50, nd.w - 24);
      }
      if (nd.target_uri) {
        ctx.fillStyle = pal.accent;
        ctx.font = `12px ${FONT_STACK}`;
        ctx.fillText(nd.target_uri, nd.x + 12, nd.y + nd.h - 14, nd.w - 24);
      }
      ctx.restore();
    }
  }
  const pngUrl = canvas.toDataURL("image/png");
  downloadDataURL(`whiteboard-${state.mode}.png`, pngUrl);
  showToast(`已离线导出高清 PNG (${w}x${h} @2x)`);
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
  downloadBlob(`whiteboard-${state.mode}.svg`, new XMLSerializer().serializeToString(clone), "image/svg+xml;charset=utf-8");
  showToast("已导出矢量 .svg 快照");
}

function exportJSON() {
  if (state.mode === "excalidraw") {
    const doc = mountAdapter.kind !== "builtin-dual" ? (mountAdapter.getSnapshot("excalidraw") || state.exDoc) : state.exDoc;
    downloadBlob("sketch.excalidraw", JSON.stringify(doc, null, 2), "application/json");
    showToast("已导出 .excalidraw 文件");
  } else {
    const doc = mountAdapter.kind !== "builtin-dual" ? (mountAdapter.getSnapshot("spatial") || state.spBoard) : state.spBoard;
    downloadBlob("canvas.fdbboard.json", JSON.stringify(doc, null, 2), "application/json");
    showToast("已导出 .fdbboard.json 文件");
  }
}

// Bind UI controls
document.querySelectorAll(".wb-seg-btn").forEach((btn) => btn.addEventListener("click", () => setMode(btn.dataset.mode)));
document.querySelectorAll("[data-tool]").forEach((btn) => btn.addEventListener("click", () => setExTool(btn.dataset.tool)));
document.querySelectorAll("[data-sp-tool]").forEach((btn) => {
  btn.addEventListener("click", () => {
    state.spTool = btn.dataset.spTool;
    state.connectFromId = null;
    document.querySelectorAll("[data-sp-tool]").forEach((b) => b.classList.toggle("is-active", b === btn));
  });
});
document.querySelectorAll("[data-quick-kind]").forEach((btn) => {
  btn.addEventListener("click", () => quickCreateSpatial(btn.dataset.quickKind));
});
document.querySelectorAll("[data-close]").forEach((btn) => {
  btn.addEventListener("click", () => document.getElementById(btn.dataset.close).close());
});
document.querySelectorAll("[data-sw]").forEach((btn) => {
  btn.addEventListener("click", () => applyInspectorProp("strokeWidth", Number(btn.dataset.sw)));
});
document.querySelectorAll("[data-ss]").forEach((btn) => {
  btn.addEventListener("click", () => applyInspectorProp("strokeStyle", btn.dataset.ss));
});
dom.rngFillOpacity.addEventListener("input", (ev) => applyInspectorProp("fillOpacity", Number(ev.target.value)));
dom.rngRoughness.addEventListener("input", (ev) => applyInspectorProp("roughness", Number(ev.target.value)));

dom.btnSnap.addEventListener("click", () => {
  state.snapToGrid = !state.snapToGrid;
  dom.btnSnap.classList.toggle("is-active", state.snapToGrid);
  dom.btnSnap.textContent = state.snapToGrid ? "吸附: 开" : "吸附: 关";
});

document.getElementById("btn-undo").addEventListener("click", undoAction);
document.getElementById("btn-redo").addEventListener("click", redoAction);
document.getElementById("btn-delete-sel").addEventListener("click", deleteSelectedExElements);
document.getElementById("btn-sp-delete").addEventListener("click", deleteSelectedSpatialItem);
document.getElementById("btn-clear").addEventListener("click", () => {
  pushUndo();
  state.exDoc = { type: "excalidraw", version: 2, source: "fdbase-ext-whiteboard", elements: [] };
  state.selectedIds.clear();
  syncInspector();
  renderExcalidraw();
});
document.getElementById("btn-sp-reset").addEventListener("click", () => {
  state.spBoard = createDemoSpatial();
  state.spSelectedId = null;
  fitView();
  showToast("已恢复空间画布示例");
});

document.getElementById("btn-zoom-in").addEventListener("click", () => { state.zoom = Math.min(3.5, state.zoom * 1.15); render(); });
document.getElementById("btn-zoom-out").addEventListener("click", () => { state.zoom = Math.max(0.25, state.zoom / 1.15); render(); });
dom.btnZoomReset.addEventListener("click", () => { state.zoom = 1; state.panX = 0; state.panY = 0; render(); });
document.getElementById("btn-fit-view").addEventListener("click", fitView);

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
    state.spBoard.frames.push({ id: nextId("frm"), title, x: snap(200 + state.spBoard.frames.length * 40), y: 80, w: 340, h: 260 });
  } else {
    if ((kind === "doc_ref" || kind === "table_ref" || kind === "slide_ref") && !uri.startsWith("fdb://")) {
      showToast("引用卡片必须填写以 fdb:// 开头的规范资源 URI");
      return;
    }
    state.spBoard.nodes.push({
      id: nextId("node"), kind, title, content,
      x: snap(220 + (state.spBoard.nodes.length % 3) * 40),
      y: snap(120 + (state.spBoard.nodes.length % 3) * 40),
      w: 292, h: 106, target_uri: uri || undefined,
    });
  }
  document.getElementById("form-spatial").reset();
  dom.dlgSpatial.close();
  renderSpatial();
  showToast("已添加到空间画布");
});

document.getElementById("btn-export-png").addEventListener("click", exportPNG);
document.getElementById("btn-export-svg").addEventListener("click", exportSVG);
document.getElementById("btn-export-json").addEventListener("click", exportJSON);
dom.btnTheme.addEventListener("click", () => {
  const root = document.documentElement;
  const next = root.getAttribute("data-theme") === "dark" ? "light" : "dark";
  root.setAttribute("data-theme", next);
  dom.btnTheme.textContent = next === "dark" ? "深色" : "浅色";
  mountAdapter.setTheme(next, {});
  render();
});

async function init() {
  dom.adapterBadge.textContent = mountAdapter.kind === "builtin-dual" ? "Built-in Dual" : `Adapter: ${mountAdapter.kind}`;
  if (mountAdapter.kind !== "builtin-dual") {
    mountAdapter.mount(dom.extMount, { mode: state.mode, exDoc: state.exDoc, spBoard: state.spBoard }, {
      onExcalidrawChange: (doc) => { state.exDoc = doc; },
      onSpatialChange: (board) => { state.spBoard = board; },
      onOpenResource: (uri, title) => openFDBResource(uri, title),
    });
  }
  syncInspector();
  render();
  try {
    await rpc.waitForPort(350);
    dom.connBadge.textContent = "已连接宿主";
    const snap = await rpc.syncTheme();
    if (snap) mountAdapter.setTheme(snap.mode, snap.tokens);
    rpc.themeListeners.push((s) => { mountAdapter.setTheme(s.mode, s.tokens); render(); });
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
