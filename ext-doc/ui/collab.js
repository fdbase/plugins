// Pure Apache-2.0 client-side y-protocols binary codec (lib0 varuint/varUint8Array/varString),
// exponential-backoff reconnect + state vector sync recovery, and LexicalYjsMountAdapter contract.
// Strictly offline, zero external dependencies, safe DOM APIs only.

export const Y_MSG_SYNC = 0;
export const Y_MSG_AWARENESS = 1;
export const Y_MSG_AUTH = 2;
export const Y_MSG_QUERY_AWARENESS = 3;

export const Y_SYNC_STEP1 = 0;
export const Y_SYNC_STEP2 = 1;
export const Y_SYNC_UPDATE = 2;
export const Y_AUTH_PERMISSION_DENIED = 0;

const enc = new TextEncoder();
const dec = new TextDecoder();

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

export function concatBytes(parts) {
  let total = 0;
  for (const p of parts) total += p.length;
  const out = new Uint8Array(total);
  let pos = 0;
  for (const p of parts) {
    out.set(p, pos);
    pos += p.length;
  }
  return out;
}

export function encodeVarUint8Array(payload) {
  const body = payload instanceof Uint8Array ? payload : new Uint8Array(0);
  return concatBytes([new Uint8Array(encodeVarUint(body.length)), body]);
}

export function decodeVarUint8Array(bytes, offset = 0) {
  const lenRes = decodeVarUint(bytes, offset);
  if (!lenRes) return null;
  const end = lenRes.next + lenRes.value;
  if (end > bytes.length) return null;
  return { value: bytes.subarray(lenRes.next, end), next: end };
}

export function encodeVarString(str) {
  return encodeVarUint8Array(enc.encode(String(str || "")));
}

export function decodeVarString(bytes, offset = 0) {
  const raw = decodeVarUint8Array(bytes, offset);
  if (!raw) return null;
  return { value: dec.decode(raw.value), next: raw.next };
}

// Standard y-protocols/sync Step 1: [0, 0, varBytes(stateVector)] (default empty SV = [0] -> [0, 0, 1, 0]).
export function encodeSyncStep1(stateVector) {
  const sv = stateVector instanceof Uint8Array && stateVector.length > 0 ? stateVector : new Uint8Array([0]);
  return concatBytes([new Uint8Array([Y_MSG_SYNC, Y_SYNC_STEP1]), encodeVarUint8Array(sv)]);
}

// Standard y-protocols/sync Step 2: [0, 1, varBytes(update)].
export function encodeSyncStep2(updateBytes) {
  return concatBytes([new Uint8Array([Y_MSG_SYNC, Y_SYNC_STEP2]), encodeVarUint8Array(updateBytes)]);
}

// Standard y-protocols/sync Update: [0, 2, varBytes(update)].
export function encodeSyncUpdate(updateBytes) {
  return concatBytes([new Uint8Array([Y_MSG_SYNC, Y_SYNC_UPDATE]), encodeVarUint8Array(updateBytes)]);
}

// Standard y-protocols/awareness binary frame: [1, varBytes(count, (clientNum, clock, varString(json))...)].
export function encodeAwarenessUpdate(entries) {
  const list = Array.isArray(entries) ? entries : [];
  const inner = [new Uint8Array(encodeVarUint(list.length))];
  for (const item of list) {
    inner.push(new Uint8Array(encodeVarUint(item.clientNum >>> 0)));
    inner.push(new Uint8Array(encodeVarUint(item.clock >>> 0)));
    inner.push(encodeVarString(item.state === null ? "null" : JSON.stringify(item.state)));
  }
  return concatBytes([new Uint8Array([Y_MSG_AWARENESS]), encodeVarUint8Array(concatBytes(inner))]);
}

// Standard y-protocols QueryAwareness frame: [3].
export function encodeQueryAwareness() {
  return new Uint8Array([Y_MSG_QUERY_AWARENESS]);
}

// Standard y-protocols/auth permission-denied frame: [2, 0, varString(reason)].
export function encodeAuthPermissionDenied(reason) {
  return concatBytes([new Uint8Array([Y_MSG_AUTH, Y_AUTH_PERMISSION_DENIED]), encodeVarString(reason || "permission denied")]);
}

// Decodes standard y-protocols binary frames (and gracefully supports raw JSON payloads from lightweight peers).
export function decodeYProtocolMessage(bytes) {
  if (!(bytes instanceof Uint8Array) || !bytes.length) return null;
  const t = decodeVarUint(bytes, 0);
  if (!t) return null;
  const msgType = t.value;
  let offset = t.next;

  if (msgType === Y_MSG_SYNC) {
    const sub = decodeVarUint(bytes, offset);
    if (!sub) return null;
    offset = sub.next;
    const rawPayload = bytes.subarray(offset);
    const framed = decodeVarUint8Array(bytes, offset);
    const payload = framed && framed.next === bytes.length ? framed.value : rawPayload;
    return {
      msgType,
      syncSub: sub.value,
      payload,
      rawPayload,
      isFramed: Boolean(framed && framed.next === bytes.length),
    };
  }

  if (msgType === Y_MSG_AWARENESS) {
    const rawPayload = bytes.subarray(offset);
    const states = [];
    const framed = decodeVarUint8Array(bytes, offset);
    if (framed && framed.next === bytes.length) {
      const inner = framed.value;
      const countRes = decodeVarUint(inner, 0);
      if (countRes) {
        let pos = countRes.next;
        let ok = true;
        for (let i = 0; i < countRes.value; i++) {
          const cid = decodeVarUint(inner, pos);
          if (!cid) { ok = false; break; }
          const clk = decodeVarUint(inner, cid.next);
          if (!clk) { ok = false; break; }
          const str = decodeVarString(inner, clk.next);
          if (!str) { ok = false; break; }
          pos = str.next;
          try {
            states.push({ clientNum: cid.value, clock: clk.value, state: JSON.parse(str.value) });
          } catch (_) {
            states.push({ clientNum: cid.value, clock: clk.value, state: null });
          }
        }
        if (ok && pos === inner.length) {
          return { msgType, syncSub: null, awarenessStates: states, rawPayload };
        }
      }
    }
    // Fallback for direct JSON awareness payloads (backwards compatibility).
    try {
      const parsed = JSON.parse(dec.decode(rawPayload));
      if (parsed && typeof parsed === "object") {
        states.push({ clientNum: 0, clock: 0, state: parsed });
      }
    } catch (_) {
      // Opaque external Yjs awareness bytes.
    }
    return { msgType, syncSub: null, awarenessStates: states, rawPayload };
  }

  if (msgType === Y_MSG_AUTH) {
    const sub = decodeVarUint(bytes, offset);
    let reason = "read-only session";
    if (sub && sub.value === Y_AUTH_PERMISSION_DENIED) {
      const str = decodeVarString(bytes, sub.next);
      if (str && str.value) reason = str.value;
    }
    return { msgType, syncSub: sub ? sub.value : 0, authReason: reason, rawPayload: bytes.subarray(offset) };
  }

  return { msgType, syncSub: null, rawPayload: bytes.subarray(offset) };
}

// Deterministic client numeric ID + Lamport state vector tracker for SyncStep1 recovery.
export class CollabStateTracker {
  constructor(clientId) {
    this.clientId = String(clientId || "local");
    this.clientNum = hashClientNum(this.clientId);
    this.localClock = 0;
    this.awarenessClock = 0;
    this.vector = new Map();
  }

  bumpLocal() {
    this.localClock += 1;
    this.vector.set(this.clientNum, this.localClock);
    return this.localClock;
  }

  bumpAwareness() {
    this.awarenessClock += 1;
    return this.awarenessClock;
  }

  observePeer(clientNum, clock) {
    const cn = Number(clientNum) >>> 0;
    const clk = Number(clock) >>> 0;
    if (!cn) return;
    const prev = this.vector.get(cn) || 0;
    if (clk > prev) this.vector.set(cn, clk);
  }

  encodeStateVector() {
    const entries = Array.from(this.vector.entries());
    const parts = [new Uint8Array(encodeVarUint(entries.length))];
    for (const [cn, clk] of entries) {
      parts.push(new Uint8Array(encodeVarUint(cn)));
      parts.push(new Uint8Array(encodeVarUint(clk)));
    }
    return concatBytes(parts);
  }
}

export function hashClientNum(str) {
  let h = 2166136261 >>> 0;
  for (let i = 0; i < str.length; i++) {
    h ^= str.charCodeAt(i);
    h = Math.imul(h, 16777619) >>> 0;
  }
  return (h & 0x0fffffff) || 1;
}

// Exponential backoff reconnect controller with 4403 revocation hard-stop.
export class CollabReconnectController {
  constructor({ baseDelayMs = 800, maxDelayMs = 15000, maxAttempts = 8, onAttempt, onStateChange } = {}) {
    this.baseDelayMs = baseDelayMs;
    this.maxDelayMs = maxDelayMs;
    this.maxAttempts = maxAttempts;
    this.onAttempt = onAttempt || null;
    this.onStateChange = onStateChange || null;
    this.attempts = 0;
    this.timer = null;
    this.revoked = false;
  }

  reset() {
    this.cancel();
    this.attempts = 0;
    this.revoked = false;
  }

  cancel() {
    if (this.timer !== null) {
      clearTimeout(this.timer);
      this.timer = null;
    }
  }

  schedule(code, reason) {
    this.cancel();
    if (code === 4403) {
      this.revoked = true;
      if (this.onStateChange) this.onStateChange({ state: "revoked", code, reason: reason || "Access revoked (4403)" });
      return false;
    }
    if (this.attempts >= this.maxAttempts) {
      if (this.onStateChange) this.onStateChange({ state: "exhausted", attempts: this.attempts, maxAttempts: this.maxAttempts });
      return false;
    }
    const exp = Math.min(this.maxDelayMs, this.baseDelayMs * Math.pow(2, this.attempts));
    const jitter = Math.round(exp * (0.85 + Math.random() * 0.3));
    this.attempts += 1;
    const attempt = this.attempts;
    if (this.onStateChange) {
      this.onStateChange({ state: "reconnecting", attempt, maxAttempts: this.maxAttempts, delayMs: jitter, reason });
    }
    this.timer = setTimeout(() => {
      this.timer = null;
      if (this.onAttempt) this.onAttempt(attempt);
    }, jitter);
    return true;
  }

  retryNow() {
    if (this.revoked) return false;
    this.cancel();
    this.attempts = 0;
    if (this.onAttempt) this.onAttempt(1);
    return true;
  }
}

// --- LexicalYjsMountAdapter: Clean External Engine Bridge Contract ---
// Allows host shells or custom builds supplying MIT @lexical/yjs + yjs assets to take over
// the canvas container with zero changes to ext-doc's transport, RBAC, or .fdbdoc.md materialization.
// By default (zero external bundles), ext-doc stays on its zero-dependency built-in block editor.

let registeredLexicalYjsFactory = null;

export function registerLexicalYjsFactory(factory) {
  if (typeof factory === "function") {
    registeredLexicalYjsFactory = factory;
  }
}

export function discoverLexicalYjsFactory() {
  if (typeof registeredLexicalYjsFactory === "function") return registeredLexicalYjsFactory;
  if (typeof window !== "undefined") {
    const ext = window.__FDBASE_LEXICAL_YJS__;
    if (ext && typeof ext.createAdapter === "function") return ext.createAdapter;
    if (typeof ext === "function") return ext;
  }
  return null;
}

export class LexicalYjsMountAdapter {
  constructor({ container, sendFrame, getMarkdown, onRemoteMarkdown, onStatus } = {}) {
    this.container = container || null;
    this.sendFrame = sendFrame || (() => Promise.resolve());
    this.getMarkdown = getMarkdown || (() => "");
    this.onRemoteMarkdown = onRemoteMarkdown || (() => {});
    this.onStatus = onStatus || (() => {});
    this.activeInstance = null;
    this.frameListeners = new Set();
    this.meta = { engine: "builtin-blocks", active: false, lexicalVersion: "", yjsVersion: "" };
  }

  canMount() {
    return Boolean(discoverLexicalYjsFactory());
  }

  getEngineInfo() {
    return { ...this.meta };
  }

  async mount({ docId, roomId, role = "editor", initialMarkdown, yDoc, awareness } = {}) {
    const factory = discoverLexicalYjsFactory();
    if (!factory) {
      return { mounted: false, reason: "MIT @lexical/yjs + yjs bundle not provided; using zero-dependency built-in block editor" };
    }
    this.unmount();
    const transport = {
      sendFrame: (bytes) => this.sendFrame(bytes),
      onFrame: (fn) => {
        if (typeof fn === "function") this.frameListeners.add(fn);
        return () => this.frameListeners.delete(fn);
      },
    };
    const instance = await factory({
      container: this.container,
      docId,
      roomId,
      role,
      readOnly: role !== "editor",
      initialMarkdown: typeof initialMarkdown === "string" ? initialMarkdown : this.getMarkdown(),
      yDoc: yDoc || null,
      awareness: awareness || null,
      transport,
      onMarkdownChange: (md) => this.onRemoteMarkdown(md),
    });
    if (!instance || typeof instance.destroy !== "function") {
      throw new Error("LexicalYjsMountAdapter factory must return an object with destroy()");
    }
    this.activeInstance = instance;
    this.meta = {
      engine: "lexical-yjs",
      active: true,
      lexicalVersion: String(instance.lexicalVersion || "external"),
      yjsVersion: String(instance.yjsVersion || "external"),
    };
    this.onStatus("Mounted external @lexical/yjs engine");
    return { mounted: true, info: this.getEngineInfo() };
  }

  applyRemoteFrame(bytes) {
    if (!this.activeInstance) return false;
    if (typeof this.activeInstance.applyRemoteFrame === "function") {
      this.activeInstance.applyRemoteFrame(bytes);
    }
    for (const fn of this.frameListeners) {
      try { fn(bytes); } catch (_) {}
    }
    return true;
  }

  setReadOnly(readOnly) {
    if (this.activeInstance && typeof this.activeInstance.setReadOnly === "function") {
      this.activeInstance.setReadOnly(Boolean(readOnly));
    }
  }

  exportMarkdown() {
    if (this.activeInstance && typeof this.activeInstance.exportMarkdown === "function") {
      return this.activeInstance.exportMarkdown();
    }
    return this.getMarkdown();
  }

  unmount() {
    if (this.activeInstance) {
      try { this.activeInstance.destroy(); } catch (_) {}
      this.activeInstance = null;
    }
    this.frameListeners.clear();
    this.meta = { engine: "builtin-blocks", active: false, lexicalVersion: "", yjsVersion: "" };
  }
}
