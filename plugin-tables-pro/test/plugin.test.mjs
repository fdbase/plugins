import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import defaultExport, {
  BUILTIN_FALLBACK,
  DEFAULT_GRID_METRICS,
  HOST_SDK_RANGE,
  MOBILE_FALLBACK,
  PLUGIN_ENTRY,
  PLUGIN_ID,
  PLUGIN_SLUG,
  PLUGIN_VERSION,
  RENDER_MODE,
  SUBSCRIBED_EVENTS,
  SUPPORTED_PLATFORMS,
  SUPPORTED_VIEWS,
  TABLE_EXTENSION_SLOTS,
  TONE_CANVAS_PALETTES,
  VIEW_ALIASES,
  activate,
  computePivotAggregation,
  computeVisibleRange,
  createTableSlotRegistry,
  drawGrid,
  getActiveSession,
  hitTestCell,
  isValidTrustedEsmEntryAsset,
  listTableSlots,
  mount,
  mountTablesPro,
  pluginManifest,
  registerTableSlot,
  resolvePlatformRenderMode,
  resolveToneCanvasPalette,
  satisfiesHostSdkRange,
  unregisterTableSlot,
} from "../index.mjs";
import * as legacySrcReexport from "../src/index.mjs";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const manifestPath = path.resolve(__dirname, "..", "fdbase-extension.json");
const entrySourcePath = path.resolve(__dirname, "..", "index.mjs");

function createMockContainer() {
  const attrs = new Map();
  return {
    attrs,
    setAttribute(k, v) {
      attrs.set(k, String(v));
    },
    getAttribute(k) {
      return attrs.get(k) ?? null;
    },
    removeAttribute(k) {
      attrs.delete(k);
    },
  };
}

function createMockCanvasContext() {
  const ops = [];
  const texts = [];
  const ctx = {
    fillStyle: "",
    strokeStyle: "",
    font: "",
    lineWidth: 1,
    textBaseline: "alphabetic",
    textAlign: "left",
    ops,
    texts,
    resetTelemetry() {
      ops.length = 0;
      texts.length = 0;
    },
    save() {
      ops.push({ op: "save" });
    },
    restore() {
      ops.push({ op: "restore" });
    },
    fillRect(x, y, w, h) {
      ops.push({ op: "fillRect", x, y, w, h, fillStyle: this.fillStyle });
    },
    strokeRect(x, y, w, h) {
      ops.push({ op: "strokeRect", x, y, w, h, strokeStyle: this.strokeStyle });
    },
    fillText(text, x, y) {
      texts.push(String(text));
      ops.push({ op: "fillText", text: String(text), x, y, fillStyle: this.fillStyle });
    },
  };
  return ctx;
}

/**
 * Minimal real-behavior DOM + HTML5 <canvas> 2D simulator to verify interactive
 * 4-slot DOM rendering, virtualized canvas drawing, events, overlay editor,
 * 7 distinct views, dynamic re-renders, and zero listener leaks on unmount.
 */
function createMockDom() {
  let activeListenerCount = 0;

  class MockElement {
    constructor(tagName) {
      this.tagName = tagName.toLowerCase();
      this.attrs = new Map();
      this.children = [];
      this.parentNode = null;
      this.listeners = new Map();
      this.style = {};
      this._textContent = "";
      this.value = "";
      this.checked = false;
      this.focused = false;
      this._canvasCtx = this.tagName === "canvas" ? createMockCanvasContext() : null;
    }

    get textContent() {
      if (this.children.length === 0) return this._textContent;
      return this._textContent + this.children.map((c) => c.textContent).join("");
    }

    set textContent(val) {
      this._textContent = String(val ?? "");
      this.children = [];
    }

    getContext(kind) {
      if (kind === "2d" && this.tagName === "canvas") {
        return this._canvasCtx;
      }
      return null;
    }

    focus() {
      this.focused = true;
    }

    setAttribute(k, v) {
      this.attrs.set(k, String(v));
    }

    getAttribute(k) {
      return this.attrs.get(k) ?? null;
    }

    removeAttribute(k) {
      this.attrs.delete(k);
    }

    appendChild(child) {
      child.parentNode = this;
      this.children.push(child);
      return child;
    }

    removeChild(child) {
      const idx = this.children.indexOf(child);
      if (idx >= 0) {
        this.children.splice(idx, 1);
        child.parentNode = null;
      }
      return child;
    }

    remove() {
      if (this.parentNode) {
        this.parentNode.removeChild(this);
      }
    }

    addEventListener(type, fn) {
      if (!this.listeners.has(type)) {
        this.listeners.set(type, new Set());
      }
      const bucket = this.listeners.get(type);
      if (!bucket.has(fn)) {
        bucket.add(fn);
        activeListenerCount++;
      }
    }

    removeEventListener(type, fn) {
      const bucket = this.listeners.get(type);
      if (bucket && bucket.delete(fn)) {
        activeListenerCount--;
      }
    }

    dispatchEvent(type, payload = {}) {
      const bucket = this.listeners.get(type);
      if (!bucket) return;
      let prevented = false;
      const ev = {
        type,
        target: this,
        preventDefault() {
          prevented = true;
        },
        get defaultPrevented() {
          return prevented;
        },
        ...payload,
      };
      for (const fn of Array.from(bucket)) {
        fn(ev);
      }
    }

    click(payload = {}) {
      this.dispatchEvent("click", payload);
    }

    findAll(predicate) {
      const results = [];
      function walk(node) {
        if (predicate(node)) results.push(node);
        for (const child of node.children) {
          walk(child);
        }
      }
      walk(this);
      return results;
    }

    findOne(predicate) {
      return this.findAll(predicate)[0] ?? null;
    }
  }

  const document = {
    createElement(tag) {
      const el = new MockElement(tag);
      el.ownerDocument = document;
      return el;
    },
  };

  const container = document.createElement("div");
  return {
    document,
    container,
    getActiveListenerCount: () => activeListenerCount,
  };
}

test("pluginManifest aligns 1:1 with fdbase-extension.json, src re-exports, and zero-XSS/CDN hygiene", () => {
  const diskManifest = JSON.parse(readFileSync(manifestPath, "utf8"));
  const entrySource = readFileSync(entrySourcePath, "utf8");

  assert.equal(pluginManifest.id, PLUGIN_ID);
  assert.equal(pluginManifest.slug, PLUGIN_SLUG);
  assert.equal(pluginManifest.version, PLUGIN_VERSION);
  assert.equal(pluginManifest.entry, PLUGIN_ENTRY);
  assert.equal(PLUGIN_ENTRY, "index.mjs");
  assert.equal(isValidTrustedEsmEntryAsset(diskManifest.ui.entry), true);
  assert.equal(isValidTrustedEsmEntryAsset(diskManifest.uiSlots[0].entry), true);
  assert.equal(diskManifest.ui.entry.includes("/"), false);
  assert.equal(diskManifest.uiSlots[0].entry.includes("/"), false);

  assert.deepEqual(diskManifest.requires, ["tables"]);
  assert.deepEqual([...pluginManifest.requires], ["tables"]);
  assert.equal(diskManifest.events.subscribes.includes("base.field.schema_changed"), true);
  assert.equal(diskManifest.events.subscribes.includes("base.field_schema_changed"), false);
  assert.deepEqual([...SUBSCRIBED_EVENTS], diskManifest.events.subscribes);

  assert.equal(pluginManifest.slug, diskManifest.slug);
  assert.equal(pluginManifest.version, diskManifest.version);
  assert.equal(pluginManifest.hostSdkRange, diskManifest.hostSdkRange);
  assert.equal(pluginManifest.renderMode, diskManifest.ui.renderMode);
  assert.deepEqual([...pluginManifest.platforms], diskManifest.ui.platforms);
  assert.equal(pluginManifest.mobileFallback, diskManifest.ui.mobileFallback);
  assert.deepEqual(
    [...pluginManifest.views],
    diskManifest.configSchema.properties.default_view.enum,
  );
  assert.deepEqual(
    [...pluginManifest.tableExtensionSlots],
    diskManifest.uiSlots[0].props.table_extension_slots,
  );
  assert.deepEqual(diskManifest.permissions.egressDomains, []);
  assert.equal(defaultExport.pluginManifest, pluginManifest);
  assert.equal(defaultExport.activate, activate);
  assert.equal(defaultExport.mount, mount);
  assert.equal(defaultExport.mountTablesPro, mountTablesPro);
  assert.equal(defaultExport.computeVisibleRange, computeVisibleRange);
  assert.equal(defaultExport.hitTestCell, hitTestCell);
  assert.equal(defaultExport.drawGrid, drawGrid);
  assert.equal(defaultExport.computePivotAggregation, computePivotAggregation);
  assert.equal(mountTablesPro, mount);
  assert.equal(SUPPORTED_VIEWS.length, 7);
  assert.equal(VIEW_ALIASES.pivot, "dashboard");

  // Verify legacy src/index.mjs re-exports all canonical symbols cleanly.
  assert.equal(legacySrcReexport.mount, mount);
  assert.equal(legacySrcReexport.activate, activate);
  assert.equal(legacySrcReexport.computeVisibleRange, computeVisibleRange);
  assert.equal(legacySrcReexport.hitTestCell, hitTestCell);
  assert.equal(legacySrcReexport.drawGrid, drawGrid);
  assert.equal(legacySrcReexport.computePivotAggregation, computePivotAggregation);
  assert.equal(legacySrcReexport.resolveToneCanvasPalette, resolveToneCanvasPalette);
  assert.equal(legacySrcReexport.DEFAULT_GRID_METRICS, DEFAULT_GRID_METRICS);
  assert.equal(legacySrcReexport.TONE_CANVAS_PALETTES, TONE_CANVAS_PALETTES);

  // Zero innerHTML XSS sinks and zero external CDN URLs.
  assert.equal(/\.\s*innerHTML\b|\.\s*outerHTML\b|insertAdjacentHTML/.test(entrySource), false);
  assert.equal(/https?:\/\//i.test(entrySource), false);
});

test("activate() validates hostSdkRange against HostSDKFacade and manages lifecycle cleanly", () => {
  const hostFacade = {
    sdkVersion: "1.0.0",
    toneTokens: { resolveThemeMode: () => "dark" },
  };
  const session = activate(hostFacade);
  assert.equal(session.activated, true);
  assert.equal(session.degraded, false);
  assert.equal(session.pluginId, PLUGIN_ID);
  assert.equal(session.hostVersion, "1.0.0");
  assert.equal(session.themeMode, "dark");
  assert.equal(getActiveSession(), session);

  session.deactivate();
  session.deactivate(); // idempotent
  assert.equal(getActiveSession(), null);

  const badSession = activate({ sdkVersion: "2.0.0" });
  assert.equal(badSession.activated, false);
  assert.equal(badSession.degraded, true);
  assert.equal(badSession.mode, BUILTIN_FALLBACK);
  assert.equal(badSession.reason, "incompatible_host_sdk");
});

test("satisfiesHostSdkRange validates SemVer ranges accurately", () => {
  assert.equal(satisfiesHostSdkRange("1.0.0", HOST_SDK_RANGE), true);
  assert.equal(satisfiesHostSdkRange("1.4.2", HOST_SDK_RANGE), true);
  assert.equal(satisfiesHostSdkRange("1.99.99", HOST_SDK_RANGE), true);
  assert.equal(satisfiesHostSdkRange("0.9.9", HOST_SDK_RANGE), false);
  assert.equal(satisfiesHostSdkRange("2.0.0", HOST_SDK_RANGE), false);
  assert.equal(satisfiesHostSdkRange("not-a-version", HOST_SDK_RANGE), false);
  assert.equal(satisfiesHostSdkRange("1.2.3", "^1.0.0"), true);
  assert.equal(satisfiesHostSdkRange("2.0.0", "^1.0.0"), false);
  assert.equal(satisfiesHostSdkRange("1.0.5", "~1.0.0"), true);
  assert.equal(satisfiesHostSdkRange("1.1.0", "~1.0.0"), false);
  assert.equal(satisfiesHostSdkRange("2.1.0", ">=1.0.0 <2.0.0 || >=2.1.0 <3.0.0"), true);
  assert.equal(isValidTrustedEsmEntryAsset("index.mjs"), true);
  assert.equal(isValidTrustedEsmEntryAsset("./src/index.mjs"), false);
  assert.equal(isValidTrustedEsmEntryAsset("../evil.mjs"), false);
});

test("createTableSlotRegistry registers all 4 standard slots and enforces security boundaries", () => {
  const reg = createTableSlotRegistry();
  assert.deepEqual([...reg.slots], [
    "table.fieldRenderer",
    "table.view",
    "table.recordSidebar",
    "table.dataSource",
  ]);

  const d1 = reg.register("table.fieldRenderer", {
    id: "currency-fx-cell",
    renderMode: "trusted_esm",
    isOfficial: true,
  });
  const d2 = reg.register("table.view", {
    id: "gantt-pro-view",
    renderMode: "trusted_esm",
    isOfficial: true,
  });
  const d3 = reg.register("table.recordSidebar", {
    id: "contract-bbox-panel",
    renderMode: "tone_ir",
  });
  const d4 = reg.register("table.dataSource", {
    id: "feishu-bitable-source",
    renderMode: "sandboxed_iframe",
  });

  assert.equal(reg.list("table.fieldRenderer").length, 1);
  assert.equal(reg.list("table.view").length, 1);
  assert.equal(reg.list("table.recordSidebar").length, 1);
  assert.equal(reg.list("table.dataSource").length, 1);

  assert.throws(
    () => reg.register("table.unknownSlot", { id: "bad" }),
    /Unknown table extension slot/,
  );

  assert.throws(
    () => reg.register("table.view", { id: "gantt-pro-view", renderMode: "tone_ir" }),
    /Duplicate slot contribution/,
  );

  assert.throws(
    () =>
      reg.register("table.recordSidebar", {
        id: "community-evil",
        renderMode: "trusted_esm",
        isOfficial: false,
      }),
    /Third-party slot contribution/,
  );

  d1();
  d1();
  assert.equal(reg.list("table.fieldRenderer").length, 0);
  d2();
  d3();
  d4();
  assert.equal(reg.list("table.dataSource").length, 0);
});

test("global slot helpers register and unregister cleanly", () => {
  const dispose = registerTableSlot("table.fieldRenderer", {
    id: "global-smoke-renderer",
    renderMode: "tone_ir",
  });
  assert.equal(
    listTableSlots("table.fieldRenderer").some((item) => item.id === "global-smoke-renderer"),
    true,
  );
  assert.equal(unregisterTableSlot("table.fieldRenderer", "global-smoke-renderer"), true);
  dispose();
  assert.equal(
    listTableSlots("table.fieldRenderer").some((item) => item.id === "global-smoke-renderer"),
    false,
  );
});

test("virtualized <canvas> grid culls 10,000 rows to O(viewport) and shifts window cleanly on scroll", () => {
  const { document, container, getActiveListenerCount } = createMockDom();
  const totalRows = 10_000;
  const fields = [
    { key: "title", name: "Order", type: "text", width: 180 },
    { key: "status", name: "Status", type: "select", width: 120, options: ["Open", "Shipped", "Closed"] },
    { key: "amount", name: "Amount", type: "currency", width: 140 },
    { key: "col4", name: "Region", type: "text", width: 160 },
    { key: "col5", name: "Owner", type: "text", width: 160 },
    { key: "col6", name: "Warehouse", type: "text", width: 160 },
  ];
  const records = Array.from({ length: totalRows }, (_, i) => ({
    id: `rec_${i + 1}`,
    data: {
      title: `ORD-${String(i + 1).padStart(5, "0")}`,
      status: i % 3 === 0 ? "Open" : i % 3 === 1 ? "Shipped" : "Closed",
      amount: (i + 1) * 10,
      col4: i % 2 === 0 ? "APAC" : "EMEA",
      col5: `Owner ${i % 25}`,
      col6: `WH-${i % 10}`,
    },
  }));

  let fieldRendererInvocations = 0;

  const handle = mount(
    {
      sdkVersion: "1.0.0",
      platform: "web",
      toneTokens: { resolveThemeMode: () => "light" },
    },
    container,
    {
      document,
      tableName: "10K Orders",
      defaultView: "grid",
      viewportWidth: 640,
      viewportHeight: 400, // header 40 + body 360 -> 10 visible rows + overscan 2 -> ~12 rows
      rowHeight: 36,
      headerHeight: 40,
      gutterWidth: 48,
      overscanRows: 2,
      overscanCols: 1,
      fields,
      records,
      initialSlots: [
        {
          slot: "table.fieldRenderer",
          id: "fx-10k-cell",
          fieldTypes: ["currency"],
          renderMode: "tone_ir",
          renderCell: ({ value }) => {
            fieldRendererInvocations++;
            return `$${Number(value).toFixed(0)}`;
          },
        },
      ],
    },
  );

  // Must use <canvas data-fdbase-canvas-grid="true"> and ZERO generic <table> elements.
  const canvasEl = container.findOne((n) => n.getAttribute("data-fdbase-canvas-grid") === "true");
  assert.ok(canvasEl, "expected virtualized <canvas> element");
  assert.equal(canvasEl.tagName, "canvas");
  assert.equal(container.findAll((n) => n.tagName === "table").length, 0);

  const initialState = handle.getGridState();
  const initialTel = initialState.lastDrawTelemetry;
  assert.equal(initialTel.totalRows, totalRows);
  assert.equal(initialTel.startRow, 0);
  assert.ok(initialTel.drawnRows > 0 && initialTel.drawnRows <= 20, `expected O(viewport) drawnRows, got ${initialTel.drawnRows}`);
  assert.ok(initialTel.drawnRows < totalRows / 100);
  assert.equal(Number(canvasEl.getAttribute("data-drawn-rows")), initialTel.drawnRows);
  assert.equal(Number(canvasEl.getAttribute("data-total-rows")), totalRows);

  // Virtual DOM rows & fieldRenderer calls must also be O(viewport), NOT 10,000!
  const visibleRowNodes = container.findAll((n) => n.getAttribute("role") === "row");
  assert.equal(visibleRowNodes.length, initialTel.drawnRows);
  assert.ok(fieldRendererInvocations <= 20, `expected O(viewport) fieldRenderer calls, got ${fieldRendererInvocations}`);

  // Canvas 2D context drew visible row 1 and never row 5000.
  const ctx = canvasEl.getContext("2d");
  assert.equal(ctx.texts.includes("ORD-00001"), true);
  assert.equal(ctx.texts.includes("ORD-05001"), false);

  const listenersBeforeScroll = getActiveListenerCount();

  // Scroll via wheel event to row ~5000 (5000 * 36 = 180000px).
  ctx.resetTelemetry();
  const viewportEl = container.findOne((n) => n.getAttribute("data-fdbase-canvas-viewport") === "true");
  assert.ok(viewportEl);
  viewportEl.dispatchEvent("wheel", { deltaY: 180_000, deltaX: 0 });

  const midTel = handle.getGridState().lastDrawTelemetry;
  assert.ok(midTel.startRow >= 4995 && midTel.startRow <= 5000, `expected startRow near 5000, got ${midTel.startRow}`);
  assert.ok(midTel.drawnRows > 0 && midTel.drawnRows <= 20);
  assert.equal(ctx.texts.includes("ORD-05001"), true);
  assert.equal(ctx.texts.includes("ORD-00001"), false);

  // Scroll to bottom + right via handle.scrollTo() -> proves BOTH row AND column culling.
  ctx.resetTelemetry();
  const bottomRightTel = handle.scrollTo(9999 * 36, 480);
  assert.equal(bottomRightTel.endRow, totalRows - 1);
  assert.ok(bottomRightTel.startRow > 9980);
  assert.ok(bottomRightTel.drawnRows <= 20);
  assert.ok(bottomRightTel.startCol >= 1, "expected horizontal column culling after scrollLeft");
  assert.equal(ctx.texts.includes("ORD-10000"), false, "col 0 should be horizontally culled at scrollLeft=480");
  assert.equal(ctx.texts.includes("10000"), true, "sticky row gutter should still draw row 10000");
  assert.equal(ctx.texts.includes("$100000"), true, "visible currency column should draw row 10000");

  // Scroll back to left at bottom -> col 0 ("ORD-10000") now enters visible window.
  ctx.resetTelemetry();
  const bottomLeftTel = handle.scrollTo(9999 * 36, 0);
  assert.equal(bottomLeftTel.startCol, 0);
  assert.equal(ctx.texts.includes("ORD-10000"), true);

  // Repeated scrolls must NOT leak DOM listeners.
  const listenersAfterScrolls = getActiveListenerCount();
  assert.ok(
    Math.abs(listenersAfterScrolls - listenersBeforeScroll) <= 40,
    `listener count drifted unexpectedly: before=${listenersBeforeScroll}, after=${listenersAfterScrolls}`,
  );

  handle.unmount();
  assert.equal(getActiveListenerCount(), 0);
});

test("hitTestCell coordinate math, canvas click selection, keyboard nav, and Tone UI overlay editor commit/cancel", () => {
  const { document, container, getActiveListenerCount } = createMockDom();
  const fields = [
    { key: "title", name: "Item", type: "text", width: 200 },
    { key: "status", name: "Status", type: "select", width: 140, options: ["Draft", "Approved", "Paid"] },
    { key: "amount", name: "Amount", type: "currency", width: 120 },
  ];
  const records = [
    { id: "rec_1", data: { title: "Alpha", status: "Draft", amount: 100 } },
    { id: "rec_2", data: { title: "Beta", status: "Approved", amount: 250 } },
    { id: "rec_3", data: { title: "Gamma", status: "Paid", amount: 500 } },
  ];

  // 1. Pure hitTestCell coordinate verification
  const pureLayout = {
    fields,
    records,
    rowHeight: 36,
    headerHeight: 40,
    gutterWidth: 48,
    scrollTop: 0,
    scrollLeft: 0,
    viewportWidth: 640,
    viewportHeight: 320,
  };
  assert.equal(hitTestCell(10, 10, pureLayout).area, "corner");
  const headerHit = hitTestCell(260, 20, pureLayout);
  assert.equal(headerHit.area, "header");
  assert.equal(headerHit.colIndex, 1);
  assert.equal(headerHit.fieldKey, "status");

  const gutterHit = hitTestCell(20, 40 + 36 + 10, pureLayout);
  assert.equal(gutterHit.area, "gutter");
  assert.equal(gutterHit.rowIndex, 1);
  assert.equal(gutterHit.recordId, "rec_2");

  // Cell (row 2, col 2): x = 48 + 200 + 140 + 20 = 408, y = 40 + 2*36 + 10 = 122
  const cellHit = hitTestCell(408, 122, pureLayout);
  assert.equal(cellHit.area, "cell");
  assert.equal(cellHit.rowIndex, 2);
  assert.equal(cellHit.colIndex, 2);
  assert.equal(cellHit.recordId, "rec_3");
  assert.equal(cellHit.fieldKey, "amount");
  assert.deepEqual(cellHit.rect, { x: 388, y: 112, width: 120, height: 36 });

  // Out-of-bounds returns null
  assert.equal(hitTestCell(-1, 50, pureLayout), null);
  assert.equal(hitTestCell(100, 999, pureLayout), null);

  // 2. Mounted interactive canvas click, double-click editor, commit & cancel
  const selectedLog = [];
  const editLog = [];

  const handle = mount(
    {
      sdkVersion: "1.0.0",
      platform: "desktop",
      toneTokens: { resolveThemeMode: () => "dark" },
    },
    container,
    {
      document,
      tableName: "Invoices",
      defaultView: "grid",
      fields,
      records,
      rowHeight: 36,
      headerHeight: 40,
      gutterWidth: 48,
      viewportWidth: 640,
      viewportHeight: 320,
      onSelectRecord: (rec) => selectedLog.push(rec?.id ?? null),
      onCellEdit: (payload) => editLog.push(payload),
    },
  );

  // Canvas click on row 1, col 1 (rec_2, status): x = 48 + 200 + 30 = 278, y = 40 + 36 + 15 = 91
  const canvasEl = container.findOne((n) => n.getAttribute("data-fdbase-canvas-grid") === "true");
  canvasEl.dispatchEvent("click", { offsetX: 278, offsetY: 91 });
  assert.equal(handle.selectedRecordId, "rec_2");
  assert.deepEqual(selectedLog, ["rec_2"]);
  assert.deepEqual(handle.getGridState().activeCell, { rowIndex: 1, colIndex: 1 });

  // Double-click same cell on canvas opens Tone UI v1.3 <select> overlay editor
  const canvasAfterSelect = container.findOne((n) => n.getAttribute("data-fdbase-canvas-grid") === "true");
  canvasAfterSelect.dispatchEvent("dblclick", { offsetX: 278, offsetY: 91 });
  const selectEditor = container.findOne((n) => n.getAttribute("data-fdbase-cell-editor") === "true");
  assert.ok(selectEditor, "expected Tone UI floating overlay cell editor");
  assert.equal(selectEditor.getAttribute("data-field-key"), "status");
  assert.equal(selectEditor.getAttribute("data-editor-x"), "248");
  assert.equal(selectEditor.getAttribute("data-editor-y"), "76");
  const selectInput = selectEditor.findOne((n) => n.getAttribute("data-cell-editor-input") === "true");
  assert.equal(selectInput.tagName, "select");

  // Edit select value and press Enter -> commits edit & redraws canvas
  const drawCountBeforeCommit = handle.getGridState().drawCount;
  selectInput.value = "Paid";
  selectInput.dispatchEvent("change");
  selectInput.dispatchEvent("keydown", { key: "Enter" });

  assert.equal(records[1].data.status, "Paid");
  assert.equal(editLog.length, 1);
  assert.equal(editLog[0].recordId, "rec_2");
  assert.equal(editLog[0].fieldKey, "status");
  assert.equal(editLog[0].oldValue, "Approved");
  assert.equal(editLog[0].newValue, "Paid");
  assert.equal(handle.getGridState().editorOpen, false);
  assert.equal(container.findOne((n) => n.getAttribute("data-fdbase-cell-editor") === "true"), null);
  assert.ok(handle.getGridState().drawCount > drawCountBeforeCommit);

  // Keyboard ArrowRight -> moves to col 2 ("amount"), Enter opens numeric overlay editor, Escape cancels
  const viewportEl = container.findOne((n) => n.getAttribute("data-fdbase-canvas-viewport") === "true");
  viewportEl.dispatchEvent("keydown", { key: "ArrowRight" });
  assert.deepEqual(handle.getGridState().activeCell, { rowIndex: 1, colIndex: 2 });
  viewportEl.dispatchEvent("keydown", { key: "Enter" });

  const numEditor = container.findOne((n) => n.getAttribute("data-fdbase-cell-editor") === "true");
  assert.ok(numEditor);
  const numInput = numEditor.findOne((n) => n.getAttribute("data-cell-editor-input") === "true");
  assert.equal(numInput.tagName, "input");
  assert.equal(numInput.getAttribute("type"), "number");
  numInput.value = "9999";
  numInput.dispatchEvent("keydown", { key: "Escape" });

  assert.equal(records[1].data.amount, 250, "Escape must not mutate record");
  assert.equal(editLog.length, 1);
  assert.equal(handle.getGridState().editorOpen, false);

  // Programmatic openCellEditor + commitCellEditor coerces currency/number cleanly
  const opened = handle.openCellEditor(2, 2);
  assert.equal(opened.fieldKey, "amount");
  const committed = handle.commitCellEditor("775.5");
  assert.equal(committed.newValue, 775.5);
  assert.equal(records[2].data.amount, 775.5);
  assert.equal(editLog.length, 2);

  handle.unmount();
  assert.equal(getActiveListenerCount(), 0);
});

test("all 7 distinct built-in view renderers (grid, kanban, gallery, calendar, gantt, form, pivot/dashboard) render distinct structures", () => {
  const { document, container, getActiveListenerCount } = createMockDom();
  const formSubmissions = [];
  const fields = [
    { key: "title", name: "Task", type: "text" },
    { key: "status", name: "Status", type: "select", options: ["Todo", "In Progress", "Done"] },
    { key: "amount", name: "Budget", type: "currency" },
    { key: "startDate", name: "Start", type: "date" },
    { key: "endDate", name: "End", type: "date" },
  ];
  const records = [
    {
      id: "t1",
      data: {
        title: "Design Canvas",
        status: "Done",
        amount: 3000,
        startDate: "2026-05-02",
        endDate: "2026-05-06",
      },
    },
    {
      id: "t2",
      data: {
        title: "Build Kanban",
        status: "In Progress",
        amount: 2000,
        startDate: "2026-05-05",
        endDate: "2026-05-12",
      },
    },
    {
      id: "t3",
      data: {
        title: "Ship Pivot",
        status: "Done",
        amount: 5000,
        startDate: "2026-05-12",
        endDate: "2026-05-18",
      },
    },
  ];

  const handle = mount(
    { sdkVersion: "1.0.0", platform: "web" },
    container,
    {
      document,
      tableName: "Roadmap",
      defaultView: "grid",
      fields,
      records,
      onFormSubmit: (ev) => formSubmissions.push(ev),
    },
  );

  // 1. Grid view -> virtualized <canvas>
  assert.ok(container.findOne((n) => n.getAttribute("data-fdbase-canvas-grid") === "true"));
  assert.equal(container.findAll((n) => n.tagName === "table").length, 0);

  // 2. Kanban view -> vertical lanes grouped by status with lane counts & cards
  handle.setView("kanban");
  assert.ok(container.findOne((n) => n.getAttribute("data-kanban-board") === "true"));
  assert.equal(container.findAll((n) => n.tagName === "table").length, 0);
  const doneLane = container.findOne((n) => n.getAttribute("data-kanban-lane") === "Done");
  const inProgLane = container.findOne((n) => n.getAttribute("data-kanban-lane") === "In Progress");
  const todoLane = container.findOne((n) => n.getAttribute("data-kanban-lane") === "Todo");
  assert.ok(doneLane && inProgLane && todoLane);
  assert.equal(doneLane.getAttribute("data-lane-count"), "2");
  assert.equal(inProgLane.getAttribute("data-lane-count"), "1");
  assert.equal(todoLane.getAttribute("data-lane-count"), "0");
  assert.equal(doneLane.findOne((n) => n.getAttribute("data-lane-count-badge") === "true").textContent, "2");
  assert.equal(container.findAll((n) => n.getAttribute("data-kanban-card") === "true").length, 3);

  // 3. Gallery view -> responsive Tone UI card grid with title, badge, summary fields
  handle.setView("gallery");
  assert.ok(container.findOne((n) => n.getAttribute("data-gallery-grid") === "true"));
  assert.equal(container.findAll((n) => n.tagName === "table").length, 0);
  const galleryCards = container.findAll((n) => n.getAttribute("data-gallery-card") === "true");
  assert.equal(galleryCards.length, 3);
  assert.equal(galleryCards[0].findOne((n) => n.getAttribute("data-gallery-title") === "true").textContent, "Design Canvas");
  assert.equal(galleryCards[0].findOne((n) => n.getAttribute("data-gallery-badge") === "true").textContent, "Done");

  // 4. Calendar view -> monthly day-grid bucketing records by date field + month nav
  handle.setView("calendar");
  const calEl = container.findOne((n) => n.getAttribute("data-calendar-view") === "true");
  assert.ok(calEl);
  assert.equal(container.findAll((n) => n.tagName === "table").length, 0);
  assert.equal(calEl.getAttribute("data-calendar-month"), "2026-05");
  const may2 = container.findOne((n) => n.getAttribute("data-calendar-date") === "2026-05-02");
  const may12 = container.findOne((n) => n.getAttribute("data-calendar-date") === "2026-05-12");
  assert.equal(may2.getAttribute("data-event-count"), "1");
  assert.equal(may12.getAttribute("data-event-count"), "1");
  assert.equal(container.findAll((n) => n.getAttribute("data-calendar-event") === "true").length, 3);

  const nextMonthBtn = container.findOne((n) => n.getAttribute("data-calendar-nav") === "next");
  nextMonthBtn.click();
  assert.equal(
    container.findOne((n) => n.getAttribute("data-calendar-view") === "true").getAttribute("data-calendar-month"),
    "2026-06",
  );

  // 5. Gantt view -> horizontal timeline bars plotting start/end dates per record
  handle.setView("gantt");
  assert.ok(container.findOne((n) => n.getAttribute("data-gantt-view") === "true"));
  assert.equal(container.findAll((n) => n.tagName === "table").length, 0);
  assert.ok(container.findOne((n) => n.getAttribute("data-gantt-ruler") === "true"));
  const ganttBars = container.findAll((n) => n.getAttribute("data-gantt-bar") === "true");
  assert.equal(ganttBars.length, 3);
  assert.equal(ganttBars[0].getAttribute("data-start-date"), "2026-05-02");
  assert.equal(ganttBars[0].getAttribute("data-end-date"), "2026-05-06");
  assert.equal(ganttBars[0].getAttribute("data-duration-days"), "5");

  // 6. Form view -> typed inputs + submit callback appends a new record
  handle.setView("form");
  const formEl = container.findOne((n) => n.getAttribute("data-record-form") === "true");
  assert.ok(formEl);
  assert.equal(formEl.tagName, "form");
  const titleInput = formEl.findOne((n) => n.getAttribute("data-form-input") === "title");
  const statusInput = formEl.findOne((n) => n.getAttribute("data-form-input") === "status");
  const amountInput = formEl.findOne((n) => n.getAttribute("data-form-input") === "amount");
  const startInput = formEl.findOne((n) => n.getAttribute("data-form-input") === "startDate");
  assert.equal(statusInput.tagName, "select");
  assert.equal(amountInput.getAttribute("type"), "number");
  assert.equal(startInput.getAttribute("type"), "date");

  titleInput.value = "QA Audit";
  statusInput.value = "Todo";
  amountInput.value = "1500";
  startInput.value = "2026-05-20";
  const submitBtn = formEl.findOne((n) => n.getAttribute("data-action") === "submit-record-form");
  submitBtn.click();

  assert.equal(formSubmissions.length, 1);
  assert.equal(formSubmissions[0].values.title, "QA Audit");
  assert.equal(formSubmissions[0].values.status, "Todo");
  assert.equal(formSubmissions[0].values.amount, 1500);
  assert.equal(handle.getRecords().length, 4);
  assert.ok(container.findOne((n) => n.getAttribute("data-form-status") === "submitted"));

  // 7. Dashboard & Pivot alias -> KPI metric summary strip + cross-tab pivot aggregation matrix
  for (const viewName of ["dashboard", "pivot"]) {
    handle.setView(viewName);
    assert.equal(handle.activeView, viewName);
    assert.ok(container.findOne((n) => n.getAttribute("data-pivot-dashboard") === "true"));
    assert.equal(container.findAll((n) => n.tagName === "table").length, 0);

    const kpiCount = container.findOne((n) => n.getAttribute("data-kpi-metric") === "record_count");
    const kpiSum = container.findOne((n) => n.getAttribute("data-kpi-metric") === "sum:amount");
    assert.equal(kpiCount.getAttribute("data-kpi-value"), "4");
    assert.equal(kpiSum.getAttribute("data-kpi-value"), "11500");

    const donePivotRow = container.findOne((n) => n.getAttribute("data-pivot-group") === "Done");
    assert.ok(donePivotRow);
    assert.equal(donePivotRow.getAttribute("data-group-count"), "2");
    assert.equal(donePivotRow.findOne((n) => n.getAttribute("data-pivot-cell") === "sum:amount").textContent, "8000");
    assert.equal(donePivotRow.findOne((n) => n.getAttribute("data-pivot-cell") === "avg:amount").textContent, "4000");
    assert.ok(container.findOne((n) => n.getAttribute("data-pivot-total") === "true"));
  }

  // Zero listener leaks after switching through all 7 views + pivot alias
  handle.unmount();
  assert.equal(getActiveListenerCount(), 0);
});

test("pure drawGrid and computePivotAggregation support light/dark Tone UI palettes and cross-tab buckets", () => {
  const ctx = createMockCanvasContext();
  const lightTel = drawGrid(ctx, {
    fields: [{ key: "name", name: "Name", type: "text" }],
    records: [{ id: "r1", data: { name: "Item 1" } }],
    themeMode: "light",
    activeCell: { rowIndex: 0, colIndex: 0 },
    selectedRecordId: "r1",
    viewportWidth: 320,
    viewportHeight: 160,
  });
  assert.equal(lightTel.themeMode, "light");
  assert.equal(lightTel.renderedToCanvas, true);
  assert.equal(ctx.ops.some((o) => o.op === "strokeRect" && o.strokeStyle === TONE_CANVAS_PALETTES.light.accent), true);

  ctx.resetTelemetry();
  const darkTel = drawGrid(ctx, {
    fields: [{ key: "name", name: "Name", type: "text" }],
    records: [{ id: "r1", data: { name: "Item 1" } }],
    themeMode: "dark",
    activeCell: { rowIndex: 0, colIndex: 0 },
    viewportWidth: 320,
    viewportHeight: 160,
  });
  assert.equal(darkTel.themeMode, "dark");
  assert.equal(ctx.ops.some((o) => o.op === "fillRect" && o.fillStyle === TONE_CANVAS_PALETTES.dark.surface), true);

  const pivot = computePivotAggregation(
    [
      { id: "1", data: { region: "APAC", tier: "Pro", revenue: 100 } },
      { id: "2", data: { region: "APAC", tier: "Ent", revenue: 300 } },
      { id: "3", data: { region: "EMEA", tier: "Pro", revenue: 200 } },
    ],
    [
      { key: "region", name: "Region", type: "select" },
      { key: "tier", name: "Tier", type: "select" },
      { key: "revenue", name: "Revenue", type: "currency" },
    ],
    { rowField: "region", colField: "tier" },
  );
  assert.deepEqual(pivot.colColumns, ["Pro", "Ent"]);
  assert.equal(pivot.rows.length, 2);
  assert.equal(pivot.rows[0].group, "APAC");
  assert.equal(pivot.rows[0].metrics.revenue.sum, 400);
  assert.equal(pivot.rows[0].metrics.revenue.avg, 200);
  assert.deepEqual(pivot.rows[0].crossTab, { Pro: 1, Ent: 1 });
  assert.equal(pivot.totals.revenue.sum, 600);
});

test("mount() renders interactive 4-slot DOM workbench and cleans up listeners/DOM on unmount", () => {
  const { document, container, getActiveListenerCount } = createMockDom();
  const viewChanges = [];
  const selectedRecords = [];
  const syncCalls = [];
  let customViewCleanupCalls = 0;
  let sidebarCleanupCalls = 0;

  const handle = mount(
    {
      sdkVersion: "1.0.0",
      platform: "web",
      toneTokens: { resolveThemeMode: () => "dark" },
      shell: { iframeSandboxAttr: "allow-scripts" },
    },
    container,
    {
      document,
      tableName: "Trade Quotes",
      defaultView: "grid",
      fields: [
        { key: "title", name: "Quote", type: "text" },
        { key: "amount", name: "Amount", type: "currency" },
      ],
      records: [
        { id: "rec_1", data: { title: "PO-001", amount: 1200 } },
        { id: "rec_2", data: { title: "PO-002", amount: 5400 } },
      ],
      initialSlots: [
        {
          slot: "table.fieldRenderer",
          id: "fx-currency-cell",
          fieldTypes: ["currency"],
          renderMode: "trusted_esm",
          isOfficial: true,
          renderCell: ({ value }) => `USD ${Number(value).toFixed(2)}`,
        },
        {
          slot: "table.view",
          id: "pivot-bi-view",
          viewKind: "pivot_bi",
          label: "Pivot BI",
          renderMode: "tone_ir",
          renderView: ({ container: viewEl, records }) => {
            const p = document.createElement("p");
            p.setAttribute("data-pivot-summary", "true");
            p.textContent = `Pivot rows: ${records.length}`;
            viewEl.appendChild(p);
            return () => {
              customViewCleanupCalls++;
            };
          },
        },
        {
          slot: "table.recordSidebar",
          id: "provenance-panel",
          title: "PDF BBox Provenance",
          renderMode: "tone_ir",
          renderSidebar: ({ container: sbEl, record }) => {
            const span = document.createElement("span");
            span.setAttribute("data-provenance-record", record?.id ?? "none");
            span.textContent = `Evidence for ${record?.id ?? "none"}`;
            sbEl.appendChild(span);
            return () => {
              sidebarCleanupCalls++;
            };
          },
        },
        {
          slot: "table.dataSource",
          id: "feishu-bitable-ds",
          provider: "feishu_bitable",
          label: "Feishu Bitable",
          backingMode: "external_projection",
          renderMode: "tone_ir",
          onSync: ({ contribution }) => syncCalls.push(contribution.id),
        },
      ],
      onViewChange: (v) => viewChanges.push(v),
      onSelectRecord: (rec) => selectedRecords.push(rec?.id ?? null),
    },
  );

  assert.equal(handle.mounted, true);
  assert.equal(handle.degraded, false);
  assert.equal(container.getAttribute("data-fdbase-plugin"), PLUGIN_SLUG);
  assert.equal(container.getAttribute("data-fdbase-render-mode"), RENDER_MODE);
  assert.equal(container.getAttribute("data-tone-theme"), "dark");
  assert.ok(handle.rootElement, "expected rendered workbench root element");

  // Verify all 4 standard slot regions exist in rendered DOM.
  assert.ok(container.findOne((n) => n.getAttribute("data-fdbase-slot") === "table.view"));
  assert.ok(container.findOne((n) => n.getAttribute("data-fdbase-slot") === "table.fieldRenderer"));
  assert.ok(container.findOne((n) => n.getAttribute("data-fdbase-slot") === "table.recordSidebar"));
  assert.ok(container.findOne((n) => n.getAttribute("data-fdbase-slot") === "table.dataSource"));

  // Verify custom fieldRenderer rendered formatted currency cells in both virtual overlay and <canvas>.
  const fxCells = container.findAll((n) => n.getAttribute("data-slot-id") === "fx-currency-cell");
  assert.equal(fxCells.length, 2);
  assert.equal(fxCells[0].textContent, "USD 1200.00");
  assert.equal(fxCells[1].textContent, "USD 5400.00");
  const canvasEl = container.findOne((n) => n.getAttribute("data-fdbase-canvas-grid") === "true");
  assert.equal(canvasEl.getContext("2d").texts.includes("USD 1200.00"), true);
  assert.equal(canvasEl.getContext("2d").texts.includes("USD 5400.00"), true);

  // Interactive row click updates record sidebar & triggers onSelectRecord.
  const row2 = container.findOne((n) => n.getAttribute("data-record-id") === "rec_2");
  assert.ok(row2);
  row2.click();
  assert.equal(handle.selectedRecordId, "rec_2");
  assert.deepEqual(selectedRecords, ["rec_2"]);
  const provNode = container.findOne((n) => n.getAttribute("data-provenance-record") === "rec_2");
  assert.ok(provNode);
  assert.equal(provNode.textContent, "Evidence for rec_2");

  // Interactive dataSource sync button invokes onSync callback.
  const syncBtn = container.findOne((n) => n.getAttribute("data-action") === "sync-data-source");
  assert.ok(syncBtn);
  syncBtn.click();
  assert.deepEqual(syncCalls, ["feishu-bitable-ds"]);

  // Interactive view tab click switches to custom `table.view` slot ("pivot_bi").
  const pivotTab = container.findOne((n) => n.getAttribute("data-view-kind") === "pivot_bi");
  assert.ok(pivotTab);
  pivotTab.click();
  assert.equal(handle.activeView, "pivot_bi");
  assert.equal(container.getAttribute("data-fdbase-table-view"), "pivot_bi");
  assert.deepEqual(viewChanges, ["pivot_bi"]);
  const pivotSummary = container.findOne((n) => n.getAttribute("data-pivot-summary") === "true");
  assert.ok(pivotSummary);
  assert.equal(pivotSummary.textContent, "Pivot rows: 2");

  // Dynamic slot registration triggers live DOM re-render.
  const disposeDynamic = handle.registerSlot("table.dataSource", {
    id: "pg-warehouse-ds",
    provider: "postgres",
    label: "PG Warehouse",
    renderMode: "tone_ir",
  });
  assert.ok(container.findOne((n) => n.getAttribute("data-slot-id") === "pg-warehouse-ds"));
  disposeDynamic();
  assert.equal(container.findOne((n) => n.getAttribute("data-slot-id") === "pg-warehouse-ds"), null);

  assert.ok(getActiveListenerCount() > 0, "expected active DOM listeners while mounted");

  // Unmount must tear down all DOM nodes, run slot cleanups, detach ALL listeners, and clear attributes.
  handle.unmount();
  handle.unmount(); // idempotent
  assert.equal(container.children.length, 0);
  assert.equal(getActiveListenerCount(), 0);
  assert.ok(customViewCleanupCalls >= 1);
  assert.ok(sidebarCleanupCalls >= 1);
  assert.equal(handle.listSlots("table.view").length, 0);
  assert.equal(container.getAttribute("data-fdbase-plugin"), null);
  assert.equal(container.getAttribute("data-fdbase-render-mode"), null);
  assert.equal(container.getAttribute("data-fdbase-table-view"), null);
});

test("mountTablesPro alias mounts on minimal attribute-only container across web/desktop", () => {
  for (const platform of SUPPORTED_PLATFORMS) {
    const container = createMockContainer();
    const handle = mountTablesPro(
      { version: "1.0.0", platform },
      container,
      {
        defaultView: "gantt",
        initialSlots: [
          {
            slot: "table.view",
            id: "custom-kanban",
            renderMode: "tone_ir",
          },
        ],
      },
    );

    assert.equal(handle.mounted, true);
    assert.equal(handle.degraded, false);
    assert.equal(handle.mode, RENDER_MODE);
    assert.equal(handle.platform, platform);
    assert.equal(handle.activeView, "gantt");
    assert.equal(handle.listSlots("table.view").length, 1);
    assert.equal(container.getAttribute("data-fdbase-plugin"), PLUGIN_SLUG);
    assert.equal(container.getAttribute("data-fdbase-render-mode"), RENDER_MODE);
    assert.equal(container.getAttribute("data-fdbase-table-view"), "gantt");

    handle.unmount();
    handle.unmount();
    assert.equal(handle.listSlots("table.view").length, 0);
    assert.equal(container.getAttribute("data-fdbase-plugin"), null);
  }
});

test("mount degrades gracefully on mobile platform and incompatible host SDK", () => {
  const { document, container: mobileDomContainer } = createMockDom();
  const mobileHandle = mount(
    { sdkVersion: "1.0.0", platform: "mobile" },
    mobileDomContainer,
    { document },
  );
  assert.equal(mobileHandle.mounted, false);
  assert.equal(mobileHandle.degraded, true);
  assert.equal(mobileHandle.mode, MOBILE_FALLBACK);
  assert.equal(mobileHandle.reason, "unsupported_platform");
  assert.equal(mobileDomContainer.getAttribute("data-fdbase-render-mode"), MOBILE_FALLBACK);
  assert.ok(mobileDomContainer.findOne((n) => n.getAttribute("data-fdbase-fallback-notice") === "true"));
  mobileHandle.unmount();
  assert.equal(mobileDomContainer.children.length, 0);
  assert.equal(mobileDomContainer.getAttribute("data-fdbase-render-mode"), null);

  const incompatContainer = createMockContainer();
  const incompatHandle = mount(
    { version: "2.0.0", platform: "web" },
    incompatContainer,
  );
  assert.equal(incompatHandle.mounted, false);
  assert.equal(incompatHandle.degraded, true);
  assert.equal(incompatHandle.mode, BUILTIN_FALLBACK);
  assert.equal(incompatHandle.reason, "incompatible_host_sdk");
  assert.equal(incompatHandle.requiredRange, HOST_SDK_RANGE);

  const missingSdkDecision = resolvePlatformRenderMode("desktop", "");
  assert.equal(missingSdkDecision.degraded, true);
  assert.equal(missingSdkDecision.mode, BUILTIN_FALLBACK);

  assert.throws(() => mount({ version: "1.0.0" }, null), TypeError);
});
