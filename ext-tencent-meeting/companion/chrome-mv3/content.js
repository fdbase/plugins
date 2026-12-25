/**
 * FDBase Tencent Meeting Companion — ISOLATED World Content Controller
 * Apache-2.0 License
 *
 * Responsibilities:
 * - Receives allowlist-sanitized business JSON from inject-main.js via strict channel postMessage.
 * - Merges start_pid paginated transcript segments cleanly.
 * - Performs 75%-viewport step virtual-list scrolling + MutationObserver + Map deduplication
 *   fallback when API payload is missing or incomplete, always restoring user scroll position.
 * - Detects password-locked pages and download-disabled/view-only indicators.
 * - Builds CanonicalMeetingPayload and dispatches to background.js after explicit user consent.
 */
(function initFdbaseWemeetContent(root) {
  "use strict";

  const CHANNEL = "fdbase.ext-tencent-meeting.companion.v1";
  const SCHEMA_VERSION = "wemeet.canonical.v1";
  const SOURCE_CHANNEL = "browser_companion";
  const QUALITY_BROWSER_CAPTURE = 40;
  const VALID_CONSENT_MODES = new Set([
    "explicit_banner",
    "announced_notice",
    "local_private",
    "none"
  ]);
  const VALID_RETENTION_POLICIES = new Set(["keep", "burn_24h", "burn_7d"]);

  function toText(v) {
    return typeof v === "string" ? v.trim() : "";
  }

  function parseTimestampToMs(raw) {
    if (typeof raw === "number" && Number.isFinite(raw)) {
      return Math.max(0, Math.trunc(raw));
    }
    const text = toText(raw);
    if (!text) return 0;
    if (/^\d+$/.test(text)) {
      return Math.max(0, parseInt(text, 10));
    }
    const match = text.match(/(\d{1,2}):(\d{2})(?::(\d{2}))?(?:\.(\d{1,3}))?/);
    if (!match) return 0;
    let hours = 0;
    let minutes = 0;
    let seconds = 0;
    if (match[3] !== undefined) {
      hours = parseInt(match[1], 10);
      minutes = parseInt(match[2], 10);
      seconds = parseInt(match[3], 10);
    } else {
      minutes = parseInt(match[1], 10);
      seconds = parseInt(match[2], 10);
    }
    const millis = match[4] ? parseInt(match[4].padEnd(3, "0"), 10) : 0;
    return ((hours * 3600 + minutes * 60 + seconds) * 1000) + millis;
  }

  function extractShareIdsFromUrl(urlStr) {
    const out = {
      sharing_id: "",
      record_file_id: "",
      meeting_id: "",
      meeting_code: "",
      share_url: ""
    };
    if (!urlStr || typeof urlStr !== "string") return out;
    try {
      const parsed = new URL(urlStr, "https://meeting.tencent.com");
      out.share_url = `${parsed.origin}${parsed.pathname}`;
      const pathMatch = parsed.pathname.match(/\/(?:cw|crm|ct)\/([A-Za-z0-9_-]+)/);
      if (pathMatch) {
        out.sharing_id = pathMatch[1];
      }
      const qRec = parsed.searchParams.get("record_file_id") || parsed.searchParams.get("recording_id") || parsed.searchParams.get("id");
      if (qRec) out.record_file_id = qRec.trim();
      const qMtg = parsed.searchParams.get("meeting_id");
      if (qMtg) out.meeting_id = qMtg.trim();
      const qCode = parsed.searchParams.get("meeting_code");
      if (qCode) out.meeting_code = qCode.trim();
    } catch (_err) {
      // Ignore invalid URL
    }
    return out;
  }

  function segmentDedupeKey(seg) {
    const pid = toText(seg && seg.pid);
    if (pid) return `pid:${pid}`;
    const ms = parseTimestampToMs(seg && seg.start_ms);
    const speaker = toText(seg && seg.speaker_name) || "unknown";
    const snippet = toText(seg && seg.text).slice(0, 32);
    return `${ms}|${speaker}|${snippet}`;
  }

  function mergeSegmentIntoMap(segMap, rawSeg, orderCounter) {
    if (!rawSeg || typeof rawSeg !== "object") return orderCounter;
    const text = toText(rawSeg.text);
    if (!text) return orderCounter;
    const startMs = parseTimestampToMs(rawSeg.start_ms);
    const endMs = Math.max(startMs, parseTimestampToMs(rawSeg.end_ms));
    const normalized = {
      pid: toText(rawSeg.pid),
      speaker_id: toText(rawSeg.speaker_id),
      speaker_name: toText(rawSeg.speaker_name) || "未知发言人",
      start_ms: startMs,
      end_ms: endMs,
      text,
      _order: orderCounter
    };
    const key = segmentDedupeKey(normalized);
    const existing = segMap.get(key);
    if (!existing) {
      segMap.set(key, normalized);
      return orderCounter + 1;
    }
    // Keep richer metadata when overlapping pages or virtual-scroll windows collide.
    if (normalized.text.length > existing.text.length) existing.text = normalized.text;
    if (!existing.speaker_id && normalized.speaker_id) existing.speaker_id = normalized.speaker_id;
    if (existing.speaker_name === "未知发言人" && normalized.speaker_name !== "未知发言人") {
      existing.speaker_name = normalized.speaker_name;
    }
    if (normalized.end_ms > existing.end_ms) existing.end_ms = normalized.end_ms;
    if (!existing.pid && normalized.pid) existing.pid = normalized.pid;
    return orderCounter;
  }

  function mergeMinutesPages(pages) {
    const segMap = new Map();
    let order = 0;
    for (const page of pages || []) {
      const list = Array.isArray(page) ? page : (page && Array.isArray(page.segments) ? page.segments : []);
      for (const seg of list) {
        order = mergeSegmentIntoMap(segMap, seg, order);
      }
    }
    return finalizeSegmentsFromMap(segMap);
  }

  function dedupeDomSegments(rawSegments) {
    const segMap = new Map();
    let order = 0;
    for (const seg of rawSegments || []) {
      order = mergeSegmentIntoMap(segMap, seg, order);
    }
    return finalizeSegmentsFromMap(segMap);
  }

  function finalizeSegmentsFromMap(segMap) {
    return Array.from(segMap.values())
      .sort((a, b) => {
        if (a.start_ms !== b.start_ms) return a.start_ms - b.start_ms;
        return a._order - b._order;
      })
      .map(({ _order, ...clean }) => clean);
  }

  function extractDomSegmentsFromContainer(container) {
    if (!container || typeof container.querySelectorAll !== "function") return [];
    const selectors = [
      "[data-pid]",
      "[data-testid='transcript-item']",
      ".minutes-paragraph",
      ".transcript-item",
      ".paragraph-item"
    ];
    let nodes = [];
    for (const sel of selectors) {
      const found = container.querySelectorAll(sel);
      if (found && found.length > 0) {
        nodes = Array.from(found);
        break;
      }
    }
    const items = [];
    for (const node of nodes) {
      const pid = (typeof node.getAttribute === "function" && node.getAttribute("data-pid")) ||
        (node.dataset && node.dataset.pid) || "";
      const startAttr = (typeof node.getAttribute === "function" && node.getAttribute("data-start-ms")) ||
        (node.dataset && node.dataset.startMs) || "";
      const endAttr = (typeof node.getAttribute === "function" && node.getAttribute("data-end-ms")) ||
        (node.dataset && node.dataset.endMs) || "";

      const speakerNode = typeof node.querySelector === "function"
        ? node.querySelector("[data-speaker], .speaker-name, .paragraph-speaker, .user-name")
        : null;
      const timeNode = typeof node.querySelector === "function"
        ? node.querySelector("[data-time], .timestamp, .paragraph-time, .time")
        : null;
      const textNode = typeof node.querySelector === "function"
        ? node.querySelector("[data-text], .paragraph-text, .transcript-text, .content-text")
        : null;

      const speakerName = toText(
        (speakerNode && speakerNode.textContent) ||
        (typeof node.getAttribute === "function" && node.getAttribute("data-speaker")) ||
        ""
      );
      const timeText = toText((timeNode && timeNode.textContent) || startAttr);
      const bodyText = toText((textNode && textNode.textContent) || node.textContent || "");
      if (!bodyText) continue;

      const startMs = parseTimestampToMs(startAttr || timeText);
      const endMs = Math.max(startMs, parseTimestampToMs(endAttr || startMs));
      items.push({
        pid: toText(pid),
        speaker_id: "",
        speaker_name: speakerName || "未知发言人",
        start_ms: startMs,
        end_ms: endMs,
        text: bodyText
      });
    }
    return items;
  }

  /**
   * Virtual-list DOM fallback:
   * Steps through container at 75% viewport increments with MutationObserver active,
   * deduplicating via Map (data-pid preferred, fallback `${ms}|${speaker}|${text.slice(0,32)}`),
   * and ALWAYS restoring original scrollTop in finally.
   */
  async function runVirtualScrollFallback(container, options) {
    if (!container) return [];
    const opts = options || {};
    const stepDelayMs = typeof opts.stepDelayMs === "number" ? opts.stepDelayMs : 140;
    const maxSteps = typeof opts.maxSteps === "number" ? opts.maxSteps : 200;
    const sleepFn = typeof opts.sleep === "function"
      ? opts.sleep
      : (ms) => new Promise((resolve) => setTimeout(resolve, ms));
    const ObserverCtor = opts.MutationObserver || (typeof MutationObserver !== "undefined" ? MutationObserver : null);
    const extractFn = typeof opts.extractSegments === "function"
      ? opts.extractSegments
      : extractDomSegmentsFromContainer;

    const originalScrollTop = Number(container.scrollTop) || 0;
    const segMap = new Map();
    let order = 0;

    function collectVisible() {
      const batch = extractFn(container) || [];
      for (const seg of batch) {
        order = mergeSegmentIntoMap(segMap, seg, order);
      }
    }

    let observer = null;
    if (typeof ObserverCtor === "function") {
      observer = new ObserverCtor(() => {
        collectVisible();
      });
      if (typeof observer.observe === "function") {
        observer.observe(container, { childList: true, subtree: true, characterData: true });
      }
    }

    try {
      container.scrollTop = 0;
      if (typeof opts.onScroll === "function") opts.onScroll(container.scrollTop);
      await sleepFn(stepDelayMs);
      collectVisible();

      let stagnantSteps = 0;
      for (let step = 0; step < maxSteps; step++) {
        const viewportHeight = Math.max(160, Number(container.clientHeight) || 600);
        const stepSize = Math.max(120, Math.floor(viewportHeight * 0.75));
        const scrollHeight = Math.max(viewportHeight, Number(container.scrollHeight) || viewportHeight);
        const maxScrollTop = Math.max(0, scrollHeight - viewportHeight);

        if (container.scrollTop >= maxScrollTop) {
          collectVisible();
          break;
        }

        const prevTop = container.scrollTop;
        const prevCount = segMap.size;
        const nextTop = Math.min(maxScrollTop, prevTop + stepSize);
        container.scrollTop = nextTop;
        if (typeof opts.onScroll === "function") opts.onScroll(container.scrollTop);
        await sleepFn(stepDelayMs);
        collectVisible();

        if (container.scrollTop === prevTop && segMap.size === prevCount) {
          stagnantSteps += 1;
          if (stagnantSteps >= 3) break;
        } else {
          stagnantSteps = 0;
        }
      }
    } finally {
      if (observer && typeof observer.disconnect === "function") {
        observer.disconnect();
      }
      container.scrollTop = originalScrollTop;
      if (typeof opts.onScroll === "function") opts.onScroll(container.scrollTop);
    }

    return finalizeSegmentsFromMap(segMap);
  }

  function detectPasswordGate(doc) {
    if (!doc || typeof doc.querySelectorAll !== "function") return false;
    const inputs = Array.from(doc.querySelectorAll("input[type='password'], input[placeholder]"));
    const gatePattern = /(访问密码|输入密码|提取码|解锁密码|enter\s*password|passcode)/i;
    for (const inp of inputs) {
      const ph = (inp.getAttribute && inp.getAttribute("placeholder")) || "";
      const aria = (inp.getAttribute && inp.getAttribute("aria-label")) || "";
      if (inp.type === "password" || gatePattern.test(ph) || gatePattern.test(aria)) {
        return true;
      }
    }
    return false;
  }

  function detectSourcePermissions(doc, apiMeta) {
    if (apiMeta && typeof apiMeta.download_allowed === "boolean") {
      return {
        download_allowed: apiMeta.download_allowed,
        access_level: apiMeta.access_level || (apiMeta.download_allowed ? "public" : "view_only")
      };
    }

    const disabledNoticeRe = /(禁止下载|不允许下载|不可下载|已关闭下载|无下载权限|仅限查看|仅查看|download\s*disabled|view[\s-]*only)/i;
    const exportActionRe = /(下载|导出|download|export)/i;

    if (doc) {
      const bodyText = toText(doc.body && doc.body.textContent);
      if (bodyText && disabledNoticeRe.test(bodyText)) {
        return { download_allowed: false, access_level: "view_only" };
      }

      if (typeof doc.querySelectorAll === "function") {
        const controls = Array.from(doc.querySelectorAll("button, [role='button'], a"));
        for (const el of controls) {
          const label = [
            el.textContent || "",
            (el.getAttribute && el.getAttribute("title")) || "",
            (el.getAttribute && el.getAttribute("aria-label")) || ""
          ].join(" ");
          if (!exportActionRe.test(label)) continue;
          const isDisabled =
            Boolean(el.disabled) ||
            (el.getAttribute && el.getAttribute("aria-disabled") === "true") ||
            (typeof el.className === "string" && /\bdisabled\b/i.test(el.className));
          if (isDisabled) {
            return { download_allowed: false, access_level: "view_only" };
          }
        }
      }
    }

    return {
      download_allowed: true,
      access_level: (apiMeta && apiMeta.access_level) || "public"
    };
  }

  // Pure-JS SHA-256 fallback so content_sha256 is deterministic even when WebCrypto subtle is absent.
  function sha256HexSync(input) {
    const str = typeof input === "string" ? input : JSON.stringify(input);
    const bytes = new TextEncoder().encode(str);
    const K = [
      0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
      0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
      0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
      0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
      0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
      0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
      0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
      0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2
    ];
    let h0 = 0x6a09e667, h1 = 0xbb67ae85, h2 = 0x3c6ef372, h3 = 0xa54ff53a;
    let h4 = 0x510e527f, h5 = 0x9b05688c, h6 = 0x1f83d9ab, h7 = 0x5be0cd19;

    const bitLen = bytes.length * 8;
    const totalLen = Math.ceil((bytes.length + 9) / 64) * 64;
    const buf = new Uint8Array(totalLen);
    buf.set(bytes);
    buf[bytes.length] = 0x80;
    const view = new DataView(buf.buffer);
    view.setUint32(totalLen - 8, Math.floor(bitLen / 0x100000000), false);
    view.setUint32(totalLen - 4, bitLen >>> 0, false);

    const w = new Uint32Array(64);
    for (let offset = 0; offset < totalLen; offset += 64) {
      for (let i = 0; i < 16; i++) w[i] = view.getUint32(offset + i * 4, false);
      for (let i = 16; i < 64; i++) {
        const s0 = ((w[i - 15] >>> 7) | (w[i - 15] << 25)) ^ ((w[i - 15] >>> 18) | (w[i - 15] << 14)) ^ (w[i - 15] >>> 3);
        const s1 = ((w[i - 2] >>> 17) | (w[i - 2] << 15)) ^ ((w[i - 2] >>> 19) | (w[i - 2] << 13)) ^ (w[i - 2] >>> 10);
        w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0;
      }
      let a = h0, b = h1, c = h2, d = h3, e = h4, f = h5, g = h6, h = h7;
      for (let i = 0; i < 64; i++) {
        const S1 = ((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7));
        const ch = (e & f) ^ (~e & g);
        const temp1 = (h + S1 + ch + K[i] + w[i]) >>> 0;
        const S0 = ((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10));
        const maj = (a & b) ^ (a & c) ^ (b & c);
        const temp2 = (S0 + maj) >>> 0;
        h = g; g = f; f = e; e = (d + temp1) >>> 0;
        d = c; c = b; b = a; a = (temp1 + temp2) >>> 0;
      }
      h0 = (h0 + a) >>> 0; h1 = (h1 + b) >>> 0; h2 = (h2 + c) >>> 0; h3 = (h3 + d) >>> 0;
      h4 = (h4 + e) >>> 0; h5 = (h5 + f) >>> 0; h6 = (h6 + g) >>> 0; h7 = (h7 + h) >>> 0;
    }

    return [h0, h1, h2, h3, h4, h5, h6, h7]
      .map((n) => n.toString(16).padStart(8, "0"))
      .join("");
  }

  function epochToIso(val) {
    if (!val) return "";
    if (typeof val === "string") {
      const d = new Date(val);
      return Number.isNaN(d.getTime()) ? "" : d.toISOString();
    }
    if (typeof val === "number" && Number.isFinite(val) && val > 0) {
      const ms = val < 1e12 ? val * 1000 : val;
      return new Date(ms).toISOString();
    }
    return "";
  }

  function buildCanonicalPayload(captureState, pageContext, options) {
    const state = captureState || {};
    const ctx = pageContext || {};
    const opts = options || {};

    const urlIds = extractShareIdsFromUrl(ctx.url || "");
    const meta = state.recordingMeta || {};

    const externalIds = {
      meeting_id: toText(meta.meeting_id || urlIds.meeting_id),
      meeting_code: toText(meta.meeting_code || urlIds.meeting_code),
      record_file_id: toText(meta.record_file_id || state.recordFileId || urlIds.record_file_id),
      sharing_id: toText(meta.sharing_id || urlIds.sharing_id)
    };
    const shareUrl = toText(urlIds.share_url || ctx.url);

    const segments = Array.isArray(state.segments) ? state.segments : [];
    const title = toText(meta.title || ctx.title) || "腾讯会议录制";
    const startedAt = epochToIso(meta.start_time || ctx.startedAt) || new Date(ctx.nowMs || Date.now()).toISOString();
    const endedAt = epochToIso(meta.end_time);

    let durationMs = Number(meta.duration_ms) || 0;
    if (durationMs <= 0 && segments.length > 0) {
      durationMs = segments.reduce((max, s) => Math.max(max, Number(s.end_ms) || Number(s.start_ms) || 0), 0);
    }

    const participantsMap = new Map();
    for (const p of meta.participants || []) {
      if (p && p.name && !participantsMap.has(p.name)) {
        participantsMap.set(p.name, { user_id: toText(p.user_id || p.speaker_id), name: toText(p.name) });
      }
    }
    for (const s of segments) {
      if (s && s.speaker_name && !participantsMap.has(s.speaker_name)) {
        participantsMap.set(s.speaker_name, { user_id: toText(s.speaker_id), name: toText(s.speaker_name) });
      }
    }

    const consentMode = VALID_CONSENT_MODES.has(opts.consent_mode) ? opts.consent_mode : "explicit_banner";
    const retentionPolicy = VALID_RETENTION_POLICIES.has(opts.retention_policy) ? opts.retention_policy : "keep";
    const consentMeta = {
      consent_ack: Boolean(opts.consent_ack),
      consent_mode: consentMode,
      retention_policy: retentionPolicy
    };

    const sourcePermissions = opts.source_permissions || detectSourcePermissions(ctx.doc, meta);
    const dedupeKey =
      externalIds.record_file_id ||
      externalIds.sharing_id ||
      `wemeet:${title.toLowerCase().replace(/\s+/g, "-")}:${startedAt.slice(0, 16)}`;

    const payload = {
      schema_version: SCHEMA_VERSION,
      dedupe_key: dedupeKey,
      source_channel: SOURCE_CHANNEL,
      quality_rank: QUALITY_BROWSER_CAPTURE,
      external_ids: externalIds,
      title,
      started_at: startedAt,
      duration_ms: Math.max(0, Math.trunc(durationMs)),
      participants: Array.from(participantsMap.values()),
      segments: segments.map((s) => ({
        pid: toText(s.pid),
        speaker_id: toText(s.speaker_id),
        speaker_name: toText(s.speaker_name) || "未知发言人",
        start_ms: Math.max(0, Math.trunc(Number(s.start_ms) || 0)),
        end_ms: Math.max(0, Math.trunc(Number(s.end_ms) || Number(s.start_ms) || 0)),
        text: toText(s.text)
      })),
      media_refs: shareUrl
        ? [{ kind: "playback_url", name: title, uri: shareUrl }]
        : [],
      consent_meta: consentMeta,
      source_permissions: {
        download_allowed: Boolean(sourcePermissions.download_allowed),
        access_level: toText(sourcePermissions.access_level) || (sourcePermissions.download_allowed ? "public" : "view_only")
      },
      content_sha256: ""
    };

    if (toText(opts.space_slug)) payload.space_slug = toText(opts.space_slug);

    if (endedAt) payload.ended_at = endedAt;
    if (state.aiSummary) payload.ai_summary = state.aiSummary;
    if (Array.isArray(state.chapters) && state.chapters.length > 0) payload.chapters = state.chapters;

    const hashBasis = JSON.stringify({
      title: payload.title,
      external_ids: payload.external_ids,
      ai_summary: payload.ai_summary || null,
      chapters: payload.chapters || [],
      segments: payload.segments
    });
    payload.content_sha256 = sha256HexSync(hashBasis);
    return payload;
  }

  function findTranscriptScrollContainer(doc) {
    if (!doc || typeof doc.querySelector !== "function") return null;
    const candidates = [
      "[data-testid='transcript-list']",
      ".minutes-list-container",
      ".minutes-list",
      ".transcript-list",
      "[class*='minutes'][class*='scroll']",
      "[class*='transcript'][class*='scroll']"
    ];
    for (const sel of candidates) {
      const el = doc.querySelector(sel);
      if (el) return el;
    }
    const firstPid = doc.querySelector("[data-pid]");
    if (firstPid) {
      let cur = firstPid.parentElement;
      while (cur && cur !== doc.body) {
        if (cur.scrollHeight > cur.clientHeight + 20) return cur;
        cur = cur.parentElement;
      }
    }
    return doc.scrollingElement || doc.documentElement || null;
  }

  function mountBrowserController(win, doc, chromeApi) {
    if (!win || !doc || !doc.body) return null;
    if (doc.getElementById("fdbase-wemeet-companion-host")) return null;

    const state = {
      segMap: new Map(),
      order: 0,
      hasMore: false,
      recordFileId: "",
      aiSummary: null,
      chapters: [],
      recordingMeta: null,
      paginationResolvers: []
    };

    function getSegments() {
      return finalizeSegmentsFromMap(state.segMap);
    }

    win.addEventListener("message", (event) => {
      if (!event || event.source !== win || event.origin !== win.location.origin) return;
      const msg = event.data;
      if (!msg || msg.channel !== CHANNEL) return;

      if (msg.type === "API_CAPTURE" && msg.payload) {
        const data = msg.payload;
        if (data.kind === "minutes_detail") {
          for (const seg of data.segments || []) {
            state.order = mergeSegmentIntoMap(state.segMap, seg, state.order);
          }
          state.hasMore = Boolean(data.more);
          if (data.record_file_id) state.recordFileId = data.record_file_id;
        } else if (data.kind === "ai_summary" && data.ai_summary) {
          state.aiSummary = data.ai_summary;
        } else if (data.kind === "chapters" && Array.isArray(data.chapters)) {
          state.chapters = data.chapters;
        } else if (data.kind === "recording_meta") {
          state.recordingMeta = Object.assign({}, state.recordingMeta || {}, data);
        }
        updateBadge();
      } else if (msg.type === "PAGINATION_DONE") {
        state.hasMore = Boolean(msg.payload && msg.payload.remaining_more);
        const waiters = state.paginationResolvers.splice(0);
        for (const resolve of waiters) resolve(msg.payload || { completed: true });
        updateBadge();
      }
    });

    function requestPagination(timeoutMs) {
      return new Promise((resolve) => {
        const timer = win.setTimeout(() => resolve({ completed: false, reason: "timeout" }), timeoutMs || 60000);
        state.paginationResolvers.push((res) => {
          win.clearTimeout(timer);
          resolve(res);
        });
        win.postMessage({ channel: CHANNEL, type: "REQUEST_PAGINATION", payload: { maxPages: 120 } }, win.location.origin);
      });
    }

    // Shadow DOM floating pill + drawer
    const host = doc.createElement("div");
    host.id = "fdbase-wemeet-companion-host";
    host.style.cssText = "position:fixed;right:20px;bottom:24px;z-index:2147483640;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;";
    const shadow = host.attachShadow({ mode: "open" });

    shadow.innerHTML = `
      <style>
        .pill{background:#18181b;color:#fafafa;border:1px solid #3f3f46;border-radius:999px;padding:10px 16px;font-size:13px;font-weight:600;cursor:pointer;box-shadow:0 8px 24px rgba(0,0,0,.22);display:flex;align-items:center;gap:8px;}
        .pill:hover{background:#27272a;}
        .badge{background:#2563eb;color:#fff;border-radius:999px;padding:2px 8px;font-size:11px;}
        .drawer{display:none;width:320px;background:#fff;color:#18181b;border:1px solid #e4e4e7;border-radius:12px;box-shadow:0 16px 40px rgba(0,0,0,.18);padding:14px;margin-bottom:10px;font-size:13px;}
        .drawer.open{display:block;}
        .hdr{display:flex;justify-content:space-between;align-items:center;margin-bottom:10px;font-weight:600;}
        .close{background:none;border:none;font-size:16px;cursor:pointer;color:#71717a;}
        .row{margin-bottom:10px;}
        .label{display:block;font-size:12px;color:#52525b;margin-bottom:4px;}
        select,input[type='text']{width:100%;box-sizing:border-box;padding:6px 8px;border:1px solid #d4d4d8;border-radius:6px;font-size:12px;}
        .meta{font-size:12px;color:#52525b;background:#f4f4f5;border-radius:8px;padding:8px;margin-bottom:10px;line-height:1.5;}
        .warn{color:#b45309;background:#fef3c7;border-radius:6px;padding:6px 8px;font-size:12px;margin-bottom:8px;}
        .consent{display:flex;gap:6px;align-items:flex-start;font-size:12px;margin-bottom:10px;}
        .btn{width:100%;padding:8px 12px;border:none;border-radius:8px;background:#18181b;color:#fff;font-size:13px;font-weight:600;cursor:pointer;}
        .btn:disabled{opacity:.45;cursor:not-allowed;}
        .status{margin-top:8px;font-size:12px;color:#27272a;word-break:break-word;}
      </style>
      <div class="drawer" id="drawer">
        <div class="hdr"><span>推送到 FDBase</span><button class="close" id="closeBtn" type="button">×</button></div>
        <div class="meta" id="metaBox">正在检测页面状态…</div>
        <div class="warn" id="warnBox" style="display:none"></div>
        <div class="row">
          <label class="label" for="spaceInput">目标知识库 Space Slug</label>
          <input id="spaceInput" type="text" placeholder="留空使用扩展弹窗默认 Space" />
        </div>
        <div class="row">
          <label class="label" for="consentMode">合规告知方式</label>
          <select id="consentMode">
            <option value="explicit_banner">界面横幅明确确认 (explicit_banner)</option>
            <option value="announced_notice">已口头/聊天区告知参会者 (announced_notice)</option>
            <option value="local_private">仅作个人私密速记 (local_private)</option>
            <option value="none">纯文本归档 (none)</option>
          </select>
        </div>
        <div class="row">
          <label class="label" for="retentionPolicy">留存策略</label>
          <select id="retentionPolicy">
            <option value="keep">长期留存 (keep)</option>
            <option value="burn_24h">24 小时后销毁 (burn_24h)</option>
            <option value="burn_7d">7 天后销毁 (burn_7d)</option>
          </select>
        </div>
        <label class="consent">
          <input type="checkbox" id="consentAck" />
          <span>我已确认获得必要授权并符合《个保法》告知要求（零腾讯 Cookie 出境）。</span>
        </label>
        <button class="btn" id="pushBtn" type="button">一键采集并推送到 FDBase</button>
        <div class="status" id="statusBox"></div>
      </div>
      <button class="pill" id="toggleBtn" type="button">
        <span>FDBase 伴侣</span>
        <span class="badge" id="badge">0 段</span>
      </button>
    `;
    doc.body.appendChild(host);

    const drawer = shadow.getElementById("drawer");
    const toggleBtn = shadow.getElementById("toggleBtn");
    const closeBtn = shadow.getElementById("closeBtn");
    const badge = shadow.getElementById("badge");
    const metaBox = shadow.getElementById("metaBox");
    const warnBox = shadow.getElementById("warnBox");
    const spaceInput = shadow.getElementById("spaceInput");
    const consentModeEl = shadow.getElementById("consentMode");
    const retentionEl = shadow.getElementById("retentionPolicy");
    const consentAckEl = shadow.getElementById("consentAck");
    const pushBtn = shadow.getElementById("pushBtn");
    const statusBox = shadow.getElementById("statusBox");

    function updateBadge() {
      const segs = getSegments();
      badge.textContent = segs.length > 0 ? `API ${segs.length} 段` : "DOM 兜底";
      const perms = detectSourcePermissions(doc, state.recordingMeta);
      const locked = detectPasswordGate(doc);
      metaBox.textContent =
        `标题：${(state.recordingMeta && state.recordingMeta.title) || doc.title || "未命名会议"} | ` +
        `已捕获：${segs.length} 段${state.hasMore ? "（有后续分页）" : ""} | ` +
        `权限：${perms.download_allowed ? "允许下载" : "禁止下载/仅查看"}`;

      if (locked) {
        warnBox.style.display = "block";
        warnBox.textContent = "检测到访问密码页：请先在页面正常输入密码解锁后再导入。";
        pushBtn.disabled = true;
      } else if (!perms.download_allowed) {
        warnBox.style.display = "block";
        warnBox.textContent = "当前页面标记为「禁止下载/仅查看」，将向 FDBase 如实上报 download_allowed=false（受租户策略管控）。";
        pushBtn.disabled = false;
      } else {
        warnBox.style.display = "none";
        pushBtn.disabled = false;
      }
    }

    if (chromeApi && chromeApi.runtime && typeof chromeApi.runtime.sendMessage === "function") {
      chromeApi.runtime.sendMessage({ type: "GET_CONFIG" }, (resp) => {
        if (!resp || !resp.config) return;
        if (resp.config.targetSpaceSlug) spaceInput.value = resp.config.targetSpaceSlug;
        if (resp.config.consentMode) consentModeEl.value = resp.config.consentMode;
        if (resp.config.retentionPolicy) retentionEl.value = resp.config.retentionPolicy;
      });
    }

    toggleBtn.addEventListener("click", () => {
      drawer.classList.toggle("open");
      updateBadge();
    });
    closeBtn.addEventListener("click", () => drawer.classList.remove("open"));

    pushBtn.addEventListener("click", async () => {
      if (detectPasswordGate(doc)) {
        statusBox.textContent = "请先解锁页面密码后再推送。";
        return;
      }
      if (!consentAckEl.checked) {
        statusBox.textContent = "请先勾选合规告知确认框。";
        return;
      }

      pushBtn.disabled = true;
      try {
        if (state.hasMore) {
          statusBox.textContent = "正在礼貌分页拉取剩余逐字稿（300-600ms 退避）…";
          await requestPagination(60000);
        }

        let segments = getSegments();
        if (segments.length === 0 || state.hasMore) {
          statusBox.textContent = "正在执行 75% 视口虚拟滚动 DOM 兜底采集…";
          const container = findTranscriptScrollContainer(doc);
          const domSegments = await runVirtualScrollFallback(container, {});
          if (domSegments.length > 0) {
            segments = mergeMinutesPages([segments, domSegments]);
          }
        }

        if (segments.length === 0 && !state.aiSummary) {
          statusBox.textContent = "未采集到逐字稿或纪要内容，请确认会议录制已加载完成后重试。";
          return;
        }

        const perms = detectSourcePermissions(doc, state.recordingMeta);
        const payload = buildCanonicalPayload(
          {
            segments,
            aiSummary: state.aiSummary,
            chapters: state.chapters,
            recordingMeta: state.recordingMeta,
            recordFileId: state.recordFileId
          },
          { url: win.location.href, title: doc.title, doc },
          {
            consent_ack: true,
            consent_mode: consentModeEl.value,
            retention_policy: retentionEl.value,
            source_permissions: perms
          }
        );

        statusBox.textContent = `正在推送 ${payload.segments.length} 段逐字稿到 FDBase…`;
        const resp = await new Promise((resolve) => {
          chromeApi.runtime.sendMessage(
            {
              type: "PUSH_MEETING",
              payload,
              spaceSlug: spaceInput.value.trim()
            },
            resolve
          );
        });

        if (resp && resp.ok) {
          const meetingId = resp.data && (resp.data.fdb_meeting_id || resp.data.meeting_id || resp.data.id);
          statusBox.textContent = `推送成功！${meetingId ? `会议 ID: ${meetingId}` : "已入库 FDBase。"}`;
        } else if (resp && resp.queued) {
          statusBox.textContent = `网络暂不可达，已存入离线重试队列（${resp.error || "将自动重试"}）。`;
        } else {
          statusBox.textContent = `推送失败：${(resp && resp.error) || "请先在扩展弹窗配置 FDBase 地址与 PAT"}`;
        }
      } finally {
        pushBtn.disabled = false;
        updateBadge();
      }
    });

    updateBadge();
    return { state, getSegments, updateBadge };
  }

  if (typeof root !== "undefined" && typeof root.window !== "undefined" && typeof root.document !== "undefined" && typeof chrome !== "undefined" && typeof module === "undefined") {
    mountBrowserController(root.window, root.document, chrome);
  }

  if (typeof module !== "undefined" && module.exports) {
    module.exports = {
      CHANNEL,
      SCHEMA_VERSION,
      SOURCE_CHANNEL,
      QUALITY_BROWSER_CAPTURE,
      parseTimestampToMs,
      extractShareIdsFromUrl,
      segmentDedupeKey,
      mergeMinutesPages,
      dedupeDomSegments,
      extractDomSegmentsFromContainer,
      runVirtualScrollFallback,
      detectPasswordGate,
      detectSourcePermissions,
      sha256HexSync,
      buildCanonicalPayload,
      mountBrowserController
    };
  }
})(typeof globalThis !== "undefined" ? globalThis : this);
