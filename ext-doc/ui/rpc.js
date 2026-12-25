// FDBase L2 Sandboxed iframe MessageChannel RPC client for ext-doc.
// Strictly offline & sandbox-safe: zero direct network calls, zero cookie access;
// 100% routed via host MessageChannel (api_proxy, open_resource_drawer, collab_channel),
// with graceful fallback to Mode A snapshot sync or standalone offline preview.

const RPC_CHANNEL = "fdbase.shell.rpc";
const RPC_INIT_TYPE = "fdbase:rpc-init";
const RPC_THEME_EVENT = "theme_state_changed";
const API_PREFIX = "/api/v1/ext/routes/ext-doc";

export const Y_MSG_SYNC = 0;
export const Y_MSG_AWARENESS = 1;
export const Y_MSG_AUTH = 2;
export const Y_SYNC_STEP1 = 0;
export const Y_SYNC_STEP2 = 1;
export const Y_SYNC_UPDATE = 2;

export function encodeVarUint(val) {
  const out = [];
  let v = val >>> 0;
  while (v >= 0x80) {
    out.push((v & 0x7f) | 0x80);
    v >>>= 7;
  }
  out.push(v);
  return out;
}

export function decodeVarUint(bytes, offset = 0) {
  let val = 0;
  let shift = 0;
  for (let i = offset; i < bytes.length && i < offset + 5; i++) {
    const b = bytes[i];
    val |= (b & 0x7f) << shift;
    if ((b & 0x80) === 0) return { value: val >>> 0, next: i + 1 };
    shift += 7;
  }
  return null;
}

export function encodeYFrame(msgType, syncSub, payloadBytes) {
  const head = encodeVarUint(msgType);
  if (syncSub !== null && syncSub !== undefined) {
    head.push(...encodeVarUint(syncSub));
  }
  const body = payloadBytes instanceof Uint8Array ? payloadBytes : new Uint8Array(0);
  const out = new Uint8Array(head.length + body.length);
  out.set(head, 0);
  out.set(body, head.length);
  return out;
}

export function decodeYFrame(bytes) {
  if (!(bytes instanceof Uint8Array) || !bytes.length) return null;
  const first = decodeVarUint(bytes, 0);
  if (!first) return null;
  const msgType = first.value;
  let offset = first.next;
  let syncSub = null;
  if (msgType === Y_MSG_SYNC) {
    const second = decodeVarUint(bytes, offset);
    if (!second) return null;
    syncSub = second.value;
    offset = second.next;
  }
  return { msgType, syncSub, payload: bytes.subarray(offset) };
}

export function bytesToBase64(bytes) {
  let bin = "";
  for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
  return btoa(bin);
}

export function base64ToBytes(b64) {
  const bin = atob(String(b64 || "").trim());
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

export class DocHostClient {
  constructor() {
    this.port = null;
    this.seq = 1;
    this.pending = new Map();
    this.readyResolvers = [];
    this.themeListeners = [];
    this.connectListeners = [];
    this.collabListeners = [];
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
      if (typeof msg.event === "string" && msg.event.startsWith("collab_channel")) {
        for (const fn of this.collabListeners) fn(msg.event, msg.params || {});
        return;
      }
      if (msg.id !== undefined && this.pending.has(msg.id)) {
        const { resolve, reject } = this.pending.get(msg.id);
        this.pending.delete(msg.id);
        if (msg.ok) {
          resolve(msg.result);
        } else {
          const detail = msg.errorDetail || {};
          const err = new Error(detail.message || msg.error || "Host RPC error");
          err.code = detail.code || "";
          reject(err);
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

  onCollabEvent(fn) {
    this.collabListeners.push(fn);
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

  async requestCollabTicket(role = "auto", ttlSeconds) {
    const params = { role };
    if (ttlSeconds !== undefined) params.ttl_seconds = ttlSeconds;
    return this.call("request_collab_ticket", params);
  }

  async openCollabChannel(params) {
    return this.call("collab_channel_open", params);
  }

  async sendCollabFrame(channelId, bytes) {
    return this.call("collab_channel_send", {
      channelId,
      channel_id: channelId,
      data: bytes,
      base64: bytesToBase64(bytes),
    });
  }

  async closeCollabChannel(channelId, code = 1000, reason = "closed by client") {
    return this.call("collab_channel_close", {
      channelId,
      channel_id: channelId,
      code,
      reason,
    });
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
