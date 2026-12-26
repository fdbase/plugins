/**
 * @fdbase/plugin-tables-pro — Official Tier 1.5 Trusted ESM Workbench Entry.
 * Apache-2.0 License. Zero external runtime dependencies.
 *
 * Features:
 * - 60fps Viewport-Culled HTML5 <canvas> Grid Renderer (`drawGrid`, `computeVisibleRange`, `hitTestCell`)
 * - Tone UI v1.3 Light/Dark Canvas Palette & Floating Overlay Cell Editor
 * - 7 Distinct Built-in View Renderers (`grid`, `kanban`, `gallery`, `calendar`, `gantt`, `form`, `dashboard`/`pivot`)
 * - 4 Standard In-Table Extension Slots (`table.fieldRenderer`, `table.view`, `table.recordSidebar`, `table.dataSource`)
 * - Zero `innerHTML` sinks, zero CDN/network egress, zero listener leaks on unmount.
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

export const VIEW_ALIASES = Object.freeze({
  pivot: "dashboard",
});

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

export const DEFAULT_GRID_METRICS = Object.freeze({
  rowHeight: 36,
  colWidth: 160,
  headerHeight: 40,
  gutterWidth: 48,
  viewportWidth: 960,
  viewportHeight: 540,
  overscanRows: 3,
  overscanCols: 1,
});

export const TONE_CANVAS_PALETTES = Object.freeze({
  light: Object.freeze({
    mode: "light",
    surface: "#FFFFFF",
    surfaceSubtle: "#F8F9FA",
    headerBg: "#F3F4F6",
    headerText: "#111827",
    textPrimary: "#111827",
    textSecondary: "#4B5563",
    textMuted: "#6B7280",
    border: "#E5E7EB",
    headerBorder: "#D1D5DB",
    rowHover: "#F9FAFB",
    rowSelected: "#EFF6FF",
    accent: "#2563EB",
    accentSoft: "rgba(37, 99, 235, 0.10)",
    gutterBg: "#F9FAFB",
    gutterText: "#6B7280",
    editorBg: "#FFFFFF",
    editorBorder: "#2563EB",
    editorShadow: "0 4px 16px rgba(17, 24, 39, 0.12)",
    fontFamily: "Inter, -apple-system, BlinkMacSystemFont, 'Segoe UI', sans-serif",
    monoFontFamily: "'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, monospace",
  }),
  dark: Object.freeze({
    mode: "dark",
    surface: "#111315",
    surfaceSubtle: "#16191D",
    headerBg: "#1B1F24",
    headerText: "#F3F4F6",
    textPrimary: "#F3F4F6",
    textSecondary: "#D1D5DB",
    textMuted: "#9CA3AF",
    border: "#262B33",
    headerBorder: "#323944",
    rowHover: "#1A1E24",
    rowSelected: "#172554",
    accent: "#60A5FA",
    accentSoft: "rgba(96, 165, 250, 0.16)",
    gutterBg: "#15181C",
    gutterText: "#9CA3AF",
    editorBg: "#1B1F24",
    editorBorder: "#60A5FA",
    editorShadow: "0 6px 20px rgba(0, 0, 0, 0.45)",
    fontFamily: "Inter, -apple-system, BlinkMacSystemFont, 'Segoe UI', sans-serif",
    monoFontFamily: "'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, monospace",
  }),
});

export function resolveToneCanvasPalette(themeMode = "light") {
  return String(themeMode || "").toLowerCase() === "dark"
    ? TONE_CANVAS_PALETTES.dark
    : TONE_CANVAS_PALETTES.light;
}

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

const NUMERIC_FIELD_TYPES = new Set(["number", "currency", "percent", "rating"]);
const DATE_FIELD_TYPES = new Set(["date", "datetime", "created_time", "updated_time"]);
const SELECT_FIELD_TYPES = new Set(["select", "single_select", "status"]);
const BOOLEAN_FIELD_TYPES = new Set(["checkbox", "boolean"]);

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

// ============================================================================
// Virtualized <canvas> Grid Math & 2D Renderer
// ============================================================================

function toPositiveNumber(value, fallback, min = 1) {
  const n = Number(value);
  return Number.isFinite(n) && n >= min ? n : fallback;
}

function toNonNegativeNumber(value, fallback) {
  const n = Number(value);
  return Number.isFinite(n) && n >= 0 ? n : fallback;
}

function resolveColumnLayout(fields, totalCols, defaultColWidth, colWidths) {
  const count = Array.isArray(fields) && fields.length > 0 ? fields.length : Math.max(0, Number(totalCols) || 0);
  const widths = new Array(count);
  const offsets = new Array(count);
  let cursor = 0;
  for (let i = 0; i < count; i++) {
    const overrideW = Array.isArray(colWidths) ? colWidths[i] : undefined;
    const fieldW = Array.isArray(fields) ? fields[i]?.width : undefined;
    const w = toPositiveNumber(overrideW ?? fieldW, defaultColWidth, 40);
    widths[i] = w;
    offsets[i] = cursor;
    cursor += w;
  }
  return { count, widths, offsets, totalWidth: cursor };
}

function findColumnIndexAtX(contentX, offsets, widths) {
  const n = offsets.length;
  if (n === 0 || contentX < 0) return -1;
  let lo = 0;
  let hi = n - 1;
  while (lo <= hi) {
    const mid = (lo + hi) >>> 1;
    const start = offsets[mid];
    const end = start + widths[mid];
    if (contentX < start) {
      hi = mid - 1;
    } else if (contentX >= end) {
      lo = mid + 1;
    } else {
      return mid;
    }
  }
  return -1;
}

/**
 * Computes the viewport-culled visible window `[startRow..endRow]` and `[startCol..endCol]`
 * with overscan in O(log C) time so 10,000+ rows only draw O(visible) cells.
 */
export function computeVisibleRange(options = {}) {
  const fields = Array.isArray(options.fields) ? options.fields : null;
  const totalRows = Math.max(0, Math.floor(Number(options.totalRows ?? options.records?.length ?? 0) || 0));
  const rowHeight = toPositiveNumber(options.rowHeight, DEFAULT_GRID_METRICS.rowHeight, 16);
  const colWidth = toPositiveNumber(options.colWidth, DEFAULT_GRID_METRICS.colWidth, 40);
  const headerHeight = toNonNegativeNumber(options.headerHeight, DEFAULT_GRID_METRICS.headerHeight);
  const gutterWidth = toNonNegativeNumber(options.gutterWidth, DEFAULT_GRID_METRICS.gutterWidth);
  const viewportHeight = toPositiveNumber(options.viewportHeight, DEFAULT_GRID_METRICS.viewportHeight, 32);
  const viewportWidth = toPositiveNumber(options.viewportWidth, DEFAULT_GRID_METRICS.viewportWidth, 64);
  const overscanRows = Math.max(0, Math.floor(toNonNegativeNumber(options.overscanRows, DEFAULT_GRID_METRICS.overscanRows)));
  const overscanCols = Math.max(0, Math.floor(toNonNegativeNumber(options.overscanCols, DEFAULT_GRID_METRICS.overscanCols)));

  const colLayout = resolveColumnLayout(fields, options.totalCols, colWidth, options.colWidths);
  const totalCols = colLayout.count;

  const bodyHeight = Math.max(rowHeight, viewportHeight - headerHeight);
  const bodyWidth = Math.max(1, viewportWidth - gutterWidth);

  const totalHeight = totalRows * rowHeight;
  const maxScrollTop = Math.max(0, totalHeight - bodyHeight);
  const scrollTop = Math.min(Math.max(0, Number(options.scrollTop) || 0), maxScrollTop);

  let startRow = 0;
  let endRow = -1;
  let visibleRowCount = 0;
  if (totalRows > 0) {
    const rawStartRow = Math.floor(scrollTop / rowHeight);
    const rawEndRow = Math.ceil((scrollTop + bodyHeight) / rowHeight) - 1;
    startRow = Math.max(0, rawStartRow - overscanRows);
    endRow = Math.min(totalRows - 1, Math.max(rawStartRow, rawEndRow) + overscanRows);
    visibleRowCount = endRow - startRow + 1;
  }

  const maxScrollLeft = Math.max(0, colLayout.totalWidth - bodyWidth);
  const scrollLeft = Math.min(Math.max(0, Number(options.scrollLeft) || 0), maxScrollLeft);

  let startCol = 0;
  let endCol = -1;
  let visibleColCount = 0;
  if (totalCols > 0) {
    let rawStartCol = findColumnIndexAtX(scrollLeft, colLayout.offsets, colLayout.widths);
    if (rawStartCol === -1) rawStartCol = 0;
    const rightEdge = Math.max(scrollLeft, scrollLeft + bodyWidth - 0.001);
    let rawEndCol = findColumnIndexAtX(rightEdge, colLayout.offsets, colLayout.widths);
    if (rawEndCol === -1) rawEndCol = totalCols - 1;
    startCol = Math.max(0, rawStartCol - overscanCols);
    endCol = Math.min(totalCols - 1, Math.max(rawStartCol, rawEndCol) + overscanCols);
    visibleColCount = endCol - startCol + 1;
  }

  return {
    startRow,
    endRow,
    startCol,
    endCol,
    visibleRowCount,
    visibleColCount,
    totalRows,
    totalCols,
    totalHeight,
    totalWidth: colLayout.totalWidth,
    bodyHeight,
    bodyWidth,
    maxScrollTop,
    maxScrollLeft,
    scrollTop,
    scrollLeft,
    rowHeight,
    colWidth,
    headerHeight,
    gutterWidth,
    viewportWidth,
    viewportHeight,
  };
}

/**
 * Maps local canvas coordinates `(x, y)` to a cell/header/gutter hit target + viewport rect.
 */
export function hitTestCell(x, y, layout = {}) {
  if (!Number.isFinite(x) || !Number.isFinite(y) || x < 0 || y < 0) {
    return null;
  }
  const fields = Array.isArray(layout.fields) ? layout.fields : [];
  const records = Array.isArray(layout.records) ? layout.records : [];
  const totalRows = Math.max(0, Math.floor(Number(layout.totalRows ?? records.length) || 0));
  const rowHeight = toPositiveNumber(layout.rowHeight, DEFAULT_GRID_METRICS.rowHeight, 16);
  const colWidth = toPositiveNumber(layout.colWidth, DEFAULT_GRID_METRICS.colWidth, 40);
  const headerHeight = toNonNegativeNumber(layout.headerHeight, DEFAULT_GRID_METRICS.headerHeight);
  const gutterWidth = toNonNegativeNumber(layout.gutterWidth, DEFAULT_GRID_METRICS.gutterWidth);
  const scrollTop = Math.max(0, Number(layout.scrollTop) || 0);
  const scrollLeft = Math.max(0, Number(layout.scrollLeft) || 0);

  if (layout.viewportWidth != null && x > layout.viewportWidth) return null;
  if (layout.viewportHeight != null && y > layout.viewportHeight) return null;

  const colLayout = resolveColumnLayout(fields, layout.totalCols, colWidth, layout.colWidths);
  const colIndex =
    x >= gutterWidth
      ? findColumnIndexAtX(x - gutterWidth + scrollLeft, colLayout.offsets, colLayout.widths)
      : -1;

  if (y < headerHeight) {
    if (x < gutterWidth) {
      return {
        area: "corner",
        rowIndex: -1,
        colIndex: -1,
        record: null,
        recordId: null,
        field: null,
        fieldKey: null,
        rect: { x: 0, y: 0, width: gutterWidth, height: headerHeight },
      };
    }
    if (colIndex < 0) return null;
    const field = fields[colIndex] ?? null;
    return {
      area: "header",
      rowIndex: -1,
      colIndex,
      record: null,
      recordId: null,
      field,
      fieldKey: field?.key ?? null,
      rect: {
        x: gutterWidth + colLayout.offsets[colIndex] - scrollLeft,
        y: 0,
        width: colLayout.widths[colIndex],
        height: headerHeight,
      },
    };
  }

  const contentY = y - headerHeight + scrollTop;
  const rowIndex = Math.floor(contentY / rowHeight);
  if (rowIndex < 0 || rowIndex >= totalRows) {
    return null;
  }

  const record = records[rowIndex] ?? null;
  const recordId = record?.id != null ? String(record.id) : null;
  const cellY = headerHeight + rowIndex * rowHeight - scrollTop;

  if (x < gutterWidth) {
    return {
      area: "gutter",
      rowIndex,
      colIndex: -1,
      record,
      recordId,
      field: null,
      fieldKey: null,
      rect: { x: 0, y: cellY, width: gutterWidth, height: rowHeight },
    };
  }

  if (colIndex < 0) return null;
  const field = fields[colIndex] ?? null;
  return {
    area: "cell",
    rowIndex,
    colIndex,
    record,
    recordId,
    field,
    fieldKey: field?.key ?? null,
    rect: {
      x: gutterWidth + colLayout.offsets[colIndex] - scrollLeft,
      y: cellY,
      width: colLayout.widths[colIndex],
      height: rowHeight,
    },
  };
}

function getRecordData(record) {
  if (record && typeof record === "object" && record.data && typeof record.data === "object") {
    return record.data;
  }
  return record && typeof record === "object" ? record : {};
}

function setRecordFieldValue(record, fieldKey, value) {
  if (!record || typeof record !== "object" || !fieldKey) return;
  if (record.data && typeof record.data === "object") {
    record.data[fieldKey] = value;
  } else {
    record[fieldKey] = value;
  }
}

function truncateCanvasText(text, maxWidthPx) {
  const str = String(text ?? "");
  const approxChars = Math.max(1, Math.floor(maxWidthPx / 7.2));
  if (str.length <= approxChars) return str;
  if (approxChars <= 1) return "…";
  return `${str.slice(0, approxChars - 1)}…`;
}

/**
 * Pure 2D HTML5 <canvas> grid renderer. Draws ONLY the viewport-culled slice
 * `[startRow..endRow] × [startCol..endCol]` plus sticky header & row gutter.
 * Works with real CanvasRenderingContext2D and headless/mock contexts.
 */
export function drawGrid(ctx, state = {}) {
  const fields = Array.isArray(state.fields) ? state.fields : [];
  const records = Array.isArray(state.records) ? state.records : [];
  const themeMode = state.themeMode || "light";
  const palette = resolveToneCanvasPalette(themeMode);
  const range = computeVisibleRange({
    fields,
    totalRows: state.totalRows ?? records.length,
    totalCols: state.totalCols ?? fields.length,
    scrollTop: state.scrollTop,
    scrollLeft: state.scrollLeft,
    rowHeight: state.rowHeight,
    colWidth: state.colWidth,
    colWidths: state.colWidths,
    headerHeight: state.headerHeight,
    gutterWidth: state.gutterWidth,
    viewportWidth: state.viewportWidth,
    viewportHeight: state.viewportHeight,
    overscanRows: state.overscanRows,
    overscanCols: state.overscanCols,
  });

  const colLayout = resolveColumnLayout(fields, range.totalCols, range.colWidth, state.colWidths);
  const selectedRecordId = state.selectedRecordId != null ? String(state.selectedRecordId) : null;
  const activeCell = state.activeCell && typeof state.activeCell === "object" ? state.activeCell : null;
  const formatCell = typeof state.formatCell === "function" ? state.formatCell : null;

  let drawnRows = 0;
  let drawnCells = 0;
  const hasCtx = Boolean(ctx && typeof ctx.fillRect === "function");

  if (hasCtx) {
    if (typeof ctx.save === "function") ctx.save();
    ctx.fillStyle = palette.surface;
    ctx.fillRect(0, 0, range.viewportWidth, range.viewportHeight);
  }

  // 1. Draw visible rows × visible columns ONLY (O(visible))
  for (let r = range.startRow; r <= range.endRow; r++) {
    drawnRows++;
    const rec = records[r] ?? null;
    const recId = rec?.id != null ? String(rec.id) : "";
    const dataMap = getRecordData(rec);
    const y = range.headerHeight + r * range.rowHeight - range.scrollTop;
    const isSelected = recId !== "" && recId === selectedRecordId;

    if (hasCtx) {
      ctx.fillStyle = isSelected
        ? palette.rowSelected
        : r % 2 === 1
          ? palette.surfaceSubtle
          : palette.surface;
      ctx.fillRect(0, y, range.viewportWidth, range.rowHeight);

      // Horizontal row hairline
      ctx.fillStyle = palette.border;
      ctx.fillRect(0, y + range.rowHeight - 1, range.viewportWidth, 1);
    }

    for (let c = range.startCol; c <= range.endCol; c++) {
      drawnCells++;
      const field = fields[c] ?? { key: `col_${c}`, name: `Col ${c + 1}`, type: "text" };
      const x = range.gutterWidth + colLayout.offsets[c] - range.scrollLeft;
      const w = colLayout.widths[c];
      const rawVal = dataMap[field.key];
      const text = formatCell
        ? String(
            formatCell({
              field,
              record: rec,
              value: rawVal,
              rowIndex: r,
              colIndex: c,
            }) ?? "",
          )
        : formatCellValue(rawVal);

      const isActive =
        activeCell !== null && activeCell.rowIndex === r && activeCell.colIndex === c;

      if (hasCtx) {
        if (isActive) {
          ctx.fillStyle = palette.accentSoft;
          ctx.fillRect(x, y, w, range.rowHeight);
        }

        // Column vertical hairline
        ctx.fillStyle = palette.border;
        ctx.fillRect(x + w - 1, y, 1, range.rowHeight);

        // Cell text
        if (typeof ctx.fillText === "function") {
          const isNumeric = NUMERIC_FIELD_TYPES.has(field.type || "");
          ctx.fillStyle = palette.textPrimary;
          ctx.font = isNumeric
            ? `400 13px ${palette.monoFontFamily}`
            : `400 13px ${palette.fontFamily}`;
          ctx.textBaseline = "middle";
          ctx.textAlign = isNumeric ? "right" : "left";
          const clipped = truncateCanvasText(text, Math.max(16, w - 20));
          const textX = isNumeric ? x + w - 10 : x + 10;
          ctx.fillText(clipped, textX, y + range.rowHeight / 2);
        }

        if (isActive && typeof ctx.strokeRect === "function") {
          ctx.strokeStyle = palette.accent;
          ctx.lineWidth = 2;
          ctx.strokeRect(x + 1, y + 1, Math.max(2, w - 2), Math.max(2, range.rowHeight - 2));
        }
      }
    }

    // Sticky row-number gutter
    if (hasCtx && range.gutterWidth > 0) {
      ctx.fillStyle = isSelected ? palette.rowSelected : palette.gutterBg;
      ctx.fillRect(0, y, range.gutterWidth, range.rowHeight);
      ctx.fillStyle = palette.border;
      ctx.fillRect(range.gutterWidth - 1, y, 1, range.rowHeight);
      ctx.fillRect(0, y + range.rowHeight - 1, range.gutterWidth, 1);
      if (typeof ctx.fillText === "function") {
        ctx.fillStyle = palette.gutterText;
        ctx.font = `400 11px ${palette.monoFontFamily}`;
        ctx.textBaseline = "middle";
        ctx.textAlign = "right";
        ctx.fillText(String(r + 1), range.gutterWidth - 8, y + range.rowHeight / 2);
      }
    }
  }

  // 2. Sticky Header Row (only visible columns)
  if (hasCtx && range.headerHeight > 0) {
    ctx.fillStyle = palette.headerBg;
    ctx.fillRect(0, 0, range.viewportWidth, range.headerHeight);

    for (let c = range.startCol; c <= range.endCol; c++) {
      const field = fields[c] ?? { key: `col_${c}`, name: `Col ${c + 1}` };
      const x = range.gutterWidth + colLayout.offsets[c] - range.scrollLeft;
      const w = colLayout.widths[c];

      ctx.fillStyle = palette.headerBorder;
      ctx.fillRect(x + w - 1, 0, 1, range.headerHeight);

      if (typeof ctx.fillText === "function") {
        ctx.fillStyle = palette.headerText;
        ctx.font = `600 12px ${palette.fontFamily}`;
        ctx.textBaseline = "middle";
        ctx.textAlign = "left";
        ctx.fillText(
          truncateCanvasText(field.name || field.key, Math.max(16, w - 20)),
          x + 10,
          range.headerHeight / 2,
        );
      }
    }

    if (range.gutterWidth > 0) {
      ctx.fillStyle = palette.headerBg;
      ctx.fillRect(0, 0, range.gutterWidth, range.headerHeight);
      ctx.fillStyle = palette.headerBorder;
      ctx.fillRect(range.gutterWidth - 1, 0, 1, range.headerHeight);
      if (typeof ctx.fillText === "function") {
        ctx.fillStyle = palette.textMuted;
        ctx.font = `600 11px ${palette.monoFontFamily}`;
        ctx.textBaseline = "middle";
        ctx.textAlign = "center";
        ctx.fillText("#", range.gutterWidth / 2, range.headerHeight / 2);
      }
    }

    ctx.fillStyle = palette.headerBorder;
    ctx.fillRect(0, range.headerHeight - 1, range.viewportWidth, 1);

    if (typeof ctx.restore === "function") ctx.restore();
  }

  return {
    ...range,
    drawnRows,
    drawnCols: range.visibleColCount,
    drawnCells,
    themeMode: palette.mode,
    renderedToCanvas: hasCtx,
  };
}

// ============================================================================
// Pivot / Dashboard Cross-Tab Aggregation Helper
// ============================================================================

function parseFiniteNumeric(value) {
  if (typeof value === "number" && Number.isFinite(value)) return value;
  if (typeof value === "string" && value.trim() !== "") {
    const cleaned = value.trim().replace(/[$,%\s,]/g, "");
    const parsed = Number(cleaned);
    if (Number.isFinite(parsed)) return parsed;
  }
  return null;
}

/**
 * Computes cross-tab pivot aggregations (group-by rows × count/sum/avg/min/max)
 * and KPI metric summaries over records and fields.
 */
export function computePivotAggregation(records = [], fields = [], options = {}) {
  const safeRecords = Array.isArray(records) ? records : [];
  const safeFields = Array.isArray(fields) ? fields : [];

  const groupField =
    safeFields.find((f) => f.key === options.rowField) ||
    safeFields.find((f) => SELECT_FIELD_TYPES.has(f.type || "")) ||
    safeFields.find((f) => /status|stage|category|region|group|type|owner/i.test(f.key || "")) ||
    safeFields.find((f) => !NUMERIC_FIELD_TYPES.has(f.type || "") && !DATE_FIELD_TYPES.has(f.type || "")) ||
    safeFields[0] ||
    null;

  const colField = options.colField
    ? safeFields.find((f) => f.key === options.colField) || null
    : null;

  const measureFields = safeFields.filter((f) => NUMERIC_FIELD_TYPES.has(f.type || ""));

  const groupMap = new Map();
  const colValuesSet = new Set();
  const totalsByMeasure = new Map(
    measureFields.map((f) => [f.key, { sum: 0, count: 0, min: Infinity, max: -Infinity }]),
  );

  for (const rec of safeRecords) {
    const dataMap = getRecordData(rec);
    const rawGroup = groupField ? dataMap[groupField.key] : "All";
    const groupKey = formatCellValue(rawGroup).trim() || "Uncategorized";

    if (!groupMap.has(groupKey)) {
      groupMap.set(groupKey, {
        group: groupKey,
        count: 0,
        measures: new Map(
          measureFields.map((f) => [f.key, { sum: 0, count: 0, min: Infinity, max: -Infinity }]),
        ),
        colBuckets: new Map(),
      });
    }
    const bucket = groupMap.get(groupKey);
    bucket.count++;

    if (colField) {
      const colVal = formatCellValue(dataMap[colField.key]).trim() || "Other";
      colValuesSet.add(colVal);
      bucket.colBuckets.set(colVal, (bucket.colBuckets.get(colVal) || 0) + 1);
    }

    for (const mf of measureFields) {
      const num = parseFiniteNumeric(dataMap[mf.key]);
      if (num === null) continue;
      const mStat = bucket.measures.get(mf.key);
      mStat.sum += num;
      mStat.count++;
      if (num < mStat.min) mStat.min = num;
      if (num > mStat.max) mStat.max = num;

      const tStat = totalsByMeasure.get(mf.key);
      tStat.sum += num;
      tStat.count++;
      if (num < tStat.min) tStat.min = num;
      if (num > tStat.max) tStat.max = num;
    }
  }

  const colColumns = Array.from(colValuesSet);
  const rows = Array.from(groupMap.values()).map((bucket) => {
    const metrics = {};
    for (const mf of measureFields) {
      const s = bucket.measures.get(mf.key);
      metrics[mf.key] = {
        sum: s.sum,
        avg: s.count > 0 ? s.sum / s.count : 0,
        min: s.count > 0 ? s.min : 0,
        max: s.count > 0 ? s.max : 0,
        count: s.count,
      };
    }
    const crossTab = {};
    for (const cv of colColumns) {
      crossTab[cv] = bucket.colBuckets.get(cv) || 0;
    }
    return {
      group: bucket.group,
      count: bucket.count,
      metrics,
      crossTab,
    };
  });

  const totals = {};
  for (const mf of measureFields) {
    const s = totalsByMeasure.get(mf.key);
    totals[mf.key] = {
      sum: s.sum,
      avg: s.count > 0 ? s.sum / s.count : 0,
      min: s.count > 0 ? s.min : 0,
      max: s.count > 0 ? s.max : 0,
      count: s.count,
    };
  }

  const kpis = [
    { id: "record_count", label: "Total Records", value: safeRecords.length, formatted: String(safeRecords.length) },
    { id: "group_count", label: "Groups", value: rows.length, formatted: String(rows.length) },
  ];
  for (const mf of measureFields.slice(0, 3)) {
    const t = totals[mf.key];
    kpis.push({
      id: `sum:${mf.key}`,
      label: `Total ${mf.name || mf.key}`,
      value: t.sum,
      formatted: formatMetricNumber(t.sum),
    });
    kpis.push({
      id: `avg:${mf.key}`,
      label: `Avg ${mf.name || mf.key}`,
      value: t.avg,
      formatted: formatMetricNumber(t.avg),
    });
  }

  return {
    groupField,
    colField,
    colColumns,
    measureFields,
    rows,
    totals,
    totalRecords: safeRecords.length,
    kpis,
  };
}

function formatMetricNumber(num) {
  if (!Number.isFinite(num)) return "0";
  if (Number.isInteger(num)) return String(num);
  return num.toFixed(2);
}

// ============================================================================
// In-Table 4-Slot Extension Registry
// ============================================================================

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

// ============================================================================
// Safe DOM Utilities (Zero innerHTML)
// ============================================================================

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

function clearChildren(parent) {
  if (!parent) return;
  if (Array.isArray(parent.children)) {
    const snapshot = parent.children.slice();
    for (const child of snapshot) {
      removeNode(parent, child);
    }
    return;
  }
  while (parent.firstChild) {
    removeNode(parent, parent.firstChild);
  }
}

function setText(el, text) {
  el.textContent = text == null ? "" : String(text);
}

function setStyles(el, styleMap) {
  if (!el || !styleMap || typeof styleMap !== "object") return;
  if (el.style && typeof el.style === "object") {
    for (const [k, v] of Object.entries(styleMap)) {
      if (v !== undefined && v !== null) {
        el.style[k] = String(v);
      }
    }
  }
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

function coerceFieldValue(field, rawValue) {
  const fType = field?.type || "text";
  if (NUMERIC_FIELD_TYPES.has(fType)) {
    if (rawValue === "" || rawValue === null || rawValue === undefined) return null;
    const n = Number(rawValue);
    return Number.isFinite(n) ? n : rawValue;
  }
  if (BOOLEAN_FIELD_TYPES.has(fType)) {
    if (typeof rawValue === "boolean") return rawValue;
    return rawValue === "true" || rawValue === "1" || rawValue === "on";
  }
  return rawValue == null ? "" : String(rawValue);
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

function parseIsoDateUtc(raw) {
  if (raw instanceof Date && !Number.isNaN(raw.getTime())) {
    return new Date(Date.UTC(raw.getUTCFullYear(), raw.getUTCMonth(), raw.getUTCDate()));
  }
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim();
  if (!trimmed) return null;
  const m = /^(\d{4})-(\d{2})-(\d{2})/.exec(trimmed);
  if (m) {
    const year = Number(m[1]);
    const month = Number(m[2]) - 1;
    const day = Number(m[3]);
    const dt = new Date(Date.UTC(year, month, day));
    if (dt.getUTCFullYear() === year && dt.getUTCMonth() === month && dt.getUTCDate() === day) {
      return dt;
    }
  }
  const parsed = new Date(trimmed);
  if (Number.isNaN(parsed.getTime())) return null;
  return new Date(Date.UTC(parsed.getUTCFullYear(), parsed.getUTCMonth(), parsed.getUTCDate()));
}

function formatIsoDateUtc(dt) {
  const y = dt.getUTCFullYear();
  const m = String(dt.getUTCMonth() + 1).padStart(2, "0");
  const d = String(dt.getUTCDate()).padStart(2, "0");
  return `${y}-${m}-${d}`;
}

function extractEventCoords(ev, targetEl) {
  if (typeof ev?.offsetX === "number" && typeof ev?.offsetY === "number") {
    return { x: ev.offsetX, y: ev.offsetY };
  }
  if (typeof ev?.clientX === "number" && typeof ev?.clientY === "number") {
    const rect =
      typeof targetEl?.getBoundingClientRect === "function"
        ? targetEl.getBoundingClientRect()
        : { left: 0, top: 0 };
    return { x: ev.clientX - (rect.left || 0), y: ev.clientY - (rect.top || 0) };
  }
  return null;
}

function readControlValue(controlEl, field) {
  if (!controlEl) return "";
  const isCheckbox =
    BOOLEAN_FIELD_TYPES.has(field?.type || "") ||
    controlEl.type === "checkbox" ||
    (typeof controlEl.getAttribute === "function" && controlEl.getAttribute("type") === "checkbox");
  if (isCheckbox) {
    if (typeof controlEl.checked === "boolean") return controlEl.checked;
    return controlEl.getAttribute?.("checked") === "true";
  }
  if (controlEl.value !== undefined) return controlEl.value;
  return controlEl.getAttribute?.("value") ?? "";
}

function writeControlValue(controlEl, field, value) {
  if (!controlEl) return;
  const isCheckbox = BOOLEAN_FIELD_TYPES.has(field?.type || "");
  if (isCheckbox) {
    const checked = Boolean(value);
    controlEl.checked = checked;
    if (typeof controlEl.setAttribute === "function") {
      if (checked) {
        controlEl.setAttribute("checked", "true");
      } else if (typeof controlEl.removeAttribute === "function") {
        controlEl.removeAttribute("checked");
      }
    }
    return;
  }
  const strVal = value == null ? "" : String(value);
  controlEl.value = strVal;
  if (typeof controlEl.setAttribute === "function") {
    controlEl.setAttribute("value", strVal);
  }
}

function createTypedInput(doc, field, initialValue, extraAttrs = {}) {
  const fType = field?.type || "text";
  const options = Array.isArray(field?.options) ? field.options : null;

  if (SELECT_FIELD_TYPES.has(fType) && options && options.length > 0) {
    const selectEl = createEl(doc, "select", {
      name: field.key,
      "data-field-key": field.key,
      "data-field-type": fType,
      ...extraAttrs,
    });
    const strVal = initialValue == null ? "" : String(initialValue);
    for (const opt of options) {
      const optVal = typeof opt === "object" && opt !== null ? String(opt.value ?? opt.label ?? "") : String(opt);
      const optLabel = typeof opt === "object" && opt !== null ? String(opt.label ?? opt.value ?? "") : String(opt);
      const optEl = createEl(
        doc,
        "option",
        {
          value: optVal,
          selected: optVal === strVal ? "selected" : null,
        },
        optLabel,
      );
      selectEl.appendChild(optEl);
    }
    writeControlValue(selectEl, field, strVal || (typeof options[0] === "object" ? options[0].value : options[0]));
    return selectEl;
  }

  if (fType === "textarea" || fType === "long_text") {
    const ta = createEl(doc, "textarea", {
      name: field.key,
      "data-field-key": field.key,
      "data-field-type": fType,
      ...extraAttrs,
    });
    writeControlValue(ta, field, initialValue);
    return ta;
  }

  let inputType = "text";
  if (NUMERIC_FIELD_TYPES.has(fType)) inputType = "number";
  else if (DATE_FIELD_TYPES.has(fType)) inputType = "date";
  else if (BOOLEAN_FIELD_TYPES.has(fType)) inputType = "checkbox";

  const inputEl = createEl(doc, "input", {
    type: inputType,
    name: field.key,
    "data-field-key": field.key,
    "data-field-type": fType,
    ...extraAttrs,
  });
  writeControlValue(inputEl, field, initialValue);
  return inputEl;
}

// ============================================================================
// Workbench Mount Entrypoint
// ============================================================================

/**
 * Mounts the official Tables Pro workbench into `container` using the host SDK facade.
 * Renders a virtualized 60fps HTML5 <canvas> grid + 6 additional distinct real views
 * (`kanban`, `gallery`, `calendar`, `gantt`, `form`, `dashboard`/`pivot`), Tone UI v1.3
 * floating overlay cell editor, and all 4 standard in-table extension slots, gracefully
 * degrading on mobile platforms or host SDK mismatch.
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
  let recordById = new Map();

  function rebuildRecordIndex() {
    recordById = new Map();
    for (let i = 0; i < records.length; i++) {
      const rec = records[i];
      if (rec?.id != null) {
        recordById.set(String(rec.id), rec);
      }
    }
  }
  rebuildRecordIndex();

  function availableViewKinds() {
    const customViews = scopedRegistry
      .list("table.view")
      .map((entry) => (typeof entry.viewKind === "string" ? entry.viewKind.trim() : entry.id))
      .filter(Boolean);
    return Array.from(new Set([...SUPPORTED_VIEWS, ...customViews]));
  }

  function isAcceptedViewKind(viewKind) {
    if (typeof viewKind !== "string" || !viewKind.trim()) return false;
    const trimmed = viewKind.trim();
    return availableViewKinds().includes(trimmed) || Object.prototype.hasOwnProperty.call(VIEW_ALIASES, trimmed);
  }

  let activeView = isAcceptedViewKind(props.defaultView) ? props.defaultView.trim() : "grid";
  let selectedRecordId =
    typeof props.selectedRecordId === "string" && props.selectedRecordId.trim()
      ? props.selectedRecordId.trim()
      : records.length > 0 && records[0]?.id != null
        ? String(records[0].id)
        : null;
  let sidebarOpen = selectedRecordId !== null || scopedRegistry.list("table.recordSidebar").length > 0;

  // Virtualized Canvas Grid State
  const gridMetrics = {
    rowHeight: toPositiveNumber(props.rowHeight, DEFAULT_GRID_METRICS.rowHeight, 16),
    colWidth: toPositiveNumber(props.colWidth, DEFAULT_GRID_METRICS.colWidth, 40),
    headerHeight: toNonNegativeNumber(props.headerHeight, DEFAULT_GRID_METRICS.headerHeight),
    gutterWidth: toNonNegativeNumber(props.gutterWidth, DEFAULT_GRID_METRICS.gutterWidth),
    viewportWidth: toPositiveNumber(props.viewportWidth, DEFAULT_GRID_METRICS.viewportWidth, 64),
    viewportHeight: toPositiveNumber(props.viewportHeight, DEFAULT_GRID_METRICS.viewportHeight, 64),
    overscanRows: Math.max(0, Math.floor(toNonNegativeNumber(props.overscanRows, DEFAULT_GRID_METRICS.overscanRows))),
    overscanCols: Math.max(0, Math.floor(toNonNegativeNumber(props.overscanCols, DEFAULT_GRID_METRICS.overscanCols))),
  };

  let scrollTop = Math.max(0, Number(props.initialScrollTop) || 0);
  let scrollLeft = Math.max(0, Number(props.initialScrollLeft) || 0);
  let activeCell = records.length > 0 && fields.length > 0 ? { rowIndex: 0, colIndex: 0 } : null;
  let drawCount = 0;
  let lastDrawTelemetry = null;
  let gridCanvasEl = null;
  let gridVirtualLayerEl = null;
  let gridEditorHostEl = null;
  let gridStatusEl = null;

  // Floating Overlay Cell Editor State
  let activeEditor = null;

  // Calendar Month State
  let calendarCursor = null;

  // Form Submission Counter / Feedback State
  let formSubmittedCount = 0;
  let lastFormStatus = "";

  const themeMode =
    typeof hostSdk?.toneTokens?.resolveThemeMode === "function"
      ? hostSdk.toneTokens.resolveThemeMode()
      : "light";
  const palette = resolveToneCanvasPalette(themeMode);

  if (typeof container.setAttribute === "function") {
    container.setAttribute("data-fdbase-plugin", PLUGIN_SLUG);
    container.setAttribute("data-fdbase-render-mode", RENDER_MODE);
    container.setAttribute("data-fdbase-table-view", activeView);
    container.setAttribute("data-tone-theme", themeMode);
  }

  let rootEl = null;
  let activeListeners = [];
  let activeRenderCleanups = [];
  let gridVirtualListeners = [];
  let gridVirtualCleanups = [];
  let editorListeners = [];
  let unmounted = false;

  function clearEditorArtifacts() {
    for (const { target, type, listener } of editorListeners) {
      if (typeof target.removeEventListener === "function") {
        target.removeEventListener(type, listener);
      }
    }
    editorListeners = [];
    if (gridEditorHostEl) {
      clearChildren(gridEditorHostEl);
    }
    activeEditor = null;
  }

  function clearGridVirtualArtifacts() {
    for (const cleanup of gridVirtualCleanups) {
      try {
        cleanup();
      } catch {
        // Isolate cleanup errors.
      }
    }
    gridVirtualCleanups = [];
    for (const { target, type, listener } of gridVirtualListeners) {
      if (typeof target.removeEventListener === "function") {
        target.removeEventListener(type, listener);
      }
    }
    gridVirtualListeners = [];
  }

  function clearRenderArtifacts() {
    clearEditorArtifacts();
    clearGridVirtualArtifacts();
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
    gridCanvasEl = null;
    gridVirtualLayerEl = null;
    gridEditorHostEl = null;
    gridStatusEl = null;
  }

  function bindListener(target, type, listener, bucket = activeListeners) {
    if (typeof target?.addEventListener !== "function") return;
    target.addEventListener(type, listener);
    bucket.push({ target, type, listener });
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
    return recordById.get(selectedRecordId) ?? null;
  }

  function renderFieldValueNode(field, record, value, cleanupBucket = activeRenderCleanups) {
    const fieldSlot = resolveFieldRenderer(field?.type);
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
            record,
            value,
            container: slotCell,
            hostSdk,
          });
          if (typeof rendered === "function") {
            cleanupBucket.push(rendered);
          } else if (rendered !== undefined && rendered !== null && typeof rendered !== "object") {
            setText(slotCell, rendered);
          }
        } catch {
          setText(slotCell, formatCellValue(value));
        }
      } else {
        setText(slotCell, formatCellValue(value));
      }
      return { node: slotCell, text: slotCell.textContent || formatCellValue(value) };
    }
    const text = formatCellValue(value);
    return { node: null, text };
  }

  function currentGridLayout() {
    return {
      fields,
      records,
      totalRows: records.length,
      totalCols: fields.length,
      scrollTop,
      scrollLeft,
      ...gridMetrics,
    };
  }

  // --------------------------------------------------------------------------
  // View 1: Virtualized HTML5 <canvas> Grid + Tone UI v1.3 Overlay Editor
  // --------------------------------------------------------------------------

  function redrawCanvasAndVirtualLayer() {
    if (unmounted) return null;
    const layout = currentGridLayout();
    const range = computeVisibleRange(layout);
    scrollTop = range.scrollTop;
    scrollLeft = range.scrollLeft;

    const formattedCells = new Map();

    // Refresh lightweight virtualized overlay nodes for ONLY visible rows × cols
    if (domEnabled && gridVirtualLayerEl) {
      clearGridVirtualArtifacts();
      clearChildren(gridVirtualLayerEl);

      if (records.length === 0) {
        gridVirtualLayerEl.appendChild(
          createEl(doc, "div", { class: "fdb-tables-pro-empty", "data-empty-state": "true" }, "No records"),
        );
      } else {
        const colLayout = resolveColumnLayout(fields, fields.length, gridMetrics.colWidth, null);
        for (let r = range.startRow; r <= range.endRow; r++) {
          const rec = records[r];
          const recId = rec?.id != null ? String(rec.id) : "";
          const isSelected = recId !== "" && recId === selectedRecordId;
          const rowY = range.headerHeight + r * range.rowHeight - range.scrollTop;

          const rowEl = createEl(doc, "div", {
            role: "row",
            class: "fdb-tables-pro-virtual-row",
            "data-record-id": recId,
            "data-row-index": String(r),
            "aria-selected": isSelected ? "true" : "false",
          });
          setStyles(rowEl, {
            position: "absolute",
            left: "0px",
            top: `${rowY}px`,
            height: `${range.rowHeight}px`,
            width: `${range.viewportWidth}px`,
          });

          bindListener(
            rowEl,
            "click",
            () => {
              activeCell = {
                rowIndex: r,
                colIndex: activeCell ? Math.min(Math.max(0, activeCell.colIndex), Math.max(0, fields.length - 1)) : 0,
              };
              selectRecord(recId);
            },
            gridVirtualListeners,
          );

          const dataMap = getRecordData(rec);
          for (let c = range.startCol; c <= range.endCol; c++) {
            const field = fields[c];
            if (!field) continue;
            const val = dataMap[field.key];
            const cellX = range.gutterWidth + colLayout.offsets[c] - range.scrollLeft;
            const cellW = colLayout.widths[c];
            const isActive =
              activeCell !== null && activeCell.rowIndex === r && activeCell.colIndex === c;

            const cellEl = createEl(doc, "div", {
              role: "gridcell",
              class: "fdb-tables-pro-virtual-cell",
              "data-field-key": field.key,
              "data-field-type": field.type || "text",
              "data-row-index": String(r),
              "data-col-index": String(c),
              "data-active-cell": isActive ? "true" : "false",
            });
            setStyles(cellEl, {
              position: "absolute",
              left: `${cellX}px`,
              top: "0px",
              width: `${cellW}px`,
              height: `${range.rowHeight}px`,
            });

            const { node, text } = renderFieldValueNode(field, rec, val, gridVirtualCleanups);
            formattedCells.set(`${r}:${c}`, text);
            if (node) {
              cellEl.appendChild(node);
            } else {
              setText(cellEl, text);
            }

            bindListener(
              cellEl,
              "dblclick",
              () => {
                openCellEditor(r, c);
              },
              gridVirtualListeners,
            );

            rowEl.appendChild(cellEl);
          }

          gridVirtualLayerEl.appendChild(rowEl);
        }
      }
    }

    // Draw 2D <canvas> over ONLY the visible slice
    const ctx =
      gridCanvasEl && typeof gridCanvasEl.getContext === "function"
        ? gridCanvasEl.getContext("2d")
        : null;

    const telemetry = drawGrid(ctx, {
      ...layout,
      scrollTop,
      scrollLeft,
      themeMode,
      selectedRecordId,
      activeCell,
      formatCell: ({ rowIndex, colIndex, field, record, value }) => {
        const key = `${rowIndex}:${colIndex}`;
        if (formattedCells.has(key)) return formattedCells.get(key);
        const fieldSlot = resolveFieldRenderer(field?.type);
        if (fieldSlot && typeof fieldSlot.renderCell === "function") {
          try {
            const rendered = fieldSlot.renderCell({
              field,
              record,
              value,
              container: null,
              hostSdk,
            });
            if (rendered !== undefined && rendered !== null && typeof rendered !== "object") {
              return String(rendered);
            }
          } catch {
            // Fall back to standard formatting.
          }
        }
        return formatCellValue(value);
      },
    });

    drawCount++;
    lastDrawTelemetry = { ...telemetry, drawCount };

    if (gridCanvasEl && typeof gridCanvasEl.setAttribute === "function") {
      gridCanvasEl.setAttribute("data-total-rows", String(telemetry.totalRows));
      gridCanvasEl.setAttribute("data-total-cols", String(telemetry.totalCols));
      gridCanvasEl.setAttribute("data-drawn-rows", String(telemetry.drawnRows));
      gridCanvasEl.setAttribute("data-drawn-cols", String(telemetry.drawnCols));
      gridCanvasEl.setAttribute("data-drawn-cells", String(telemetry.drawnCells));
      gridCanvasEl.setAttribute("data-visible-start-row", String(telemetry.startRow));
      gridCanvasEl.setAttribute("data-visible-end-row", String(telemetry.endRow));
      gridCanvasEl.setAttribute("data-visible-start-col", String(telemetry.startCol));
      gridCanvasEl.setAttribute("data-visible-end-col", String(telemetry.endCol));
      gridCanvasEl.setAttribute("data-scroll-top", String(Math.round(telemetry.scrollTop)));
      gridCanvasEl.setAttribute("data-scroll-left", String(Math.round(telemetry.scrollLeft)));
      gridCanvasEl.setAttribute("data-draw-count", String(drawCount));
    }

    if (gridStatusEl) {
      const statusText =
        telemetry.totalRows === 0
          ? "0 rows · Virtualized Canvas"
          : `Rows ${telemetry.startRow + 1}–${telemetry.endRow + 1} of ${telemetry.totalRows} (${telemetry.drawnRows} drawn) · Virtualized Canvas`;
      setText(gridStatusEl, statusText);
    }

    return lastDrawTelemetry;
  }

  function ensureCellVisible(rowIndex, colIndex) {
    const layout = currentGridLayout();
    const bodyHeight = Math.max(layout.rowHeight, layout.viewportHeight - layout.headerHeight);
    const bodyWidth = Math.max(1, layout.viewportWidth - layout.gutterWidth);

    const cellTop = rowIndex * layout.rowHeight;
    const cellBottom = cellTop + layout.rowHeight;
    if (cellTop < scrollTop) {
      scrollTop = cellTop;
    } else if (cellBottom > scrollTop + bodyHeight) {
      scrollTop = Math.max(0, cellBottom - bodyHeight);
    }

    const colLayout = resolveColumnLayout(fields, fields.length, layout.colWidth, null);
    if (colIndex >= 0 && colIndex < colLayout.count) {
      const cellLeft = colLayout.offsets[colIndex];
      const cellRight = cellLeft + colLayout.widths[colIndex];
      if (cellLeft < scrollLeft) {
        scrollLeft = cellLeft;
      } else if (cellRight > scrollLeft + bodyWidth) {
        scrollLeft = Math.max(0, cellRight - bodyWidth);
      }
    }
  }

  function openCellEditor(rowIndex, colIndex) {
    if (unmounted) return null;
    if (rowIndex < 0 || rowIndex >= records.length || colIndex < 0 || colIndex >= fields.length) {
      return null;
    }
    if (activeView !== "grid") {
      setView("grid");
    }

    const record = records[rowIndex];
    const field = fields[colIndex];
    const recId = record?.id != null ? String(record.id) : "";
    const oldValue = getRecordData(record)[field.key];

    activeCell = { rowIndex, colIndex };
    ensureCellVisible(rowIndex, colIndex);
    redrawCanvasAndVirtualLayer();

    const colLayout = resolveColumnLayout(fields, fields.length, gridMetrics.colWidth, null);
    const rect = {
      x: gridMetrics.gutterWidth + colLayout.offsets[colIndex] - scrollLeft,
      y: gridMetrics.headerHeight + rowIndex * gridMetrics.rowHeight - scrollTop,
      width: colLayout.widths[colIndex],
      height: gridMetrics.rowHeight,
    };

    clearEditorArtifacts();

    let inputEl = null;
    let draftValue = oldValue;

    if (domEnabled && gridEditorHostEl) {
      const overlayEl = createEl(doc, "div", {
        class: "fdb-tables-pro-cell-editor",
        "data-fdbase-cell-editor": "true",
        "data-tone-theme": themeMode,
        "data-row-index": String(rowIndex),
        "data-col-index": String(colIndex),
        "data-record-id": recId,
        "data-field-key": field.key,
        "data-editor-x": String(Math.round(rect.x)),
        "data-editor-y": String(Math.round(rect.y)),
        "data-editor-width": String(Math.round(rect.width)),
        "data-editor-height": String(Math.round(rect.height)),
      });
      setStyles(overlayEl, {
        position: "absolute",
        left: `${rect.x}px`,
        top: `${rect.y}px`,
        minWidth: `${rect.width}px`,
        minHeight: `${rect.height}px`,
        background: palette.editorBg,
        border: `2px solid ${palette.editorBorder}`,
        borderRadius: "8px",
        boxShadow: palette.editorShadow,
        zIndex: "20",
      });

      inputEl = createTypedInput(doc, field, oldValue, {
        class: "fdb-tables-pro-cell-editor-input",
        "data-cell-editor-input": "true",
        "aria-label": `Edit ${field.name || field.key}`,
      });

      const onDraftChange = (ev) => {
        if (ev?.target) {
          draftValue = readControlValue(ev.target, field);
        } else {
          draftValue = readControlValue(inputEl, field);
        }
        if (activeEditor) {
          activeEditor.draftValue = draftValue;
        }
      };
      bindListener(inputEl, "input", onDraftChange, editorListeners);
      bindListener(inputEl, "change", onDraftChange, editorListeners);
      bindListener(
        inputEl,
        "keydown",
        (ev) => {
          if (ev?.key === "Enter") {
            if (typeof ev.preventDefault === "function") ev.preventDefault();
            commitCellEditor();
          } else if (ev?.key === "Escape") {
            if (typeof ev.preventDefault === "function") ev.preventDefault();
            cancelCellEditor();
          }
        },
        editorListeners,
      );

      const saveBtn = createEl(
        doc,
        "button",
        {
          type: "button",
          class: "fdb-tables-pro-editor-save",
          "data-action": "commit-cell-edit",
        },
        "Save",
      );
      bindListener(
        saveBtn,
        "click",
        () => {
          commitCellEditor();
        },
        editorListeners,
      );

      const cancelBtn = createEl(
        doc,
        "button",
        {
          type: "button",
          class: "fdb-tables-pro-editor-cancel",
          "data-action": "cancel-cell-edit",
        },
        "Cancel",
      );
      bindListener(
        cancelBtn,
        "click",
        () => {
          cancelCellEditor();
        },
        editorListeners,
      );

      overlayEl.appendChild(inputEl);
      overlayEl.appendChild(saveBtn);
      overlayEl.appendChild(cancelBtn);
      gridEditorHostEl.appendChild(overlayEl);

      if (typeof inputEl.focus === "function") {
        inputEl.focus();
      }
    }

    activeEditor = {
      rowIndex,
      colIndex,
      recordId: recId,
      fieldKey: field.key,
      field,
      record,
      oldValue,
      draftValue,
      rect,
      inputElement: inputEl,
    };

    return { ...activeEditor };
  }

  function commitCellEditor(overrideValue) {
    if (unmounted || !activeEditor) return null;
    const editor = activeEditor;
    const rawNext =
      overrideValue !== undefined
        ? overrideValue
        : editor.inputElement
          ? readControlValue(editor.inputElement, editor.field)
          : editor.draftValue;
    const newValue = coerceFieldValue(editor.field, rawNext);

    setRecordFieldValue(editor.record, editor.fieldKey, newValue);
    clearEditorArtifacts();

    const payload = {
      record: editor.record,
      recordId: editor.recordId,
      field: editor.field,
      fieldKey: editor.fieldKey,
      rowIndex: editor.rowIndex,
      colIndex: editor.colIndex,
      oldValue: editor.oldValue,
      newValue,
    };

    if (typeof props.onCellEdit === "function") {
      props.onCellEdit(payload);
    }

    // Re-render workbench if selected record sidebar needs updating, otherwise fast canvas redraw
    if (selectedRecordId && selectedRecordId === editor.recordId) {
      renderWorkbench();
    } else {
      redrawCanvasAndVirtualLayer();
    }

    return payload;
  }

  function cancelCellEditor() {
    if (!activeEditor) return false;
    clearEditorArtifacts();
    return true;
  }

  function renderGridView(viewHost) {
    const stageEl = createEl(doc, "div", {
      class: "fdb-tables-pro-canvas-stage",
      "data-view-surface": "grid",
      "data-virtualized": "true",
      "data-tone-theme": themeMode,
    });

    const viewportEl = createEl(doc, "div", {
      class: "fdb-tables-pro-canvas-viewport",
      "data-fdbase-canvas-viewport": "true",
      tabindex: "0",
      role: "grid",
      "aria-rowcount": String(records.length),
      "aria-colcount": String(fields.length),
    });
    setStyles(viewportEl, {
      position: "relative",
      width: `${gridMetrics.viewportWidth}px`,
      height: `${gridMetrics.viewportHeight}px`,
      overflow: "hidden",
      background: palette.surface,
      border: `1px solid ${palette.border}`,
      borderRadius: "10px",
    });

    gridCanvasEl = createEl(doc, "canvas", {
      class: "fdb-tables-pro-canvas",
      "data-fdbase-canvas-grid": "true",
      width: String(gridMetrics.viewportWidth),
      height: String(gridMetrics.viewportHeight),
      "data-tone-theme": themeMode,
    });
    gridCanvasEl.width = gridMetrics.viewportWidth;
    gridCanvasEl.height = gridMetrics.viewportHeight;
    setStyles(gridCanvasEl, {
      display: "block",
      width: `${gridMetrics.viewportWidth}px`,
      height: `${gridMetrics.viewportHeight}px`,
    });

    // Wheel scroll virtualization (updates ONLY visible slice, O(visible))
    bindListener(viewportEl, "wheel", (ev) => {
      if (typeof ev?.preventDefault === "function") ev.preventDefault();
      const deltaY = Number(ev?.deltaY) || 0;
      const deltaX = Number(ev?.deltaX) || 0;
      scrollTo(scrollTop + deltaY, scrollLeft + deltaX);
    });

    // Canvas click selection & hit-testing
    bindListener(gridCanvasEl, "click", (ev) => {
      const coords = extractEventCoords(ev, gridCanvasEl);
      if (!coords) return;
      const hit = hitTestCell(coords.x, coords.y, currentGridLayout());
      if (!hit || hit.rowIndex < 0) return;
      activeCell = {
        rowIndex: hit.rowIndex,
        colIndex: hit.colIndex >= 0 ? hit.colIndex : 0,
      };
      if (hit.recordId) {
        selectRecord(hit.recordId);
      } else {
        redrawCanvasAndVirtualLayer();
      }
    });

    // Canvas double-click opens Tone UI v1.3 floating overlay cell editor
    bindListener(gridCanvasEl, "dblclick", (ev) => {
      const coords = extractEventCoords(ev, gridCanvasEl);
      if (!coords) return;
      const hit = hitTestCell(coords.x, coords.y, currentGridLayout());
      if (hit && hit.area === "cell") {
        openCellEditor(hit.rowIndex, hit.colIndex);
      }
    });

    // Keyboard navigation & editor shortcuts
    bindListener(viewportEl, "keydown", (ev) => {
      if (!ev || records.length === 0 || fields.length === 0) return;
      if (activeEditor) {
        if (ev.key === "Escape") {
          if (typeof ev.preventDefault === "function") ev.preventDefault();
          cancelCellEditor();
        }
        return;
      }
      const curRow = activeCell ? activeCell.rowIndex : 0;
      const curCol = activeCell ? activeCell.colIndex : 0;
      let nextRow = curRow;
      let nextCol = curCol;
      let handled = true;

      switch (ev.key) {
        case "ArrowDown":
          nextRow = Math.min(records.length - 1, curRow + 1);
          break;
        case "ArrowUp":
          nextRow = Math.max(0, curRow - 1);
          break;
        case "ArrowRight":
        case "Tab":
          nextCol = Math.min(fields.length - 1, curCol + 1);
          break;
        case "ArrowLeft":
          nextCol = Math.max(0, curCol - 1);
          break;
        case "Enter":
        case "F2":
          if (typeof ev.preventDefault === "function") ev.preventDefault();
          openCellEditor(curRow, curCol);
          return;
        default:
          handled = false;
      }

      if (handled) {
        if (typeof ev.preventDefault === "function") ev.preventDefault();
        activeCell = { rowIndex: nextRow, colIndex: nextCol };
        ensureCellVisible(nextRow, nextCol);
        const rec = records[nextRow];
        if (rec?.id != null && String(rec.id) !== selectedRecordId) {
          selectRecord(String(rec.id));
        } else {
          redrawCanvasAndVirtualLayer();
        }
      }
    });

    gridVirtualLayerEl = createEl(doc, "div", {
      class: "fdb-tables-pro-virtual-layer",
      "data-fdbase-virtual-layer": "true",
    });
    setStyles(gridVirtualLayerEl, {
      position: "absolute",
      inset: "0",
      pointerEvents: "none",
    });

    gridEditorHostEl = createEl(doc, "div", {
      class: "fdb-tables-pro-editor-host",
      "data-fdbase-editor-host": "true",
    });

    viewportEl.appendChild(gridCanvasEl);
    viewportEl.appendChild(gridVirtualLayerEl);
    viewportEl.appendChild(gridEditorHostEl);
    stageEl.appendChild(viewportEl);

    gridStatusEl = createEl(doc, "div", {
      class: "fdb-tables-pro-grid-status",
      "data-grid-status": "true",
    });
    stageEl.appendChild(gridStatusEl);
    viewHost.appendChild(stageEl);

    redrawCanvasAndVirtualLayer();
  }

  // --------------------------------------------------------------------------
  // View 2: Kanban — Status/Select Grouped Vertical Lanes + Cards + Counts
  // --------------------------------------------------------------------------

  function pickTitleField() {
    return (
      fields.find((f) => /title|name|subject|summary/i.test(f.key || "")) ||
      fields.find((f) => (f.type || "text") === "text") ||
      fields[0] ||
      null
    );
  }

  function renderKanbanView(viewHost) {
    const groupField =
      fields.find((f) => f.key === props.kanbanGroupField) ||
      fields.find((f) => SELECT_FIELD_TYPES.has(f.type || "")) ||
      fields.find((f) => /status|stage|state|phase/i.test(f.key || "")) ||
      fields[0] ||
      null;
    const titleField = pickTitleField();

    const boardEl = createEl(doc, "div", {
      class: "fdb-tables-pro-kanban",
      "data-view-surface": "kanban",
      "data-kanban-board": "true",
      "data-group-field": groupField?.key || "",
    });

    const lanes = new Map();
    if (Array.isArray(groupField?.options)) {
      for (const opt of groupField.options) {
        const label = typeof opt === "object" && opt !== null ? String(opt.value ?? opt.label ?? "") : String(opt);
        if (label && !lanes.has(label)) {
          lanes.set(label, []);
        }
      }
    }

    for (const rec of records) {
      const dataMap = getRecordData(rec);
      const laneKey = groupField
        ? formatCellValue(dataMap[groupField.key]).trim() || "Uncategorized"
        : "All";
      if (!lanes.has(laneKey)) {
        lanes.set(laneKey, []);
      }
      lanes.get(laneKey).push(rec);
    }

    if (lanes.size === 0) {
      lanes.set("Backlog", []);
    }

    const laneKeys = Array.from(lanes.keys());
    for (let laneIdx = 0; laneIdx < laneKeys.length; laneIdx++) {
      const laneName = laneKeys[laneIdx];
      const laneRecords = lanes.get(laneName);

      const laneEl = createEl(doc, "section", {
        class: "fdb-tables-pro-kanban-lane",
        "data-kanban-lane": laneName,
        "data-lane-count": String(laneRecords.length),
      });

      const laneHeader = createEl(doc, "header", { class: "fdb-tables-pro-kanban-lane-header" });
      laneHeader.appendChild(createEl(doc, "h3", { "data-lane-title": "true" }, laneName));
      laneHeader.appendChild(
        createEl(
          doc,
          "span",
          { class: "fdb-tables-pro-badge", "data-lane-count-badge": "true" },
          String(laneRecords.length),
        ),
      );
      laneEl.appendChild(laneHeader);

      const cardsWrap = createEl(doc, "div", { class: "fdb-tables-pro-kanban-cards" });
      for (const rec of laneRecords) {
        const recId = rec?.id != null ? String(rec.id) : "";
        const dataMap = getRecordData(rec);
        const isSelected = recId !== "" && recId === selectedRecordId;

        const cardEl = createEl(doc, "article", {
          class: "fdb-tables-pro-kanban-card",
          "data-kanban-card": "true",
          "data-record-id": recId,
          "aria-selected": isSelected ? "true" : "false",
        });
        bindListener(cardEl, "click", () => {
          selectRecord(recId);
        });

        const titleVal = titleField ? formatCellValue(dataMap[titleField.key]) : recId;
        cardEl.appendChild(createEl(doc, "h4", { "data-card-title": "true" }, titleVal || recId));

        for (const f of fields) {
          if (f === titleField || f === groupField) continue;
          const metaRow = createEl(doc, "div", {
            class: "fdb-tables-pro-card-meta",
            "data-field-key": f.key,
          });
          metaRow.appendChild(createEl(doc, "span", { class: "fdb-tables-pro-meta-label" }, `${f.name || f.key}: `));
          const { node, text } = renderFieldValueNode(f, rec, dataMap[f.key]);
          if (node) {
            metaRow.appendChild(node);
          } else {
            metaRow.appendChild(createEl(doc, "span", { class: "fdb-tables-pro-meta-value" }, text));
          }
          cardEl.appendChild(metaRow);
        }

        cardsWrap.appendChild(cardEl);
      }

      laneEl.appendChild(cardsWrap);
      boardEl.appendChild(laneEl);
    }

    viewHost.appendChild(boardEl);
  }

  // --------------------------------------------------------------------------
  // View 3: Gallery — Responsive Tone UI Card Grid
  // --------------------------------------------------------------------------

  function renderGalleryView(viewHost) {
    const titleField = pickTitleField();
    const badgeField =
      fields.find((f) => SELECT_FIELD_TYPES.has(f.type || "")) ||
      fields.find((f) => /status|stage|tag|category/i.test(f.key || "")) ||
      null;
    const summaryFields = fields.filter((f) => f !== titleField && f !== badgeField).slice(0, 4);

    const galleryEl = createEl(doc, "div", {
      class: "fdb-tables-pro-gallery",
      "data-view-surface": "gallery",
      "data-gallery-grid": "true",
      "data-card-count": String(records.length),
    });

    if (records.length === 0) {
      galleryEl.appendChild(
        createEl(doc, "div", { class: "fdb-tables-pro-empty", "data-empty-state": "true" }, "No cards to display"),
      );
    } else {
      for (const rec of records) {
        const recId = rec?.id != null ? String(rec.id) : "";
        const dataMap = getRecordData(rec);
        const isSelected = recId !== "" && recId === selectedRecordId;
        const cardTitle = titleField ? formatCellValue(dataMap[titleField.key]) || recId : recId;

        const cardEl = createEl(doc, "article", {
          class: "fdb-tables-pro-gallery-card",
          "data-gallery-card": "true",
          "data-record-id": recId,
          "aria-selected": isSelected ? "true" : "false",
        });
        bindListener(cardEl, "click", () => {
          selectRecord(recId);
        });

        const coverEl = createEl(doc, "div", { class: "fdb-tables-pro-gallery-cover" });
        coverEl.appendChild(
          createEl(doc, "span", { class: "fdb-tables-pro-gallery-monogram" }, cardTitle.slice(0, 2).toUpperCase()),
        );
        if (badgeField) {
          const badgeText = formatCellValue(dataMap[badgeField.key]);
          if (badgeText) {
            coverEl.appendChild(
              createEl(
                doc,
                "span",
                { class: "fdb-tables-pro-badge", "data-gallery-badge": "true" },
                badgeText,
              ),
            );
          }
        }
        cardEl.appendChild(coverEl);

        cardEl.appendChild(createEl(doc, "h3", { "data-gallery-title": "true" }, cardTitle));

        const dl = createEl(doc, "dl", { class: "fdb-tables-pro-gallery-fields" });
        for (const sf of summaryFields) {
          dl.appendChild(createEl(doc, "dt", {}, sf.name || sf.key));
          const dd = createEl(doc, "dd", { "data-field-key": sf.key });
          const { node, text } = renderFieldValueNode(sf, rec, dataMap[sf.key]);
          if (node) {
            dd.appendChild(node);
          } else {
            setText(dd, text);
          }
          dl.appendChild(dd);
        }
        cardEl.appendChild(dl);
        galleryEl.appendChild(cardEl);
      }
    }

    viewHost.appendChild(galleryEl);
  }

  // --------------------------------------------------------------------------
  // View 4: Calendar — Monthly Day-Grid Bucketing Records by Date Field
  // --------------------------------------------------------------------------

  function pickDateFields() {
    const byType = fields.filter((f) => DATE_FIELD_TYPES.has(f.type || ""));
    if (byType.length > 0) return byType;
    return fields.filter((f) => /date|due|start|end|deadline|time/i.test(f.key || ""));
  }

  function resolveCalendarMonth(dateField) {
    if (calendarCursor) return calendarCursor;
    if (typeof props.calendarMonth === "string") {
      const m = /^(\d{4})-(\d{2})$/.exec(props.calendarMonth.trim());
      if (m) {
        calendarCursor = { year: Number(m[1]), month: Number(m[2]) - 1 };
        return calendarCursor;
      }
    }
    if (dateField) {
      for (const rec of records) {
        const dt = parseIsoDateUtc(getRecordData(rec)[dateField.key]);
        if (dt) {
          calendarCursor = { year: dt.getUTCFullYear(), month: dt.getUTCMonth() };
          return calendarCursor;
        }
      }
    }
    const now = new Date();
    calendarCursor = { year: now.getUTCFullYear(), month: now.getUTCMonth() };
    return calendarCursor;
  }

  function renderCalendarView(viewHost) {
    const dateFields = pickDateFields();
    const dateField =
      fields.find((f) => f.key === props.calendarDateField) || dateFields[0] || null;
    const titleField = pickTitleField();
    const { year, month } = resolveCalendarMonth(dateField);
    const monthIso = `${year}-${String(month + 1).padStart(2, "0")}`;

    const calEl = createEl(doc, "div", {
      class: "fdb-tables-pro-calendar",
      "data-view-surface": "calendar",
      "data-calendar-view": "true",
      "data-calendar-month": monthIso,
      "data-date-field": dateField?.key || "",
    });

    const navBar = createEl(doc, "div", { class: "fdb-tables-pro-calendar-header" });
    const prevBtn = createEl(
      doc,
      "button",
      { type: "button", "data-calendar-nav": "prev", "aria-label": "Previous month" },
      "Prev",
    );
    bindListener(prevBtn, "click", () => {
      const prev = new Date(Date.UTC(year, month - 1, 1));
      calendarCursor = { year: prev.getUTCFullYear(), month: prev.getUTCMonth() };
      renderWorkbench();
    });
    const nextBtn = createEl(
      doc,
      "button",
      { type: "button", "data-calendar-nav": "next", "aria-label": "Next month" },
      "Next",
    );
    bindListener(nextBtn, "click", () => {
      const next = new Date(Date.UTC(year, month + 1, 1));
      calendarCursor = { year: next.getUTCFullYear(), month: next.getUTCMonth() };
      renderWorkbench();
    });

    navBar.appendChild(prevBtn);
    navBar.appendChild(createEl(doc, "strong", { "data-calendar-month-label": "true" }, monthIso));
    navBar.appendChild(nextBtn);
    calEl.appendChild(navBar);

    const weekdaysRow = createEl(doc, "div", { class: "fdb-tables-pro-calendar-weekdays" });
    for (const wd of ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"]) {
      weekdaysRow.appendChild(createEl(doc, "span", { "data-weekday": wd }, wd));
    }
    calEl.appendChild(weekdaysRow);

    const buckets = new Map();
    const unscheduled = [];
    for (const rec of records) {
      const dt = dateField ? parseIsoDateUtc(getRecordData(rec)[dateField.key]) : null;
      if (!dt) {
        unscheduled.push(rec);
        continue;
      }
      const key = formatIsoDateUtc(dt);
      if (!buckets.has(key)) buckets.set(key, []);
      buckets.get(key).push(rec);
    }

    const firstWeekday = new Date(Date.UTC(year, month, 1)).getUTCDay();
    const daysInMonth = new Date(Date.UTC(year, month + 1, 0)).getUTCDate();
    const gridEl = createEl(doc, "div", {
      class: "fdb-tables-pro-calendar-grid",
      "data-calendar-grid": "true",
    });

    for (let pad = 0; pad < firstWeekday; pad++) {
      gridEl.appendChild(
        createEl(doc, "div", { class: "fdb-tables-pro-calendar-day-pad", "data-calendar-pad": "true" }),
      );
    }

    for (let day = 1; day <= daysInMonth; day++) {
      const dayIso = `${monthIso}-${String(day).padStart(2, "0")}`;
      const dayRecords = buckets.get(dayIso) || [];
      const dayCell = createEl(doc, "div", {
        class: "fdb-tables-pro-calendar-day",
        "data-calendar-date": dayIso,
        "data-day-of-month": String(day),
        "data-event-count": String(dayRecords.length),
      });
      dayCell.appendChild(createEl(doc, "span", { class: "fdb-tables-pro-day-number" }, String(day)));

      for (const rec of dayRecords) {
        const recId = rec?.id != null ? String(rec.id) : "";
        const label = titleField ? formatCellValue(getRecordData(rec)[titleField.key]) || recId : recId;
        const pill = createEl(
          doc,
          "button",
          {
            type: "button",
            class: "fdb-tables-pro-calendar-event",
            "data-calendar-event": "true",
            "data-record-id": recId,
            "aria-selected": recId === selectedRecordId ? "true" : "false",
          },
          label,
        );
        bindListener(pill, "click", () => {
          selectRecord(recId);
        });
        dayCell.appendChild(pill);
      }

      gridEl.appendChild(dayCell);
    }
    calEl.appendChild(gridEl);

    if (unscheduled.length > 0) {
      calEl.appendChild(
        createEl(
          doc,
          "div",
          { class: "fdb-tables-pro-calendar-unscheduled", "data-calendar-unscheduled": String(unscheduled.length) },
          `Unscheduled records: ${unscheduled.length}`,
        ),
      );
    }

    viewHost.appendChild(calEl);
  }

  // --------------------------------------------------------------------------
  // View 5: Gantt — Horizontal Timeline Bar Chart
  // --------------------------------------------------------------------------

  function renderGanttView(viewHost) {
    const dateFields = pickDateFields();
    const startField =
      fields.find((f) => f.key === props.ganttStartField) ||
      dateFields.find((f) => /start|begin|from/i.test(f.key || "")) ||
      dateFields[0] ||
      null;
    const endField =
      fields.find((f) => f.key === props.ganttEndField) ||
      dateFields.find((f) => f !== startField && /end|due|finish|to/i.test(f.key || "")) ||
      dateFields.find((f) => f !== startField) ||
      startField;
    const titleField = pickTitleField();

    const DAY_MS = 86400000;
    const items = [];
    let minMs = Infinity;
    let maxMs = -Infinity;

    for (const rec of records) {
      const dataMap = getRecordData(rec);
      const startDt = startField ? parseIsoDateUtc(dataMap[startField.key]) : null;
      const rawEndDt = endField ? parseIsoDateUtc(dataMap[endField.key]) : null;
      if (!startDt && !rawEndDt) {
        items.push({ record: rec, startDt: null, endDt: null, durationDays: 0 });
        continue;
      }
      const effStart = startDt || rawEndDt;
      let effEnd = rawEndDt || new Date(effStart.getTime() + DAY_MS);
      if (effEnd.getTime() < effStart.getTime()) {
        effEnd = effStart;
      }
      const startMs = effStart.getTime();
      const endMs = effEnd.getTime() + DAY_MS; // inclusive end day
      if (startMs < minMs) minMs = startMs;
      if (endMs > maxMs) maxMs = endMs;
      const durationDays = Math.max(1, Math.round((endMs - startMs) / DAY_MS));
      items.push({ record: rec, startDt: effStart, endDt: effEnd, startMs, endMs, durationDays });
    }

    const hasSpan = Number.isFinite(minMs) && Number.isFinite(maxMs) && maxMs > minMs;
    const totalSpanMs = hasSpan ? maxMs - minMs : DAY_MS;

    const ganttEl = createEl(doc, "div", {
      class: "fdb-tables-pro-gantt",
      "data-view-surface": "gantt",
      "data-gantt-view": "true",
      "data-start-field": startField?.key || "",
      "data-end-field": endField?.key || "",
    });

    // Timeline ruler header
    const rulerEl = createEl(doc, "div", {
      class: "fdb-tables-pro-gantt-ruler",
      "data-gantt-ruler": "true",
    });
    if (hasSpan) {
      const tickCount = Math.min(6, Math.max(2, Math.ceil(totalSpanMs / DAY_MS)));
      for (let i = 0; i < tickCount; i++) {
        const ratio = tickCount === 1 ? 0 : i / (tickCount - 1);
        const tickDt = new Date(minMs + Math.round(ratio * (totalSpanMs - DAY_MS)));
        rulerEl.appendChild(
          createEl(doc, "span", { "data-gantt-tick": formatIsoDateUtc(tickDt) }, formatIsoDateUtc(tickDt)),
        );
      }
    } else {
      rulerEl.appendChild(createEl(doc, "span", {}, "No timeline dates"));
    }
    ganttEl.appendChild(rulerEl);

    const rowsWrap = createEl(doc, "div", { class: "fdb-tables-pro-gantt-rows" });
    for (const item of items) {
      const rec = item.record;
      const recId = rec?.id != null ? String(rec.id) : "";
      const isSelected = recId !== "" && recId === selectedRecordId;
      const label = titleField ? formatCellValue(getRecordData(rec)[titleField.key]) || recId : recId;

      const rowEl = createEl(doc, "div", {
        class: "fdb-tables-pro-gantt-row",
        "data-gantt-row": "true",
        "data-record-id": recId,
        "aria-selected": isSelected ? "true" : "false",
      });
      bindListener(rowEl, "click", () => {
        selectRecord(recId);
      });

      rowEl.appendChild(createEl(doc, "div", { class: "fdb-tables-pro-gantt-label" }, label));

      const trackEl = createEl(doc, "div", { class: "fdb-tables-pro-gantt-track" });
      if (item.startDt && hasSpan) {
        const offsetPct = Number((((item.startMs - minMs) / totalSpanMs) * 100).toFixed(2));
        const widthPct = Number(Math.max(4, ((item.endMs - item.startMs) / totalSpanMs) * 100).toFixed(2));
        const startIso = formatIsoDateUtc(item.startDt);
        const endIso = formatIsoDateUtc(item.endDt);

        const barEl = createEl(
          doc,
          "div",
          {
            class: "fdb-tables-pro-gantt-bar",
            "data-gantt-bar": "true",
            "data-record-id": recId,
            "data-start-date": startIso,
            "data-end-date": endIso,
            "data-duration-days": String(item.durationDays),
            "data-offset-pct": String(offsetPct),
            "data-width-pct": String(widthPct),
          },
          `${label} (${item.durationDays}d)`,
        );
        setStyles(barEl, {
          marginLeft: `${offsetPct}%`,
          width: `${widthPct}%`,
        });
        trackEl.appendChild(barEl);
      } else {
        trackEl.appendChild(
          createEl(doc, "span", { class: "fdb-tables-pro-gantt-unscheduled" }, "No schedule"),
        );
      }

      rowEl.appendChild(trackEl);
      rowsWrap.appendChild(rowEl);
    }

    ganttEl.appendChild(rowsWrap);
    viewHost.appendChild(ganttEl);
  }

  // --------------------------------------------------------------------------
  // View 6: Form — Interactive Tone UI Record Entry / Edit Form
  // --------------------------------------------------------------------------

  function renderFormView(viewHost) {
    const formMode = props.formMode === "edit" ? "edit" : "create";
    const targetRecord = formMode === "edit" ? findSelectedRecord() : null;
    const initialData = targetRecord ? getRecordData(targetRecord) : {};

    const formEl = createEl(doc, "form", {
      class: "fdb-tables-pro-form",
      "data-view-surface": "form",
      "data-record-form": "true",
      "data-form-mode": formMode,
    });

    formEl.appendChild(
      createEl(
        doc,
        "h3",
        { class: "fdb-tables-pro-form-title" },
        formMode === "edit" && targetRecord
          ? `Edit Record ${targetRecord.id}`
          : `New ${props.tableName || "Record"}`,
      ),
    );

    const controls = new Map();
    const draftValues = {};

    for (const field of fields) {
      const groupEl = createEl(doc, "div", {
        class: "fdb-tables-pro-form-field",
        "data-form-field": field.key,
      });
      groupEl.appendChild(
        createEl(
          doc,
          "label",
          {
            class: "fdb-tables-pro-form-label",
            "data-form-label": field.key,
          },
          field.name || field.key,
        ),
      );

      const initVal = formMode === "edit" ? initialData[field.key] : field.defaultValue ?? "";
      draftValues[field.key] = initVal;

      const inputEl = createTypedInput(doc, field, initVal, {
        class: "fdb-tables-pro-form-input",
        "data-form-input": field.key,
      });
      controls.set(field.key, { field, inputEl });

      const syncVal = () => {
        draftValues[field.key] = readControlValue(inputEl, field);
      };
      bindListener(inputEl, "input", syncVal);
      bindListener(inputEl, "change", syncVal);

      groupEl.appendChild(inputEl);
      formEl.appendChild(groupEl);
    }

    function submitForm() {
      const values = {};
      for (const [key, { field, inputEl }] of controls.entries()) {
        const raw = readControlValue(inputEl, field);
        values[key] = coerceFieldValue(field, raw);
      }

      let savedRecord;
      if (formMode === "edit" && targetRecord) {
        for (const [key, val] of Object.entries(values)) {
          setRecordFieldValue(targetRecord, key, val);
        }
        savedRecord = targetRecord;
      } else {
        const nextId = `rec_${records.length + 1}_${formSubmittedCount + 1}`;
        savedRecord = { id: nextId, data: values };
        records.push(savedRecord);
        rebuildRecordIndex();
        selectedRecordId = nextId;
      }

      formSubmittedCount++;
      lastFormStatus = `Saved ${savedRecord.id}`;

      if (typeof props.onFormSubmit === "function") {
        props.onFormSubmit({ record: savedRecord, values, mode: formMode });
      }
      if (formMode === "create" && typeof props.onCreateRecord === "function") {
        props.onCreateRecord(savedRecord);
      }
      renderWorkbench();
      return savedRecord;
    }

    bindListener(formEl, "submit", (ev) => {
      if (typeof ev?.preventDefault === "function") ev.preventDefault();
      submitForm();
    });

    const actionsEl = createEl(doc, "div", { class: "fdb-tables-pro-form-actions" });
    const submitBtn = createEl(
      doc,
      "button",
      {
        type: "submit",
        class: "fdb-tables-pro-btn-primary",
        "data-action": "submit-record-form",
      },
      formMode === "edit" ? "Save Changes" : "Create Record",
    );
    bindListener(submitBtn, "click", (ev) => {
      if (typeof ev?.preventDefault === "function") ev.preventDefault();
      submitForm();
    });

    const resetBtn = createEl(
      doc,
      "button",
      {
        type: "button",
        class: "fdb-tables-pro-btn-secondary",
        "data-action": "reset-record-form",
      },
      "Reset",
    );
    bindListener(resetBtn, "click", () => {
      for (const { field, inputEl } of controls.values()) {
        writeControlValue(inputEl, field, field.defaultValue ?? "");
      }
      lastFormStatus = "";
    });

    actionsEl.appendChild(submitBtn);
    actionsEl.appendChild(resetBtn);
    formEl.appendChild(actionsEl);

    if (lastFormStatus) {
      formEl.appendChild(
        createEl(
          doc,
          "p",
          { class: "fdb-tables-pro-form-status", "data-form-status": "submitted" },
          lastFormStatus,
        ),
      );
    }

    viewHost.appendChild(formEl);
  }

  // --------------------------------------------------------------------------
  // View 7: Pivot / Dashboard — KPI Metric Strip + Cross-Tab Aggregation Matrix
  // --------------------------------------------------------------------------

  function renderPivotDashboardView(viewHost) {
    const pivot = computePivotAggregation(records, fields, {
      rowField: props.pivotRowField,
      colField: props.pivotColField,
    });

    const dashEl = createEl(doc, "div", {
      class: "fdb-tables-pro-pivot-dashboard",
      "data-view-surface": activeView,
      "data-pivot-dashboard": "true",
      "data-group-field": pivot.groupField?.key || "",
    });

    // 1. KPI Metric Summary Strip
    const kpiStrip = createEl(doc, "section", {
      class: "fdb-tables-pro-kpi-strip",
      "data-kpi-strip": "true",
    });
    for (const kpi of pivot.kpis) {
      const kpiCard = createEl(doc, "article", {
        class: "fdb-tables-pro-kpi-card",
        "data-kpi-metric": kpi.id,
        "data-kpi-value": String(kpi.value),
      });
      kpiCard.appendChild(createEl(doc, "span", { class: "fdb-tables-pro-kpi-label" }, kpi.label));
      kpiCard.appendChild(createEl(doc, "strong", { class: "fdb-tables-pro-kpi-value" }, kpi.formatted));
      kpiStrip.appendChild(kpiCard);
    }
    dashEl.appendChild(kpiStrip);

    // 2. Cross-Tab Pivot Aggregation Matrix (CSS Grid, zero generic <table>)
    const matrixEl = createEl(doc, "section", {
      class: "fdb-tables-pro-pivot-matrix",
      "data-pivot-matrix": "true",
      role: "grid",
    });

    const headerRow = createEl(doc, "div", {
      class: "fdb-tables-pro-pivot-row fdb-tables-pro-pivot-header",
      role: "row",
      "data-pivot-header": "true",
    });
    headerRow.appendChild(
      createEl(doc, "div", { role: "columnheader" }, pivot.groupField?.name || pivot.groupField?.key || "Group"),
    );
    headerRow.appendChild(createEl(doc, "div", { role: "columnheader" }, "Count"));
    for (const colBucket of pivot.colColumns) {
      headerRow.appendChild(
        createEl(doc, "div", { role: "columnheader", "data-pivot-col": colBucket }, colBucket),
      );
    }
    for (const mf of pivot.measureFields) {
      headerRow.appendChild(createEl(doc, "div", { role: "columnheader" }, `Sum (${mf.name || mf.key})`));
      headerRow.appendChild(createEl(doc, "div", { role: "columnheader" }, `Avg (${mf.name || mf.key})`));
    }
    matrixEl.appendChild(headerRow);

    for (const row of pivot.rows) {
      const rowEl = createEl(doc, "div", {
        class: "fdb-tables-pro-pivot-row",
        role: "row",
        "data-pivot-row": "true",
        "data-pivot-group": row.group,
        "data-group-count": String(row.count),
      });
      rowEl.appendChild(createEl(doc, "div", { role: "gridcell", "data-pivot-cell": "group" }, row.group));
      rowEl.appendChild(createEl(doc, "div", { role: "gridcell", "data-pivot-cell": "count" }, String(row.count)));
      for (const colBucket of pivot.colColumns) {
        rowEl.appendChild(
          createEl(
            doc,
            "div",
            { role: "gridcell", "data-pivot-cell": `col:${colBucket}` },
            String(row.crossTab[colBucket] || 0),
          ),
        );
      }
      for (const mf of pivot.measureFields) {
        const m = row.metrics[mf.key];
        rowEl.appendChild(
          createEl(
            doc,
            "div",
            { role: "gridcell", "data-pivot-cell": `sum:${mf.key}` },
            formatMetricNumber(m.sum),
          ),
        );
        rowEl.appendChild(
          createEl(
            doc,
            "div",
            { role: "gridcell", "data-pivot-cell": `avg:${mf.key}` },
            formatMetricNumber(m.avg),
          ),
        );
      }
      matrixEl.appendChild(rowEl);
    }

    // Grand Total Row
    const totalRow = createEl(doc, "div", {
      class: "fdb-tables-pro-pivot-row fdb-tables-pro-pivot-total",
      role: "row",
      "data-pivot-total": "true",
    });
    totalRow.appendChild(createEl(doc, "div", { role: "gridcell" }, "Grand Total"));
    totalRow.appendChild(createEl(doc, "div", { role: "gridcell" }, String(pivot.totalRecords)));
    for (const colBucket of pivot.colColumns) {
      const colSum = pivot.rows.reduce((acc, r) => acc + (r.crossTab[colBucket] || 0), 0);
      totalRow.appendChild(createEl(doc, "div", { role: "gridcell" }, String(colSum)));
    }
    for (const mf of pivot.measureFields) {
      const t = pivot.totals[mf.key];
      totalRow.appendChild(createEl(doc, "div", { role: "gridcell" }, formatMetricNumber(t.sum)));
      totalRow.appendChild(createEl(doc, "div", { role: "gridcell" }, formatMetricNumber(t.avg)));
    }
    matrixEl.appendChild(totalRow);

    dashEl.appendChild(matrixEl);
    viewHost.appendChild(dashEl);
  }

  // --------------------------------------------------------------------------
  // Workbench Composition
  // --------------------------------------------------------------------------

  function renderWorkbench() {
    if (unmounted || !domEnabled) return;
    clearRenderArtifacts();
    if (rootEl) {
      removeNode(container, rootEl);
    }

    const views = availableViewKinds();
    if (!isAcceptedViewKind(activeView)) {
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
    const canonicalActiveView = VIEW_ALIASES[activeView] || activeView;
    for (const viewKind of views) {
      const customSlot = scopedRegistry
        .list("table.view")
        .find((item) => (item.viewKind || item.id) === viewKind);
      const isSelectedTab = viewKind === activeView || (!customSlot && viewKind === canonicalActiveView);
      const tabBtn = createEl(
        doc,
        "button",
        {
          type: "button",
          role: "tab",
          "data-view-kind": viewKind,
          "data-custom-view-slot": customSlot ? customSlot.id : null,
          "aria-selected": isSelectedTab ? "true" : "false",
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
            ? hostSdk.shell.validateIframeEntryUrl(
                customViewSlot.entryUrl,
                customViewSlot.allowedIframeOrigins ?? [],
              )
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
      switch (canonicalActiveView) {
        case "kanban":
          renderKanbanView(viewHost);
          break;
        case "gallery":
          renderGalleryView(viewHost);
          break;
        case "calendar":
          renderCalendarView(viewHost);
          break;
        case "gantt":
          renderGanttView(viewHost);
          break;
        case "form":
          renderFormView(viewHost);
          break;
        case "dashboard":
          renderPivotDashboardView(viewHost);
          break;
        case "grid":
        default:
          renderGridView(viewHost);
          break;
      }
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

  function scrollTo(nextScrollTop = scrollTop, nextScrollLeft = scrollLeft) {
    if (unmounted) return lastDrawTelemetry;
    if (activeEditor) {
      clearEditorArtifacts();
    }
    const range = computeVisibleRange({
      ...currentGridLayout(),
      scrollTop: nextScrollTop,
      scrollLeft: nextScrollLeft,
    });
    scrollTop = range.scrollTop;
    scrollLeft = range.scrollLeft;
    if (activeView === "grid") {
      return redrawCanvasAndVirtualLayer();
    }
    return range;
  }

  function setView(viewKind) {
    if (unmounted) return activeView;
    if (!isAcceptedViewKind(viewKind)) {
      return activeView;
    }
    activeView = viewKind.trim();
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
      rebuildRecordIndex();
      calendarCursor = null;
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
    getRecords: () => records.slice(),
    scrollTo,
    hitTestCell: (x, y) => hitTestCell(x, y, currentGridLayout()),
    openCellEditor,
    commitCellEditor,
    cancelCellEditor,
    getGridState: () => ({
      scrollTop,
      scrollLeft,
      ...gridMetrics,
      activeCell: activeCell ? { ...activeCell } : null,
      editorOpen: activeEditor !== null,
      activeEditor: activeEditor
        ? {
            rowIndex: activeEditor.rowIndex,
            colIndex: activeEditor.colIndex,
            recordId: activeEditor.recordId,
            fieldKey: activeEditor.fieldKey,
            rect: { ...activeEditor.rect },
          }
        : null,
      drawCount,
      lastDrawTelemetry: lastDrawTelemetry ? { ...lastDrawTelemetry } : null,
    }),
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
  resolveToneCanvasPalette,
  computeVisibleRange,
  hitTestCell,
  drawGrid,
  computePivotAggregation,
});
