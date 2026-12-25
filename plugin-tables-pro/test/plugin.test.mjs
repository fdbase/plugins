import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import defaultExport, {
  BUILTIN_FALLBACK,
  HOST_SDK_RANGE,
  MOBILE_FALLBACK,
  PLUGIN_ID,
  PLUGIN_SLUG,
  PLUGIN_VERSION,
  RENDER_MODE,
  SUPPORTED_PLATFORMS,
  SUPPORTED_VIEWS,
  TABLE_EXTENSION_SLOTS,
  createTableSlotRegistry,
  listTableSlots,
  mountTablesPro,
  pluginManifest,
  registerTableSlot,
  resolvePlatformRenderMode,
  satisfiesHostSdkRange,
  unregisterTableSlot,
} from "../src/index.mjs";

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

test("pluginManifest aligns 1:1 with fdbase-extension.json metadata", () => {
  const diskManifest = JSON.parse(readFileSync(manifestPath, "utf8"));
  assert.equal(pluginManifest.id, PLUGIN_ID);
  assert.equal(pluginManifest.slug, PLUGIN_SLUG);
  assert.equal(pluginManifest.version, PLUGIN_VERSION);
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
  assert.equal(SUPPORTED_VIEWS.length, 7);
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

  // Rejects unknown slots
  assert.throws(
    () => reg.register("table.unknownSlot", { id: "bad" }),
    /Unknown table extension slot/,
  );

  // Rejects duplicate IDs
  assert.throws(
    () => reg.register("table.view", { id: "gantt-pro-view", renderMode: "tone_ir" }),
    /Duplicate slot contribution/,
  );

  // Rejects third-party trusted_esm privilege escalation
  assert.throws(
    () =>
      reg.register("table.recordSidebar", {
        id: "community-evil",
        renderMode: "trusted_esm",
        isOfficial: false,
      }),
    /Third-party slot contribution/,
  );

  // Idempotent disposal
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

test("mountTablesPro mounts on web/desktop with compatible SDK and cleans up on unmount", () => {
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
    handle.unmount(); // idempotent
    assert.equal(handle.listSlots("table.view").length, 0);
    assert.equal(container.getAttribute("data-fdbase-plugin"), null);
  }
});

test("mountTablesPro degrades gracefully on mobile platform and incompatible host SDK", () => {
  const mobileContainer = createMockContainer();
  const mobileHandle = mountTablesPro(
    { version: "1.0.0", platform: "mobile" },
    mobileContainer,
  );
  assert.equal(mobileHandle.mounted, false);
  assert.equal(mobileHandle.degraded, true);
  assert.equal(mobileHandle.mode, MOBILE_FALLBACK);
  assert.equal(mobileHandle.reason, "unsupported_platform");
  assert.equal(mobileContainer.getAttribute("data-fdbase-render-mode"), MOBILE_FALLBACK);

  const incompatContainer = createMockContainer();
  const incompatHandle = mountTablesPro(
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

  assert.throws(() => mountTablesPro({ version: "1.0.0" }, null), TypeError);
});
