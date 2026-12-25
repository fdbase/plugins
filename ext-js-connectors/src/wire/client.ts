// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import net from "node:net";
import {
  DEFAULT_MAX_FRAME_SIZE,
  HEADER_PLUGIN_TOKEN,
  JSONRPC_VERSION,
  RpcErrorCode,
  WireMethod,
  WireRPCError,
  type AttachmentRef,
  type Frame,
  type HostCaller,
  type RegisterResult,
  type RPCError,
} from "./protocol.ts";

export interface DispatchOutput {
  readonly result?: unknown;
  readonly error?: RPCError;
  readonly attachments?: AttachmentRef[];
}

export interface BridgeDispatcher {
  registerPayload(): unknown;
  setHostCaller(caller: HostCaller | null): void;
  dispatch(method: string, params: unknown): Promise<DispatchOutput>;
}

interface PendingCall {
  readonly resolve: (frame: Frame) => void;
  readonly reject: (err: Error) => void;
  readonly timer: NodeJS.Timeout;
}

/**
 * Full-duplex JSON-RPC 2.0 session multiplexing inbound Host -> Plugin RPCs
 * and outbound Plugin -> Host CallHost requests over Reverse WS or UDS.
 */
export class PeerSession implements HostCaller {
  private readonly bridge: BridgeDispatcher;
  private readonly writeRaw: (raw: Buffer) => Promise<void>;
  private readonly closeUnderlying: () => void;
  private readonly pending = new Map<number, PendingCall>();
  private nextId = 0;
  private closed = false;

  constructor(
    bridge: BridgeDispatcher,
    writeRaw: (raw: Buffer) => Promise<void>,
    closeUnderlying: () => void,
  ) {
    this.bridge = bridge;
    this.writeRaw = writeRaw;
    this.closeUnderlying = closeUnderlying;
  }

  async callHost<TResult = unknown>(
    method: string,
    params: unknown,
    timeoutMs = 30_000,
  ): Promise<TResult> {
    if (this.closed) {
      throw new Error("wire client: peer session closed");
    }
    this.nextId += 1;
    const id = this.nextId;

    const frame: Frame = {
      jsonrpc: JSONRPC_VERSION,
      id,
      method,
      params,
    };

    const promise = new Promise<Frame>((resolve, reject) => {
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new Error(`wire client: ${method} timed out after ${timeoutMs}ms`));
      }, timeoutMs);
      timer.unref();
      this.pending.set(id, { resolve, reject, timer });
    });

    try {
      await this.sendFrame(frame);
    } catch (err) {
      const entry = this.pending.get(id);
      if (entry) {
        clearTimeout(entry.timer);
        this.pending.delete(id);
      }
      throw err;
    }

    const resp = await promise;
    if (resp.error) {
      throw new WireRPCError(resp.error.code, resp.error.message, resp.error.data);
    }
    return resp.result as TResult;
  }

  async sendFrame(frame: Frame): Promise<void> {
    const raw = Buffer.from(JSON.stringify(frame), "utf8");
    if (raw.byteLength > DEFAULT_MAX_FRAME_SIZE) {
      throw new Error(
        `wire client: outbound frame size ${raw.byteLength} exceeds ${DEFAULT_MAX_FRAME_SIZE} bytes`,
      );
    }
    await this.writeRaw(raw);
  }

  handleIncomingRaw(raw: Buffer): void {
    if (raw.byteLength > DEFAULT_MAX_FRAME_SIZE) {
      return;
    }
    let frame: Frame;
    try {
      frame = JSON.parse(raw.toString("utf8")) as Frame;
    } catch {
      return;
    }

    // Response to an outbound Plugin -> Host CallHost request.
    if (!frame.method && typeof frame.id === "number" && frame.id !== 0) {
      const entry = this.pending.get(frame.id);
      if (entry) {
        clearTimeout(entry.timer);
        this.pending.delete(frame.id);
        entry.resolve(frame);
      }
      return;
    }

    // Inbound Host -> Plugin request.
    if (typeof frame.method === "string" && frame.method.length > 0) {
      void this.handleInboundRequest(frame);
    }
  }

  private async handleInboundRequest(req: Frame): Promise<void> {
    let out: DispatchOutput;
    try {
      out = await this.bridge.dispatch(req.method!, req.params);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      out = {
        error: {
          code: RpcErrorCode.InternalError,
          message,
        },
      };
    }

    if (typeof req.id !== "number" || req.id === 0) {
      return;
    }

    const resp: Frame = {
      jsonrpc: JSONRPC_VERSION,
      id: req.id,
      ...(out.error ? { error: out.error } : { result: out.result }),
      ...(out.attachments && out.attachments.length > 0 ? { attachments: out.attachments } : {}),
    };
    try {
      await this.sendFrame(resp);
    } catch {
      // Ignore send errors on closing session.
    }
  }

  close(reason = "peer session closed"): void {
    if (this.closed) {
      return;
    }
    this.closed = true;
    for (const [id, entry] of this.pending) {
      clearTimeout(entry.timer);
      entry.reject(new Error(`wire client: ${reason}`));
      this.pending.delete(id);
    }
    this.closeUnderlying();
  }
}

export interface ReverseWSConnection {
  readonly session: PeerSession;
  readonly registerResult: RegisterResult;
  readonly closed: Promise<void>;
  close(): void;
}

/**
 * Connects to the FDBase host over Reverse WebSocket using Node 22 native
 * WebSocket with X-FDBase-Plugin-Token header authentication.
 */
export async function connectReverseWS(
  bridge: BridgeDispatcher,
  endpoint: string,
  token?: string,
  registerTimeoutMs = 10_000,
): Promise<ReverseWSConnection> {
  const headers: Record<string, string> = {};
  if (token?.trim()) {
    headers[HEADER_PLUGIN_TOKEN] = token.trim();
  }

  // Node 22 undici WebSocket accepts { headers } as second argument.
  const WebSocketCtor = globalThis.WebSocket as unknown as new (
    url: string,
    options?: { headers?: Record<string, string> },
  ) => WebSocket;
  const ws = new WebSocketCtor(endpoint, Object.keys(headers).length > 0 ? { headers } : undefined);

  await new Promise<void>((resolve, reject) => {
    const onOpen = (): void => {
      ws.removeEventListener("error", onError);
      resolve();
    };
    const onError = (): void => {
      ws.removeEventListener("open", onOpen);
      reject(new Error(`wire client: failed to dial reverse ws "${endpoint}"`));
    };
    ws.addEventListener("open", onOpen, { once: true });
    ws.addEventListener("error", onError, { once: true });
  });

  const session = new PeerSession(
    bridge,
    async (raw: Buffer) => {
      if (ws.readyState !== ws.OPEN) {
        throw new Error("wire client: websocket not open");
      }
      ws.send(raw.toString("utf8"));
    },
    () => {
      if (ws.readyState === ws.OPEN || ws.readyState === ws.CONNECTING) {
        ws.close(1000, "shutdown");
      }
    },
  );

  bridge.setHostCaller(session);

  ws.addEventListener("message", (evt: MessageEvent) => {
    const data = evt.data;
    if (typeof data === "string") {
      session.handleIncomingRaw(Buffer.from(data, "utf8"));
    } else if (data instanceof ArrayBuffer) {
      session.handleIncomingRaw(Buffer.from(data));
    } else if (ArrayBuffer.isView(data)) {
      session.handleIncomingRaw(Buffer.from(data.buffer, data.byteOffset, data.byteLength));
    }
  });

  const closed = new Promise<void>((resolve) => {
    ws.addEventListener(
      "close",
      () => {
        session.close("websocket closed");
        bridge.setHostCaller(null);
        resolve();
      },
      { once: true },
    );
  });

  let registerResult: RegisterResult;
  try {
    registerResult = await session.callHost<RegisterResult>(
      WireMethod.PluginRegister,
      bridge.registerPayload(),
      registerTimeoutMs,
    );
  } catch (err) {
    session.close("plugin.register failed");
    bridge.setHostCaller(null);
    throw err;
  }

  return {
    session,
    registerResult,
    closed,
    close: () => session.close("client shutdown"),
  };
}

/**
 * Encodes a payload with the 4-byte big-endian length prefix used by FDBase UDS wire v2.
 */
export function encodeLengthPrefixedFrame(raw: Buffer): Buffer {
  if (raw.byteLength === 0 || raw.byteLength > DEFAULT_MAX_FRAME_SIZE) {
    throw new Error(`wire client: invalid UDS frame length ${raw.byteLength}`);
  }
  const out = Buffer.allocUnsafe(4 + raw.byteLength);
  out.writeUInt32BE(raw.byteLength, 0);
  raw.copy(out, 4);
  return out;
}

export interface UDSConnection {
  readonly session: PeerSession;
  readonly registerResult?: RegisterResult;
  readonly closed: Promise<void>;
  close(): void;
}

/**
 * Attaches a full-duplex 4-byte big-endian length-prefixed JSON-RPC 2.0 session
 * onto a connected net.Socket (Unix Domain Socket).
 */
export async function serveUDSConn(
  bridge: BridgeDispatcher,
  socket: net.Socket,
  initiateHandshake = true,
  registerTimeoutMs = 10_000,
): Promise<UDSConnection> {
  const session = new PeerSession(
    bridge,
    async (raw: Buffer) => {
      const packet = encodeLengthPrefixedFrame(raw);
      await new Promise<void>((resolve, reject) => {
        socket.write(packet, (err) => (err ? reject(err) : resolve()));
      });
    },
    () => {
      socket.destroy();
    },
  );

  bridge.setHostCaller(session);

  let buf: Buffer = Buffer.alloc(0);
  socket.on("data", (chunk: Buffer) => {
    buf = buf.byteLength === 0 ? chunk : Buffer.concat([buf, chunk]);
    while (buf.byteLength >= 4) {
      const size = buf.readUInt32BE(0);
      if (size === 0 || size > DEFAULT_MAX_FRAME_SIZE) {
        session.close(`invalid UDS frame length ${size}`);
        return;
      }
      if (buf.byteLength < 4 + size) {
        break;
      }
      const payload = buf.subarray(4, 4 + size);
      buf = buf.subarray(4 + size);
      session.handleIncomingRaw(payload);
    }
  });

  const closed = new Promise<void>((resolve) => {
    socket.once("close", () => {
      session.close("uds socket closed");
      bridge.setHostCaller(null);
      resolve();
    });
    socket.once("error", () => {
      session.close("uds socket error");
      bridge.setHostCaller(null);
    });
  });

  let registerResult: RegisterResult | undefined;
  if (initiateHandshake) {
    try {
      registerResult = await session.callHost<RegisterResult>(
        WireMethod.PluginRegister,
        bridge.registerPayload(),
        registerTimeoutMs,
      );
    } catch (err) {
      session.close("uds plugin.register failed");
      bridge.setHostCaller(null);
      throw err;
    }
  }

  return {
    session,
    registerResult,
    closed,
    close: () => session.close("uds client shutdown"),
  };
}

/**
 * Dials a Unix Domain Socket and runs the full-duplex FDBase ext/wire v2 session.
 */
export async function dialUDS(
  bridge: BridgeDispatcher,
  socketPath: string,
  registerTimeoutMs = 10_000,
): Promise<UDSConnection> {
  const socket = await new Promise<net.Socket>((resolve, reject) => {
    const sock = net.createConnection({ path: socketPath });
    sock.once("connect", () => {
      sock.removeListener("error", onErr);
      resolve(sock);
    });
    const onErr = (err: Error): void => reject(err);
    sock.once("error", onErr);
  });
  return serveUDSConn(bridge, socket, true, registerTimeoutMs);
}
