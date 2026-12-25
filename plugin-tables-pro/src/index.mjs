/**
 * @fdbase/plugin-tables-pro — Official Tier 1.5 Trusted ESM Workbench Entry.
 * Apache-2.0 License. Zero external runtime dependencies.
 */

export const PLUGIN_ID = "fdbase.plugin-tables-pro";
export const PLUGIN_SLUG = "plugin-tables-pro";
export const PLUGIN_VERSION = "1.0.0";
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

export const pluginManifest = Object.freeze({
  schemaVersion: "fdbase.ext/v2",
  id: PLUGIN_ID,
  slug: PLUGIN_SLUG,
  version: PLUGIN_VERSION,
  license: "Apache-2.0",
  renderMode: RENDER_MODE,
  hostSdkRange: HOST_SDK_RANGE,
  platforms: SUPPORTED_PLATFORMS,
  mobileFallback: MOBILE_FALLBACK,
  views: SUPPORTED_VIEWS,
  tableExtensionSlots: TABLE_EXTENSION_SLOTS,
  requires: Object.freeze(["mod-tables"]),
  egressDomains: Object.freeze([]),
});

function parseSemVerCore(raw) {
  if (typeof raw !== "string") {
    return null;
  }
  const trimmed = raw.trim().replace(/^v/, "");
  const match = /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$/.exec(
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
    const isOfficial = contribution.isOfficial === true;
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

    let disposed = false;
    return function dispose() {
      if (disposed) return;
      disposed = true;
      bucket.delete(id);
    };
  }

  function unregister(slotName, id) {
    const bucket = assertValidSlot(slotName);
    return bucket.delete(id);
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
    for (const bucket of buckets.values()) {
      bucket.clear();
    }
  }

  return Object.freeze({
    slots: TABLE_EXTENSION_SLOTS,
    register,
    unregister,
    list,
    clear,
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

/**
 * Mounts the official Tables Pro workbench into `container` using the host SDK facade.
 * Never throws on mobile platforms or host SDK mismatch; returns a structured fallback descriptor.
 */
export function mountTablesPro(hostSdk, container, props = {}) {
  if (!container || typeof container !== "object") {
    throw new TypeError("mountTablesPro requires a valid container target");
  }
  const hostVersion =
    typeof hostSdk?.version === "string"
      ? hostSdk.version
      : typeof hostSdk?.sdkVersion === "string"
        ? hostSdk.sdkVersion
        : "";
  const platform = props.platform ?? hostSdk?.platform ?? "web";
  const decision = resolvePlatformRenderMode(platform, hostVersion);

  if (decision.degraded) {
    if (typeof container.setAttribute === "function") {
      container.setAttribute("data-fdbase-plugin", PLUGIN_SLUG);
      container.setAttribute("data-fdbase-render-mode", decision.mode);
    }
    return {
      mounted: false,
      degraded: true,
      pluginSlug: PLUGIN_SLUG,
      mode: decision.mode,
      reason: decision.reason,
      hostVersion,
      requiredRange: HOST_SDK_RANGE,
      unmount() {},
    };
  }

  const activeView = SUPPORTED_VIEWS.includes(props.defaultView) ? props.defaultView : "grid";
  const scopedRegistry = createTableSlotRegistry();

  if (Array.isArray(props.initialSlots)) {
    for (const item of props.initialSlots) {
      scopedRegistry.register(item.slot, item);
    }
  }

  if (typeof container.setAttribute === "function") {
    container.setAttribute("data-fdbase-plugin", PLUGIN_SLUG);
    container.setAttribute("data-fdbase-render-mode", RENDER_MODE);
    container.setAttribute("data-fdbase-table-view", activeView);
  }

  let unmounted = false;
  return {
    mounted: true,
    degraded: false,
    pluginSlug: PLUGIN_SLUG,
    version: PLUGIN_VERSION,
    mode: RENDER_MODE,
    platform: decision.platform,
    activeView,
    views: SUPPORTED_VIEWS,
    slots: scopedRegistry,
    registerSlot: scopedRegistry.register,
    listSlots: scopedRegistry.list,
    unmount() {
      if (unmounted) return;
      unmounted = true;
      scopedRegistry.clear();
      if (typeof container.removeAttribute === "function") {
        container.removeAttribute("data-fdbase-plugin");
        container.removeAttribute("data-fdbase-render-mode");
        container.removeAttribute("data-fdbase-table-view");
      }
    },
  };
}

export default Object.freeze({
  pluginManifest,
  mountTablesPro,
  createTableSlotRegistry,
  registerTableSlot,
  unregisterTableSlot,
  listTableSlots,
  satisfiesHostSdkRange,
  resolvePlatformRenderMode,
});
