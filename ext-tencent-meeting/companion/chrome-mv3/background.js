/**
 * FDBase Tencent Meeting Companion — MV3 Service Worker
 * Apache-2.0 License
 *
 * Security invariants:
 * - Zero access to Tencent cookies or browser cookie jars.
 * - Sends sanitized CanonicalMeetingPayload over HTTPS (or localhost dev) using ONLY
 *   the user's configured FDBase PAT (`Authorization: Bearer <FDBASE_PAT>`) and
 *   deterministic `X-Idempotency-Key`.
 * - Persists transient failures in chrome.storage.local offline retry queue.
 */
(function initFdbaseWemeetBackground(root) {
  "use strict";

  const CONFIG_KEY = "fdbase_companion_config";
  const QUEUE_KEY = "fdbase_companion_retry_queue";
  const RETRY_ALARM = "fdbase_wemeet_retry_flush";
  const INGEST_PATH = "/api/v1/ext/routes/ext-tencent-meeting/ingest/browser";
  const MAX_RETRY_ATTEMPTS = 6;
  const BACKOFF_SECONDS = [30, 60, 120, 300, 600, 900];

  const FORBIDDEN_PAYLOAD_KEY_RE = /^(cookie|cookies|set_cookie|authorization|csrf|csrf_token|x_csrf_token|session_token|session_id|access_token)$/i;

  function buildIngestEndpoint(fdbaseUrl) {
    if (!fdbaseUrl || typeof fdbaseUrl !== "string") {
      throw new Error("请先配置 FDBase 服务器地址");
    }
    const parsed = new URL(fdbaseUrl.trim());
    const isLocal = parsed.hostname === "localhost" || parsed.hostname === "127.0.0.1";
    if (parsed.protocol !== "https:" && !(parsed.protocol === "http:" && isLocal)) {
      throw new Error("FDBase 地址必须使用 HTTPS（本地开发允许 http://localhost 或 http://127.0.0.1）");
    }
    const base = `${parsed.origin}${parsed.pathname.replace(/\/+$/, "")}`;
    return `${base}${INGEST_PATH}`;
  }

  function buildIdempotencyKey(payload) {
    const dedupe = (payload && payload.dedupe_key) ? String(payload.dedupe_key) : "meeting";
    const hash = (payload && payload.content_sha256) ? String(payload.content_sha256).slice(0, 16) : "nohash";
    const safeDedupe = dedupe.replace(/[^A-Za-z0-9._:-]/g, "_").slice(0, 64);
    return `wemeet-companion-${safeDedupe}-${hash}`;
  }

  function findForbiddenKey(obj, pathPrefix) {
    if (!obj || typeof obj !== "object") return null;
    if (Array.isArray(obj)) {
      for (let i = 0; i < obj.length; i++) {
        const hit = findForbiddenKey(obj[i], `${pathPrefix}[${i}]`);
        if (hit) return hit;
      }
      return null;
    }
    for (const key of Object.keys(obj)) {
      if (FORBIDDEN_PAYLOAD_KEY_RE.test(key)) {
        return pathPrefix ? `${pathPrefix}.${key}` : key;
      }
      const hit = findForbiddenKey(obj[key], pathPrefix ? `${pathPrefix}.${key}` : key);
      if (hit) return hit;
    }
    return null;
  }

  function assertPayloadClean(payload) {
    if (!payload || typeof payload !== "object") {
      throw new Error("载荷为空");
    }
    if (!payload.consent_meta || payload.consent_meta.consent_ack !== true) {
      throw new Error("缺少用户合规确认 (consent_ack=true)");
    }
    const forbidden = findForbiddenKey(payload, "");
    if (forbidden) {
      throw new Error(`安全拦截：载荷包含禁止字段 ${forbidden}`);
    }
  }

  function isTransientStatus(status) {
    return status === 0 || status === 408 || status === 429 || (status >= 500 && status <= 599);
  }

  async function storageGet(storageArea, key, fallback) {
    if (!storageArea || typeof storageArea.get !== "function") return fallback;
    const res = await storageArea.get(key);
    return res && res[key] !== undefined ? res[key] : fallback;
  }

  async function storageSet(storageArea, key, value) {
    if (!storageArea || typeof storageArea.set !== "function") return;
    await storageArea.set({ [key]: value });
  }

  async function enqueueRetryItem(storageArea, item) {
    const queue = await storageGet(storageArea, QUEUE_KEY, []);
    const list = Array.isArray(queue) ? queue.slice() : [];
    const idx = list.findIndex((q) => q.idempotencyKey === item.idempotencyKey);
    if (idx >= 0) {
      list[idx] = item;
    } else {
      list.push(item);
    }
    // Cap queue length to 50 items to stay well inside extension storage limits.
    const trimmed = list.slice(-50);
    await storageSet(storageArea, QUEUE_KEY, trimmed);
    return trimmed.length;
  }

  async function sendIngestRequest(endpoint, pat, idempotencyKey, payload, spaceSlug, fetchImpl) {
    const doFetch = fetchImpl || root.fetch;
    if (typeof doFetch !== "function") {
      throw new Error("fetch unavailable");
    }
    const headers = {
      "Content-Type": "application/json",
      "Authorization": `Bearer ${pat}`,
      "X-Idempotency-Key": idempotencyKey
    };
    const bodyObj = spaceSlug ? Object.assign({ space_slug: spaceSlug }, payload) : payload;
    if (spaceSlug) {
      headers["X-FDBase-Space"] = spaceSlug;
    }

    const resp = await doFetch(endpoint, {
      method: "POST",
      headers,
      body: JSON.stringify(bodyObj)
    });

    let data = null;
    try {
      data = await resp.json();
    } catch (_err) {
      data = null;
    }
    return {
      ok: Boolean(resp && resp.ok),
      status: resp ? Number(resp.status) : 0,
      data
    };
  }

  async function pushToFDBase(config, payload, spaceSlug, deps) {
    const opts = deps || {};
    const nowFn = typeof opts.now === "function" ? opts.now : Date.now;
    const storageArea = opts.storage;
    const alarmsApi = opts.alarms;

    if (!config || !config.fdbaseUrl || !config.pat) {
      return { ok: false, queued: false, error: "未配置 FDBase 地址或 PAT，请点击扩展图标完成配置。" };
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

    try {
      const res = await sendIngestRequest(endpoint, config.pat.trim(), idempotencyKey, payload, effectiveSpace, opts.fetch);
      if (res.ok) {
        return { ok: true, queued: false, status: res.status, idempotencyKey, data: res.data };
      }
      const errMsg = (res.data && (res.data.error || res.data.message)) || `HTTP ${res.status}`;
      if (isTransientStatus(res.status)) {
        const delaySec = BACKOFF_SECONDS[0];
        await enqueueRetryItem(storageArea, {
          idempotencyKey,
          endpoint,
          payload,
          spaceSlug: effectiveSpace,
          attempts: 1,
          maxAttempts: MAX_RETRY_ATTEMPTS,
          nextRetryAt: nowFn() + delaySec * 1000,
          createdAt: nowFn(),
          lastError: errMsg
        });
        if (alarmsApi && typeof alarmsApi.create === "function") {
          alarmsApi.create(RETRY_ALARM, { delayInMinutes: 1 });
        }
        return { ok: false, queued: true, status: res.status, idempotencyKey, error: errMsg };
      }
      return { ok: false, queued: false, status: res.status, idempotencyKey, error: errMsg };
    } catch (netErr) {
      const errMsg = (netErr && netErr.message) || "network_error";
      const delaySec = BACKOFF_SECONDS[0];
      await enqueueRetryItem(storageArea, {
        idempotencyKey,
        endpoint,
        payload,
        spaceSlug: effectiveSpace,
        attempts: 1,
        maxAttempts: MAX_RETRY_ATTEMPTS,
        nextRetryAt: nowFn() + delaySec * 1000,
        createdAt: nowFn(),
        lastError: errMsg
      });
      if (alarmsApi && typeof alarmsApi.create === "function") {
        alarmsApi.create(RETRY_ALARM, { delayInMinutes: 1 });
      }
      return { ok: false, queued: true, status: 0, idempotencyKey, error: errMsg };
    }
  }

  async function flushRetryQueue(deps) {
    const opts = deps || {};
    const storageArea = opts.storage;
    const nowFn = typeof opts.now === "function" ? opts.now : Date.now;
    const force = Boolean(opts.force);

    const config = await storageGet(storageArea, CONFIG_KEY, null);
    const queue = await storageGet(storageArea, QUEUE_KEY, []);
    if (!Array.isArray(queue) || queue.length === 0) {
      return { processed: 0, succeeded: 0, remaining: 0 };
    }
    if (!config || !config.pat) {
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
        const res = await sendIngestRequest(
          item.endpoint,
          config.pat.trim(),
          item.idempotencyKey,
          item.payload,
          item.spaceSlug,
          opts.fetch
        );
        if (res.ok) {
          succeeded += 1;
          continue;
        }
        if (isTransientStatus(res.status) && item.attempts < (item.maxAttempts || MAX_RETRY_ATTEMPTS)) {
          const nextAttempts = item.attempts + 1;
          const backoff = BACKOFF_SECONDS[Math.min(nextAttempts - 1, BACKOFF_SECONDS.length - 1)];
          remaining.push(Object.assign({}, item, {
            attempts: nextAttempts,
            nextRetryAt: nowFn() + backoff * 1000,
            lastError: (res.data && (res.data.error || res.data.message)) || `HTTP ${res.status}`
          }));
        }
      } catch (err) {
        if (item.attempts < (item.maxAttempts || MAX_RETRY_ATTEMPTS)) {
          const nextAttempts = item.attempts + 1;
          const backoff = BACKOFF_SECONDS[Math.min(nextAttempts - 1, BACKOFF_SECONDS.length - 1)];
          remaining.push(Object.assign({}, item, {
            attempts: nextAttempts,
            nextRetryAt: nowFn() + backoff * 1000,
            lastError: (err && err.message) || "network_error"
          }));
        }
      }
    }

    await storageSet(storageArea, QUEUE_KEY, remaining);
    if (remaining.length > 0 && opts.alarms && typeof opts.alarms.create === "function") {
      opts.alarms.create(RETRY_ALARM, { delayInMinutes: 1 });
    }
    return { processed, succeeded, remaining: remaining.length };
  }

  function registerServiceWorkerListeners(chromeApi) {
    if (!chromeApi || !chromeApi.runtime) return;
    const storageArea = chromeApi.storage && chromeApi.storage.local;
    const alarmsApi = chromeApi.alarms;

    chromeApi.runtime.onMessage.addListener((message, _sender, sendResponse) => {
      if (!message || typeof message.type !== "string") return false;

      if (message.type === "GET_CONFIG") {
        storageGet(storageArea, CONFIG_KEY, {})
          .then((cfg) => {
            const safe = {
              fdbaseUrl: (cfg && cfg.fdbaseUrl) || "",
              hasPat: Boolean(cfg && cfg.pat),
              targetSpaceSlug: (cfg && cfg.targetSpaceSlug) || "",
              consentMode: (cfg && cfg.consentMode) || "explicit_banner",
              retentionPolicy: (cfg && cfg.retentionPolicy) || "keep"
            };
            sendResponse({ ok: true, config: safe });
          })
          .catch((err) => sendResponse({ ok: false, error: err.message }));
        return true;
      }

      if (message.type === "PUSH_MEETING") {
        storageGet(storageArea, CONFIG_KEY, null)
          .then((cfg) =>
            pushToFDBase(cfg, message.payload, message.spaceSlug, {
              storage: storageArea,
              alarms: alarmsApi
            })
          )
          .then((res) => sendResponse(res))
          .catch((err) => sendResponse({ ok: false, queued: false, error: err.message }));
        return true;
      }

      if (message.type === "GET_QUEUE_STATUS") {
        storageGet(storageArea, QUEUE_KEY, [])
          .then((q) => sendResponse({ ok: true, count: Array.isArray(q) ? q.length : 0 }))
          .catch((err) => sendResponse({ ok: false, count: 0, error: err.message }));
        return true;
      }

      if (message.type === "FLUSH_QUEUE") {
        flushRetryQueue({ storage: storageArea, alarms: alarmsApi, force: true })
          .then((res) => sendResponse(Object.assign({ ok: true }, res)))
          .catch((err) => sendResponse({ ok: false, error: err.message }));
        return true;
      }

      return false;
    });

    if (alarmsApi && alarmsApi.onAlarm) {
      alarmsApi.onAlarm.addListener((alarm) => {
        if (alarm && alarm.name === RETRY_ALARM) {
          flushRetryQueue({ storage: storageArea, alarms: alarmsApi });
        }
      });
    }
  }

  if (typeof chrome !== "undefined" && typeof module === "undefined") {
    registerServiceWorkerListeners(chrome);
  }

  if (typeof module !== "undefined" && module.exports) {
    module.exports = {
      CONFIG_KEY,
      QUEUE_KEY,
      INGEST_PATH,
      buildIngestEndpoint,
      buildIdempotencyKey,
      assertPayloadClean,
      pushToFDBase,
      flushRetryQueue,
      registerServiceWorkerListeners
    };
  }
})(typeof globalThis !== "undefined" ? globalThis : this);
