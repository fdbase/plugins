// Modular ExternalCanvasMountAdapter bridge for optional self-hosted MIT
// @excalidraw/excalidraw (Mode A) and MIT @xyflow/react (Mode B) assets,
// plus default zero-dependency BuiltInDualCanvasAdapter for ext-whiteboard.
// Pure Apache-2.0, strictly offline, zero external network dependencies.

export function spatialBoardToXYFlow(board) {
  const b = board || { frames: [], nodes: [], edges: [] };
  const frameNodes = (b.frames || []).map((fr) => ({
    id: fr.id,
    type: "group",
    position: { x: Number(fr.x) || 0, y: Number(fr.y) || 0 },
    style: { width: Number(fr.w) || 320, height: Number(fr.h) || 260 },
    data: { kind: "frame", title: fr.title || fr.id, color_token: fr.color_token || "accent" },
  }));
  const cardNodes = (b.nodes || []).map((nd) => ({
    id: nd.id,
    type: nd.kind || "note",
    position: { x: Number(nd.x) || 0, y: Number(nd.y) || 0 },
    parentId: nd.frame_id || undefined,
    style: { width: Number(nd.w) || 292, height: Number(nd.h) || 106 },
    data: {
      kind: nd.kind || "note",
      title: nd.title || nd.id,
      content: nd.content || "",
      target_uri: nd.target_uri || undefined,
    },
  }));
  const flowEdges = (b.edges || []).map((e) => ({
    id: e.id,
    source: e.from,
    target: e.to,
    label: e.label || "",
    animated: e.style === "dashed",
    data: { style: e.style || "solid", arrow_end: e.arrow_end !== false },
  }));
  return { nodes: [...frameNodes, ...cardNodes], edges: flowEdges };
}

export function xyFlowToSpatialBoard(flowNodes, flowEdges, baseBoard = {}) {
  const frames = [];
  const nodes = [];
  for (const n of flowNodes || []) {
    const pos = n.position || { x: 0, y: 0 };
    const st = n.style || {};
    const d = n.data || {};
    if (n.type === "group" || d.kind === "frame") {
      frames.push({
        id: n.id,
        title: d.title || n.id,
        x: Math.round(Number(pos.x) || 0),
        y: Math.round(Number(pos.y) || 0),
        w: Math.round(Number(st.width || n.width) || 320),
        h: Math.round(Number(st.height || n.height) || 260),
        color_token: d.color_token || "accent",
      });
    } else {
      nodes.push({
        id: n.id,
        kind: d.kind || n.type || "note",
        title: d.title || n.id,
        content: d.content || "",
        x: Math.round(Number(pos.x) || 0),
        y: Math.round(Number(pos.y) || 0),
        w: Math.round(Number(st.width || n.width) || 292),
        h: Math.round(Number(st.height || n.height) || 106),
        frame_id: n.parentId || undefined,
        target_uri: d.target_uri || undefined,
      });
    }
  }
  const edges = (flowEdges || []).map((e) => ({
    id: e.id,
    from: e.source,
    to: e.target,
    label: e.label || "",
    style: (e.data && e.data.style) || (e.animated ? "dashed" : "solid"),
    arrow_end: e.data ? e.data.arrow_end !== false : true,
  }));
  return {
    schema: "fdb.board/v1",
    id: baseBoard.id || "board-default",
    title: baseBoard.title || "Spatial Canvas",
    space: baseBoard.space || "default",
    rel_path: baseBoard.rel_path || "boards/canvas.fdbboard.json",
    viewport: baseBoard.viewport || { x: 0, y: 0, zoom: 1 },
    frames,
    nodes,
    edges,
  };
}

/**
 * Unified external canvas mount interface for self-hosted MIT @excalidraw/excalidraw
 * and MIT @xyflow/react bundles.
 */
export class ExternalCanvasMountAdapter {
  constructor(options = {}) {
    this.kind = "external-canvas";
    this.excalidrawFactory = typeof options.excalidrawFactory === "function" ? options.excalidrawFactory : null;
    this.excalidrawAPI = options.excalidrawAPI || null;
    this.xyflowFactory = typeof options.xyflowFactory === "function" ? options.xyflowFactory : null;
    this.xyflowInstance = options.xyflowInstance || null;
    this.container = null;
    this.callbacks = {};
    this.mode = options.mode || "excalidraw";
    this.themeMode = "light";
    this.exDoc = null;
    this.spBoard = null;
    this._disposables = [];
  }

  supportsMode(mode) {
    if (mode === "excalidraw") return Boolean(this.excalidrawAPI || this.excalidrawFactory);
    if (mode === "spatial") return Boolean(this.xyflowInstance || this.xyflowFactory);
    return false;
  }

  mount(container, initialState = {}, callbacks = {}) {
    this.container = container;
    this.callbacks = callbacks || {};
    this.mode = initialState.mode || this.mode;
    this.exDoc = initialState.exDoc || null;
    this.spBoard = initialState.spBoard || null;

    if (!this.excalidrawAPI && this.excalidrawFactory) {
      const mounted = this.excalidrawFactory({
        container,
        initialData: this.exDoc,
        theme: this.themeMode,
        onChange: (elements, appState) => {
          this.exDoc = {
            type: "excalidraw",
            version: 2,
            source: "fdbase-ext-whiteboard",
            elements: Array.isArray(elements) ? elements : [],
            appState: appState || {},
          };
          if (this.callbacks.onExcalidrawChange) this.callbacks.onExcalidrawChange(this.exDoc);
        },
      });
      this.excalidrawAPI = (mounted && mounted.api) || mounted;
      if (mounted && typeof mounted.unmount === "function") this._disposables.push(() => mounted.unmount());
    }

    if (!this.xyflowInstance && this.xyflowFactory) {
      const flowData = spatialBoardToXYFlow(this.spBoard);
      const mounted = this.xyflowFactory({
        container,
        nodes: flowData.nodes,
        edges: flowData.edges,
        theme: this.themeMode,
        onChange: (nodes, edges) => {
          this.spBoard = xyFlowToSpatialBoard(nodes, edges, this.spBoard || {});
          if (this.callbacks.onSpatialChange) this.callbacks.onSpatialChange(this.spBoard);
        },
        onNodeDoubleClick: (node) => {
          const uri = node && node.data && node.data.target_uri;
          if (uri && this.callbacks.onOpenResource) {
            this.callbacks.onOpenResource(uri, (node.data && node.data.title) || uri);
          }
        },
      });
      this.xyflowInstance = (mounted && mounted.instance) || mounted;
      if (mounted && typeof mounted.unmount === "function") this._disposables.push(() => mounted.unmount());
    }

    if (this.exDoc && this.excalidrawAPI) this.loadDocument("excalidraw", this.exDoc);
    if (this.spBoard && this.xyflowInstance) this.loadDocument("spatial", this.spBoard);
    return this;
  }

  setMode(mode) {
    this.mode = mode === "spatial" ? "spatial" : "excalidraw";
    if (this.container && this.container.setAttribute) {
      this.container.setAttribute("data-canvas-mode", this.mode);
    }
  }

  loadDocument(mode, doc) {
    if (mode === "excalidraw") {
      this.exDoc = doc;
      if (this.excalidrawAPI && typeof this.excalidrawAPI.updateScene === "function") {
        this.excalidrawAPI.updateScene({
          elements: (doc && doc.elements) || [],
          appState: { theme: this.themeMode },
        });
      }
    } else {
      this.spBoard = doc;
      if (this.xyflowInstance) {
        const flow = spatialBoardToXYFlow(doc);
        if (typeof this.xyflowInstance.setNodes === "function") this.xyflowInstance.setNodes(flow.nodes);
        if (typeof this.xyflowInstance.setEdges === "function") this.xyflowInstance.setEdges(flow.edges);
      }
    }
  }

  getSnapshot(mode = this.mode) {
    if (mode === "excalidraw") {
      if (this.excalidrawAPI && typeof this.excalidrawAPI.getSceneElements === "function") {
        return {
          type: "excalidraw",
          version: 2,
          source: "fdbase-ext-whiteboard",
          elements: this.excalidrawAPI.getSceneElements(),
          appState: typeof this.excalidrawAPI.getAppState === "function" ? this.excalidrawAPI.getAppState() : {},
        };
      }
      return this.exDoc;
    }
    if (this.xyflowInstance && typeof this.xyflowInstance.getNodes === "function") {
      const nodes = this.xyflowInstance.getNodes();
      const edges = typeof this.xyflowInstance.getEdges === "function" ? this.xyflowInstance.getEdges() : [];
      return xyFlowToSpatialBoard(nodes, edges, this.spBoard || {});
    }
    return this.spBoard;
  }

  setTheme(mode, tokens = {}) {
    this.themeMode = mode === "dark" ? "dark" : "light";
    if (this.container && this.container.setAttribute) {
      this.container.setAttribute("data-theme", this.themeMode);
      for (const [k, v] of Object.entries(tokens || {})) {
        if (k.startsWith("--tone-") && typeof v === "string" && this.container.style) {
          this.container.style.setProperty(k, v);
        }
      }
    }
    if (this.excalidrawAPI && typeof this.excalidrawAPI.updateScene === "function") {
      this.excalidrawAPI.updateScene({ appState: { theme: this.themeMode } });
    }
    if (this.xyflowInstance && typeof this.xyflowInstance.setTheme === "function") {
      this.xyflowInstance.setTheme(this.themeMode, tokens || {});
    }
  }

  fitView() {
    if (this.mode === "excalidraw" && this.excalidrawAPI && typeof this.excalidrawAPI.scrollToContent === "function") {
      this.excalidrawAPI.scrollToContent();
    } else if (this.mode === "spatial" && this.xyflowInstance && typeof this.xyflowInstance.fitView === "function") {
      this.xyflowInstance.fitView({ padding: 0.16 });
    }
  }

  unmount() {
    while (this._disposables.length) {
      const fn = this._disposables.pop();
      try { fn(); } catch { /* ignore cleanup error */ }
    }
    if (this.container && typeof this.container.replaceChildren === "function") {
      this.container.replaceChildren();
    }
  }
}

export class BuiltInDualCanvasAdapter {
  constructor() {
    this.kind = "builtin-dual";
  }
  supportsMode() { return true; }
  mount() { return this; }
  setMode() {}
  loadDocument() {}
  getSnapshot() { return null; }
  setTheme() {}
  fitView() {}
  unmount() {}
}

export function resolveWhiteboardMountAdapter(env = globalThis) {
  const hostEnv = env || {};
  const ext = hostEnv.__FDBASE_WHITEBOARD_ADAPTER__;
  if (ext && typeof ext.mount === "function" && typeof ext.getSnapshot === "function") {
    return ext;
  }
  if (
    hostEnv.__FDBASE_WHITEBOARD_EXCALIDRAW__ ||
    hostEnv.__FDBASE_WHITEBOARD_XYFLOW__ ||
    typeof hostEnv.__FDBASE_WHITEBOARD_EXCALIDRAW_FACTORY__ === "function" ||
    typeof hostEnv.__FDBASE_WHITEBOARD_XYFLOW_FACTORY__ === "function"
  ) {
    return new ExternalCanvasMountAdapter({
      excalidrawAPI: hostEnv.__FDBASE_WHITEBOARD_EXCALIDRAW__ || null,
      excalidrawFactory: hostEnv.__FDBASE_WHITEBOARD_EXCALIDRAW_FACTORY__ || null,
      xyflowInstance: hostEnv.__FDBASE_WHITEBOARD_XYFLOW__ || null,
      xyflowFactory: hostEnv.__FDBASE_WHITEBOARD_XYFLOW_FACTORY__ || null,
    });
  }
  return new BuiltInDualCanvasAdapter();
}
