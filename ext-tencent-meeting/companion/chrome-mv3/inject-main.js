/**
 * FDBase Tencent Meeting Companion — MAIN World Passive Interceptor
 * Apache-2.0 License
 *
 * Security invariants:
 * - Passively observes business JSON from meeting.tencent.com/wemeet-cloudrecording-webapi/...
 * - Uses strict allowlist field extraction; never accesses cookies, session storage,
 *   or request/response credentials.
 * - Communicates solely with content.js over window.postMessage using a strict channel tag
 *   scoped to window.location.origin.
 */
(function initFdbaseWemeetMainInterceptor(root) {
  "use strict";

  const CHANNEL = "fdbase.ext-tencent-meeting.companion.v1";
  const INSTALL_FLAG = "__fdbaseWemeetMainInterceptorInstalled";
  const WEBAPI_PREFIX = "/wemeet-cloudrecording-webapi/";
  const ALLOWED_HOST = "meeting.tencent.com";

  // Allowlisted query parameters preserved when building polite start_pid pagination requests.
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

  function toStringSafe(val) {
    if (typeof val === "string") return val.trim();
    if (typeof val === "number" && Number.isFinite(val)) return String(val);
    return "";
  }

  function toIntSafe(val, fallback) {
    const n = Number(val);
    if (Number.isFinite(n)) return Math.trunc(n);
    return fallback;
  }

  function toBoolOrNull(val) {
    if (typeof val === "boolean") return val;
    if (val === 1 || val === "1" || val === "true") return true;
    if (val === 0 || val === "0" || val === "false") return false;
    return null;
  }

  function parseWebApiUrl(rawUrl, baseHref) {
    if (!rawUrl || typeof rawUrl !== "string") return null;
    try {
      const base = baseHref || (root.location && root.location.href) || "https://meeting.tencent.com/";
      const parsed = new URL(rawUrl, base);
      if (parsed.hostname !== ALLOWED_HOST) return null;
      if (!parsed.pathname.includes(WEBAPI_PREFIX)) return null;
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
    if (
      p.includes("/chapters") ||
      p.includes("/smart-chapters") ||
      p.includes("/smart/chapters")
    ) {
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
          if (Array.isArray(s.words)) {
            return s.words.map((w) => toStringSafe(w && (w.text || w.word))).join("");
          }
          return "";
        })
        .join("")
        .trim();
    }
    if (Array.isArray(para.words)) {
      return para.words.map((w) => toStringSafe(w && (w.text || w.word))).join("").trim();
    }
    return "";
  }

  function sanitizeMinutesDetail(raw) {
    if (!raw || typeof raw !== "object") return null;
    const rootObj = raw.data && typeof raw.data === "object" ? raw.data : raw;
    const minutesObj = rootObj.minutes && typeof rootObj.minutes === "object" ? rootObj.minutes : rootObj;
    const rawList =
      (Array.isArray(minutesObj.paragraphs) && minutesObj.paragraphs) ||
      (Array.isArray(minutesObj.segments) && minutesObj.segments) ||
      (Array.isArray(minutesObj.list) && minutesObj.list) ||
      [];

    const segments = [];
    for (const item of rawList) {
      if (!item || typeof item !== "object") continue;
      const text = extractParagraphText(item);
      if (!text) continue;
      const speakerObj = item.speaker && typeof item.speaker === "object" ? item.speaker : null;
      const pid = toStringSafe(item.pid || item.paragraph_id || item.id);
      const startMs = toIntSafe(
        item.start_ms !== undefined ? item.start_ms : item.start_time,
        0
      );
      const endMs = toIntSafe(
        item.end_ms !== undefined ? item.end_ms : item.end_time,
        startMs
      );
      const speakerId = toStringSafe(
        item.speaker_id || (speakerObj && (speakerObj.user_id || speakerObj.id || speakerObj.speaker_id))
      );
      const speakerName = toStringSafe(
        item.speaker_name || (speakerObj && (speakerObj.user_name || speakerObj.name || speakerObj.nickname)) || (typeof item.speaker === "string" ? item.speaker : "")
      );
      segments.push({
        pid,
        speaker_id: speakerId,
        speaker_name: speakerName || "未知发言人",
        start_ms: Math.max(0, startMs),
        end_ms: Math.max(Math.max(0, startMs), endMs),
        text
      });
    }

    const more = Boolean(
      minutesObj.more === true ||
      minutesObj.has_more === true ||
      rootObj.more === true ||
      rootObj.has_more === true
    );
    const lastPid = segments.length > 0 ? segments[segments.length - 1].pid : "";
    const nextPid = toStringSafe(
      minutesObj.next_pid || rootObj.next_pid || minutesObj.last_pid || rootObj.last_pid || lastPid
    );

    return {
      kind: "minutes_detail",
      segments,
      more,
      next_pid: nextPid,
      lang: toStringSafe(minutesObj.lang || rootObj.lang),
      record_file_id: toStringSafe(rootObj.record_file_id || rootObj.recording_id || minutesObj.record_file_id)
    };
  }

  function sanitizeSummary(raw) {
    if (!raw || typeof raw !== "object") return null;
    const rootObj = raw.data && typeof raw.data === "object" ? raw.data : raw;
    const summaryObj = rootObj.summary && typeof rootObj.summary === "object" ? rootObj.summary : rootObj;

    const overview = toStringSafe(
      summaryObj.overview ||
      summaryObj.full_summary ||
      summaryObj.summary_text ||
      summaryObj.begin_summary ||
      (typeof rootObj.summary === "string" ? rootObj.summary : "")
    );

    const rawKeywords = Array.isArray(summaryObj.keywords)
      ? summaryObj.keywords
      : Array.isArray(rootObj.keywords)
        ? rootObj.keywords
        : [];
    const keywords = rawKeywords
      .map((k) => (typeof k === "string" ? k.trim() : toStringSafe(k && (k.keyword || k.word || k.name))))
      .filter(Boolean);

    const rawSpeakers = Array.isArray(summaryObj.speaker_summaries)
      ? summaryObj.speaker_summaries
      : Array.isArray(rootObj.speaker_summaries)
        ? rootObj.speaker_summaries
        : [];
    const speakerSummaries = rawSpeakers
      .filter((s) => s && typeof s === "object")
      .map((s) => ({
        speaker_name: toStringSafe(s.speaker_name || s.name || s.user_name),
        summary: toStringSafe(s.summary || s.content || s.text)
      }))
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
        const title = toStringSafe(t.title || t.text || t.content || t.todo_name);
        if (!title) return null;
        return {
          title,
          assignee: toStringSafe(t.assignee || t.owner || t.user_name),
          due_date: toStringSafe(t.due_date || t.deadline)
        };
      })
      .filter(Boolean);

    if (!overview && keywords.length === 0 && speakerSummaries.length === 0 && actionItems.length === 0) {
      return null;
    }

    return {
      kind: "ai_summary",
      ai_summary: {
        overview,
        keywords,
        speaker_summaries: speakerSummaries,
        action_items: actionItems
      }
    };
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
        title: toStringSafe(c.title || c.topic_name || c.name),
        summary: toStringSafe(c.summary || c.content || c.description),
        start_ms: Math.max(0, toIntSafe(c.start_ms !== undefined ? c.start_ms : c.start_time, 0)),
        end_ms: Math.max(0, toIntSafe(c.end_ms !== undefined ? c.end_ms : c.end_time, 0))
      }))
      .filter((c) => c.title || c.summary);

    if (chapters.length === 0) return null;
    return {
      kind: "chapters",
      chapters
    };
  }

  function sanitizeRecordingMeta(raw) {
    if (!raw || typeof raw !== "object") return null;
    const rootObj = raw.data && typeof raw.data === "object" ? raw.data : raw;
    const info =
      (rootObj.meeting_info && typeof rootObj.meeting_info === "object" && rootObj.meeting_info) ||
      (rootObj.record_info && typeof rootObj.record_info === "object" && rootObj.record_info) ||
      rootObj;

    const downloadFlagCandidates = [
      rootObj.download_allowed,
      rootObj.allow_download,
      rootObj.can_download,
      rootObj.export_allowed,
      info.download_allowed,
      info.allow_download,
      info.can_download,
      info.export_allowed
    ];
    let downloadAllowed = null;
    for (const candidate of downloadFlagCandidates) {
      const parsed = toBoolOrNull(candidate);
      if (parsed !== null) {
        downloadAllowed = parsed;
        break;
      }
    }
    if (toBoolOrNull(rootObj.is_view_only) === true || toBoolOrNull(info.is_view_only) === true) {
      downloadAllowed = false;
    }

    const rawParticipants =
      (Array.isArray(rootObj.participants) && rootObj.participants) ||
      (Array.isArray(info.participants) && info.participants) ||
      (Array.isArray(rootObj.speakers) && rootObj.speakers) ||
      [];
    const participants = rawParticipants
      .filter((p) => p && typeof p === "object")
      .map((p) => ({
        user_id: toStringSafe(p.user_id || p.speaker_id || p.id),
        name: toStringSafe(p.name || p.user_name || p.speaker_name || p.nickname)
      }))
      .filter((p) => p.name);

    return {
      kind: "recording_meta",
      title: toStringSafe(info.subject || info.title || info.meeting_title || rootObj.subject || rootObj.title),
      meeting_id: toStringSafe(info.meeting_id || rootObj.meeting_id),
      meeting_code: toStringSafe(info.meeting_code || rootObj.meeting_code),
      record_file_id: toStringSafe(info.record_file_id || info.recording_id || rootObj.record_file_id || rootObj.recording_id),
      sharing_id: toStringSafe(info.sharing_id || rootObj.sharing_id),
      start_time: toIntSafe(info.start_time !== undefined ? info.start_time : rootObj.start_time, 0),
      end_time: toIntSafe(info.end_time !== undefined ? info.end_time : rootObj.end_time, 0),
      duration_ms: Math.max(0, toIntSafe(info.duration_ms !== undefined ? info.duration_ms : info.duration, 0)),
      participants,
      download_allowed: downloadAllowed,
      access_level: toStringSafe(rootObj.access_level || info.access_level)
    };
  }

  function sanitizeEndpointResponse(kind, raw) {
    if (kind === "minutes_detail") return sanitizeMinutesDetail(raw);
    if (kind === "ai_summary") return sanitizeSummary(raw);
    if (kind === "chapters") return sanitizeChapters(raw);
    if (kind === "recording_meta") return sanitizeRecordingMeta(raw);
    return null;
  }

  function buildSafePaginationUrl(templateUrl, nextPid, baseHref) {
    const parsed = parseWebApiUrl(templateUrl, baseHref);
    if (!parsed || !nextPid) return null;
    const clean = new URL(parsed.pathname, parsed.origin);
    for (const [k, v] of parsed.searchParams.entries()) {
      if (SAFE_QUERY_PARAMS.has(k.toLowerCase())) {
        clean.searchParams.set(k, v);
      }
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

  function installInterceptor(win, deps) {
    const targetWin = win || root;
    if (!targetWin || targetWin[INSTALL_FLAG]) return null;
    const options = deps || {};
    const sleepFn =
      typeof options.sleep === "function"
        ? options.sleep
        : (ms) => new Promise((resolve) => targetWin.setTimeout(resolve, ms));
    const rngFn = typeof options.random === "function" ? options.random : Math.random;

    const paginationState = {
      templateUrl: "",
      more: false,
      nextPid: "",
      inFlight: false
    };

    function emit(type, payload) {
      try {
        const origin = (targetWin.location && targetWin.location.origin) || "https://meeting.tencent.com";
        targetWin.postMessage({ channel: CHANNEL, type, payload }, origin);
      } catch (_err) {
        // Ignore postMessage failure in restricted frames
      }
    }

    function handleCapturedPayload(urlStr, rawJson) {
      const baseHref = (targetWin.location && targetWin.location.href) || "https://meeting.tencent.com/";
      const kind = classifyEndpoint(urlStr, baseHref);
      if (!kind) return;
      const sanitized = sanitizeEndpointResponse(kind, rawJson);
      if (!sanitized) return;

      if (kind === "minutes_detail") {
        paginationState.templateUrl = urlStr;
        paginationState.more = Boolean(sanitized.more);
        if (sanitized.next_pid) {
          paginationState.nextPid = sanitized.next_pid;
        }
      }
      emit("API_CAPTURE", sanitized);
    }

    const originalFetch = typeof targetWin.fetch === "function" ? targetWin.fetch.bind(targetWin) : null;
    if (originalFetch) {
      targetWin.fetch = function wrappedFdbaseFetch(input, init) {
        const urlStr = typeof input === "string" ? input : input && typeof input.url === "string" ? input.url : "";
        const promise = originalFetch(input, init);
        const baseHref = (targetWin.location && targetWin.location.href) || "https://meeting.tencent.com/";
        if (urlStr && classifyEndpoint(urlStr, baseHref)) {
          promise
            .then((resp) => {
              if (!resp || !resp.ok || typeof resp.clone !== "function") return;
              return resp
                .clone()
                .json()
                .then((json) => handleCapturedPayload(urlStr, json))
                .catch(() => {});
            })
            .catch(() => {});
        }
        return promise;
      };
    }

    const OriginalXHR = targetWin.XMLHttpRequest;
    if (typeof OriginalXHR === "function" && OriginalXHR.prototype) {
      const xhrUrls = new WeakMap();
      const origOpen = OriginalXHR.prototype.open;
      const origSend = OriginalXHR.prototype.send;

      OriginalXHR.prototype.open = function wrappedFdbaseXhrOpen(method, url) {
        if (typeof url === "string") {
          xhrUrls.set(this, url);
        }
        return origOpen.apply(this, arguments);
      };

      OriginalXHR.prototype.send = function wrappedFdbaseXhrSend() {
        const urlStr = xhrUrls.get(this) || "";
        const baseHref = (targetWin.location && targetWin.location.href) || "https://meeting.tencent.com/";
        if (urlStr && classifyEndpoint(urlStr, baseHref) && typeof this.addEventListener === "function") {
          this.addEventListener("load", () => {
            try {
              if (this.status < 200 || this.status >= 300) return;
              let data = null;
              if (this.responseType === "json" && this.response && typeof this.response === "object") {
                data = this.response;
              } else if ((!this.responseType || this.responseType === "text") && typeof this.responseText === "string") {
                data = JSON.parse(this.responseText);
              }
              if (data) handleCapturedPayload(urlStr, data);
            } catch (_err) {
              // Ignore non-JSON payloads
            }
          });
        }
        return origSend.apply(this, arguments);
      };
    }

    async function runPolitePagination(reqOptions) {
      if (paginationState.inFlight) {
        emit("PAGINATION_DONE", { completed: false, pages_fetched: 0, remaining_more: paginationState.more, reason: "already_in_flight" });
        return;
      }
      if (!originalFetch || !paginationState.templateUrl || !paginationState.more || !paginationState.nextPid) {
        emit("PAGINATION_DONE", {
          completed: !paginationState.more,
          pages_fetched: 0,
          remaining_more: paginationState.more,
          reason: paginationState.more ? "missing_template" : "already_complete"
        });
        return;
      }

      const maxPages = Math.min(200, Math.max(1, toIntSafe(reqOptions && reqOptions.maxPages, 100)));
      const seenPids = new Set();
      let pagesFetched = 0;
      let reason = "complete";

      paginationState.inFlight = true;
      try {
        while (paginationState.more && paginationState.nextPid && pagesFetched < maxPages) {
          if (seenPids.has(paginationState.nextPid)) {
            reason = "cursor_loop";
            break;
          }
          seenPids.add(paginationState.nextPid);

          const delay = randomBackoffMs(300, 600, rngFn);
          await sleepFn(delay);

          const baseHref = (targetWin.location && targetWin.location.href) || "https://meeting.tencent.com/";
          const nextUrl = buildSafePaginationUrl(paginationState.templateUrl, paginationState.nextPid, baseHref);
          if (!nextUrl) {
            reason = "invalid_url";
            break;
          }

          let resp;
          try {
            resp = await originalFetch(nextUrl, {
              method: "GET",
              credentials: "same-origin"
            });
          } catch (_netErr) {
            reason = "network_error";
            break;
          }

          if (!resp || !resp.ok) {
            reason = `http_${resp ? resp.status : 0}`;
            break;
          }

          let rawJson;
          try {
            rawJson = await resp.json();
          } catch (_parseErr) {
            reason = "invalid_json";
            break;
          }

          const sanitized = sanitizeMinutesDetail(rawJson);
          if (!sanitized) {
            reason = "empty_page";
            break;
          }
          pagesFetched += 1;
          paginationState.more = Boolean(sanitized.more);
          paginationState.nextPid = sanitized.next_pid || "";
          emit("API_CAPTURE", sanitized);

          if (!paginationState.more || !paginationState.nextPid) {
            break;
          }
        }
        if (paginationState.more && pagesFetched >= maxPages) {
          reason = "max_pages_reached";
        }
      } finally {
        paginationState.inFlight = false;
      }

      emit("PAGINATION_DONE", {
        completed: !paginationState.more,
        pages_fetched: pagesFetched,
        remaining_more: paginationState.more,
        reason
      });
    }

    if (typeof targetWin.addEventListener === "function") {
      targetWin.addEventListener("message", (event) => {
        if (!event || event.source !== targetWin) return;
        const expectedOrigin = (targetWin.location && targetWin.location.origin) || "https://meeting.tencent.com";
        if (event.origin !== expectedOrigin) return;
        const msg = event.data;
        if (!msg || msg.channel !== CHANNEL) return;
        if (msg.type === "REQUEST_PAGINATION") {
          runPolitePagination(msg.payload || {});
        }
      });
    }

    try {
      Object.defineProperty(targetWin, INSTALL_FLAG, {
        value: true,
        enumerable: false,
        configurable: false
      });
    } catch (_err) {
      targetWin[INSTALL_FLAG] = true;
    }

    return {
      paginationState,
      runPolitePagination
    };
  }

  // Auto-install in browser MAIN world
  if (typeof root !== "undefined" && typeof root.window !== "undefined" && typeof module === "undefined") {
    installInterceptor(root.window);
  }

  if (typeof module !== "undefined" && module.exports) {
    module.exports = {
      CHANNEL,
      classifyEndpoint,
      sanitizeMinutesDetail,
      sanitizeSummary,
      sanitizeChapters,
      sanitizeRecordingMeta,
      sanitizeEndpointResponse,
      buildSafePaginationUrl,
      randomBackoffMs,
      installInterceptor
    };
  }
})(typeof globalThis !== "undefined" ? globalThis : this);
