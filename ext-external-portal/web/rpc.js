// FDBase L2 Sandboxed iframe MessageChannel RPC client for ext-external-portal.
// Primary transport: host MessageChannel api_proxy (zero cookies).
// Fallback: same-origin fetch when opened outside the host iframe in standalone mode.

const RPC_CHANNEL = "fdbase.shell.rpc";
const RPC_INIT_TYPE = "fdbase:rpc-init";
const RPC_THEME_EVENT = "theme_state_changed";
const API_PREFIX = "/api/v1/ext/routes/ext-external-portal";
export const PUBLIC_PORTAL_PREFIX = "/public/ext/ext-external-portal";

export function buildPublicPortalURL(portalURL, publicPath, token) {
  const path =
    (typeof publicPath === "string" && publicPath.trim()) ||
    (token ? `${PUBLIC_PORTAL_PREFIX}/portal?token=${encodeURIComponent(token)}` : "");
  if (typeof portalURL === "string" && portalURL.trim() !== "") {
    if (portalURL.startsWith("/") && window.location && window.location.origin && window.location.origin !== "null") {
      return `${window.location.origin}${portalURL}`;
    }
    return portalURL;
  }
  if (path && window.location && window.location.origin && window.location.origin !== "null") {
    return `${window.location.origin}${path}`;
  }
  return path;
}

export class HostRPCClient {
  constructor() {
    this.port = null;
    this.seq = 1;
    this.pending = new Map();
    this.readyResolvers = [];
    this.themeListeners = [];
    this.standaloneFallback = false;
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
    this.standaloneFallback = false;
    port.onmessage = (event) => {
      const msg = event.data;
      if (!msg || msg.channel !== RPC_CHANNEL || msg.version !== 1) return;
      if (msg.event === RPC_THEME_EVENT && msg.params) {
        applyThemeSnapshot(msg.params);
        for (const fn of this.themeListeners) fn(msg.params);
        return;
      }
      if (msg.id !== undefined && this.pending.has(msg.id)) {
        const { resolve, reject } = this.pending.get(msg.id);
        this.pending.delete(msg.id);
        if (msg.ok) {
          resolve(msg.result);
        } else {
          const detail = msg.errorDetail || {};
          reject(new Error(detail.message || msg.error || "与工作台通信失败，请刷新页面重试"));
        }
      }
    };
    if (typeof port.start === "function") port.start();
    const waiters = this.readyResolvers.splice(0, this.readyResolvers.length);
    for (const r of waiters) r(port);
  }

  _isEmbedded() {
    try {
      return window.parent !== window;
    } catch (_) {
      return true;
    }
  }

  waitForPort(timeoutMs = 2500) {
    if (this.port) return Promise.resolve(this.port);
    if (!this._isEmbedded()) {
      this.standaloneFallback = true;
      return Promise.reject(new Error("standalone"));
    }
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        this.standaloneFallback = true;
        reject(new Error("未连接到工作台容器"));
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
    try {
      return await this.call("get_context", {});
    } catch (_) {
      return { spaceSlug: "", userId: "" };
    }
  }

  async syncTheme() {
    try {
      const snap = await this.call("get_theme_state", {});
      applyThemeSnapshot(snap);
      return snap;
    } catch (_) {
      return null;
    }
  }

  async api(method, subPath, { query, body, headers } = {}) {
    const cleanSub = subPath.startsWith("/") ? subPath : `/${subPath}`;
    const fullPath = `${API_PREFIX}${cleanSub}`;
    if (!this.standaloneFallback) {
      try {
        const res = await this.call("api_proxy", {
          method: method.toUpperCase(),
          path: fullPath,
          query,
          body,
          headers,
        });
        return unwrapResponse(res);
      } catch (err) {
        if (!this.standaloneFallback) throw err;
      }
    }
    return this._directFetch(method, fullPath, { query, body, headers });
  }

  async _directFetch(method, fullPath, { query, body, headers } = {}) {
    let target = fullPath;
    if (query && typeof query === "object") {
      const qs = new URLSearchParams();
      for (const [k, v] of Object.entries(query)) {
        if (v !== undefined && v !== null && String(v) !== "") qs.set(k, String(v));
      }
      const encoded = qs.toString();
      if (encoded) target += `?${encoded}`;
    }
    const init = {
      method: method.toUpperCase(),
      headers: Object.assign({ "Content-Type": "application/json" }, headers || {}),
    };
    if (body !== undefined && init.method !== "GET" && init.method !== "HEAD") {
      init.body = JSON.stringify(body);
    }
    const resp = await fetch(target, init);
    let parsed = null;
    try {
      parsed = await resp.json();
    } catch (_) {
      parsed = null;
    }
    return unwrapResponse({ ok: resp.ok, status: resp.status, body: parsed });
  }
}

function unwrapResponse(res) {
  if (!res || !res.ok) {
    const errObj = res && res.body && res.body.error;
    const msg =
      (errObj && typeof errObj === "object" && errObj.message) ||
      (typeof errObj === "string" && errObj) ||
      mapStatusError(res ? res.status : 0);
    const err = new Error(msg);
    err.code = errObj && errObj.code ? errObj.code : "ERR";
    err.status = res ? res.status : 0;
    throw err;
  }
  return res.body;
}

export function applyThemeSnapshot(snapshot) {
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

function mapStatusError(status) {
  switch (status) {
    case 401:
      return "登录状态已过期，请刷新页面后重试";
    case 403:
      return "当前账号没有执行该操作的权限";
    case 404:
      return "未找到目标对账单据或争议记录";
    case 409:
      return "单据状态不允许此操作，请刷新后重试";
    default:
      return "服务暂时不可用，请稍后重试";
  }
}
