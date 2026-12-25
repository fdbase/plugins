// ==UserScript==
// @name         FDBase Tencent Meeting Companion
// @namespace    https://fdbase.com/extensions/ext-tencent-meeting
// @version      0.1.0
// @description  Zero-cookie dual-channel capture of Tencent Meeting cloud recording transcripts, AI summary, and chapters to FDBase.
// @author       FDBase
// @license      Apache-2.0
// @match        https://meeting.tencent.com/cw/*
// @match        https://meeting.tencent.com/crm/*
// @match        https://meeting.tencent.com/ct/*
// @match        https://meeting.tencent.com/v2/cloud-record/*
// @run-at       document-start
// @grant        GM_xmlhttpRequest
// @grant        GM_getValue
// @grant        GM_setValue
// @grant        GM_registerMenuCommand
// @connect      *
// ==/UserScript==

(function initFdbaseWemeetUserscript(root) {
  "use strict";

  const SCHEMA_VERSION = "wemeet.canonical.v1";
  const SOURCE_CHANNEL = "browser_companion";
  const QUALITY_BROWSER_CAPTURE = 40;
  const INGEST_PATH = "/api/v1/ext/routes/ext-tencent-meeting/ingest/browser";
  const CONFIG_KEY = "fdbase_wemeet_userscript_config";
  const QUEUE_KEY = "fdbase_wemeet_userscript_retry_queue";
  const WEBAPI_PREFIX = "/wemeet-cloudrecording-webapi/";
  const ALLOWED_HOST = "meeting.tencent.com";
  const MAX_RETRY_ATTEMPTS = 6;
  const BACKOFF_SECONDS = [30, 60, 120, 300, 600, 900];

  const VALID_CONSENT_MODES = new Set(["explicit_banner", "announced_notice", "local_private", "none"]);
  const VALID_RETENTION_POLICIES = new Set(["keep", "burn_24h", "burn_7d"]);
  const SAFE_QUERY_PARAMS = new Set([
    "id",
    "recording_id",
    "record_id",
    "record_file_id",
    "sharing_id",
    "lang",
    "limit",
    "page_size",
    "size",
    "pid_type",
    "minutes_version",
    "is_single",
    "type"
  ]);
  const FORBIDDEN_PAYLOAD_KEY_RE = /^(cookie|cookies|set_cookie|authorization|csrf|csrf_token|x_csrf_token|session_token|session_id|access_token)$/i;

  function toText(v) {
    if (typeof v === "string") return v.trim();
    if (typeof v === "number" && Number.isFinite(v)) return String(v);
    return "";
  }

  function toInt(v, fallback) {
    const n = Number(v);
    return Number.isFinite(n) ? Math.trunc(n) : fallback;
  }

  function toBoolOrNull(v) {
    if (typeof v === "boolean") return v;
    if (v === 1 || v === "1" || v === "true") return true;
    if (v === 0 || v === "0" || v === "false") return false;
    return null;
  }

  function parseWebApiUrl(rawUrl, baseHref) {
    if (!rawUrl || typeof rawUrl !== "string") return null;
    try {
      const parsed = new URL(rawUrl, baseHref || "https://meeting.tencent.com/");
      if (parsed.hostname !== ALLOWED_HOST || !parsed.pathname.includes(WEBAPI_PREFIX)) return null;
      return parsed;
    } catch (_err) {
      return null;
    }
  }

  function classifyEndpoint(rawUrl, baseHref) {
    const parsed = parseWebApiUrl(rawUrl, baseHref);
    if (!parsed) return null;
    const p = parsed.pathname.toLowerCase();
    if (p.includes("/minutes/detail")) return "minutes_detail";
    if (
      p.includes("/smart-summary") ||
      p.includes("/minutes/summary") ||
      p.includes("/ai-summary") ||
      p.includes("/full-summary") ||
      p.includes("/smart/minutes") ||
      p.includes("/smart/fullsummary")
    ) {
      return "ai_summary";
    }
    if (p.includes("/chapters") || p.includes("/smart-chapters") || p.includes("/smart/chapters")) {
      return "chapters";
    }
    if (
      p.includes("/record/detail") ||
      p.includes("/recording/detail") ||
      p.includes("/records/detail") ||
      p.includes("/share/detail") ||
      p.includes("/meeting/detail") ||
      p.includes("/common-record-info")
    ) {
      return "recording_meta";
    }
    return null;
  }

  function extractParagraphText(para) {
    if (!para || typeof para !== "object") return "";
    if (typeof para.text === "string" && para.text.trim()) return para.text.trim();
    if (typeof para.content === "string" && para.content.trim()) return para.content.trim();
    const sentences = Array.isArray(para.sentences) ? para.sentences : [];
    if (sentences.length > 0) {
      return sentences
        .map((s) => {
          if (typeof s === "string") return s;
          if (!s || typeof s !== "object") return "";
          if (typeof s.text === "string" && s.text) return s.text;
          if (Array.isArray(s.words)) return s.words.map((w) => toText(w && (w.text || w.word))).join("");
          return "";
        })
        .join("")
        .trim();
    }
    if (Array.isArray(para.words)) {
      return para.words.map((w) => toText(w && (w.text || w.word))).join("").trim();
    }
    return "";
  }

  function sanitizeMinutesDetail(raw) {
    if (!raw || typeof raw !== "object") return null;
    const rootObj = raw.data && typeof raw.data === "object" ? raw.data : raw;
    const minutesObj = rootObj.minutes && typeof rootObj.minutes === "object" ? rootObj.minutes : rootObj;
    const list =
      (Array.isArray(minutesObj.paragraphs) && minutesObj.paragraphs) ||
      (Array.isArray(minutesObj.segments) && minutesObj.segments) ||
      (Array.isArray(minutesObj.list) && minutesObj.list) ||
      [];

    const segments = [];
    for (const item of list) {
      if (!item || typeof item !== "object") continue;
      const text = extractParagraphText(item);
      if (!text) continue;
      const spk = item.speaker && typeof item.speaker === "object" ? item.speaker : null;
      const startMs = Math.max(0, toInt(item.start_ms !== undefined ? item.start_ms : item.start_time, 0));
      const endMs = Math.max(startMs, toInt(item.end_ms !== undefined ? item.end_ms : item.end_time, startMs));
      segments.push({
        pid: toText(item.pid || item.paragraph_id || item.id),
        speaker_id: toText(item.speaker_id || (spk && (spk.user_id || spk.id || spk.speaker_id))),
        speaker_name: toText(item.speaker_name || (spk && (spk.user_name || spk.name || spk.nickname)) || (typeof item.speaker === "string" ? item.speaker : "")) || "未知发言人",
        start_ms: startMs,
        end_ms: endMs,
        text
      });
    }

    const more = Boolean(minutesObj.more === true || minutesObj.has_more === true || rootObj.more === true || rootObj.has_more === true);
    const lastPid = segments.length > 0 ? segments[segments.length - 1].pid : "";
    const nextPid = toText(minutesObj.next_pid || rootObj.next_pid || minutesObj.last_pid || rootObj.last_pid || lastPid);
    return {
      kind: "minutes_detail",
      segments,
      more,
      next_pid: nextPid,
      record_file_id: toText(rootObj.record_file_id || rootObj.recording_id || minutesObj.record_file_id)
    };
  }

  function sanitizeSummary(raw) {
    if (!raw || typeof raw !== "object") return null;
    const rootObj = raw.data && typeof raw.data === "object" ? raw.data : raw;
    const summaryObj = rootObj.summary && typeof rootObj.summary === "object" ? rootObj.summary : rootObj;
    const overview = toText(
      summaryObj.overview || summaryObj.full_summary || summaryObj.summary_text || summaryObj.begin_summary ||
      (typeof rootObj.summary === "string" ? rootObj.summary : "")
    );
    const rawKeywords = Array.isArray(summaryObj.keywords) ? summaryObj.keywords : (Array.isArray(rootObj.keywords) ? rootObj.keywords : []);
    const keywords = rawKeywords.map((k) => (typeof k === "string" ? k.trim() : toText(k && (k.keyword || k.word || k.name)))).filter(Boolean);
    const rawSpeakers = Array.isArray(summaryObj.speaker_summaries) ? summaryObj.speaker_summaries : (Array.isArray(rootObj.speaker_summaries) ? rootObj.speaker_summaries : []);
    const speakerSummaries = rawSpeakers
      .filter((s) => s && typeof s === "object")
      .map((s) => ({ speaker_name: toText(s.speaker_name || s.name || s.user_name), summary: toText(s.summary || s.content || s.text) }))
      .filter((s) => s.summary);
    const rawTodos =
      (Array.isArray(summaryObj.action_items) && summaryObj.action_items) ||
      (Array.isArray(summaryObj.todos) && summaryObj.todos) ||
      (Array.isArray(rootObj.action_items) && rootObj.action_items) ||
      (Array.isArray(rootObj.todo_list) && rootObj.todo_list) ||
      [];
    const actionItems = rawTodos
      .map((t) => {
        if (typeof t === "string") return { title: t.trim(), assignee: "", due_date: "" };
        if (!t || typeof t !== "object") return null;
        const title = toText(t.title || t.text || t.content || t.todo_name);
        return title ? { title, assignee: toText(t.assignee || t.owner || t.user_name), due_date: toText(t.due_date || t.deadline) } : null;
      })
      .filter(Boolean);
    if (!overview && !keywords.length && !speakerSummaries.length && !actionItems.length) return null;
    return { kind: "ai_summary", ai_summary: { overview, keywords, speaker_summaries: speakerSummaries, action_items: actionItems } };
  }

  function sanitizeChapters(raw) {
    if (!raw || typeof raw !== "object") return null;
    const rootObj = raw.data && typeof raw.data === "object" ? raw.data : raw;
    const list =
      (Array.isArray(rootObj.chapters) && rootObj.chapters) ||
      (Array.isArray(rootObj.chapter_list) && rootObj.chapter_list) ||
      (Array.isArray(rootObj.topics) && rootObj.topics) ||
      [];
    const chapters = list
      .filter((c) => c && typeof c === "object")
      .map((c) => ({
        title: toText(c.title || c.topic_name || c.name),
        summary: toText(c.summary || c.content || c.description),
        start_ms: Math.max(0, toInt(c.start_ms !== undefined ? c.start_ms : c.start_time, 0)),
        end_ms: Math.max(0, toInt(c.end_ms !== undefined ? c.end_ms : c.end_time, 0))
      }))
      .filter((c) => c.title || c.summary);
    return chapters.length ? { kind: "chapters", chapters } : null;
  }

  function sanitizeRecordingMeta(raw) {
    if (!raw || typeof raw !== "object") return null;
    const rootObj = raw.data && typeof raw.data === "object" ? raw.data : raw;
    const info =
      (rootObj.meeting_info && typeof rootObj.meeting_info === "object" && rootObj.meeting_info) ||
      (rootObj.record_info && typeof rootObj.record_info === "object" && rootObj.record_info) ||
      rootObj;

    let downloadAllowed = null;
    for (const c of [rootObj.download_allowed, rootObj.allow_download, rootObj.can_download, info.download_allowed, info.allow_download, info.can_download]) {
      const b = toBoolOrNull(c);
      if (b !== null) {
        downloadAllowed = b;
        break;
      }
    }
    if (toBoolOrNull(rootObj.is_view_only) === true || toBoolOrNull(info.is_view_only) === true) {
      downloadAllowed = false;
    }

    const rawParticipants = (Array.isArray(rootObj.participants) && rootObj.participants) || (Array.isArray(info.participants) && info.participants) || [];
    const participants = rawParticipants
      .filter((p) => p && typeof p === "object")
      .map((p) => ({ user_id: toText(p.user_id || p.speaker_id || p.id), name: toText(p.name || p.user_name || p.speaker_name) }))
      .filter((p) => p.name);

    return {
      kind: "recording_meta",
      title: toText(info.subject || info.title || rootObj.subject || rootObj.title),
      meeting_id: toText(info.meeting_id || rootObj.meeting_id),
      meeting_code: toText(info.meeting_code || rootObj.meeting_code),
      record_file_id: toText(info.record_file_id || info.recording_id || rootObj.record_file_id || rootObj.recording_id),
      sharing_id: toText(info.sharing_id || rootObj.sharing_id),
      start_time: toInt(info.start_time !== undefined ? info.start_time : rootObj.start_time, 0),
      end_time: toInt(info.end_time !== undefined ? info.end_time : rootObj.end_time, 0),
      duration_ms: Math.max(0, toInt(info.duration_ms !== undefined ? info.duration_ms : info.duration, 0)),
      participants,
      download_allowed: downloadAllowed,
      access_level: toText(rootObj.access_level || info.access_level)
    };
  }

  function buildSafePaginationUrl(templateUrl, nextPid, baseHref) {
    const parsed = parseWebApiUrl(templateUrl, baseHref);
    if (!parsed || !nextPid) return null;
    const clean = new URL(parsed.pathname, parsed.origin);
    for (const [k, v] of parsed.searchParams.entries()) {
      if (SAFE_QUERY_PARAMS.has(k.toLowerCase())) clean.searchParams.set(k, v);
    }
    clean.searchParams.set("start_pid", String(nextPid));
    return clean.toString();
  }

  function randomBackoffMs(minMs, maxMs, rng) {
    const lo = typeof minMs === "number" ? minMs : 300;
    const hi = typeof maxMs === "number" ? maxMs : 600;
    const r = typeof rng === "function" ? rng() : Math.random();
    return lo + Math.floor(Math.max(0, Math.min(0.999999, r)) * (hi - lo + 1));
  }

  function parseTimestampToMs(raw) {
    if (typeof raw === "number" && Number.isFinite(raw)) return Math.max(0, Math.trunc(raw));
    const text = toText(raw);
    if (!text) return 0;
    if (/^\d+$/.test(text)) return Math.max(0, parseInt(text, 10));
    const m = text.match(/(\d{1,2}):(\d{2})(?::(\d{2}))?(?:\.(\d{1,3}))?/);
    if (!m) return 0;
    const h = m[3] !== undefined ? parseInt(m[1], 10) : 0;
    const min = m[3] !== undefined ? parseInt(m[2], 10) : parseInt(m[1], 10);
    const sec = m[3] !== undefined ? parseInt(m[3], 10) : parseInt(m[2], 10);
    const ms = m[4] ? parseInt(m[4].padEnd(3, "0"), 10) : 0;
    return ((h * 3600 + min * 60 + sec) * 1000) + ms;
  }

  function segmentDedupeKey(seg) {
    const pid = toText(seg && seg.pid);
    if (pid) return `pid:${pid}`;
    return `${parseTimestampToMs(seg && seg.start_ms)}|${toText(seg && seg.speaker_name) || "unknown"}|${toText(seg && seg.text).slice(0, 32)}`;
  }

  function mergeSegmentIntoMap(segMap, rawSeg, orderCounter) {
    if (!rawSeg || typeof rawSeg !== "object") return orderCounter;
    const text = toText(rawSeg.text);
    if (!text) return orderCounter;
    const startMs = parseTimestampToMs(rawSeg.start_ms);
    const endMs = Math.max(startMs, parseTimestampToMs(rawSeg.end_ms));
    const norm = {
      pid: toText(rawSeg.pid),
      speaker_id: toText(rawSeg.speaker_id),
      speaker_name: toText(rawSeg.speaker_name) || "未知发言人",
      start_ms: startMs,
      end_ms: endMs,
      text,
      _order: orderCounter
    };
    const key = segmentDedupeKey(norm);
    const prev = segMap.get(key);
    if (!prev) {
      segMap.set(key, norm);
      return orderCounter + 1;
    }
    if (norm.text.length > prev.text.length) prev.text = norm.text;
    if (!prev.speaker_id && norm.speaker_id) prev.speaker_id = norm.speaker_id;
    if (prev.speaker_name === "未知发言人" && norm.speaker_name !== "未知发言人") prev.speaker_name = norm.speaker_name;
    if (norm.end_ms > prev.end_ms) prev.end_ms = norm.end_ms;
    return orderCounter;
  }

  function finalizeSegmentsFromMap(segMap) {
    return Array.from(segMap.values())
      .sort((a, b) => (a.start_ms !== b.start_ms ? a.start_ms - b.start_ms : a._order - b._order))
      .map(({ _order, ...clean }) => clean);
  }

  function extractShareIdsFromUrl(urlStr) {
    const out = { sharing_id: "", record_file_id: "", meeting_id: "", meeting_code: "", share_url: "" };
    if (!urlStr || typeof urlStr !== "string") return out;
    try {
      const parsed = new URL(urlStr, "https://meeting.tencent.com");
      out.share_url = `${parsed.origin}${parsed.pathname}`;
      const m = parsed.pathname.match(/\/(?:cw|crm|ct)\/([A-Za-z0-9_-]+)/);
      if (m) out.sharing_id = m[1];
      out.record_file_id = toText(parsed.searchParams.get("record_file_id") || parsed.searchParams.get("recording_id") || parsed.searchParams.get("id"));
      out.meeting_id = toText(parsed.searchParams.get("meeting_id"));
      out.meeting_code = toText(parsed.searchParams.get("meeting_code"));
    } catch (_err) {
      // Ignore
    }
    return out;
  }

  function detectPasswordGate(doc) {
    if (!doc || typeof doc.querySelectorAll !== "function") return false;
    const inputs = Array.from(doc.querySelectorAll("input[type='password'], input[placeholder]"));
    const re = /(访问密码|输入密码|提取码|解锁密码|enter\s*password|passcode)/i;
    return inputs.some((inp) => inp.type === "password" || re.test((inp.getAttribute && inp.getAttribute("placeholder")) || ""));
  }

  function detectSourcePermissions(doc, apiMeta) {
    if (apiMeta && typeof apiMeta.download_allowed === "boolean") {
      return { download_allowed: apiMeta.download_allowed, access_level: apiMeta.access_level || (apiMeta.download_allowed ? "public" : "view_only") };
    }
    const disabledRe = /(禁止下载|不允许下载|不可下载|已关闭下载|无下载权限|仅限查看|仅查看|download\s*disabled|view[\s-]*only)/i;
    const exportRe = /(下载|导出|download|export)/i;
    if (doc) {
      if (disabledRe.test(toText(doc.body && doc.body.textContent))) {
        return { download_allowed: false, access_level: "view_only" };
      }
      if (typeof doc.querySelectorAll === "function") {
        for (const el of Array.from(doc.querySelectorAll("button, [role='button'], a"))) {
          const label = `${el.textContent || ""} ${(el.getAttribute && el.getAttribute("title")) || ""} ${(el.getAttribute && el.getAttribute("aria-label")) || ""}`;
          if (!exportRe.test(label)) continue;
          if (el.disabled || (el.getAttribute && el.getAttribute("aria-disabled") === "true") || /\bdisabled\b/i.test(String(el.className || ""))) {
            return { download_allowed: false, access_level: "view_only" };
          }
        }
      }
    }
    return { download_allowed: true, access_level: (apiMeta && apiMeta.access_level) || "public" };
  }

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
    return [h0, h1, h2, h3, h4, h5, h6, h7].map((n) => n.toString(16).padStart(8, "0")).join("");
  }

  function epochToIso(val) {
    if (!val) return "";
    if (typeof val === "string") {
      const d = new Date(val);
      return Number.isNaN(d.getTime()) ? "" : d.toISOString();
    }
    if (typeof val === "number" && Number.isFinite(val) && val > 0) {
      return new Date(val < 1e12 ? val * 1000 : val).toISOString();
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
      if (p && p.name && !participantsMap.has(p.name)) participantsMap.set(p.name, { user_id: toText(p.user_id || p.speaker_id), name: toText(p.name) });
    }
    for (const s of segments) {
      if (s && s.speaker_name && !participantsMap.has(s.speaker_name)) participantsMap.set(s.speaker_name, { user_id: toText(s.speaker_id), name: toText(s.speaker_name) });
    }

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
      media_refs: shareUrl ? [{ kind: "playback_url", name: title, uri: shareUrl }] : [],
      consent_meta: {
        consent_ack: Boolean(opts.consent_ack),
        consent_mode: VALID_CONSENT_MODES.has(opts.consent_mode) ? opts.consent_mode : "explicit_banner",
        retention_policy: VALID_RETENTION_POLICIES.has(opts.retention_policy) ? opts.retention_policy : "keep"
      },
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

    payload.content_sha256 = sha256HexSync(JSON.stringify({
      title: payload.title,
      external_ids: payload.external_ids,
      ai_summary: payload.ai_summary || null,
      chapters: payload.chapters || [],
      segments: payload.segments
    }));
    return payload;
  }

  function buildIngestEndpoint(fdbaseUrl) {
    if (!fdbaseUrl || typeof fdbaseUrl !== "string") throw new Error("请先配置 FDBase 服务器地址");
    const parsed = new URL(fdbaseUrl.trim());
    const isLocal = parsed.hostname === "localhost" || parsed.hostname === "127.0.0.1";
    if (parsed.protocol !== "https:" && !(parsed.protocol === "http:" && isLocal)) {
      throw new Error("FDBase 地址必须使用 HTTPS（本地开发允许 http://localhost 或 http://127.0.0.1）");
    }
    return `${parsed.origin}${parsed.pathname.replace(/\/+$/, "")}${INGEST_PATH}`;
  }

  function buildIdempotencyKey(payload) {
    const dedupe = (payload && payload.dedupe_key ? String(payload.dedupe_key) : "meeting").replace(/[^A-Za-z0-9._:-]/g, "_").slice(0, 64);
    const hash = payload && payload.content_sha256 ? String(payload.content_sha256).slice(0, 16) : "nohash";
    return `wemeet-companion-${dedupe}-${hash}`;
  }

  function findForbiddenKey(obj, prefix) {
    if (!obj || typeof obj !== "object") return null;
    if (Array.isArray(obj)) {
      for (let i = 0; i < obj.length; i++) {
        const hit = findForbiddenKey(obj[i], `${prefix}[${i}]`);
        if (hit) return hit;
      }
      return null;
    }
    for (const k of Object.keys(obj)) {
      if (FORBIDDEN_PAYLOAD_KEY_RE.test(k)) return prefix ? `${prefix}.${k}` : k;
      const hit = findForbiddenKey(obj[k], prefix ? `${prefix}.${k}` : k);
      if (hit) return hit;
    }
    return null;
  }

  function assertPayloadClean(payload) {
    if (!payload || typeof payload !== "object") throw new Error("载荷为空");
    if (!payload.consent_meta || payload.consent_meta.consent_ack !== true) {
      throw new Error("缺少用户合规确认 (consent_ack=true)");
    }
    const bad = findForbiddenKey(payload, "");
    if (bad) throw new Error(`安全拦截：载荷包含禁止字段 ${bad}`);
  }

  function isTransientStatus(status) {
    return status === 0 || status === 408 || status === 429 || (status >= 500 && status <= 599);
  }

  function gmPostJson(gmRequestFn, endpoint, pat, idempotencyKey, payload, spaceSlug) {
    return new Promise((resolve) => {
      const headers = {
        "Content-Type": "application/json",
        "Authorization": `Bearer ${pat}`,
        "X-Idempotency-Key": idempotencyKey
      };
      if (spaceSlug) headers["X-FDBase-Space"] = spaceSlug;
      const bodyObj = spaceSlug ? Object.assign({ space_slug: spaceSlug }, payload) : payload;

      gmRequestFn({
        method: "POST",
        url: endpoint,
        headers,
        data: JSON.stringify(bodyObj),
        timeout: 20000,
        onload: (resp) => {
          let data = null;
          try {
            data = JSON.parse(resp.responseText || "null");
          } catch (_err) {
            data = null;
          }
          resolve({ ok: resp.status >= 200 && resp.status < 300, status: resp.status, data });
        },
        onerror: () => resolve({ ok: false, status: 0, data: { error: "network_error" } }),
        ontimeout: () => resolve({ ok: false, status: 408, data: { error: "timeout" } })
      });
    });
  }

  async function pushViaUserscript(config, payload, spaceSlug, deps) {
    const opts = deps || {};
    const gmRequest = opts.gmXmlhttpRequest || (typeof GM_xmlhttpRequest === "function" ? GM_xmlhttpRequest : null);
    const gmGet = opts.gmGetValue || (typeof GM_getValue === "function" ? GM_getValue : () => "[]");
    const gmSet = opts.gmSetValue || (typeof GM_setValue === "function" ? GM_setValue : () => {});
    const nowFn = typeof opts.now === "function" ? opts.now : Date.now;

    if (!config || !config.fdbaseUrl || !config.pat) {
      return { ok: false, queued: false, error: "请先配置 FDBase 地址与 PAT" };
    }
    if (!gmRequest) {
      return { ok: false, queued: false, error: "GM_xmlhttpRequest 不可用" };
    }

    let endpoint;
    try {
      endpoint = buildIngestEndpoint(config.fdbaseUrl);
      assertPayloadClean(payload);
    } catch (err) {
      return { ok: false, queued: false, error: err.message };
    }

    const effectiveSpace = (spaceSlug || config.targetSpaceSlug || "").trim();
    const idempotencyKey = buildIdempotencyKey(payload);
    const res = await gmPostJson(gmRequest, endpoint, config.pat.trim(), idempotencyKey, payload, effectiveSpace);
    if (res.ok) {
      return { ok: true, queued: false, status: res.status, idempotencyKey, data: res.data };
    }

    const errMsg = (res.data && (res.data.error || res.data.message)) || `HTTP ${res.status}`;
    if (isTransientStatus(res.status)) {
      let queue = [];
      try {
        const raw = gmGet(QUEUE_KEY, "[]");
        queue = typeof raw === "string" ? JSON.parse(raw) : (Array.isArray(raw) ? raw : []);
      } catch (_err) {
        queue = [];
      }
      const nextItem = {
        idempotencyKey,
        endpoint,
        payload,
        spaceSlug: effectiveSpace,
        attempts: 1,
        maxAttempts: MAX_RETRY_ATTEMPTS,
        nextRetryAt: nowFn() + BACKOFF_SECONDS[0] * 1000,
        lastError: errMsg
      };
      const idx = queue.findIndex((q) => q.idempotencyKey === idempotencyKey);
      if (idx >= 0) queue[idx] = nextItem;
      else queue.push(nextItem);
      gmSet(QUEUE_KEY, JSON.stringify(queue.slice(-50)));
      return { ok: false, queued: true, status: res.status, idempotencyKey, error: errMsg };
    }
    return { ok: false, queued: false, status: res.status, idempotencyKey, error: errMsg };
  }

  async function flushUserscriptQueue(config, deps) {
    const opts = deps || {};
    const gmRequest = opts.gmXmlhttpRequest || (typeof GM_xmlhttpRequest === "function" ? GM_xmlhttpRequest : null);
    const gmGet = opts.gmGetValue || (typeof GM_getValue === "function" ? GM_getValue : () => "[]");
    const gmSet = opts.gmSetValue || (typeof GM_setValue === "function" ? GM_setValue : () => {});
    const nowFn = typeof opts.now === "function" ? opts.now : Date.now;
    const force = Boolean(opts.force);

    let queue = [];
    try {
      const raw = gmGet(QUEUE_KEY, "[]");
      queue = typeof raw === "string" ? JSON.parse(raw) : (Array.isArray(raw) ? raw : []);
    } catch (_err) {
      queue = [];
    }
    if (!queue.length || !config || !config.pat || !gmRequest) {
      return { processed: 0, succeeded: 0, remaining: queue.length };
    }

    const remaining = [];
    let processed = 0;
    let succeeded = 0;
    for (const item of queue) {
      if (!force && item.nextRetryAt > nowFn()) {
        remaining.push(item);
        continue;
      }
      processed += 1;
      try {
        assertPayloadClean(item.payload);
        const res = await gmPostJson(gmRequest, item.endpoint, config.pat.trim(), item.idempotencyKey, item.payload, item.spaceSlug);
        if (res.ok) {
          succeeded += 1;
          continue;
        }
        if (isTransientStatus(res.status) && item.attempts < (item.maxAttempts || MAX_RETRY_ATTEMPTS)) {
          const nextAttempts = item.attempts + 1;
          const backoff = BACKOFF_SECONDS[Math.min(nextAttempts - 1, BACKOFF_SECONDS.length - 1)];
          remaining.push(Object.assign({}, item, { attempts: nextAttempts, nextRetryAt: nowFn() + backoff * 1000 }));
        }
      } catch (_err) {
        if (item.attempts < (item.maxAttempts || MAX_RETRY_ATTEMPTS)) {
          remaining.push(Object.assign({}, item, { attempts: item.attempts + 1, nextRetryAt: nowFn() + BACKOFF_SECONDS[0] * 1000 }));
        }
      }
    }
    gmSet(QUEUE_KEY, JSON.stringify(remaining));
    return { processed, succeeded, remaining: remaining.length };
  }

  function extractDomSegmentsFromContainer(container) {
    if (!container || typeof container.querySelectorAll !== "function") return [];
    const selectors = ["[data-pid]", "[data-testid='transcript-item']", ".minutes-paragraph", ".transcript-item"];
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
      const pid = (node.getAttribute && node.getAttribute("data-pid")) || (node.dataset && node.dataset.pid) || "";
      const startAttr = (node.getAttribute && node.getAttribute("data-start-ms")) || "";
      const speakerNode = node.querySelector && node.querySelector("[data-speaker], .speaker-name, .paragraph-speaker, .user-name");
      const timeNode = node.querySelector && node.querySelector("[data-time], .timestamp, .paragraph-time, .time");
      const textNode = node.querySelector && node.querySelector("[data-text], .paragraph-text, .transcript-text, .content-text");
      const text = toText((textNode && textNode.textContent) || node.textContent || "");
      if (!text) continue;
      const startMs = parseTimestampToMs(startAttr || (timeNode && timeNode.textContent));
      items.push({
        pid: toText(pid),
        speaker_id: "",
        speaker_name: toText((speakerNode && speakerNode.textContent) || "") || "未知发言人",
        start_ms: startMs,
        end_ms: startMs,
        text
      });
    }
    return items;
  }

  async function runVirtualScrollFallback(container, options) {
    if (!container) return [];
    const opts = options || {};
    const stepDelayMs = typeof opts.stepDelayMs === "number" ? opts.stepDelayMs : 140;
    const maxSteps = typeof opts.maxSteps === "number" ? opts.maxSteps : 200;
    const sleepFn = typeof opts.sleep === "function" ? opts.sleep : (ms) => new Promise((r) => setTimeout(r, ms));
    const ObserverCtor = opts.MutationObserver || (typeof MutationObserver !== "undefined" ? MutationObserver : null);
    const extractFn = typeof opts.extractSegments === "function" ? opts.extractSegments : extractDomSegmentsFromContainer;

    const originalScrollTop = Number(container.scrollTop) || 0;
    const segMap = new Map();
    let order = 0;

    function collect() {
      for (const seg of extractFn(container) || []) {
        order = mergeSegmentIntoMap(segMap, seg, order);
      }
    }

    let observer = null;
    if (typeof ObserverCtor === "function") {
      observer = new ObserverCtor(() => collect());
      if (typeof observer.observe === "function") {
        observer.observe(container, { childList: true, subtree: true, characterData: true });
      }
    }

    try {
      container.scrollTop = 0;
      await sleepFn(stepDelayMs);
      collect();
      let stagnant = 0;
      for (let step = 0; step < maxSteps; step++) {
        const vh = Math.max(160, Number(container.clientHeight) || 600);
        const stepSize = Math.max(120, Math.floor(vh * 0.75));
        const maxTop = Math.max(0, Math.max(vh, Number(container.scrollHeight) || vh) - vh);
        if (container.scrollTop >= maxTop) {
          collect();
          break;
        }
        const prevTop = container.scrollTop;
        const prevSize = segMap.size;
        container.scrollTop = Math.min(maxTop, prevTop + stepSize);
        await sleepFn(stepDelayMs);
        collect();
        if (container.scrollTop === prevTop && segMap.size === prevSize) {
          stagnant += 1;
          if (stagnant >= 3) break;
        } else {
          stagnant = 0;
        }
      }
    } finally {
      if (observer && typeof observer.disconnect === "function") observer.disconnect();
      container.scrollTop = originalScrollTop;
    }
    return finalizeSegmentsFromMap(segMap);
  }

  function startUserscriptRuntime() {
    const pageWin = typeof unsafeWindow !== "undefined" ? unsafeWindow : root.window;
    if (!pageWin) return;

    const state = {
      segMap: new Map(),
      order: 0,
      hasMore: false,
      nextPid: "",
      templateUrl: "",
      recordFileId: "",
      aiSummary: null,
      chapters: [],
      recordingMeta: null
    };

    function ingestApiJson(urlStr, raw) {
      const kind = classifyEndpoint(urlStr, pageWin.location && pageWin.location.href);
      if (!kind) return;
      if (kind === "minutes_detail") {
        const s = sanitizeMinutesDetail(raw);
        if (!s) return;
        for (const seg of s.segments) state.order = mergeSegmentIntoMap(state.segMap, seg, state.order);
        state.hasMore = Boolean(s.more);
        if (s.next_pid) state.nextPid = s.next_pid;
        state.templateUrl = urlStr;
        if (s.record_file_id) state.recordFileId = s.record_file_id;
      } else if (kind === "ai_summary") {
        const s = sanitizeSummary(raw);
        if (s) state.aiSummary = s.ai_summary;
      } else if (kind === "chapters") {
        const s = sanitizeChapters(raw);
        if (s) state.chapters = s.chapters;
      } else if (kind === "recording_meta") {
        const s = sanitizeRecordingMeta(raw);
        if (s) state.recordingMeta = Object.assign({}, state.recordingMeta || {}, s);
      }
      if (typeof onStateChange === "function") onStateChange();
    }

    const origFetch = typeof pageWin.fetch === "function" ? pageWin.fetch.bind(pageWin) : null;
    if (origFetch) {
      pageWin.fetch = function wrappedUserscriptFetch(input, init) {
        const urlStr = typeof input === "string" ? input : (input && input.url) || "";
        const p = origFetch(input, init);
        if (urlStr && classifyEndpoint(urlStr, pageWin.location && pageWin.location.href)) {
          p.then((r) => (r && r.ok && r.clone ? r.clone().json().then((j) => ingestApiJson(urlStr, j)).catch(() => {}) : null)).catch(() => {});
        }
        return p;
      };
    }

    if (typeof pageWin.XMLHttpRequest === "function" && pageWin.XMLHttpRequest.prototype) {
      const xhrUrls = new WeakMap();
      const origOpen = pageWin.XMLHttpRequest.prototype.open;
      const origSend = pageWin.XMLHttpRequest.prototype.send;
      pageWin.XMLHttpRequest.prototype.open = function wrappedOpen(method, url) {
        if (typeof url === "string") xhrUrls.set(this, url);
        return origOpen.apply(this, arguments);
      };
      pageWin.XMLHttpRequest.prototype.send = function wrappedSend() {
        const urlStr = xhrUrls.get(this) || "";
        if (urlStr && classifyEndpoint(urlStr, pageWin.location && pageWin.location.href)) {
          this.addEventListener("load", () => {
            try {
              if (this.status < 200 || this.status >= 300) return;
              const data = this.responseType === "json" ? this.response : JSON.parse(this.responseText);
              if (data) ingestApiJson(urlStr, data);
            } catch (_err) {
              // Ignore
            }
          });
        }
        return origSend.apply(this, arguments);
      };
    }

    async function fetchRemainingPages() {
      if (!origFetch || !state.templateUrl || !state.hasMore || !state.nextPid) return;
      const seen = new Set();
      let pages = 0;
      while (state.hasMore && state.nextPid && pages < 120 && !seen.has(state.nextPid)) {
        seen.add(state.nextPid);
        await new Promise((r) => setTimeout(r, randomBackoffMs(300, 600)));
        const nextUrl = buildSafePaginationUrl(state.templateUrl, state.nextPid, pageWin.location && pageWin.location.href);
        if (!nextUrl) break;
        const resp = await origFetch(nextUrl, { method: "GET", credentials: "same-origin" });
        if (!resp || !resp.ok) break;
        const raw = await resp.json();
        const s = sanitizeMinutesDetail(raw);
        if (!s) break;
        pages += 1;
        for (const seg of s.segments) state.order = mergeSegmentIntoMap(state.segMap, seg, state.order);
        state.hasMore = Boolean(s.more);
        state.nextPid = s.next_pid || "";
      }
    }

    function loadConfig() {
      try {
        const raw = typeof GM_getValue === "function" ? GM_getValue(CONFIG_KEY, "{}") : "{}";
        return typeof raw === "string" ? JSON.parse(raw) : (raw || {});
      } catch (_err) {
        return {};
      }
    }

    function saveConfig(cfg) {
      if (typeof GM_setValue === "function") GM_setValue(CONFIG_KEY, JSON.stringify(cfg));
    }

    let onStateChange = null;

    function mountUi() {
      const doc = pageWin.document;
      if (!doc || !doc.body || doc.getElementById("fdbase-wemeet-us-host")) return;
      const host = doc.createElement("div");
      host.id = "fdbase-wemeet-us-host";
      host.style.cssText = "position:fixed;right:20px;bottom:24px;z-index:2147483640;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;";
      const shadow = host.attachShadow({ mode: "open" });
      shadow.innerHTML = `
        <style>
          .pill{background:#18181b;color:#fff;border:1px solid #3f3f46;border-radius:999px;padding:10px 16px;font-size:13px;font-weight:600;cursor:pointer;box-shadow:0 8px 24px rgba(0,0,0,.22);display:flex;align-items:center;gap:8px;}
          .badge{background:#2563eb;color:#fff;border-radius:999px;padding:2px 8px;font-size:11px;}
          .drawer{display:none;width:330px;background:#fff;color:#18181b;border:1px solid #e4e4e7;border-radius:12px;box-shadow:0 16px 40px rgba(0,0,0,.18);padding:14px;margin-bottom:10px;font-size:12px;}
          .drawer.open{display:block;}
          .row{margin-bottom:8px;}
          label{display:block;color:#52525b;margin-bottom:3px;}
          input,select{width:100%;box-sizing:border-box;padding:6px 8px;border:1px solid #d4d4d8;border-radius:6px;font-size:12px;}
          .btn{width:100%;padding:8px;border:none;border-radius:8px;background:#18181b;color:#fff;font-weight:600;cursor:pointer;margin-top:6px;}
          .btn.sec{background:#f4f4f5;color:#18181b;border:1px solid #d4d4d8;}
          .status{margin-top:8px;word-break:break-word;color:#27272a;}
          .meta{background:#f4f4f5;border-radius:8px;padding:8px;margin-bottom:8px;}
          .consent{display:flex;gap:6px;align-items:flex-start;margin:8px 0;}
        </style>
        <div class="drawer" id="drawer">
          <div style="display:flex;justify-content:space-between;align-items:center;font-weight:600;margin-bottom:8px;">
            <span>FDBase 油猴伴侣</span>
            <button id="closeBtn" type="button" style="border:none;background:none;cursor:pointer;font-size:16px;">×</button>
          </div>
          <div class="meta" id="metaBox">检测中…</div>
          <div class="row"><label>FDBase 地址</label><input id="urlIn" type="url" placeholder="https://box.fdbase.com" /></div>
          <div class="row"><label>FDBase PAT</label><input id="patIn" type="password" placeholder="留空保留已保存 PAT" /></div>
          <div class="row"><label>目标 Space Slug</label><input id="spaceIn" type="text" placeholder="team-kb" /></div>
          <div class="row"><label>合规告知方式</label><select id="modeSel"><option value="explicit_banner">explicit_banner</option><option value="announced_notice">announced_notice</option><option value="local_private">local_private</option><option value="none">none</option></select></div>
          <div class="row"><label>留存策略</label><select id="retSel"><option value="keep">keep</option><option value="burn_24h">burn_24h</option><option value="burn_7d">burn_7d</option></select></div>
          <label class="consent"><input id="ackIn" type="checkbox" style="width:auto;" /><span>我已确认获得必要授权并符合《个保法》要求（零腾讯 Cookie 出境）。</span></label>
          <button class="btn" id="pushBtn" type="button">推送到 FDBase</button>
          <button class="btn sec" id="retryBtn" type="button">重试离线队列</button>
          <div class="status" id="statusBox"></div>
        </div>
        <button class="pill" id="toggleBtn" type="button"><span>FDBase 伴侣</span><span class="badge" id="badge">0 段</span></button>
      `;
      doc.body.appendChild(host);

      const drawer = shadow.getElementById("drawer");
      const badge = shadow.getElementById("badge");
      const metaBox = shadow.getElementById("metaBox");
      const urlIn = shadow.getElementById("urlIn");
      const patIn = shadow.getElementById("patIn");
      const spaceIn = shadow.getElementById("spaceIn");
      const modeSel = shadow.getElementById("modeSel");
      const retSel = shadow.getElementById("retSel");
      const ackIn = shadow.getElementById("ackIn");
      const pushBtn = shadow.getElementById("pushBtn");
      const retryBtn = shadow.getElementById("retryBtn");
      const statusBox = shadow.getElementById("statusBox");

      const cfg = loadConfig();
      urlIn.value = cfg.fdbaseUrl || "";
      spaceIn.value = cfg.targetSpaceSlug || "";
      modeSel.value = cfg.consentMode || "explicit_banner";
      retSel.value = cfg.retentionPolicy || "keep";

      onStateChange = () => {
        const segs = finalizeSegmentsFromMap(state.segMap);
        const perms = detectSourcePermissions(doc, state.recordingMeta);
        badge.textContent = segs.length > 0 ? `API ${segs.length} 段` : "DOM 兜底";
        metaBox.textContent = `已捕获 ${segs.length} 段${state.hasMore ? "（待续页）" : ""} | ${perms.download_allowed ? "允许下载" : "禁止下载/仅查看"}`;
        pushBtn.disabled = detectPasswordGate(doc);
      };

      shadow.getElementById("toggleBtn").addEventListener("click", () => {
        drawer.classList.toggle("open");
        onStateChange();
      });
      shadow.getElementById("closeBtn").addEventListener("click", () => drawer.classList.remove("open"));
      if (typeof GM_registerMenuCommand === "function") {
        GM_registerMenuCommand("打开 FDBase 腾讯会议伴侣", () => {
          drawer.classList.add("open");
          onStateChange();
        });
      }

      pushBtn.addEventListener("click", async () => {
        if (detectPasswordGate(doc)) {
          statusBox.textContent = "请先输入页面密码解锁后再推送。";
          return;
        }
        if (!ackIn.checked) {
          statusBox.textContent = "请先勾选合规确认框。";
          return;
        }
        const saved = loadConfig();
        const nextCfg = {
          fdbaseUrl: urlIn.value.trim().replace(/\/+$/, ""),
          pat: patIn.value.trim() || saved.pat || "",
          targetSpaceSlug: spaceIn.value.trim(),
          consentMode: modeSel.value,
          retentionPolicy: retSel.value
        };
        saveConfig(nextCfg);
        patIn.value = "";

        pushBtn.disabled = true;
        try {
          if (state.hasMore) {
            statusBox.textContent = "正在礼貌分页拉取剩余逐字稿…";
            await fetchRemainingPages();
          }
          let segments = finalizeSegmentsFromMap(state.segMap);
          if (segments.length === 0 || state.hasMore) {
            statusBox.textContent = "正在执行 75% 视口虚拟滚动 DOM 兜底…";
            const container = doc.querySelector("[data-testid='transcript-list'], .minutes-list, .transcript-list") || doc.scrollingElement || doc.documentElement;
            const domSegs = await runVirtualScrollFallback(container, {});
            const mergedMap = new Map();
            let ord = 0;
            for (const s of segments.concat(domSegs)) ord = mergeSegmentIntoMap(mergedMap, s, ord);
            segments = finalizeSegmentsFromMap(mergedMap);
          }
          const payload = buildCanonicalPayload(
            { segments, aiSummary: state.aiSummary, chapters: state.chapters, recordingMeta: state.recordingMeta, recordFileId: state.recordFileId },
            { url: pageWin.location.href, title: doc.title, doc },
            { consent_ack: true, consent_mode: nextCfg.consentMode, retention_policy: nextCfg.retentionPolicy }
          );
          statusBox.textContent = `正在推送 ${payload.segments.length} 段到 FDBase…`;
          const res = await pushViaUserscript(nextCfg, payload, nextCfg.targetSpaceSlug, {});
          if (res.ok) statusBox.textContent = "推送成功！";
          else if (res.queued) statusBox.textContent = `网络失败已入离线队列（${res.error}）。`;
          else statusBox.textContent = `推送失败：${res.error}`;
        } finally {
          pushBtn.disabled = false;
          onStateChange();
        }
      });

      retryBtn.addEventListener("click", async () => {
        const res = await flushUserscriptQueue(loadConfig(), { force: true });
        statusBox.textContent = `队列重试完成：成功 ${res.succeeded}，剩余 ${res.remaining}`;
      });

      // Best-effort background flush of queued items on page load
      flushUserscriptQueue(cfg, { force: false }).catch(() => {});
      onStateChange();
    }

    if (pageWin.document && pageWin.document.readyState === "loading") {
      pageWin.document.addEventListener("DOMContentLoaded", mountUi, { once: true });
    } else {
      mountUi();
    }
  }

  if (typeof module === "undefined" && typeof window !== "undefined") {
    startUserscriptRuntime();
  }

  if (typeof module !== "undefined" && module.exports) {
    module.exports = {
      SCHEMA_VERSION,
      SOURCE_CHANNEL,
      QUALITY_BROWSER_CAPTURE,
      INGEST_PATH,
      CONFIG_KEY,
      QUEUE_KEY,
      classifyEndpoint,
      sanitizeMinutesDetail,
      sanitizeSummary,
      sanitizeChapters,
      sanitizeRecordingMeta,
      buildSafePaginationUrl,
      randomBackoffMs,
      parseTimestampToMs,
      segmentDedupeKey,
      extractShareIdsFromUrl,
      detectPasswordGate,
      detectSourcePermissions,
      buildCanonicalPayload,
      buildIngestEndpoint,
      buildIdempotencyKey,
      assertPayloadClean,
      pushViaUserscript,
      flushUserscriptQueue,
      runVirtualScrollFallback
    };
  }
})(typeof globalThis !== "undefined" ? globalThis : this);
