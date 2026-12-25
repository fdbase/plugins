// FDBase ext-tencent-meeting L2 Sandboxed iframe workbench.
// Zero direct network calls, zero cookie access: 100% routed via host MessageChannel api_proxy.

const RPC_CHANNEL = "fdbase.shell.rpc";
const RPC_INIT_TYPE = "fdbase:rpc-init";
const RPC_THEME_EVENT = "theme_state_changed";
const API_PREFIX = "/api/v1/ext/routes/ext-tencent-meeting";

// Chunk size 2 MiB (~2.67 MiB base64) stays safely under the 4 MiB http.invoke hard cap.
// Files > 2.5 MiB (strictly covering all files > 3.5 MiB) auto-switch to chunked upload.
const CHUNK_SIZE_BYTES = 2 * 1024 * 1024;
const CHUNK_THRESHOLD_BYTES = Math.floor(2.5 * 1024 * 1024);
const MAX_DIRECT_BASE64_BYTES = Math.floor(3.5 * 1024 * 1024);
const ALLOWED_EXTS = [".docx", ".txt", ".srt", ".vtt", ".pdf", ".mp4", ".m4a"];
const NOTICE_COPY = "【会议纪要提醒】本场会议将进行文字转写与纪要整理，仅用于团队内部存档与后续跟进，不采集跨会议声纹；如有异议请随时告知。";

class HostRPCClient {
  constructor() {
    this.port = null;
    this.seq = 1;
    this.pending = new Map();
    this.readyResolvers = [];
    this._bindHandshake();
  }

  _bindHandshake() {
    window.addEventListener("message", (event) => {
      const data = event.data;
      if (!data || typeof data !== "object") return;
      if (data.type === RPC_INIT_TYPE && data.channel === RPC_CHANNEL && event.ports && event.ports[0]) {
        this._attachPort(event.ports[0]);
      }
    });
  }

  _attachPort(port) {
    this.port = port;
    port.onmessage = (event) => {
      const msg = event.data;
      if (!msg || msg.channel !== RPC_CHANNEL || msg.version !== 1) return;
      if (msg.event === RPC_THEME_EVENT && msg.params) {
        applyThemeSnapshot(msg.params);
        return;
      }
      if (msg.id !== undefined && this.pending.has(msg.id)) {
        const { resolve, reject } = this.pending.get(msg.id);
        this.pending.delete(msg.id);
        if (msg.ok) {
          resolve(msg.result);
        } else {
          const detail = msg.errorDetail || {};
          reject(new Error(detail.message || msg.error || "宿主通信失败，请刷新页面重试"));
        }
      }
    };
    if (typeof port.start === "function") port.start();
    const waiters = this.readyResolvers.splice(0, this.readyResolvers.length);
    for (const r of waiters) r(port);
  }

  waitForPort(timeoutMs = 4000) {
    if (this.port) return Promise.resolve(this.port);
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        reject(new Error("未连接到 FDBase 宿主窗口，请在 FDBase 工作台内打开此插件"));
      }, timeoutMs);
      this.readyResolvers.push((p) => {
        clearTimeout(timer);
        resolve(p);
      });
    });
  }

  async call(method, params) {
    const port = await this.waitForPort();
    const id = this.seq++;
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      port.postMessage({
        channel: RPC_CHANNEL,
        version: 1,
        id,
        method,
        params,
      });
    });
  }

  async getContext() {
    return this.call("get_context", {});
  }

  async syncTheme() {
    try {
      const snap = await this.call("get_theme_state", {});
      if (snap) {
        applyThemeSnapshot(snap);
        return snap;
      }
    } catch (_) {
      // Fallback to OS color scheme before host handshake completes.
    }
    const dark = window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches;
    applyThemeSnapshot({ mode: dark ? "dark" : "light" });
    return { mode: dark ? "dark" : "light" };
  }

  async openResourceDrawer(uri, title) {
    return this.call("open_resource_drawer", { uri, title });
  }

  async api(method, subPath, { query, body, headers } = {}) {
    const cleanSub = subPath.startsWith("/") ? subPath : `/${subPath}`;
    const res = await this.call("api_proxy", {
      method: method.toUpperCase(),
      path: `${API_PREFIX}${cleanSub}`,
      query,
      body,
      headers,
    });
    if (!res || !res.ok) {
      throw buildApiError(res ? res.status : 0, res ? res.body : null);
    }
    return res.body !== undefined ? res.body : res.bodyText;
  }
}

function applyThemeSnapshot(snapshot) {
  if (!snapshot || typeof snapshot !== "object") return;
  const root = document.documentElement;
  if (snapshot.mode === "dark" || snapshot.mode === "light") {
    root.setAttribute("data-theme", snapshot.mode);
  }
  if (snapshot.tokens && typeof snapshot.tokens === "object") {
    for (const [k, v] of Object.entries(snapshot.tokens)) {
      if (k.startsWith("--tone-") && typeof v === "string") {
        root.style.setProperty(k, v);
      }
    }
  }
}

function buildApiError(status, body) {
  let msg = "";
  let code = "";
  if (body && typeof body === "object") {
    if (typeof body.error === "string") {
      msg = body.error;
    } else if (body.error && typeof body.error.message === "string") {
      msg = body.error.message;
      code = body.error.code || "";
    } else if (typeof body.message === "string") {
      msg = body.message;
    }
    if (!code && typeof body.code === "string") code = body.code;
  }
  const err = new Error(msg || mapStatusError(status));
  err.status = status;
  err.code = code;
  return err;
}

function mapStatusError(status) {
  switch (status) {
    case 400:
      return "请求参数有误，请检查后重试";
    case 401:
      return "登录状态已过期，请刷新页面后重试";
    case 403:
      return "没有执行此操作的权限（或受限于禁止下载策略）";
    case 404:
      return "目标接口或记录不存在";
    case 409:
      return "已存在更高质量记录，如需替换请勾选强制覆盖";
    case 413:
      return "单次请求超出 4 MiB 上限，请使用分片上传或桌面端";
    case 429:
      return "已触发 500246 配额保护熔断，请稍后再试";
    default:
      return "服务暂时不可用，请稍后重试";
  }
}

const rpc = new HostRPCClient();
const state = {
  tab: "import",
  spaceSlug: "",
  selectedFile: null,
  uploading: false,
  config: null,
  syncStatus: null,
  meetings: [],
};

const $ = (id) => document.getElementById(id);

function esc(val) {
  return String(val ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;");
}

function showBanner(msg, tone = "info") {
  const el = $("status-banner");
  if (!msg) {
    el.textContent = "";
    el.className = "tm-banner is-hidden";
    return;
  }
  el.textContent = msg;
  el.className = "tm-banner" + (tone === "error" ? " is-error" : tone === "success" ? " is-success" : "");
}

function formatBytes(bytes) {
  const n = Number(bytes) || 0;
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KiB`;
  return `${(n / (1024 * 1024)).toFixed(2)} MiB`;
}

function formatDuration(ms) {
  const sec = Math.max(0, Math.floor((Number(ms) || 0) / 1000));
  const h = Math.floor(sec / 3600);
  const m = Math.floor((sec % 3600) / 60);
  const s = sec % 60;
  if (h > 0) return `${h}小时${String(m).padStart(2, "0")}分`;
  if (m > 0) return `${m}分${String(s).padStart(2, "0")}秒`;
  return `${s}秒`;
}

function formatTime(iso) {
  if (!iso) return "时间未知";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  const pad = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

function bytesToBase64(uint8) {
  const step = 0x8000;
  let bin = "";
  for (let i = 0; i < uint8.length; i += step) {
    bin += String.fromCharCode.apply(null, uint8.subarray(i, i + step));
  }
  return btoa(bin);
}

async function copyText(text, okMsg) {
  try {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text);
    } else {
      const ta = document.createElement("textarea");
      ta.value = text;
      ta.setAttribute("readonly", "");
      ta.style.position = "fixed";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.select();
      document.execCommand("copy");
      document.body.removeChild(ta);
    }
    showBanner(okMsg || "已复制到剪贴板", "success");
  } catch (_) {
    showBanner("浏览器限制了自动复制，请手动全选复制", "error");
  }
}

function switchTab(tabName) {
  state.tab = tabName;
  document.querySelectorAll(".tm-tab").forEach((btn) => {
    const active = btn.dataset.tab === tabName;
    btn.classList.toggle("is-active", active);
    btn.setAttribute("aria-selected", active ? "true" : "false");
  });
  ["import", "companion", "sync"].forEach((name) => {
    const panel = $(`panel-${name}`);
    if (panel) panel.classList.toggle("is-hidden", name !== tabName);
  });
  if (tabName === "companion") renderCompanionSnippet();
}

function getEffectiveSpace() {
  const manual = $("import-space")?.value.trim();
  const cfgSpace = state.config?.target_space_slug || "";
  return manual || state.spaceSlug || cfgSpace || "";
}

function checkConsent(isAudioFile = false) {
  if (!$("consent-ack").checked) {
    showBanner("请先勾选合规导入授权确认框后再继续", "error");
    $("consent-ack").focus();
    return null;
  }
  const consentMode = $("consent-mode").value;
  if (isAudioFile && consentMode === "none") {
    showBanner("导入音视频文件时不能选择「无录音纯文本导出件」，请选择实际告知方式", "error");
    $("consent-mode").focus();
    return null;
  }
  return {
    consent_ack: true,
    consent_mode: consentMode,
    retention_policy: $("retention-policy").value,
  };
}

function setProgress(visible, pct, label) {
  const wrap = $("upload-progress-wrap");
  wrap.classList.toggle("is-hidden", !visible);
  const clamped = Math.max(0, Math.min(100, Math.round(pct)));
  $("upload-progress-label").textContent = label || "";
  $("upload-progress-pct").textContent = `${clamped}%`;
  $("upload-progress-fill").style.width = `${clamped}%`;
  $("upload-progress-bar").setAttribute("aria-valuenow", String(clamped));
}

function selectFile(file) {
  if (!file) return;
  const lower = file.name.toLowerCase();
  const okExt = ALLOWED_EXTS.some((ext) => lower.endsWith(ext));
  if (!okExt) {
    showBanner(`不支持的文件格式：${file.name}（支持 ${ALLOWED_EXTS.join(" / ")}）`, "error");
    return;
  }
  state.selectedFile = file;
  const chunked = file.size > CHUNK_THRESHOLD_BYTES;
  const modeTag = chunked ? "自动 2 MiB 分片上传" : "直传导入";
  $("selected-file-meta").textContent = `已选择：${file.name}（${formatBytes(file.size)} · ${modeTag}）`;
  $("btn-start-upload").classList.remove("is-hidden");
  showBanner("");
}

async function handleFileUpload() {
  if (state.uploading) return;
  const file = state.selectedFile;
  if (!file) {
    showBanner("请先选择要导入的会议文件", "error");
    return;
  }
  const lower = file.name.toLowerCase();
  const isAudio = lower.endsWith(".mp4") || lower.endsWith(".m4a");
  const consent = checkConsent(isAudio);
  if (!consent) return;

  state.uploading = true;
  $("btn-start-upload").disabled = true;
  $("btn-pick-file").disabled = true;
  showBanner("");

  const title = $("import-title").value.trim();
  const spaceSlug = getEffectiveSpace();
  const forceOverwrite = $("import-force").checked;

  try {
    const needsChunk = file.size > CHUNK_THRESHOLD_BYTES || Math.ceil((file.size * 4) / 3) > MAX_DIRECT_BASE64_BYTES;
    let res;
    if (!needsChunk) {
      setProgress(true, 25, "正在读取并编码文件...");
      const buf = new Uint8Array(await file.arrayBuffer());
      const contentBase64 = bytesToBase64(buf);
      setProgress(true, 65, "正在解析并写入 FDBase...");
      res = await rpc.api("POST", "/ingest/file", {
        body: {
          filename: file.name,
          content_type: file.type || "application/octet-stream",
          content_base64: contentBase64,
          space_slug: spaceSlug,
          title,
          force_overwrite: forceOverwrite,
          ...consent,
        },
      });
      setProgress(true, 100, "导入完成");
    } else {
      const totalChunks = Math.ceil(file.size / CHUNK_SIZE_BYTES);
      setProgress(true, 5, `正在初始化分片上传（共 ${totalChunks} 片）...`);
      const initRes = await rpc.api("POST", "/ingest/upload/init", {
        body: {
          filename: file.name,
          total_size: file.size,
          total_chunks: totalChunks,
          content_type: file.type || "application/octet-stream",
          space_slug: spaceSlug,
          title,
          force_overwrite: forceOverwrite,
          ...consent,
        },
      });
      const uploadId = initRes?.upload_id;
      if (!uploadId) throw new Error("服务端未返回有效 upload_id");

      for (let i = 0; i < totalChunks; i++) {
        const start = i * CHUNK_SIZE_BYTES;
        const end = Math.min(file.size, start + CHUNK_SIZE_BYTES);
        const sliceBuf = new Uint8Array(await file.slice(start, end).arrayBuffer());
        const dataBase64 = bytesToBase64(sliceBuf);
        const pct = 10 + Math.round(((i + 1) / totalChunks) * 75);
        setProgress(true, pct, `正在分片上传 (${i + 1}/${totalChunks})...`);
        await rpc.api("POST", "/ingest/upload/chunk", {
          body: {
            upload_id: uploadId,
            chunk_index: i,
            data_base64: dataBase64,
          },
        });
      }

      setProgress(true, 92, "分片已传完，正在合并解析与落库...");
      res = await rpc.api("POST", "/ingest/upload/complete", {
        body: { upload_id: uploadId },
      });
      setProgress(true, 100, "导入完成");
    }

    const upgradedNote = res?.upgraded ? "（已无损升级已有记录）" : "";
    const importedTitle = res?.meeting?.title || res?.title || file.name;
    showBanner(`已成功导入「${importedTitle}」${upgradedNote}`, "success");
    state.selectedFile = null;
    $("file-input").value = "";
    $("selected-file-meta").textContent = "超过 3.5 MiB 自动切片上传；超 64 MiB 音视频建议配合桌面端处理";
    $("btn-start-upload").classList.add("is-hidden");
    await refreshMeetings();
  } catch (err) {
    showBanner(err.message || "文件导入失败，请稍后重试", "error");
  } finally {
    state.uploading = false;
    $("btn-start-upload").disabled = false;
    $("btn-pick-file").disabled = false;
    setTimeout(() => setProgress(false, 0, ""), 1600);
  }
}

async function handleShareUrlSubmit(event) {
  event.preventDefault();
  const consent = checkConsent(false);
  if (!consent) return;

  const rawUrl = $("share-url-input").value.trim();
  const validShare = /(?:meeting\.tencent\.com\/|^)(cw|crm|ct)\/[A-Za-z0-9_-]+/i.test(rawUrl);
  if (!validShare) {
    showBanner("请输入有效的腾讯会议分享链接（包含 cw/、crm/ 或 ct/）", "error");
    $("share-url-input").focus();
    return;
  }

  const btn = $("btn-import-url");
  btn.disabled = true;
  $("share-companion-hint").classList.add("is-hidden");
  showBanner("");

  try {
    const res = await rpc.api("POST", "/ingest/share-url", {
      body: {
        share_url: rawUrl,
        passcode: $("share-passcode-input").value.trim(),
        space_slug: getEffectiveSpace(),
        ...consent,
      },
    });
    if (res?.status === "companion_required") {
      $("share-companion-hint").classList.remove("is-hidden");
      showBanner(res.message || "当前链接需要通过浏览器伴侣采集", "info");
    } else {
      const shareTitle = res?.meeting?.title || res?.title || "腾讯会议";
      showBanner(`已导入分享会议「${shareTitle}」`, "success");
      $("share-url-input").value = "";
      $("share-passcode-input").value = "";
      await refreshMeetings();
    }
  } catch (err) {
    showBanner(err.message || "分享链接导入失败", "error");
  } finally {
    btn.disabled = false;
  }
}

function qualityBadgeInfo(item) {
  const rank = Number(item.quality_rank) || 0;
  const ch = String(item.source_channel || "");
  if (rank >= 50 || ch === "enterprise_api" || ch === "tmeet_cli") {
    return { label: "官方云录制", cls: "tm-badge-ok", upgradable: false };
  }
  if (rank >= 40 || ch === "browser_companion") {
    return { label: "伴侣采集", cls: "tm-badge-accent", upgradable: Boolean(item.upgradable) };
  }
  if (rank >= 20 || ch === "file_import") {
    return { label: "导出文档", cls: "", upgradable: true };
  }
  return { label: "端侧双轨", cls: "tm-badge-warn", upgradable: true };
}

function renderMeetings() {
  const list = $("meetings-list");
  const items = state.meetings || [];
  $("meetings-count").textContent = String(items.length);

  if (items.length === 0) {
    list.innerHTML = `<div class="tm-empty"><p class="tm-muted">还没有导入过腾讯会议记录。拖拽导出文件或粘贴分享链接即可开始。</p></div>`;
    return;
  }

  list.innerHTML = items
    .map((m) => {
      const badge = qualityBadgeInfo(m);
      const canUpgrade = typeof m.upgradable === "boolean" ? m.upgradable : badge.upgradable;
      const kbUri = m.kb_uri || (m.vfs_rel_path ? `fdb://${m.space_slug || getEffectiveSpace() || "default"}/file/${m.vfs_rel_path}` : "");
      const mtgUri = m.meeting_uri || (m.fdb_meeting_id ? `fdb://${m.space_slug || getEffectiveSpace() || "default"}/ext:meetings/meeting/${m.fdb_meeting_id}` : "");
      const segText = m.segment_count ? `${m.segment_count} 段发言` : "已归档";
      return `
        <article class="tm-meeting-item">
          <div class="tm-meeting-info">
            <div class="tm-row">
              <span class="tm-meeting-title">${esc(m.title || "未命名腾讯会议")}</span>
              <span class="tm-badge ${badge.cls}">${esc(badge.label)}</span>
              ${canUpgrade ? `<span class="tm-badge tm-badge-warn">可升级</span>` : ""}
            </div>
            <div class="tm-meta-line">
              <span>${esc(formatTime(m.started_at || m.updated_at))}</span>
              ${m.duration_ms ? `<span>时长 ${esc(formatDuration(m.duration_ms))}</span>` : ""}
              <span>${esc(segText)}</span>
              ${m.vfs_rel_path ? `<span>文档 ${esc(m.vfs_rel_path)}</span>` : ""}
            </div>
          </div>
          <div class="tm-row">
            ${kbUri ? `<button type="button" class="tm-btn tm-btn-sm" data-open-uri="${esc(kbUri)}" data-open-title="${esc(m.title || "知识库文档")}">知识库文档</button>` : ""}
            ${mtgUri ? `<button type="button" class="tm-btn tm-btn-sm" data-open-uri="${esc(mtgUri)}" data-open-title="${esc(m.title || "会议中心")}">会议中心</button>` : ""}
          </div>
        </article>`;
    })
    .join("");
}

function renderCompanionSnippet() {
  const baseInput = $("companion-base-url").value.trim() || "<你的 FDBase 服务地址>";
  const spaceSlug = $("companion-space-slug").value.trim() || getEffectiveSpace() || "<目标空间标识>";
  const consentMode = $("consent-mode")?.value || "announced_notice";
  const snippet = {
    fdbaseUrl: baseInput,
    endpoint: `${API_PREFIX}/ingest/browser`,
    spaceSlug,
    consentMode,
    pat: "<粘贴你的最小权限 PAT（space:read, space:write）>",
  };
  $("companion-snippet").textContent = JSON.stringify(snippet, null, 2);
}

async function fetchUserscriptText() {
  const body = await rpc.api("GET", "/companion/userscript.js");
  if (typeof body === "string") return body;
  if (body && typeof body.script === "string") return body.script;
  if (body && typeof body.content === "string") return body.content;
  throw new Error("未获取到油猴脚本内容");
}

async function handleDownloadUserscript() {
  try {
    const scriptText = await fetchUserscriptText();
    const blob = new Blob([scriptText], { type: "text/javascript;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = "fdbase-tencent-meeting.user.js";
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    setTimeout(() => URL.revokeObjectURL(url), 1000);
    showBanner("已开始下载 fdbase-tencent-meeting.user.js", "success");
  } catch (err) {
    showBanner(err.message || "下载油猴脚本失败", "error");
  }
}

async function handleCopyUserscript() {
  try {
    const scriptText = await fetchUserscriptText();
    await copyText(scriptText, "已复制油猴脚本全文，可直接新建脚本粘贴保存");
  } catch (err) {
    showBanner(err.message || "获取油猴脚本失败", "error");
  }
}

function updateModeVisibility(mode) {
  document.querySelectorAll(".tm-mode-card").forEach((card) => {
    card.classList.toggle("is-selected", card.dataset.modeCard === mode);
  });
  $("sync-section-tmeet").classList.toggle("is-hidden", mode !== "tmeet_cli");
  $("sync-section-enterprise").classList.toggle("is-hidden", mode !== "enterprise_aksk");
}

function setSecretHint(id, configured) {
  const el = $(id);
  if (!el) return;
  el.textContent = configured ? "已配置（只写不回显）" : "未配置";
  el.classList.toggle("is-set", Boolean(configured));
}

function renderConfigAndStatus() {
  const cfg = state.config || {};
  const st = state.syncStatus || {};

  const mode = cfg.auth_mode || st.auth_mode || "manual_only";
  const radio = document.querySelector(`input[name="auth_mode"][value="${mode}"]`);
  if (radio) radio.checked = true;
  updateModeVisibility(mode);

  $("cfg-app-id").value = cfg.app_id || "";
  $("cfg-sdk-id").value = cfg.sdk_id || "";
  $("cfg-target-space").value = cfg.target_space_slug || state.spaceSlug || "";
  $("cfg-vfs-mirror").checked = cfg.enable_vfs_markdown_mirror !== false;
  $("cfg-meetings-sink").checked = cfg.enable_meetings_center_sink !== false;
  $("cfg-allow-disabled").checked = Boolean(cfg.allow_download_disabled_companion);

  const sec = cfg.secrets_configured || {};
  setSecretHint("hint-secret-id", sec.secret_id ?? cfg.secret_id_configured);
  setSecretHint("hint-secret-key", sec.secret_key ?? cfg.secret_key_configured);
  setSecretHint("hint-webhook-token", sec.webhook_token ?? cfg.webhook_token_configured);
  setSecretHint("hint-encoding-aes-key", sec.encoding_aes_key ?? cfg.encoding_aes_key_configured);
  setSecretHint("hint-sts-token", sec.sts_token ?? cfg.sts_token_configured);
  setSecretHint("hint-fdbase-pat", sec.fdbase_pat ?? cfg.fdbase_pat_configured);

  if (cfg.webhook_endpoint_hint || st.webhook_endpoint) {
    $("webhook-endpoint-code").textContent = cfg.webhook_endpoint_hint || st.webhook_endpoint;
  }

  // Status indicators
  $("pill-tmeet-bin").textContent = st.tmeet_installed ? (st.tmeet_logged_in ? "CLI 已登录" : "CLI 未扫码登录") : "未检测到 tmeet";
  $("pill-tmeet-wss").textContent = st.wss_active ? "WSS 监听中" : "WSS 未连接";
  $("pill-tmeet-wss").className = "tm-badge" + (st.wss_active ? " tm-badge-ok" : "");
  $("pill-ent-ready").textContent = st.enterprise_ready ? "凭据就绪" : "待配置凭据";
  $("pill-ent-ready").className = "tm-badge" + (st.enterprise_ready ? " tm-badge-ok" : "");

  if (st.quota_blocked_until) {
    $("quota-cooldown-text").textContent = ` 当前处于熔断冷却期，预计解除时间：${formatTime(st.quota_blocked_until)}。`;
    $("status-pill").textContent = "配额熔断";
    $("status-pill").className = "tm-badge tm-badge-warn";
  } else {
    $("quota-cooldown-text").textContent = "";
    $("status-pill").textContent = "就绪";
    $("status-pill").className = "tm-badge tm-badge-ok";
  }

  $("desktop-status-pill").textContent = st.desktop_watch_status === "active" ? "桌面端在线" : "等待桌面端联动";
  $("ffmpeg-status-val").textContent = st.ffmpeg_available ? "可用（支持 32 kbps Opus 自动抽音）" : "未安装（纯文本导入或转交桌面端）";
  $("sync-last-info").textContent = st.last_sync_at ? `最近同步：${formatTime(st.last_sync_at)}` : "尚未执行后台自动同步";

  if (!$("companion-space-slug").value && (cfg.target_space_slug || state.spaceSlug)) {
    $("companion-space-slug").value = cfg.target_space_slug || state.spaceSlug;
  }
  renderCompanionSnippet();
}

async function handleSaveConfig(event) {
  event.preventDefault();
  const btn = $("btn-save-config");
  btn.disabled = true;
  showBanner("");

  const selectedRadio = document.querySelector('input[name="auth_mode"]:checked');
  const payload = {
    auth_mode: selectedRadio ? selectedRadio.value : "manual_only",
    app_id: $("cfg-app-id").value.trim(),
    sdk_id: $("cfg-sdk-id").value.trim(),
    target_space_slug: $("cfg-target-space").value.trim(),
    enable_vfs_markdown_mirror: $("cfg-vfs-mirror").checked,
    enable_meetings_center_sink: $("cfg-meetings-sink").checked,
    allow_download_disabled_companion: $("cfg-allow-disabled").checked,
  };

  // Write-only secret fields: only transmit if user typed a new value, then clear DOM inputs immediately.
  const secretFields = [
    ["cfg-secret-id", "secret_id"],
    ["cfg-secret-key", "secret_key"],
    ["cfg-webhook-token", "webhook_token"],
    ["cfg-encoding-aes-key", "encoding_aes_key"],
    ["cfg-sts-token", "sts_token"],
    ["cfg-fdbase-pat", "fdbase_pat"],
  ];
  for (const [elId, key] of secretFields) {
    const val = $(elId).value.trim();
    if (val) payload[key] = val;
  }

  try {
    state.config = await rpc.api("PUT", "/config", { body: payload });
    for (const [elId] of secretFields) $(elId).value = "";
    state.syncStatus = await rpc.api("GET", "/sync/status");
    renderConfigAndStatus();
    showBanner("同步设置已保存（密钥已加密入库且不回显）", "success");
  } catch (err) {
    showBanner(err.message || "保存设置失败", "error");
  } finally {
    btn.disabled = false;
  }
}

async function triggerSync(mode, checkOnly) {
  showBanner("");
  try {
    const res = await rpc.api("POST", "/sync/trigger", {
      body: {
        mode,
        check_only: Boolean(checkOnly),
        space_slug: getEffectiveSpace(),
      },
    });
    showBanner(res?.message || (checkOnly ? "连通性自检通过" : `同步完成，新增 ${res?.synced_count || 0} 条记录`), "success");
    await refreshAll();
  } catch (err) {
    showBanner(err.message || "同步操作失败", "error");
  }
}

async function refreshMeetings() {
  const space = getEffectiveSpace();
  const data = await rpc.api("GET", "/meetings", {
    query: space ? { space_slug: space, limit: 50 } : { limit: 50 },
  });
  state.meetings = data?.meetings || data?.items || [];
  renderMeetings();
}

async function refreshAll() {
  const [cfg, st] = await Promise.all([
    rpc.api("GET", "/config"),
    rpc.api("GET", "/sync/status"),
  ]);
  state.config = cfg || {};
  state.syncStatus = st || {};
  renderConfigAndStatus();
  await refreshMeetings();
}

function bindEvents() {
  // Tabs + keyboard navigation
  const tabs = Array.from(document.querySelectorAll(".tm-tab"));
  tabs.forEach((btn, idx) => {
    btn.addEventListener("click", () => switchTab(btn.dataset.tab));
    btn.addEventListener("keydown", (e) => {
      if (e.key === "ArrowRight" || e.key === "ArrowLeft") {
        e.preventDefault();
        const next = tabs[(idx + (e.key === "ArrowRight" ? 1 : -1) + tabs.length) % tabs.length];
        next.focus();
        switchTab(next.dataset.tab);
      }
    });
  });

  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape") showBanner("");
  });

  $("btn-refresh").addEventListener("click", async () => {
    try {
      await refreshAll();
      showBanner("已刷新最新状态", "success");
    } catch (err) {
      showBanner(err.message || "刷新失败", "error");
    }
  });

  // Dropzone & file picker
  const dropzone = $("dropzone");
  const fileInput = $("file-input");

  $("btn-pick-file").addEventListener("click", (e) => {
    e.stopPropagation();
    fileInput.click();
  });
  dropzone.addEventListener("click", (e) => {
    if (e.target.closest("button")) return;
    fileInput.click();
  });
  dropzone.addEventListener("keydown", (e) => {
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      fileInput.click();
    }
  });
  dropzone.addEventListener("dragover", (e) => {
    e.preventDefault();
    dropzone.classList.add("is-dragover");
  });
  dropzone.addEventListener("dragleave", () => dropzone.classList.remove("is-dragover"));
  dropzone.addEventListener("drop", (e) => {
    e.preventDefault();
    dropzone.classList.remove("is-dragover");
    if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files[0]) {
      selectFile(e.dataTransfer.files[0]);
    }
  });
  fileInput.addEventListener("change", () => {
    if (fileInput.files && fileInput.files[0]) selectFile(fileInput.files[0]);
  });
  $("btn-start-upload").addEventListener("click", handleFileUpload);

  // Share URL form & companion jump
  $("form-share-url").addEventListener("submit", handleShareUrlSubmit);
  $("btn-jump-companion").addEventListener("click", () => switchTab("companion"));

  // Resource drawer navigation for recent meetings
  $("meetings-list").addEventListener("click", async (e) => {
    const btn = e.target.closest("[data-open-uri]");
    if (!btn) return;
    const uri = btn.getAttribute("data-open-uri");
    const title = btn.getAttribute("data-open-title") || "查看详情";
    try {
      await rpc.openResourceDrawer(uri, title);
    } catch (_) {
      showBanner(`资源定位：${uri}`, "info");
    }
  });

  // Companion tab controls
  $("btn-download-userscript").addEventListener("click", handleDownloadUserscript);
  $("btn-copy-userscript").addEventListener("click", handleCopyUserscript);
  $("btn-copy-snippet").addEventListener("click", () => copyText($("companion-snippet").textContent, "已复制伴侣配置串"));
  $("btn-copy-notice").addEventListener("click", () => copyText(NOTICE_COPY, "已复制合规告知话术，可粘贴到腾讯会议聊天区"));
  $("companion-base-url").addEventListener("input", renderCompanionSnippet);
  $("companion-space-slug").addEventListener("input", renderCompanionSnippet);
  $("consent-mode").addEventListener("change", renderCompanionSnippet);

  // Sync settings controls
  document.querySelectorAll('input[name="auth_mode"]').forEach((radio) => {
    radio.addEventListener("change", () => updateModeVisibility(radio.value));
  });
  $("form-sync-config").addEventListener("submit", handleSaveConfig);
  $("btn-trigger-tmeet").addEventListener("click", () => triggerSync("tmeet_cli", false));
  $("btn-check-enterprise").addEventListener("click", () => triggerSync("enterprise_aksk", true));
  $("btn-copy-webhook").addEventListener("click", () => copyText($("webhook-endpoint-code").textContent, "已复制 Webhook 回调路径"));
}

async function init() {
  bindEvents();
  renderCompanionSnippet();
  await rpc.syncTheme();
  try {
    const ctx = await rpc.getContext();
    if (ctx && ctx.spaceSlug) {
      state.spaceSlug = ctx.spaceSlug;
      $("space-pill").textContent = `空间：${ctx.spaceSlug}`;
      $("space-pill").classList.remove("is-hidden");
    }
    await refreshAll();
  } catch (err) {
    $("status-pill").textContent = "未连接";
    $("status-pill").className = "tm-badge tm-badge-warn";
    showBanner(err.message || "初始化工作台失败", "error");
    renderMeetings();
  }
}

init();
