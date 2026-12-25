import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import defaultExport, {
  BUILTIN_FALLBACK,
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
  activate,
  createTableSlotRegistry,
  getActiveSession,
  isValidTrustedEsmEntryAsset,
  listTableSlots,
  mount,
  mountTablesPro,
  pluginManifest,
  registerTableSlot,
  resolvePlatformRenderMode,
  satisfiesHostSdkRange,
  unregisterTableSlot,
} from "../index.mjs";
import * as legacySrcReexport from "../src/index.mjs";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const manifestPath = path.resolve(__dirname, "..", "fdbase-extension.json");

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

/**
 * Minimal real-behavior DOM simulator to verify interactive 4-slot DOM rendering,
 * click events, dynamic re-renders, and zero listener leaks on unmount.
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
      this._textContent = "";
    }

    get textContent() {
      if (this.children.length === 0) return this._textContent;
      return this._textContent + this.children.map((c) => c.textContent).join("");
    }

    set textContent(val) {
      this._textContent = String(val ?? "");
      this.children = [];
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

    click() {
      const bucket = this.listeners.get("click");
      if (!bucket) return;
      for (const fn of Array.from(bucket)) {
        fn({ type: "click", target: this });
      }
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

test("pluginManifest aligns 1:1 with fdbase-extension.json and server Trusted ESM contracts", () => {
  const diskManifest = JSON.parse(readFileSync(manifestPath, "utf8"));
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
    [...pluginManifest.tableExtensionSlots],
    diskManifest.uiSlots[0].props.table_extension_slots,
  );
  assert.deepEqual(diskManifest.permissions.egressDomains, []);
  assert.equal(defaultExport.pluginManifest, pluginManifest);
  assert.equal(defaultExport.activate, activate);
  assert.equal(defaultExport.mount, mount);
  assert.equal(defaultExport.mountTablesPro, mountTablesPro);
  assert.equal(mountTablesPro, mount);
  assert.equal(legacySrcReexport.mount, mount);
  assert.equal(legacySrcReexport.activate, activate);
  assert.equal(SUPPORTED_VIEWS.length, 7);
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

  // Verify custom fieldRenderer rendered formatted currency cells.
  const fxCells = container.findAll((n) => n.getAttribute("data-slot-id") === "fx-currency-cell");
  assert.equal(fxCells.length, 2);
  assert.equal(fxCells[0].textContent, "USD 1200.00");
  assert.equal(fxCells[1].textContent, "USD 5400.00");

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
