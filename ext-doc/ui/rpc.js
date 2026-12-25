// FDBase L2 Sandboxed iframe MessageChannel RPC client for ext-doc.
// Strictly offline & sandbox-safe: zero direct network calls, zero cookie access;
// 100% routed via host MessageChannel api_proxy and open_resource_drawer,
// with graceful fallback to standalone offline preview outside FDBase.

const RPC_CHANNEL = "fdbase.shell.rpc";
const RPC_INIT_TYPE = "fdbase:rpc-init";
const RPC_THEME_EVENT = "theme_state_changed";
const API_PREFIX = "/api/v1/ext/routes/ext-doc";

export class DocHostClient {
  constructor() {
    this.port = null;
    this.seq = 1;
    this.pending = new Map();
    this.readyResolvers = [];
    this.themeListeners = [];
    this.connectListeners = [];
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
          reject(new Error(detail.message || msg.error || "Host RPC error"));
        }
      }
    };
    if (typeof port.start === "function") port.start();
    const waiters = this.readyResolvers.splice(0, this.readyResolvers.length);
    for (const r of waiters) r(port);
    for (const fn of this.connectListeners) fn(port);
  }

  isConnected() {
    return Boolean(this.port);
  }

  onConnect(fn) {
    this.connectListeners.push(fn);
  }

  waitForPort(timeoutMs = 350) {
    if (this.port) return Promise.resolve(this.port);
    return new Promise((resolve) => {
      const timer = setTimeout(() => resolve(null), timeoutMs);
      this.readyResolvers.push((p) => {
        clearTimeout(timer);
        resolve(p);
      });
    });
  }

  async call(method, params) {
    const port = await this.waitForPort(2500);
    if (!port) {
      throw new Error("FDBase host bridge unavailable");
    }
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
    const snap = await this.call("get_theme_state", {});
    applyThemeSnapshot(snap);
    return snap;
  }

  async openResourceDrawer(uri, title, anchor) {
    const params = { uri, title };
    if (anchor) params.anchor = anchor;
    return this.call("open_resource_drawer", params);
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
      const errObj = res && res.body && res.body.error;
      const msg = (errObj && errObj.message) || `API request failed (${res ? res.status : 0})`;
      const err = new Error(msg);
      err.status = res ? res.status : 0;
      err.payload = res ? res.body : null;
      throw err;
    }
    return res.body;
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
