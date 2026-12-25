import test from "node:test";
import assert from "node:assert/strict";

import {
  ExternalCanvasMountAdapter,
  BuiltInDualCanvasAdapter,
  resolveWhiteboardMountAdapter,
  spatialBoardToXYFlow,
  xyFlowToSpatialBoard,
} from "./ui/adapter.js";

test("spatialBoardToXYFlow and xyFlowToSpatialBoard round-trip fdb.board/v1 faithfully", () => {
  const board = {
    schema: "fdb.board/v1",
    id: "canvas_1",
    title: "Architecture Canvas",
    space: "product",
    rel_path: "boards/arch.fdbboard.json",
    viewport: { x: 10, y: 20, zoom: 1.2 },
    frames: [{ id: "frm_1", title: "Core", x: 40, y: 40, w: 340, h: 280, color_token: "accent" }],
    nodes: [
      {
        id: "n1", kind: "doc_ref", title: "PRD", content: "Spec", x: 60, y: 90, w: 280, h: 100,
        frame_id: "frm_1", target_uri: "fdb://product/vfs/file/docs/prd.fdbdoc.md",
      },
      {
        id: "n2", kind: "entity", title: "Release", content: "v2", x: 420, y: 90, w: 280, h: 100,
        target_uri: "fdb://product/ontology/entity/ent_v2",
      },
    ],
    edges: [{ id: "e1", from: "n1", to: "n2", label: "links", style: "dashed", arrow_end: true }],
  };

  const flow = spatialBoardToXYFlow(board);
  assert.equal(flow.nodes.length, 3);
  assert.equal(flow.nodes[0].type, "group");
  assert.equal(flow.nodes[1].parentId, "frm_1");
  assert.equal(flow.edges.length, 1);
  assert.equal(flow.edges[0].animated, true);

  const restored = xyFlowToSpatialBoard(flow.nodes, flow.edges, board);
  assert.equal(restored.schema, "fdb.board/v1");
  assert.equal(restored.frames.length, 1);
  assert.equal(restored.nodes.length, 2);
  assert.equal(restored.nodes[0].target_uri, "fdb://product/vfs/file/docs/prd.fdbdoc.md");
  assert.equal(restored.edges[0].style, "dashed");
  assert.equal(restored.edges[0].from, "n1");
  assert.equal(restored.edges[0].to, "n2");
});

test("ExternalCanvasMountAdapter mounts MIT Excalidraw & XYFlow bridges, syncs theme and fitView", () => {
  const calls = { exScenes: [], flowNodes: [], flowEdges: [], fitViews: 0, scrollToContent: 0, unmounted: 0, themes: [] };
  let exElements = [{ id: "r1", type: "rectangle", x: 10, y: 10, width: 100, height: 60 }];
  let flowState = { nodes: [], edges: [] };

  const mockExAPI = {
    updateScene(scene) {
      calls.exScenes.push(scene);
      if (scene.elements) exElements = scene.elements;
    },
    getSceneElements: () => exElements,
    getAppState: () => ({ theme: "dark" }),
    scrollToContent: () => { calls.scrollToContent += 1; },
  };
  const mockFlowInstance = {
    setNodes(ns) { flowState.nodes = ns; calls.flowNodes.push(ns); },
    setEdges(es) { flowState.edges = es; calls.flowEdges.push(es); },
    getNodes: () => flowState.nodes,
    getEdges: () => flowState.edges,
    fitView: () => { calls.fitViews += 1; },
    setTheme: (mode, tokens) => calls.themes.push({ mode, tokens }),
  };

  const attrs = new Map();
  const styleProps = new Map();
  const fakeContainer = {
    setAttribute: (k, v) => attrs.set(k, v),
    style: { setProperty: (k, v) => styleProps.set(k, v) },
    replaceChildren: () => {},
  };

  const adapter = new ExternalCanvasMountAdapter({
    excalidrawFactory: () => ({ api: mockExAPI, unmount: () => { calls.unmounted += 1; } }),
    xyflowFactory: () => ({ instance: mockFlowInstance, unmount: () => { calls.unmounted += 1; } }),
  });

  adapter.mount(fakeContainer, {
    mode: "excalidraw",
    exDoc: { type: "excalidraw", version: 2, elements: exElements },
    spBoard: { frames: [], nodes: [{ id: "n1", kind: "note", title: "Hi", x: 0, y: 0, w: 200, h: 90 }], edges: [] },
  });

  assert.equal(adapter.supportsMode("excalidraw"), true);
  assert.equal(adapter.supportsMode("spatial"), true);
  adapter.fitView();
  assert.equal(calls.scrollToContent, 1);

  adapter.setMode("spatial");
  assert.equal(attrs.get("data-canvas-mode"), "spatial");
  adapter.fitView();
  assert.equal(calls.fitViews, 1);

  adapter.setTheme("dark", { "--tone-accent": "rgb(37, 99, 235)" });
  assert.equal(attrs.get("data-theme"), "dark");
  assert.equal(styleProps.get("--tone-accent"), "rgb(37, 99, 235)");
  assert.equal(calls.themes[0].mode, "dark");

  const snapEx = adapter.getSnapshot("excalidraw");
  assert.equal(snapEx.elements.length, 1);
  const snapSp = adapter.getSnapshot("spatial");
  assert.equal(snapSp.nodes.length, 1);

  adapter.unmount();
  assert.equal(calls.unmounted, 2);
});

test("resolveWhiteboardMountAdapter auto-wraps external providers and falls back to BuiltInDualCanvasAdapter", () => {
  const ext = resolveWhiteboardMountAdapter({ __FDBASE_WHITEBOARD_EXCALIDRAW__: { getSceneElements: () => [] } });
  assert.ok(ext instanceof ExternalCanvasMountAdapter);
  assert.equal(ext.supportsMode("excalidraw"), true);
  assert.equal(ext.supportsMode("spatial"), false);

  const builtin = resolveWhiteboardMountAdapter({});
  assert.ok(builtin instanceof BuiltInDualCanvasAdapter);
  assert.equal(builtin.kind, "builtin-dual");
});
