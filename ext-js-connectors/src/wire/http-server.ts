// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import crypto from "node:crypto";
import http from "node:http";
import {
  DEFAULT_MAX_FRAME_SIZE,
  HEADER_PLUGIN_TOKEN,
  HEADER_RPC_SIGNATURE,
  JSONRPC_VERSION,
  RpcErrorCode,
  type Frame,
  type HealthStatus,
} from "./protocol.ts";
import type { DispatchOutput } from "./client.ts";

export interface HttpBridgeTarget {
  readonly transport: string;
  readonly token: string;
  readonly hmacSecret: string;
  healthStatus(): HealthStatus;
  dispatch(method: string, params: unknown): Promise<DispatchOutput>;
}

export interface HttpServerOptions {
  readonly enableRpcEndpoint?: boolean;
}

function getHeaderSingle(req: http.IncomingMessage, name: string): string {
  const val = req.headers[name.toLowerCase()];
  if (Array.isArray(val)) {
    return (val[0] ?? "").trim();
  }
  return typeof val === "string" ? val.trim() : "";
}

function extractRequestToken(req: http.IncomingMessage): string {
  const direct = getHeaderSingle(req, HEADER_PLUGIN_TOKEN);
  if (direct) {
    return direct;
  }
  const auth = getHeaderSingle(req, "authorization");
  if (auth.length > 7 && auth.slice(0, 7).toLowerCase() === "bearer ") {
    return auth.slice(7).trim();
  }
  return "";
}

function constantTimeStringEqual(a: string, b: string): boolean {
  const bufA = Buffer.from(a, "utf8");
  const bufB = Buffer.from(b, "utf8");
  if (bufA.byteLength !== bufB.byteLength) {
    return false;
  }
  return crypto.timingSafeEqual(bufA, bufB);
}

export function signHmacSha256(secret: string, body: Buffer | string): string {
  const mac = crypto.createHmac("sha256", secret).update(body).digest("hex");
  return `sha256=${mac}`;
}

function verifyHmacSha256(secret: string, body: Buffer, headerValue: string): boolean {
  const expected = signHmacSha256(secret, body);
  return constantTimeStringEqual(headerValue.trim().toLowerCase(), expected.toLowerCase());
}

/**
 * Verifies Bearer / X-FDBase-Plugin-Token or X-FDBase-Signature (HMAC-SHA256)
 * on HTTP /rpc requests. Fails closed if neither token nor HMAC secret is configured.
 */
export function verifyHttpRpcAuth(
  req: http.IncomingMessage,
  rawBody: Buffer,
  token: string,
  hmacSecret: string,
): { ok: boolean; status: number; reason?: string } {
  if (!token && !hmacSecret) {
    return { ok: false, status: 503, reason: "wire auth token or hmac secret not configured" };
  }

  if (token) {
    const gotTok = extractRequestToken(req);
    if (gotTok && constantTimeStringEqual(gotTok, token)) {
      const sigHdr = getHeaderSingle(req, HEADER_RPC_SIGNATURE);
      if (hmacSecret && sigHdr && !verifyHmacSha256(hmacSecret, rawBody, sigHdr)) {
        return { ok: false, status: 401, reason: "invalid HMAC signature" };
      }
      return { ok: true, status: 200 };
    }
  }

  if (hmacSecret) {
    const sigHdr = getHeaderSingle(req, HEADER_RPC_SIGNATURE);
    if (sigHdr && verifyHmacSha256(hmacSecret, rawBody, sigHdr)) {
      return { ok: true, status: 200 };
    }
  }

  return { ok: false, status: 401, reason: "unauthorized" };
}

/**
 * Creates the HTTP server exposing GET /healthz and (when enabled) POST /rpc
 * with Bearer/Token/HMAC-SHA256 authentication and 16 MiB body cap.
 */
export function createWireHttpServer(
  bridge: HttpBridgeTarget,
  opts: HttpServerOptions = {},
): http.Server {
  const rpcEnabled =
    opts.enableRpcEndpoint ??
    (bridge.transport === "streamable_http" || bridge.transport === "http");

  return http.createServer((req, res) => {
    const urlPath = (req.url ?? "/").split("?")[0];
    if (urlPath === "/healthz" && req.method === "GET") {
      const payload = JSON.stringify(bridge.healthStatus());
      res.writeHead(200, { "content-type": "application/json" });
      res.end(payload);
      return;
    }

    if (urlPath === "/rpc" && rpcEnabled) {
      if (req.method !== "POST") {
        res.writeHead(405, { "content-type": "application/json" });
        res.end(JSON.stringify({ error: "method not allowed" }));
        return;
      }
      const chunks: Buffer[] = [];
      let total = 0;
      let tooLarge = false;

      req.on("data", (chunk: Buffer) => {
        total += chunk.byteLength;
        if (total > DEFAULT_MAX_FRAME_SIZE) {
          tooLarge = true;
          req.destroy();
          return;
        }
        chunks.push(chunk);
      });

      req.on("end", () => {
        if (tooLarge) {
          res.writeHead(413, { "content-type": "application/json" });
          res.end(JSON.stringify({ error: "payload exceeds 16 MiB frame limit" }));
          return;
        }
        const rawBody = Buffer.concat(chunks);
        const auth = verifyHttpRpcAuth(req, rawBody, bridge.token, bridge.hmacSecret);
        if (!auth.ok) {
          res.writeHead(auth.status, { "content-type": "application/json" });
          res.end(JSON.stringify({ error: auth.reason ?? "unauthorized" }));
          return;
        }

        let frame: Frame;
        try {
          frame = JSON.parse(rawBody.toString("utf8")) as Frame;
        } catch {
          const errFrame: Frame = {
            jsonrpc: JSONRPC_VERSION,
            error: { code: RpcErrorCode.ParseError, message: "invalid JSON-RPC payload" },
          };
          res.writeHead(200, { "content-type": "application/json" });
          res.end(JSON.stringify(errFrame));
          return;
        }

        void bridge.dispatch(frame.method ?? "", frame.params).then((out) => {
          const respFrame: Frame = {
            jsonrpc: JSONRPC_VERSION,
            id: frame.id,
            ...(out.error ? { error: out.error } : { result: out.result }),
            ...(out.attachments && out.attachments.length > 0 ? { attachments: out.attachments } : {}),
          };
          res.writeHead(200, { "content-type": "application/json" });
          res.end(JSON.stringify(respFrame));
        });
      });
      return;
    }

    res.writeHead(404, { "content-type": "application/json" });
    res.end(JSON.stringify({ error: "not found" }));
  });
}
