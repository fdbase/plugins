/**
 * @fdbase/plugin-tables-pro — Official Tier 1.5 Trusted ESM Workbench Entry.
 * Apache-2.0 License. Zero external runtime dependencies.
 */

export const PLUGIN_ID = "fdbase.plugin-tables-pro";
export const PLUGIN_SLUG = "plugin-tables-pro";
export const PLUGIN_VERSION = "1.0.0";
export const PLUGIN_ENTRY = "index.mjs";
export const HOST_SDK_RANGE = ">=1.0.0 <2.0.0";
export const RENDER_MODE = "trusted_esm";
export const MOBILE_FALLBACK = "tone_ir_compact";
export const BUILTIN_FALLBACK = "builtin_compact";

export const SUPPORTED_PLATFORMS = Object.freeze(["web", "desktop"]);

export const SUPPORTED_VIEWS = Object.freeze([
  "grid",
  "kanban",
  "calendar",
  "gallery",
  "gantt",
  "form",
  "dashboard",
]);

export const TABLE_EXTENSION_SLOTS = Object.freeze([
  "table.fieldRenderer",
  "table.view",
  "table.recordSidebar",
  "table.dataSource",
]);

export const SUBSCRIBED_EVENTS = Object.freeze([
  "base.field.schema_changed",
  "base.record.upserted",
  "base.record.deleted",
]);

const ALLOWED_THIRD_PARTY_RENDER_MODES = new Set([
  "tone_ir",
  "sandboxed_iframe",
]);

const ALLOWED_ALL_RENDER_MODES = new Set([
  "builtin",
  "tone_ir",
  "sandboxed_iframe",
  "trusted_esm",
]);

const TRUSTED_ESM_ASSET_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.(?:js|mjs)$/;

export const pluginManifest = Object.freeze({
  schemaVersion: "fdbase.ext/v2",
  id: PLUGIN_ID,
  slug: PLUGIN_SLUG,
  version: PLUGIN_VERSION,
  entry: PLUGIN_ENTRY,
  license: "Apache-2.0",
  renderMode: RENDER_MODE,
  hostSdkRange: HOST_SDK_RANGE,
  platforms: SUPPORTED_PLATFORMS,
  mobileFallback: MOBILE_FALLBACK,
  views: SUPPORTED_VIEWS,
  tableExtensionSlots: TABLE_EXTENSION_SLOTS,
  requires: Object.freeze(["tables"]),
  subscribes: SUBSCRIBED_EVENTS,
  egressDomains: Object.freeze([]),
});

function parseSemVerCore(raw) {
  if (typeof raw !== "string") {
    return null;
  }
  const trimmed = raw.trim().replace(/^v/, "");
  const match =
    /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$/.exec(
      trimmed,
    );
  if (!match) {
    return null;
  }
  return {
    major: Number(match[1]),
    minor: Number(match[2]),
    patch: Number(match[3]),
    pre: match[4] ?? "",
  };
}

function compareSemVer(a, b) {
  if (a.major !== b.major) return a.major < b.major ? -1 : 1;
  if (a.minor !== b.minor) return a.minor < b.minor ? -1 : 1;
  if (a.patch !== b.patch) return a.patch < b.patch ? -1 : 1;
  if (a.pre === b.pre) return 0;
  if (a.pre === "") return 1;
  if (b.pre === "") return -1;
  return a.pre < b.pre ? -1 : 1;
}

function matchComparator(host, token) {
  let op = "=";
  let verStr = token;
  for (const prefix of [">=", "<=", ">", "<", "=", "^", "~"]) {
    if (token.startsWith(prefix)) {
      op = prefix;
      verStr = token.slice(prefix.length);
      break;
    }
  }
  const target = parseSemVerCore(verStr);
  if (!target) {
    return { valid: false, matched: false };
  }
  const cmp = compareSemVer(host, target);
  switch (op) {
    case "=":
      return { valid: true, matched: cmp === 0 };
    case ">=":
      return { valid: true, matched: cmp >= 0 };
    case "<=":
      return { valid: true, matched: cmp <= 0 };
    case ">":
      return { valid: true, matched: cmp > 0 };
    case "<":
      return { valid: true, matched: cmp < 0 };
    case "^": {
      if (cmp < 0) return { valid: true, matched: false };
      let upper;
      if (target.major > 0) {
        upper = { major: target.major + 1, minor: 0, patch: 0, pre: "" };
      } else if (target.minor > 0) {
        upper = { major: 0, minor: target.minor + 1, patch: 0, pre: "" };
      } else {
        upper = { major: 0, minor: 0, patch: target.patch + 1, pre: "" };
      }
      return { valid: true, matched: compareSemVer(host, upper) < 0 };
    }
    case "~": {
      if (cmp < 0) return { valid: true, matched: false };
      const upper = { major: target.major, minor: target.minor + 1, patch: 0, pre: "" };
      return { valid: true, matched: compareSemVer(host, upper) < 0 };
    }
    default:
      return { valid: false, matched: false };
  }
}

/**
 * Checks whether a host SDK SemVer string satisfies a range expression (e.g. ">=1.0.0 <2.0.0").
 */
export function satisfiesHostSdkRange(hostVersion, rangeExpr = HOST_SDK_RANGE) {
  const host = parseSemVerCore(hostVersion);
  if (!host || typeof rangeExpr !== "string" || !rangeExpr.trim()) {
    return false;
  }
  const orGroups = rangeExpr.split("||");
  let anyMatched = false;
  for (const rawGroup of orGroups) {
    const tokens = rawGroup.trim().split(/\s+/).filter(Boolean);
    if (tokens.length === 0) {
      return false;
    }
    let groupMatched = true;
    for (const tok of tokens) {
      const res = matchComparator(host, tok);
      if (!res.valid) {
        return false;
      }
      if (!res.matched) {
        groupMatched = false;
      }
    }
    if (groupMatched) {
      anyMatched = true;
    }
  }
  return anyMatched;
}

/**
 * Validates that an ESM entry asset name is a single-segment filename acceptable to
 * server-side ValidateTrustedESMAssetName (no path separators or traversal).
 */
export function isValidTrustedEsmEntryAsset(assetName) {
  if (typeof assetName !== "string") return false;
  if (assetName.includes("/") || assetName.includes("\\") || assetName.includes("..")) {
    return false;
  }
  return TRUSTED_ESM_ASSET_RE.test(assetName);
}

function extractHostSdkVersion(hostSdk) {
  if (!hostSdk || typeof hostSdk !== "object") {
    return "";
  }
  if (typeof hostSdk.sdkVersion === "string" && hostSdk.sdkVersion.trim()) {
    return hostSdk.sdkVersion.trim();
  }
  if (typeof hostSdk.version === "string" && hostSdk.version.trim()) {
    return hostSdk.version.trim();
  }
  return "";
}

/**
 * Determines whether the workbench should mount as Tier 1.5 trusted_esm or gracefully degrade.
 */
export function resolvePlatformRenderMode(platform = "web", hostSdkVersion = "") {
  const normalizedPlatform = typeof platform === "string" ? platform.trim().toLowerCase() : "";
  if (!SUPPORTED_PLATFORMS.includes(normalizedPlatform)) {
    return {
      mode: MOBILE_FALLBACK,
      degraded: true,
      reason: "unsupported_platform",
      platform: normalizedPlatform || "unknown",
    };
  }
  if (!satisfiesHostSdkRange(hostSdkVersion, HOST_SDK_RANGE)) {
    return {
      mode: BUILTIN_FALLBACK,
      degraded: true,
      reason: "incompatible_host_sdk",
      platform: normalizedPlatform,
    };
  }
  return {
    mode: RENDER_MODE,
    degraded: false,
    reason: null,
    platform: normalizedPlatform,
  };
}

/**
 * Creates an isolated registry for the 4 standard in-table extension slots.
 */
export function createTableSlotRegistry() {
  const buckets = new Map(TABLE_EXTENSION_SLOTS.map((slot) => [slot, new Map()]));
  const listeners = new Set();

  function notify() {
    for (const listener of listeners) {
      try {
        listener();
      } catch {
        // Isolate subscriber errors so slot updates never crash the workbench.
      }
    }
  }

  function assertValidSlot(slotName) {
    if (!buckets.has(slotName)) {
      throw new Error(
        `Unknown table extension slot "${slotName}". Expected one of: ${TABLE_EXTENSION_SLOTS.join(", ")}`,
      );
    }
    return buckets.get(slotName);
  }

  function register(slotName, contribution) {
    const bucket = assertValidSlot(slotName);
    if (!contribution || typeof contribution !== "object") {
      throw new TypeError("Slot contribution must be a non-null object");
    }
    const id = typeof contribution.id === "string" ? contribution.id.trim() : "";
    if (!id) {
      throw new Error(`Slot contribution for "${slotName}" requires a non-empty id`);
    }
    const renderMode = contribution.renderMode ?? "tone_ir";
    if (!ALLOWED_ALL_RENDER_MODES.has(renderMode)) {
      throw new Error(`Invalid renderMode "${renderMode}" for slot contribution "${id}"`);
    }
    const isOfficial = contribution.isOfficial === true || contribution.officialSigned === true;
    if (!isOfficial && !ALLOWED_THIRD_PARTY_RENDER_MODES.has(renderMode)) {
      throw new Error(
        `Third-party slot contribution "${id}" cannot use renderMode "${renderMode}" (must use tone_ir or sandboxed_iframe)`,
      );
    }
    if (bucket.has(id)) {
      throw new Error(`Duplicate slot contribution id "${id}" in slot "${slotName}"`);
    }
    const entry = Object.freeze({
      ...contribution,
      id,
      slot: slotName,
      renderMode,
      isOfficial,
    });
    bucket.set(id, entry);
    notify();

    let disposed = false;
    return function dispose() {
      if (disposed) return;
      disposed = true;
      if (bucket.delete(id)) {
        notify();
      }
    };
  }

  function unregister(slotName, id) {
    const bucket = assertValidSlot(slotName);
    const removed = bucket.delete(id);
    if (removed) {
      notify();
    }
    return removed;
  }

  function list(slotName) {
    if (slotName !== undefined) {
      return Object.freeze(Array.from(assertValidSlot(slotName).values()));
    }
    const snapshot = {};
    for (const [name, bucket] of buckets.entries()) {
      snapshot[name] = Object.freeze(Array.from(bucket.values()));
    }
    return Object.freeze(snapshot);
  }

  function clear() {
    let changed = false;
    for (const bucket of buckets.values()) {
      if (bucket.size > 0) {
        bucket.clear();
        changed = true;
      }
    }
    if (changed) {
      notify();
    }
  }

  function subscribe(listener) {
    if (typeof listener !== "function") {
      throw new TypeError("Slot registry subscriber must be a function");
    }
    listeners.add(listener);
    return function unsubscribe() {
      listeners.delete(listener);
    };
  }

  return Object.freeze({
    slots: TABLE_EXTENSION_SLOTS,
    register,
    unregister,
    list,
    clear,
    subscribe,
  });
}

const defaultSlotRegistry = createTableSlotRegistry();

export function registerTableSlot(slotName, contribution) {
  return defaultSlotRegistry.register(slotName, contribution);
}

export function unregisterTableSlot(slotName, id) {
  return defaultSlotRegistry.unregister(slotName, id);
}

export function listTableSlots(slotName) {
  return defaultSlotRegistry.list(slotName);
}

let activeHostSession = null;

/**
 * Activates @fdbase/plugin-tables-pro against the FDBase Host SDK Facade.
 * Called automatically by the host Tier 1.5 Trusted ESM loader (`loadTrustedEsmPlugin`).
 */
export function activate(hostSdk) {
  const hostVersion = extractHostSdkVersion(hostSdk);
  if (!satisfiesHostSdkRange(hostVersion, HOST_SDK_RANGE)) {
    return Object.freeze({
      activated: false,
      degraded: true,
      pluginId: PLUGIN_ID,
      pluginSlug: PLUGIN_SLUG,
      version: PLUGIN_VERSION,
      mode: BUILTIN_FALLBACK,
      reason: "incompatible_host_sdk",
      hostVersion,
      requiredRange: HOST_SDK_RANGE,
      deactivate() {},
    });
  }

  let active = true;
  const session = Object.freeze({
    activated: true,
    degraded: false,
    pluginId: PLUGIN_ID,
    pluginSlug: PLUGIN_SLUG,
    version: PLUGIN_VERSION,
    mode: RENDER_MODE,
    hostVersion,
    requiredRange: HOST_SDK_RANGE,
    manifest: pluginManifest,
    slots: defaultSlotRegistry,
    subscribes: SUBSCRIBED_EVENTS,
    themeMode:
      typeof hostSdk?.toneTokens?.resolveThemeMode === "function"
        ? hostSdk.toneTokens.resolveThemeMode()
        : "light",
    deactivate() {
      if (!active) return;
      active = false;
      if (activeHostSession === session) {
        activeHostSession = null;
      }
    },
  });

  activeHostSession = session;
  return session;
}

export function getActiveSession() {
  return activeHostSession;
}

function resolveDocument(container, props) {
  if (props?.document && typeof props.document.createElement === "function") {
    return props.document;
  }
  if (container?.ownerDocument && typeof container.ownerDocument.createElement === "function") {
    return container.ownerDocument;
  }
  if (typeof globalThis.document === "object" && typeof globalThis.document?.createElement === "function") {
    return globalThis.document;
  }
  return null;
}

function canRenderDom(container, doc) {
  return Boolean(doc && typeof container?.appendChild === "function");
}

function removeNode(parent, child) {
  if (!child) return;
  if (typeof child.remove === "function") {
    child.remove();
    return;
  }
  if (parent && typeof parent.removeChild === "function") {
    parent.removeChild(child);
  }
}

function setText(el, text) {
  el.textContent = text == null ? "" : String(text);
}

function formatCellValue(value) {
  if (value === null || value === undefined) return "";
  if (typeof value === "string" || typeof value === "number" || typeof value === "boolean") {
    return String(value);
  }
  if (Array.isArray(value)) {
    return value.map((item) => formatCellValue(item)).filter(Boolean).join(", ");
  }
  if (typeof value === "object") {
    if (typeof value.name === "string") return value.name;
    if (typeof value.text === "string") return value.text;
    try {
      return JSON.stringify(value);
    } catch {
      return "[object]";
    }
  }
  return String(value);
}

function createEl(doc, tag, attrs = {}, text = null) {
  const el = doc.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null) continue;
    if (typeof el.setAttribute === "function") {
      el.setAttribute(k, String(v));
    }
  }
  if (text !== null) {
    setText(el, text);
  }
  return el;
}

/**
 * Mounts the official Tables Pro workbench into `container` using the host SDK facade.
 * Renders an interactive 7-view workbench with all 4 standard in-table extension slots
 * (`table.fieldRenderer`, `table.view`, `table.recordSidebar`, `table.dataSource`),
 * gracefully degrading on mobile platforms or host SDK mismatch.
 */
export function mount(hostSdk, container, props = {}) {
  if (!container || typeof container !== "object") {
    throw new TypeError("mount requires a valid container target");
  }
  const hostVersion = extractHostSdkVersion(hostSdk);
  const platform = props.platform ?? hostSdk?.platform ?? "web";
  const decision = resolvePlatformRenderMode(platform, hostVersion);
  const doc = resolveDocument(container, props);
  const domEnabled = canRenderDom(container, doc);

  if (decision.degraded) {
    if (typeof container.setAttribute === "function") {
      container.setAttribute("data-fdbase-plugin", PLUGIN_SLUG);
      container.setAttribute("data-fdbase-render-mode", decision.mode);
    }
    let fallbackEl = null;
    if (domEnabled) {
      fallbackEl = createEl(
        doc,
        "section",
        {
          class: "fdb-tables-pro-fallback",
          "data-fdbase-fallback-notice": "true",
          "data-fdbase-render-mode": decision.mode,
          "data-fdbase-fallback-reason": decision.reason,
        },
        decision.reason === "unsupported_platform"
          ? "Tables Compact View: Full 60fps canvas grid and Gantt views are available on Web and Desktop."
          : `Tables Compact View: Host SDK ${hostVersion || "unknown"} is outside ${HOST_SDK_RANGE}.`,
      );
      container.appendChild(fallbackEl);
    }
    let unmounted = false;
    return {
      mounted: false,
      degraded: true,
      pluginSlug: PLUGIN_SLUG,
      mode: decision.mode,
      reason: decision.reason,
      hostVersion,
      requiredRange: HOST_SDK_RANGE,
      rootElement: fallbackEl,
      unmount() {
        if (unmounted) return;
        unmounted = true;
        removeNode(container, fallbackEl);
        fallbackEl = null;
        if (typeof container.removeAttribute === "function") {
          container.removeAttribute("data-fdbase-plugin");
          container.removeAttribute("data-fdbase-render-mode");
        }
      },
    };
  }

  const scopedRegistry = createTableSlotRegistry();
  if (Array.isArray(props.initialSlots)) {
    for (const item of props.initialSlots) {
      scopedRegistry.register(item.slot, item);
    }
  }

  let fields = Array.isArray(props.fields) ? props.fields.slice() : [];
  let records = Array.isArray(props.records) ? props.records.slice() : [];

  function availableViewKinds() {
    const customViews = scopedRegistry
      .list("table.view")
      .map((entry) => (typeof entry.viewKind === "string" ? entry.viewKind.trim() : entry.id))
      .filter(Boolean);
    return Array.from(new Set([...SUPPORTED_VIEWS, ...customViews]));
  }

  let activeView = availableViewKinds().includes(props.defaultView) ? props.defaultView : "grid";
  let selectedRecordId =
    typeof props.selectedRecordId === "string" && props.selectedRecordId.trim()
      ? props.selectedRecordId.trim()
      : records.length > 0 && records[0]?.id
        ? String(records[0].id)
        : null;
  let sidebarOpen = selectedRecordId !== null || scopedRegistry.list("table.recordSidebar").length > 0;

  const themeMode =
    typeof hostSdk?.toneTokens?.resolveThemeMode === "function"
      ? hostSdk.toneTokens.resolveThemeMode()
      : "light";

  if (typeof container.setAttribute === "function") {
    container.setAttribute("data-fdbase-plugin", PLUGIN_SLUG);
    container.setAttribute("data-fdbase-render-mode", RENDER_MODE);
    container.setAttribute("data-fdbase-table-view", activeView);
    container.setAttribute("data-tone-theme", themeMode);
  }

  let rootEl = null;
  let activeListeners = [];
  let activeRenderCleanups = [];
  let unmounted = false;

  function clearRenderArtifacts() {
    for (const cleanup of activeRenderCleanups) {
      try {
        cleanup();
      } catch {
        // Never allow slot cleanup errors to break teardown.
      }
    }
    activeRenderCleanups = [];
    for (const { target, type, listener } of activeListeners) {
      if (typeof target.removeEventListener === "function") {
        target.removeEventListener(type, listener);
      }
    }
    activeListeners = [];
  }

  function bindListener(target, type, listener) {
    if (typeof target?.addEventListener !== "function") return;
    target.addEventListener(type, listener);
    activeListeners.push({ target, type, listener });
  }

  function resolveFieldRenderer(fieldType) {
    if (!fieldType) return null;
    const renderers = scopedRegistry.list("table.fieldRenderer");
    for (const entry of renderers) {
      if (!Array.isArray(entry.fieldTypes) || entry.fieldTypes.includes(fieldType)) {
        return entry;
      }
    }
    return null;
  }

  function findSelectedRecord() {
    if (!selectedRecordId) return null;
    return records.find((rec) => String(rec?.id ?? "") === selectedRecordId) ?? null;
  }

  function renderWorkbench() {
    if (unmounted || !domEnabled) return;
    clearRenderArtifacts();
    if (rootEl) {
      removeNode(container, rootEl);
    }

    const views = availableViewKinds();
    if (!views.includes(activeView)) {
      activeView = "grid";
    }
    if (typeof container.setAttribute === "function") {
      container.setAttribute("data-fdbase-table-view", activeView);
    }

    rootEl = createEl(doc, "section", {
      class: "fdb-tables-pro-workbench",
      "data-fdbase-workbench-root": "true",
      "data-fdbase-active-view": activeView,
      "data-tone-theme": themeMode,
    });

    // 1. Header + 7-View / Custom View Switcher
    const header = createEl(doc, "header", {
      class: "fdb-tables-pro-toolbar",
      "data-fdbase-toolbar": "true",
    });
    const titleEl = createEl(
      doc,
      "h2",
      { class: "fdb-tables-pro-title" },
      props.tableName || "Tables Pro Workbench",
    );
    header.appendChild(titleEl);

    const tablist = createEl(doc, "div", {
      role: "tablist",
      class: "fdb-tables-pro-views",
      "data-fdbase-view-tabs": "true",
    });
    for (const viewKind of views) {
      const customSlot = scopedRegistry
        .list("table.view")
        .find((item) => (item.viewKind || item.id) === viewKind);
      const tabBtn = createEl(
        doc,
        "button",
        {
          type: "button",
          role: "tab",
          "data-view-kind": viewKind,
          "data-custom-view-slot": customSlot ? customSlot.id : null,
          "aria-selected": viewKind === activeView ? "true" : "false",
        },
        customSlot?.label || viewKind,
      );
      bindListener(tabBtn, "click", () => {
        setView(viewKind);
      });
      tablist.appendChild(tabBtn);
    }
    header.appendChild(tablist);
    rootEl.appendChild(header);

    // 2. Main Body (table.view + table.fieldRenderer + table.recordSidebar)
    const body = createEl(doc, "div", {
      class: "fdb-tables-pro-body",
      "data-fdbase-workbench-body": "true",
    });

    const viewHost = createEl(doc, "main", {
      class: "fdb-tables-pro-view-stage",
      "data-fdbase-slot": "table.view",
      "data-active-view": activeView,
    });

    const customViewSlot = scopedRegistry
      .list("table.view")
      .find((item) => (item.viewKind || item.id) === activeView);

    if (customViewSlot) {
      const customPanel = createEl(doc, "div", {
        class: "fdb-tables-pro-custom-view",
        "data-slot-id": customViewSlot.id,
        "data-render-mode": customViewSlot.renderMode,
      });
      if (typeof customViewSlot.renderView === "function") {
        try {
          const cleanup = customViewSlot.renderView({
            container: customPanel,
            fields,
            records,
            activeView,
            hostSdk,
            selectRecord,
          });
          if (typeof cleanup === "function") {
            activeRenderCleanups.push(cleanup);
          }
        } catch (err) {
          customPanel.appendChild(
            createEl(
              doc,
              "p",
              { "data-slot-error": "true" },
              `View slot "${customViewSlot.id}" failed: ${err?.message || "unknown error"}`,
            ),
          );
        }
      } else if (customViewSlot.renderMode === "sandboxed_iframe" && customViewSlot.entryUrl) {
        const sandboxAttr =
          typeof hostSdk?.shell?.iframeSandboxAttr === "string"
            ? hostSdk.shell.iframeSandboxAttr
            : "allow-scripts";
        const safeUrl =
          typeof hostSdk?.shell?.validateIframeEntryUrl === "function"
            ? hostSdk.shell.validateIframeEntryUrl(customViewSlot.entryUrl, customViewSlot.allowedIframeOrigins ?? [])
            : customViewSlot.entryUrl;
        if (safeUrl) {
          customPanel.appendChild(
            createEl(doc, "iframe", {
              src: safeUrl,
              sandbox: sandboxAttr,
              title: customViewSlot.label || customViewSlot.id,
              "data-slot-iframe": customViewSlot.id,
            }),
          );
        }
      } else {
        setText(
          customPanel,
          `${customViewSlot.label || customViewSlot.id} (${customViewSlot.renderMode}) — ${records.length} record(s)`,
        );
      }
      viewHost.appendChild(customPanel);
    } else {
      const tableEl = createEl(doc, "table", {
        class: "fdb-tables-pro-grid",
        "data-view-surface": activeView,
      });
      const thead = createEl(doc, "thead");
      const headRow = createEl(doc, "tr");
      for (const field of fields) {
        headRow.appendChild(
          createEl(
            doc,
            "th",
            {
              "data-field-key": field.key,
              "data-field-type": field.type || "text",
            },
            field.name || field.key,
          ),
        );
      }
      thead.appendChild(headRow);
      tableEl.appendChild(thead);

      const tbody = createEl(doc, "tbody");
      if (records.length === 0) {
        const emptyRow = createEl(doc, "tr", { "data-empty-state": "true" });
        emptyRow.appendChild(createEl(doc, "td", {}, "No records"));
        tbody.appendChild(emptyRow);
      } else {
        for (const rec of records) {
          const recId = String(rec?.id ?? "");
          const isSelected = recId !== "" && recId === selectedRecordId;
          const tr = createEl(doc, "tr", {
            "data-record-id": recId,
            "aria-selected": isSelected ? "true" : "false",
          });
          bindListener(tr, "click", () => {
            selectRecord(recId);
          });
          const dataMap = rec?.data && typeof rec.data === "object" ? rec.data : rec || {};
          for (const field of fields) {
            const val = dataMap[field.key];
            const td = createEl(doc, "td", {
              "data-field-key": field.key,
              "data-field-type": field.type || "text",
            });
            const fieldSlot = resolveFieldRenderer(field.type);
            if (fieldSlot) {
              const slotCell = createEl(doc, "span", {
                "data-fdbase-slot": "table.fieldRenderer",
                "data-slot-id": fieldSlot.id,
                "data-render-mode": fieldSlot.renderMode,
                "data-field-key": field.key,
              });
              if (typeof fieldSlot.renderCell === "function") {
                try {
                  const rendered = fieldSlot.renderCell({
                    field,
                    record: rec,
                    value: val,
                    container: slotCell,
                    hostSdk,
                  });
                  if (typeof rendered === "function") {
                    activeRenderCleanups.push(rendered);
                  } else if (rendered !== undefined && rendered !== null && typeof rendered !== "object") {
                    setText(slotCell, rendered);
                  }
                } catch {
                  setText(slotCell, formatCellValue(val));
                }
              } else {
                setText(slotCell, formatCellValue(val));
              }
              td.appendChild(slotCell);
            } else {
              setText(td, formatCellValue(val));
            }
            tr.appendChild(td);
          }
          tbody.appendChild(tr);
        }
      }
      tableEl.appendChild(tbody);
      viewHost.appendChild(tableEl);
    }
    body.appendChild(viewHost);

    // 3. Record Sidebar Slot Container (`table.recordSidebar`)
    const sidebarSlots = scopedRegistry.list("table.recordSidebar");
    const selectedRecord = findSelectedRecord();
    const sidebarEl = createEl(doc, "aside", {
      class: "fdb-tables-pro-sidebar",
      "data-fdbase-slot": "table.recordSidebar",
      "data-open": sidebarOpen ? "true" : "false",
      "data-selected-record": selectedRecordId || "",
    });
    const sidebarHeader = createEl(doc, "div", { class: "fdb-tables-pro-sidebar-header" });
    sidebarHeader.appendChild(
      createEl(
        doc,
        "span",
        { "data-sidebar-title": "true" },
        selectedRecord ? `Record: ${selectedRecord.id}` : "Record Details",
      ),
    );
    const toggleBtn = createEl(
      doc,
      "button",
      {
        type: "button",
        "data-action": "toggle-sidebar",
      },
      sidebarOpen ? "Close" : "Open",
    );
    bindListener(toggleBtn, "click", () => {
      sidebarOpen = !sidebarOpen;
      renderWorkbench();
    });
    sidebarHeader.appendChild(toggleBtn);
    sidebarEl.appendChild(sidebarHeader);

    if (sidebarOpen) {
      for (const slotContrib of sidebarSlots) {
        const panel = createEl(doc, "section", {
          class: "fdb-tables-pro-sidebar-panel",
          "data-slot-id": slotContrib.id,
          "data-render-mode": slotContrib.renderMode,
        });
        panel.appendChild(createEl(doc, "h3", {}, slotContrib.title || slotContrib.label || slotContrib.id));
        const panelBody = createEl(doc, "div", { "data-sidebar-panel-body": slotContrib.id });
        if (typeof slotContrib.renderSidebar === "function") {
          try {
            const cleanup = slotContrib.renderSidebar({
              container: panelBody,
              record: selectedRecord,
              fields,
              hostSdk,
            });
            if (typeof cleanup === "function") {
              activeRenderCleanups.push(cleanup);
            }
          } catch (err) {
            setText(panelBody, `Sidebar slot error: ${err?.message || "unknown error"}`);
          }
        } else {
          setText(
            panelBody,
            selectedRecord
              ? `Inspecting ${selectedRecord.id} via ${slotContrib.id}`
              : `Ready (${slotContrib.renderMode})`,
          );
        }
        panel.appendChild(panelBody);
        sidebarEl.appendChild(panel);
      }
    }
    body.appendChild(sidebarEl);
    rootEl.appendChild(body);

    // 4. Data Source Slot Footer (`table.dataSource`)
    const dataSourceSlots = scopedRegistry.list("table.dataSource");
    const footerEl = createEl(doc, "footer", {
      class: "fdb-tables-pro-datasources",
      "data-fdbase-slot": "table.dataSource",
    });
    for (const ds of dataSourceSlots) {
      const dsItem = createEl(doc, "div", {
        class: "fdb-tables-pro-datasource-item",
        "data-slot-id": ds.id,
        "data-provider": ds.provider || ds.id,
        "data-backing-mode": ds.backingMode || "external_projection",
        "data-render-mode": ds.renderMode,
      });
      dsItem.appendChild(
        createEl(
          doc,
          "span",
          { "data-datasource-label": ds.id },
          ds.label || ds.provider || ds.id,
        ),
      );
      const syncBtn = createEl(
        doc,
        "button",
        {
          type: "button",
          "data-action": "sync-data-source",
          "data-slot-id": ds.id,
        },
        "Sync",
      );
      bindListener(syncBtn, "click", () => {
        if (typeof ds.onSync === "function") {
          ds.onSync({ contribution: ds, hostSdk });
        }
        if (typeof props.onSyncDataSource === "function") {
          props.onSyncDataSource(ds);
        }
      });
      dsItem.appendChild(syncBtn);
      footerEl.appendChild(dsItem);
    }
    rootEl.appendChild(footerEl);

    container.appendChild(rootEl);
  }

  function setView(viewKind) {
    if (unmounted) return activeView;
    const views = availableViewKinds();
    if (!views.includes(viewKind)) {
      return activeView;
    }
    activeView = viewKind;
    if (typeof container.setAttribute === "function") {
      container.setAttribute("data-fdbase-table-view", activeView);
    }
    renderWorkbench();
    if (typeof props.onViewChange === "function") {
      props.onViewChange(activeView);
    }
    return activeView;
  }

  function selectRecord(recordId) {
    if (unmounted) return selectedRecordId;
    selectedRecordId = recordId == null || recordId === "" ? null : String(recordId);
    if (selectedRecordId !== null) {
      sidebarOpen = true;
    }
    renderWorkbench();
    if (typeof props.onSelectRecord === "function") {
      props.onSelectRecord(findSelectedRecord());
    }
    return selectedRecordId;
  }

  function setData(next = {}) {
    if (unmounted) return;
    if (Array.isArray(next.fields)) {
      fields = next.fields.slice();
    }
    if (Array.isArray(next.records)) {
      records = next.records.slice();
    }
    renderWorkbench();
  }

  const unsubscribeSlots = scopedRegistry.subscribe(() => {
    renderWorkbench();
  });

  renderWorkbench();

  const handle = {
    mounted: true,
    degraded: false,
    pluginSlug: PLUGIN_SLUG,
    version: PLUGIN_VERSION,
    mode: RENDER_MODE,
    platform: decision.platform,
    get activeView() {
      return activeView;
    },
    get selectedRecordId() {
      return selectedRecordId;
    },
    get rootElement() {
      return rootEl;
    },
    views: SUPPORTED_VIEWS,
    slots: scopedRegistry,
    registerSlot: scopedRegistry.register,
    listSlots: scopedRegistry.list,
    setView,
    selectRecord,
    setData,
    render: renderWorkbench,
    unmount() {
      if (unmounted) return;
      unmounted = true;
      unsubscribeSlots();
      clearRenderArtifacts();
      removeNode(container, rootEl);
      rootEl = null;
      scopedRegistry.clear();
      if (typeof container.removeAttribute === "function") {
        container.removeAttribute("data-fdbase-plugin");
        container.removeAttribute("data-fdbase-render-mode");
        container.removeAttribute("data-fdbase-table-view");
        container.removeAttribute("data-tone-theme");
      }
    },
  };

  return handle;
}

/**
 * Legacy compatibility alias for `mount`.
 */
export const mountTablesPro = mount;

export default Object.freeze({
  pluginManifest,
  activate,
  mount,
  mountTablesPro,
  getActiveSession,
  createTableSlotRegistry,
  registerTableSlot,
  unregisterTableSlot,
  listTableSlots,
  satisfiesHostSdkRange,
  isValidTrustedEsmEntryAsset,
  resolvePlatformRenderMode,
});
