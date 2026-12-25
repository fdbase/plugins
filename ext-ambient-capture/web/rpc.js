// FDBase L2 Sandboxed iframe MessageChannel RPC client for ext-ambient-capture.
// Primary transport routes through host api_proxy (zero cookie access); falls back to same-origin relative fetch outside iframe.

const RPC_CHANNEL = "fdbase.shell.rpc";
const RPC_INIT_TYPE = "fdbase:rpc-init";
const RPC_THEME_EVENT = "theme_state_changed";
const API_PREFIX = "/api/v1/ext/routes/ext-ambient-capture";

export class HostRPCClient {
  constructor() {
    this.port = null;
    this.useDirectFallback = false;
    this.seq = 1;
    this.pending = new Map();
    this.readyResolvers = [];
    this.themeListeners = [];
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
    this.useDirectFallback = false;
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
          reject(new Error(detail.message || msg.error || "连接工作台失败，请刷新页面重试"));
        }
      }
    };
    if (typeof port.start === "function") port.start();
    const waiters = this.readyResolvers.splice(0, this.readyResolvers.length);
    for (const r of waiters) r(port);
  }

  waitForPort(timeoutMs = 1200) {
    if (this.port) return Promise.resolve(this.port);
    if (this.useDirectFallback || window.parent === window) {
      this.useDirectFallback = true;
      return Promise.resolve(null);
    }
    return new Promise((resolve) => {
      const timer = setTimeout(() => {
        this.useDirectFallback = true;
        resolve(null);
      }, timeoutMs);
      this.readyResolvers.push((p) => {
        clearTimeout(timer);
        resolve(p);
      });
    });
  }

  async call(method, params) {
    const port = await this.waitForPort();
    if (!port) return null;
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
    const res = await this.call("get_context", {});
    return res || {};
  }

  async syncTheme() {
    const snap = await this.call("get_theme_state", {});
    if (snap) {
      applyThemeSnapshot(snap);
      return snap;
    }
    const prefersDark = window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches;
    applyThemeSnapshot({ mode: prefersDark ? "dark" : "light" });
    return { mode: prefersDark ? "dark" : "light" };
  }

  async api(method, subPath, { query, body, headers } = {}) {
    const cleanSub = subPath.startsWith("/") ? subPath : `/${subPath}`;
    const port = await this.waitForPort();
    if (port) {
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
      return res.body;
    }
    return this._directFetch(method, cleanSub, { query, body, headers });
  }

  async _directFetch(method, cleanSub, { query, body, headers } = {}) {
    const qs = buildQueryString(query);
    const url = `${API_PREFIX}${cleanSub}${qs ? `?${qs}` : ""}`;
    const init = {
      method: method.toUpperCase(),
      headers: Object.assign({ Accept: "application/json" }, headers || {}),
    };
    if (body !== undefined && body !== null && init.method !== "GET" && init.method !== "HEAD") {
      init.headers["Content-Type"] = "application/json";
      init.body = typeof body === "string" ? body : JSON.stringify(body);
    }
    const resp = await fetch(url, init);
    let data = null;
    try {
      data = await resp.json();
    } catch (_) {
      data = null;
    }
    if (!resp.ok) {
      throw buildApiError(resp.status, data);
    }
    return data;
  }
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

function buildQueryString(query) {
  if (!query || typeof query !== "object") return "";
  const sp = new URLSearchParams();
  for (const [k, v] of Object.entries(query)) {
    if (v !== undefined && v !== null && String(v).trim() !== "") {
      sp.set(k, String(v));
    }
  }
  return sp.toString();
}

function buildApiError(status, body) {
  let msg = "";
  if (body && typeof body === "object") {
    if (typeof body.error === "string") {
      msg = body.error;
    } else if (body.error && typeof body.error.message === "string") {
      msg = body.error.message;
    }
  }
  const err = new Error(msg || mapStatusError(status));
  err.status = status;
  return err;
}

function mapStatusError(status) {
  switch (status) {
    case 400:
      return "提交的内容格式有误，请检查后重试";
    case 401:
      return "登录状态已过期，请刷新页面后重试";
    case 403:
      return "你没有当前操作权限";
    case 404:
      return "未找到对应的单据草稿";
    case 409:
      return "该单据状态已变更，已无法重复执行此操作";
    case 413:
      return "提交的文字内容过大，请精简后再试";
    case 422:
      return "存在必须先核对处理的问题，请修改草稿或勾选人工核实后再确认";
    default:
      return "服务暂时不可用，请稍后重试";
  }
}
