// FDBase L2 Sandboxed iframe MessageChannel RPC client for ext-mail-archive.
// Strictly cookie-free and direct-network-free: 100% routed through host api_proxy.

const RPC_CHANNEL = "fdbase.shell.rpc";
const RPC_INIT_TYPE = "fdbase:rpc-init";
const RPC_THEME_EVENT = "theme_state_changed";
const API_PREFIX = "/api/v1/ext/routes/ext-mail-archive";

export class MailHostRPC {
  constructor() {
    this.port = null;
    this.seq = 1;
    this.pending = new Map();
    this.readyWaiters = [];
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
          const err = new Error(humanizeMailError(detail.code, detail.status || 0));
          err.code = detail.code || "HOST_RPC_ERROR";
          err.diagnostic = detail.message || msg.error || "";
          reject(err);
        }
      }
    };
    if (typeof port.start === "function") port.start();
    const waiters = this.readyWaiters.splice(0, this.readyWaiters.length);
    for (const fn of waiters) fn(port);
  }

  waitForPort(timeoutMs = 3500) {
    if (this.port) return Promise.resolve(this.port);
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        const err = new Error("请在 FDBase 工作台内打开客户邮件档案");
        err.code = "HOST_NOT_CONNECTED";
        reject(err);
      }, timeoutMs);
      this.readyWaiters.push((p) => {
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

  async syncTheme() {
    const snap = await this.call("get_theme_state", {});
    applyThemeSnapshot(snap);
    return snap;
  }

  async getContext() {
    return this.call("get_context", {});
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
      const errObj = (res && res.body && (res.body.error || res.body)) || {};
      const code = errObj.code || "";
      const status = res ? res.status : 0;
      const err = new Error(humanizeMailError(code, status));
      err.code = code || "API_ERROR";
      err.status = status;
      err.diagnostic = errObj.detail || errObj.message || "";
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

export function humanizeMailError(code, status) {
  switch (code) {
    case "MAIL_AUTH_EXPIRED":
      return "邮箱授权已过期，请前往接入邮箱重新登录恢复同步";
    case "MAIL_PROVIDER_RATE_LIMITED":
      return "邮箱服务商当前访问较频繁，系统已自动放缓同步节奏";
    case "MAIL_NOT_FOUND":
      return "未找到该往来记录，或当前账号暂无查看权限";
    case "MAIL_UNDER_LEGAL_HOLD":
      return "该邮件处于法务保全冻结期，当前无法删除或清理";
    case "MAIL_INJECTION_QUARANTINED":
      return "检测到可疑诱导指令，该内容已自动隔离以保护企业数据";
    case "MAIL_AUDIT_UNAVAILABLE":
      return "审计记录服务暂不可用，为保护隐私已暂停跨人查阅";
    case "MAIL_APPROVAL_REQUIRED":
      return "对外发送前必须先完成人工确认审批";
    default:
      break;
  }
  switch (status) {
    case 401:
      return "登录状态已过期，请刷新页面后重试";
    case 403:
      return "当前账号暂无该操作权限";
    case 404:
      return "未找到该往来记录，或当前账号暂无查看权限";
    case 409:
      return "该记录已被保护或更新，请刷新后重试";
    case 429:
      return "请求过于频繁，请稍后再试";
    default:
      return "客户邮件档案服务暂时不可用，请稍后重试";
  }
}
