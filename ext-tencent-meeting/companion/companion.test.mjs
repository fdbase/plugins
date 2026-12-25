import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { createRequire } from "node:module";

const require = createRequire(import.meta.url);
const __dirname = path.dirname(fileURLToPath(import.meta.url));
const mv3Dir = path.join(__dirname, "chrome-mv3");
const userscriptPath = path.join(__dirname, "userscript", "fdbase-tencent-meeting.user.js");

const injectMain = require(path.join(mv3Dir, "inject-main.js"));
const contentMod = require(path.join(mv3Dir, "content.js"));
const backgroundMod = require(path.join(mv3Dir, "background.js"));
const popupMod = require(path.join(mv3Dir, "popup.js"));
const userscriptMod = require(userscriptPath);

test("manifest.json enforces minimal MV3 permissions (zero <all_urls>, zero cookies)", () => {
  const raw = fs.readFileSync(path.join(mv3Dir, "manifest.json"), "utf8");
  const manifest = JSON.parse(raw);

  assert.equal(manifest.manifest_version, 3);
  assert.deepEqual(manifest.host_permissions, ["https://meeting.tencent.com/*"]);
  assert.deepEqual(manifest.optional_host_permissions, [
    "https://*/*",
    "http://localhost/*",
    "http://127.0.0.1/*"
  ]);

  assert.equal(raw.includes("<all_urls>"), false, "manifest must never request <all_urls>");
  assert.equal((manifest.permissions || []).includes("cookies"), false, "manifest must never request cookies permission");
  assert.equal((manifest.optional_permissions || []).includes("cookies"), false);

  const mainScript = manifest.content_scripts.find((cs) => cs.js.includes("inject-main.js"));
  assert.ok(mainScript, "inject-main.js must be registered");
  assert.equal(mainScript.run_at, "document_start");
  assert.equal(mainScript.world, "MAIN");
  assert.deepEqual(mainScript.matches, ["https://meeting.tencent.com/*"]);

  const isolatedScript = manifest.content_scripts.find((cs) => cs.js.includes("content.js"));
  assert.ok(isolatedScript, "content.js must be registered");
  assert.equal(isolatedScript.world, "ISOLATED");
});

test("static security scan: zero document.cookie / Tencent Authorization / csrf scraping across companion sources", () => {
  const allSources = [
    path.join(mv3Dir, "inject-main.js"),
    path.join(mv3Dir, "content.js"),
    path.join(mv3Dir, "background.js"),
    path.join(mv3Dir, "popup.js"),
    path.join(mv3Dir, "popup.html"),
    userscriptPath
  ];

  const globalForbiddenPatterns = [
    /\bdocument\s*\.\s*cookie\b/i,
    /\bchrome\s*\.\s*cookies\b/i,
    /\bcookieStore\b/i,
    /\bgetResponseHeader\b/i,
    /\bgetAllResponseHeaders\b/i,
    /\bsetRequestHeader\b/i
  ];

  for (const filePath of allSources) {
    const src = fs.readFileSync(filePath, "utf8");
    const rel = path.relative(__dirname, filePath);
    for (const pattern of globalForbiddenPatterns) {
      assert.equal(pattern.test(src), false, `${rel} matched forbidden pattern ${pattern}`);
    }
  }

  // Capture-side scripts (inject-main.js and content.js) must never reference Authorization or csrf at all.
  for (const captureFile of [path.join(mv3Dir, "inject-main.js"), path.join(mv3Dir, "content.js")]) {
    const src = fs.readFileSync(captureFile, "utf8");
    const rel = path.relative(__dirname, captureFile);
    assert.equal(/\bAuthorization\b/i.test(src), false, `${rel} must not reference Authorization`);
    assert.equal(/\bcsrf\b/i.test(src), false, `${rel} must not reference csrf`);
  }

  // Outbound senders (background.js and userscript) may ONLY set Authorization: Bearer <FDBASE_PAT>.
  for (const senderFile of [path.join(mv3Dir, "background.js"), userscriptPath]) {
    const src = fs.readFileSync(senderFile, "utf8");
    const rel = path.relative(__dirname, senderFile);
    assert.match(src, /"Authorization":\s*`Bearer \$\{pat\}`/, `${rel} must send FDBase PAT Bearer header`);
    assert.equal(/headers\s*\.\s*get\s*\(\s*['"]authorization['"]/i.test(src), false, `${rel} must never read inbound Authorization`);
    assert.equal(/headers\s*\.\s*get\s*\(\s*['"][^'"]*csrf/i.test(src), false, `${rel} must never read inbound csrf`);
  }

  // popup.html must satisfy MV3 CSP (no inline script / no inline on*= handlers).
  const popupHtml = fs.readFileSync(path.join(mv3Dir, "popup.html"), "utf8");
  assert.equal(/<script(?![^>]*\bsrc=)[^>]*>/i.test(popupHtml), false, "popup.html must not contain inline <script>");
  assert.equal(/\bon[a-z]+\s*=/i.test(popupHtml), false, "popup.html must not contain inline event handlers");
});

test("inject-main.js: allowlist sanitization drops sensitive fields & safe pagination strips auth query params", () => {
  const dirtyMinutes = {
    code: 0,
    cookie: "secret-cookie-should-drop",
    authorization: "Bearer tencent-secret",
    csrf_token: "csrf-123",
    data: {
      record_file_id: "rec_999",
      minutes: {
        more: true,
        next_pid: "p2",
        paragraphs: [
          {
            pid: "p1",
            start_time: 1200,
            end_time: 4500,
            speaker: { user_id: "u1", user_name: "张三", session_token: "leak" },
            sentences: [{ words: [{ text: "大家" }, { text: "上午好。" }] }]
          }
        ]
      }
    }
  };

  const clean = injectMain.sanitizeMinutesDetail(dirtyMinutes);
  assert.equal(clean.kind, "minutes_detail");
  assert.equal(clean.more, true);
  assert.equal(clean.next_pid, "p2");
  assert.equal(clean.record_file_id, "rec_999");
  assert.equal(clean.segments.length, 1);
  assert.deepEqual(clean.segments[0], {
    pid: "p1",
    speaker_id: "u1",
    speaker_name: "张三",
    start_ms: 1200,
    end_ms: 4500,
    text: "大家上午好。"
  });
  const serialized = JSON.stringify(clean);
  assert.equal(serialized.includes("secret-cookie"), false);
  assert.equal(serialized.includes("tencent-secret"), false);
  assert.equal(serialized.includes("csrf-123"), false);
  assert.equal(serialized.includes("session_token"), false);

  const safeUrl = injectMain.buildSafePaginationUrl(
    "https://meeting.tencent.com/wemeet-cloudrecording-webapi/v1/minutes/detail?id=abc&limit=50&token=secret&csrf=bad",
    "p2"
  );
  assert.ok(safeUrl);
  const parsed = new URL(safeUrl);
  assert.equal(parsed.searchParams.get("id"), "abc");
  assert.equal(parsed.searchParams.get("limit"), "50");
  assert.equal(parsed.searchParams.get("start_pid"), "p2");
  assert.equal(parsed.searchParams.get("token"), null);
  assert.equal(parsed.searchParams.get("csrf"), null);

  for (const r of [0, 0.25, 0.5, 0.9999]) {
    const ms = injectMain.randomBackoffMs(300, 600, () => r);
    assert.ok(ms >= 300 && ms <= 600, `backoff ${ms} out of [300, 600]`);
  }
});

test("inject-main.js: passive fetch/XHR capture + polite start_pid pagination loop with 300-600ms backoff", async () => {
  const posted = [];
  const listeners = new Map();
  const sleepCalls = [];
  const fetchRequests = [];

  class FakeXHR {
    constructor() {
      this._listeners = {};
      this.status = 200;
      this.responseType = "text";
      this.responseText = "";
    }
    addEventListener(type, fn) {
      this._listeners[type] = this._listeners[type] || [];
      this._listeners[type].push(fn);
    }
    open(_method, _url) {}
    send() {
      for (const fn of this._listeners.load || []) fn();
    }
  }

  const fakeWin = {
    location: { origin: "https://meeting.tencent.com", href: "https://meeting.tencent.com/cw/share123" },
    postMessage(data, origin) {
      posted.push({ data, origin });
    },
    addEventListener(type, fn) {
      listeners.set(type, fn);
    },
    setTimeout,
    XMLHttpRequest: FakeXHR,
    async fetch(url, init) {
      fetchRequests.push({ url, init });
      if (url.includes("start_pid=p2")) {
        return {
          ok: true,
          status: 200,
          async json() {
            return {
              data: {
                minutes: {
                  more: false,
                  next_pid: "",
                  paragraphs: [
                    { pid: "p3", start_time: 8000, end_time: 12000, speaker_name: "李四", text: "第二页内容" }
                  ]
                }
              }
            };
          }
        };
      }
      return {
        ok: true,
        status: 200,
        clone() {
          return {
            async json() {
              return {
                data: {
                  record_file_id: "rf_101",
                  minutes: {
                    more: true,
                    next_pid: "p2",
                    paragraphs: [
                      { pid: "p1", start_time: 1000, end_time: 4000, speaker_name: "张三", text: "第一页第一句" },
                      { pid: "p2", start_time: 4500, end_time: 7500, speaker_name: "张三", text: "第一页第二句" }
                    ]
                  }
                }
              };
            }
          };
        }
      };
    }
  };

  const controller = injectMain.installInterceptor(fakeWin, {
    sleep: async (ms) => sleepCalls.push(ms),
    random: () => 0.5
  });
  assert.ok(controller);

  // Trigger passive fetch capture for page 1
  await fakeWin.fetch("https://meeting.tencent.com/wemeet-cloudrecording-webapi/v1/minutes/detail?id=abc&limit=2");
  await new Promise((r) => setImmediate(r));

  // Trigger passive XHR capture for AI summary
  const xhr = new fakeWin.XMLHttpRequest();
  xhr.responseText = JSON.stringify({
    data: {
      overview: "本次评审明确了 Q2 发布节奏。",
      keywords: ["Q2", "发布"],
      action_items: [{ title: "输出架构文档", assignee: "张三", due_date: "2026-05-01" }]
    }
  });
  xhr.open("GET", "/wemeet-cloudrecording-webapi/v1/smart-summary?id=abc");
  xhr.send();

  // Trigger polite pagination via message event
  const onMsg = listeners.get("message");
  onMsg({
    source: fakeWin,
    origin: "https://meeting.tencent.com",
    data: { channel: injectMain.CHANNEL, type: "REQUEST_PAGINATION", payload: { maxPages: 10 } }
  });
  await new Promise((r) => setTimeout(r, 10));

  assert.equal(sleepCalls.length, 1);
  assert.ok(sleepCalls[0] >= 300 && sleepCalls[0] <= 600);
  assert.equal(fetchRequests.length, 2);
  assert.equal(fetchRequests[1].init.credentials, "same-origin");

  const captures = posted.filter((p) => p.data.type === "API_CAPTURE").map((p) => p.data.payload);
  assert.equal(captures.filter((c) => c.kind === "minutes_detail").length, 2);
  assert.equal(captures.filter((c) => c.kind === "ai_summary").length, 1);

  const doneMsg = posted.find((p) => p.data.type === "PAGINATION_DONE");
  assert.ok(doneMsg);
  assert.equal(doneMsg.data.payload.completed, true);
  assert.equal(doneMsg.data.payload.pages_fetched, 1);
});

test("start_pid pagination merge logic deduplicates overlapping pages and preserves timeline order", () => {
  const page1 = {
    segments: [
      { pid: "p1", speaker_id: "u1", speaker_name: "张三", start_ms: 1000, end_ms: 3000, text: "开场" },
      { pid: "p2", speaker_id: "", speaker_name: "未知发言人", start_ms: 3500, end_ms: 5000, text: "议题" }
    ]
  };
  const page2 = {
    segments: [
      // Overlapping p2 with richer speaker + longer text
      { pid: "p2", speaker_id: "u2", speaker_name: "李四", start_ms: 3500, end_ms: 6200, text: "议题一：多源归一架构" },
      { pid: "p3", speaker_id: "u1", speaker_name: "张三", start_ms: 7000, end_ms: 9500, text: "收尾与分工" }
    ]
  };

  const merged = contentMod.mergeMinutesPages([page1, page2]);
  assert.equal(merged.length, 3);
  assert.deepEqual(merged.map((s) => s.pid), ["p1", "p2", "p3"]);
  assert.equal(merged[1].speaker_name, "李四");
  assert.equal(merged[1].speaker_id, "u2");
  assert.equal(merged[1].end_ms, 6200);
  assert.equal(merged[1].text, "议题一：多源归一架构");
});

test("virtual-scroll DOM fallback steps at 75% viewport, uses MutationObserver + Map dedupe, and restores scrollTop", async () => {
  // Simulated 1200px virtual list with 400px viewport -> 75% step = 300px
  const allRows = [
    { top: 0, pid: "dom-1", speaker_name: "王五", start_ms: 1000, end_ms: 2000, text: "第一段带 data-pid" },
    { top: 250, pid: "dom-2", speaker_name: "赵六", start_ms: 3000, end_ms: 4000, text: "第二段重叠窗口" },
    { top: 550, pid: "", speaker_name: "王五", start_ms: 6000, end_ms: 7500, text: "无 pid 回退去重测试：超过三十二个字符的会议逐字稿正文内容验证" },
    { top: 850, pid: "dom-4", speaker_name: "赵六", start_ms: 9000, end_ms: 11000, text: "底部最后一段" }
  ];

  const scrollPositions = [];
  let observerCallback = null;
  let disconnected = false;

  class MockMutationObserver {
    constructor(cb) {
      observerCallback = cb;
    }
    observe() {}
    disconnect() {
      disconnected = true;
    }
  }

  const container = {
    scrollTop: 185, // User's original scroll position before fallback
    clientHeight: 400,
    scrollHeight: 1200
  };

  const extractVisible = (el) => {
    const start = el.scrollTop - 50;
    const end = el.scrollTop + el.clientHeight + 50;
    return allRows
      .filter((r) => r.top >= start && r.top <= end)
      .map(({ top, ...seg }) => seg);
  };

  const segments = await contentMod.runVirtualScrollFallback(container, {
    stepDelayMs: 1,
    sleep: async () => {
      // Simulate virtual DOM firing a mutation during scroll
      if (observerCallback) observerCallback([]);
    },
    MutationObserver: MockMutationObserver,
    extractSegments: extractVisible,
    onScroll: (pos) => scrollPositions.push(pos)
  });

  // Verify 75% viewport increments: 0 -> 300 -> 600 -> 800 (maxScrollTop), then restored to 185
  assert.deepEqual(scrollPositions, [0, 300, 600, 800, 185]);
  assert.equal(container.scrollTop, 185, "original user scrollTop must be restored");
  assert.equal(disconnected, true, "MutationObserver must be disconnected");
  assert.equal(segments.length, 4);
  assert.equal(segments[0].pid, "dom-1");
  assert.equal(segments[2].pid, "");

  // Direct fallback key test without data-pid
  const deduped = contentMod.dedupeDomSegments([
    { pid: "", speaker_name: "张三", start_ms: 5000, text: "同一条没有 data-pid 的发言重复渲染" },
    { pid: "", speaker_name: "张三", start_ms: 5000, text: "同一条没有 data-pid 的发言重复渲染" },
    { pid: "p9", speaker_name: "李四", start_ms: 6000, text: "有 data-pid" },
    { pid: "p9", speaker_name: "李四", start_ms: 6000, text: "有 data-pid 更完整版本" }
  ]);
  assert.equal(deduped.length, 2);
  assert.equal(deduped[1].text, "有 data-pid 更完整版本");
});

test("download_allowed flag & password-gate detection handle view-only and restricted pages accurately", () => {
  // 1. API explicit flag overrides DOM
  assert.deepEqual(
    contentMod.detectSourcePermissions({ body: { textContent: "正常页面" } }, { download_allowed: false }),
    { download_allowed: false, access_level: "view_only" }
  );
  assert.deepEqual(
    contentMod.detectSourcePermissions({ body: { textContent: "禁止下载" } }, { download_allowed: true, access_level: "enterprise" }),
    { download_allowed: true, access_level: "enterprise" }
  );

  // 2. DOM text indicator ("禁止下载" / "仅查看")
  assert.equal(
    contentMod.detectSourcePermissions({ body: { textContent: "当前录制已开启禁止下载，仅限查看" }, querySelectorAll: () => [] }, null).download_allowed,
    false
  );

  // 3. DOM disabled download button indicator
  const docWithDisabledExport = {
    body: { textContent: "会议录制详情" },
    querySelectorAll: () => [
      { textContent: "导出纪要", disabled: true, getAttribute: () => "", className: "" }
    ]
  };
  assert.equal(contentMod.detectSourcePermissions(docWithDisabledExport, null).download_allowed, false);

  // 4. Normal downloadable page
  const normalDoc = {
    body: { textContent: "产品周会录制" },
    querySelectorAll: () => [
      { textContent: "下载录制", disabled: false, getAttribute: () => "", className: "" }
    ]
  };
  assert.equal(contentMod.detectSourcePermissions(normalDoc, null).download_allowed, true);

  // 5. Password-gated page detection
  const lockedDoc = {
    querySelectorAll: () => [{ type: "password", getAttribute: () => "请输入访问密码" }]
  };
  assert.equal(contentMod.detectPasswordGate(lockedDoc), true);
  assert.equal(contentMod.detectPasswordGate({ querySelectorAll: () => [] }), false);
});

test("CanonicalMeetingPayload normalization matches Go normalizer contract identically in MV3 and Userscript", () => {
  const captureState = {
    recordingMeta: {
      title: "产品研发周会",
      meeting_id: "mtg_123456",
      meeting_code: "987654321",
      record_file_id: "rec_file_001",
      start_time: 1736931600, // 2025-01-15T09:00:00Z
      end_time: 1736935200,
      duration_ms: 3600000,
      participants: [{ user_id: "u1", name: "张三" }],
      download_allowed: false
    },
    aiSummary: {
      overview: "对齐了插件双落点架构。",
      keywords: ["FDBase", "腾讯会议"],
      speaker_summaries: [{ speaker_name: "张三", summary: "介绍伴侣零 Cookie 方案" }],
      action_items: [{ title: "补充单测", assignee: "李四", due_date: "2026-06-01" }]
    },
    chapters: [{ title: "方案讨论", start_ms: 0, end_ms: 1200000, summary: "讨论三种采集通道" }],
    segments: [
      { pid: "p1", speaker_id: "u1", speaker_name: "张三", start_ms: 1200, end_ms: 4500, text: "大家上午好。" }
    ]
  };
  const pageCtx = {
    url: "https://meeting.tencent.com/cw/AbCdEf123?foo=bar",
    title: "fallback title",
    nowMs: 1736931600000
  };
  const opts = {
    space_slug: "team-kb",
    consent_ack: true,
    consent_mode: "announced_notice",
    retention_policy: "burn_24h"
  };

  const mv3Payload = contentMod.buildCanonicalPayload(captureState, pageCtx, opts);
  const usPayload = userscriptMod.buildCanonicalPayload(captureState, pageCtx, opts);

  assert.deepEqual(mv3Payload, usPayload, "MV3 and Userscript must emit identical CanonicalMeetingPayload");
  assert.equal(mv3Payload.schema_version, "wemeet.canonical.v1");
  assert.equal(mv3Payload.source_channel, "browser_companion");
  assert.equal(mv3Payload.quality_rank, 40);
  assert.equal(mv3Payload.space_slug, "team-kb");
  assert.equal(mv3Payload.dedupe_key, "rec_file_001");
  assert.equal(mv3Payload.external_ids.sharing_id, "AbCdEf123");
  assert.equal(mv3Payload.external_ids.record_file_id, "rec_file_001");
  assert.equal(mv3Payload.media_refs[0].kind, "playback_url");
  assert.equal(mv3Payload.media_refs[0].uri, "https://meeting.tencent.com/cw/AbCdEf123");
  assert.equal(mv3Payload.source_permissions.download_allowed, false);
  assert.equal(mv3Payload.source_permissions.access_level, "view_only");
  assert.deepEqual(mv3Payload.consent_meta, {
    consent_ack: true,
    consent_mode: "announced_notice",
    retention_policy: "burn_24h"
  });
  assert.match(mv3Payload.content_sha256, /^[a-f0-9]{64}$/);
});

test("background.js: HTTPS push, Bearer PAT + X-Idempotency-Key, pre-flight guards, offline retry queue, and popup host permission", async () => {
  const store = {};
  const fakeStorage = {
    async get(key) {
      return { [key]: store[key] };
    },
    async set(obj) {
      Object.assign(store, obj);
    }
  };
  const alarmsCreated = [];
  const fakeAlarms = {
    create(name, info) {
      alarmsCreated.push({ name, info });
    }
  };

  const config = {
    fdbaseUrl: "https://box.fdbase.com/",
    pat: "fdb_pat_test_123",
    targetSpaceSlug: "team-kb"
  };
  store[backgroundMod.CONFIG_KEY] = config;

  const validPayload = contentMod.buildCanonicalPayload(
    { segments: [{ pid: "p1", speaker_name: "张三", start_ms: 1000, end_ms: 2000, text: "测试推送" }] },
    { url: "https://meeting.tencent.com/crm/xyz789", title: "测试会议", nowMs: 1736931600000 },
    { consent_ack: true, consent_mode: "explicit_banner", retention_policy: "keep" }
  );

  // 1. Rejects missing consent_ack
  const noConsent = Object.assign({}, validPayload, { consent_meta: { consent_ack: false, consent_mode: "explicit_banner", retention_policy: "keep" } });
  const rNoConsent = await backgroundMod.pushToFDBase(config, noConsent, "team-kb", { storage: fakeStorage, fetch: async () => { throw new Error("should not call"); } });
  assert.equal(rNoConsent.ok, false);
  assert.equal(rNoConsent.queued, false);
  assert.match(rNoConsent.error, /consent_ack/);

  // 2. Rejects forbidden cookie field in payload
  const dirtyPayload = Object.assign({ cookie: "bad" }, validPayload);
  const rDirty = await backgroundMod.pushToFDBase(config, dirtyPayload, "team-kb", { storage: fakeStorage, fetch: async () => { throw new Error("should not call"); } });
  assert.equal(rDirty.ok, false);
  assert.match(rDirty.error, /安全拦截/);

  // 3. Transient failure enqueues into chrome.storage.local and succeeds on flushRetryQueue
  let callCount = 0;
  let capturedReq = null;
  const flakyFetch = async (url, init) => {
    callCount += 1;
    capturedReq = { url, init };
    if (callCount === 1) {
      throw new Error("ECONNRESET");
    }
    return {
      ok: true,
      status: 200,
      async json() {
        return { fdb_meeting_id: "mtg_fdb_42", vfs_path: "meetings/tencent/2025-01/test.md" };
      }
    };
  };

  const firstRes = await backgroundMod.pushToFDBase(config, validPayload, "team-kb", {
    storage: fakeStorage,
    alarms: fakeAlarms,
    fetch: flakyFetch,
    now: () => 1000
  });
  assert.equal(firstRes.ok, false);
  assert.equal(firstRes.queued, true);
  assert.equal(alarmsCreated.length, 1);
  assert.equal(store[backgroundMod.QUEUE_KEY].length, 1);

  assert.equal(capturedReq.url, "https://box.fdbase.com/api/v1/ext/routes/ext-tencent-meeting/ingest/browser");
  assert.equal(capturedReq.init.headers.Authorization, "Bearer fdb_pat_test_123");
  assert.match(capturedReq.init.headers["X-Idempotency-Key"], /^wemeet-companion-xyz789-/);

  const flushRes = await backgroundMod.flushRetryQueue({
    storage: fakeStorage,
    alarms: fakeAlarms,
    fetch: flakyFetch,
    now: () => 60000
  });
  assert.equal(flushRes.processed, 1);
  assert.equal(flushRes.succeeded, 1);
  assert.equal(flushRes.remaining, 0);

  // 4. Permanent 403 (download_allowed=false blocked by tenant policy) does not queue for retry
  const r403 = await backgroundMod.pushToFDBase(config, validPayload, "team-kb", {
    storage: fakeStorage,
    fetch: async () => ({ ok: false, status: 403, async json() { return { error: "download_disabled_blocked" }; } })
  });
  assert.equal(r403.ok, false);
  assert.equal(r403.queued, false);
  assert.equal(r403.status, 403);

  // 5. popup.js builds minimal dynamic host permission origin pattern
  assert.equal(popupMod.buildHostPermissionPattern("https://box.fdbase.com/subpath"), "https://box.fdbase.com/*");
  assert.equal(popupMod.buildHostPermissionPattern("http://localhost:8080"), "http://localhost:8080/*");
  assert.throws(() => popupMod.buildHostPermissionPattern("http://example.com"), /https/i);
});

test("userscript: GM_xmlhttpRequest push & GM_setValue offline retry queue work end-to-end", async () => {
  const gmStore = {};
  const gmGet = (k, def) => (Object.prototype.hasOwnProperty.call(gmStore, k) ? gmStore[k] : def);
  const gmSet = (k, v) => { gmStore[k] = v; };

  const cfg = {
    fdbaseUrl: "https://box.fdbase.com",
    pat: "fdb_pat_us_456",
    targetSpaceSlug: "eng-space"
  };

  const payload = userscriptMod.buildCanonicalPayload(
    { segments: [{ pid: "p1", speaker_name: "Alice", start_ms: 500, end_ms: 1500, text: "Userscript test" }] },
    { url: "https://meeting.tencent.com/ct/tok001", title: "US Sync", nowMs: 1736931600000 },
    { consent_ack: true, consent_mode: "local_private", retention_policy: "burn_7d" }
  );

  let attempt = 0;
  let lastReq = null;
  const mockGmXhr = (opts) => {
    attempt += 1;
    lastReq = opts;
    if (attempt === 1) {
      opts.onerror();
    } else {
      opts.onload({ status: 200, responseText: JSON.stringify({ fdb_meeting_id: "mtg_us_1" }) });
    }
  };

  const res1 = await userscriptMod.pushViaUserscript(cfg, payload, "eng-space", {
    gmXmlhttpRequest: mockGmXhr,
    gmGetValue: gmGet,
    gmSetValue: gmSet,
    now: () => 1000
  });
  assert.equal(res1.ok, false);
  assert.equal(res1.queued, true);
  assert.equal(lastReq.url, "https://box.fdbase.com/api/v1/ext/routes/ext-tencent-meeting/ingest/browser");
  assert.equal(lastReq.headers.Authorization, "Bearer fdb_pat_us_456");
  assert.ok(lastReq.headers["X-Idempotency-Key"]);
  assert.equal(JSON.parse(gmStore[userscriptMod.QUEUE_KEY]).length, 1);

  const flushRes = await userscriptMod.flushUserscriptQueue(cfg, {
    gmXmlhttpRequest: mockGmXhr,
    gmGetValue: gmGet,
    gmSetValue: gmSet,
    now: () => 60000
  });
  assert.equal(flushRes.succeeded, 1);
  assert.equal(flushRes.remaining, 0);
});
