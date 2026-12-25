// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import assert from "node:assert/strict";
import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import {
  HEADER_PLUGIN_TOKEN,
  HEADER_RPC_SIGNATURE,
  JSONRPC_VERSION,
  WireMethod,
  type Frame,
} from "../src/wire/protocol.ts";
import { createWireHttpServer, signHmacSha256, WireBridge } from "../src/wire/server.ts";
import { connectReverseWS, dialUDS, encodeLengthPrefixedFrame } from "../src/wire/client.ts";
import { NetsecBlockedError, netsecFetch } from "../src/wire/netsec-fetch.ts";
import { sanitizeCredentialsForConnector } from "../src/wire/host-rpc.ts";
import { parseCliArgs } from "../src/index.ts";

/** Minimal RFC 6455 text-frame WebSocket server helper for Reverse WS tests. */
function encodeWsTextFrame(text: string): Buffer {
  const payload = Buffer.from(text, "utf8");
  const len = payload.byteLength;
  if (len < 126) {
    return Buffer.concat([Buffer.from([0x81, len]), payload]);
  }
  const hdr = Buffer.alloc(4);
  hdr[0] = 0x81;
  hdr[1] = 126;
  hdr.writeUInt16BE(len, 2);
  return Buffer.concat([hdr, payload]);
}

function decodeWsClientFrames(buf: Buffer): { frames: string[]; rest: Buffer } {
  const frames: string[] = [];
  let offset = 0;
  while (offset + 2 <= buf.byteLength) {
    const b1 = buf[offset + 1]!;
    const masked = (b1 & 0x80) !== 0;
    let payloadLen = b1 & 0x7f;
    let headerLen = 2;
    if (payloadLen === 126) {
      if (offset + 4 > buf.byteLength) break;
      payloadLen = buf.readUInt16BE(offset + 2);
      headerLen = 4;
    } else if (payloadLen === 127) {
      if (offset + 10 > buf.byteLength) break;
      payloadLen = Number(buf.readBigUInt64BE(offset + 2));
      headerLen = 10;
    }
    const maskLen = masked ? 4 : 0;
    if (offset + headerLen + maskLen + payloadLen > buf.byteLength) break;
    const payload = Buffer.alloc(payloadLen);
    if (masked) {
      const mask = buf.subarray(offset + headerLen, offset + headerLen + 4);
      const raw = buf.subarray(offset + headerLen + 4, offset + headerLen + 4 + payloadLen);
      for (let i = 0; i < payloadLen; i += 1) {
        payload[i] = raw[i]! ^ mask[i % 4]!;
      }
    } else {
      buf.copy(payload, 0, offset + headerLen, offset + headerLen + payloadLen);
    }
    const opcode = buf[offset]! & 0x0f;
    if (opcode === 0x01) {
      frames.push(payload.toString("utf8"));
    }
    offset += headerLen + maskLen + payloadLen;
  }
  return { frames, rest: buf.subarray(offset) };
}

test("netsecFetch blocks SSRF private/loopback/metadata IPs, IPv6 ULA/loopback, and .master.key", async () => {
  const blockedUrls = [
    "http://169.254.169.254/latest/meta-data/",
    "http://127.0.0.1:8080/api/v1/secrets",
    "http://10.0.0.1/internal",
    "http://172.16.5.4/admin",
    "http://172.31.255.1/admin",
    "http://192.168.1.10/router",
    "http://[::1]:8080/healthz",
    "http://[0::1]:8080/healthz",
    "http://[::0:1]:8080/healthz",
    "http://[0:0:0:0:0:ffff:127.0.0.1]/mapped-full",
    "http://[::169.254.169.254]/v4-compat",
    "http://[::ffff:0:169.254.169.254]/v4-translated",
    "http://[64:ff9b::169.254.169.254]/nat64",
    "http://[64:ff9b:1::1]/nat64-local",
    "http://[fec0::1]/site-local",
    "http://[2002:7f00:0001::1]/6to4-loopback",
    "http://[fc00::1]/ula",
    "http://[fd12:3456::1]/ula",
    "http://[::ffff:127.0.0.1]/mapped",
    "http://[::ffff:169.254.169.254]/mapped-meta",
    "http://metadata.google.internal/computeMetadata/v1/",
    "http://localhost/local",
    "https://api.example.com/files/.master.key",
    "not-a-valid-url",
  ];

  for (const url of blockedUrls) {
    await assert.rejects(
      () => netsecFetch(url),
      NetsecBlockedError,
      `expected SSRF/netsec block for ${url}`,
    );
  }

  await assert.rejects(
    () =>
      netsecFetch("https://api.example.com/ok", {
        headers: { "X-Path": "/data/.master.key" },
      }),
    NetsecBlockedError,
  );
});

test("netsecFetch routes outbound HTTP requests through configured HTTP_PROXY", async () => {
  const seenProxyUrls: string[] = [];
  const proxyServer = http.createServer((req, res) => {
    seenProxyUrls.push(req.url ?? "");
    res.writeHead(200, { "content-type": "application/json" });
    res.end(JSON.stringify({ proxied: true, url: req.url }));
  });

  await new Promise<void>((resolve) => proxyServer.listen(0, "127.0.0.1", resolve));
  const proxyAddr = proxyServer.address() as net.AddressInfo;
  try {
    const resp = await netsecFetch(
      "http://api.public-example.test/v1/ping",
      { method: "GET" },
      { httpProxy: `http://127.0.0.1:${proxyAddr.port}` },
    );
    assert.equal(resp.status, 200);
    assert.deepEqual(resp.json(), { proxied: true, url: "http://api.public-example.test/v1/ping" });
    assert.deepEqual(seenProxyUrls, ["http://api.public-example.test/v1/ping"]);
  } finally {
    proxyServer.close();
  }
});

test("Wire HTTP /healthz and /rpc enforce Bearer, X-FDBase-Plugin-Token, and HMAC-SHA256 auth", async () => {
  const token = "wire-secret-tok-123";
  const hmacSecret = "hmac-secret-456";
  const bridge = new WireBridge({
    slug: "ext-js-connectors",
    transport: "streamable_http",
    token,
    hmacSecret,
  });

  const server = createWireHttpServer(bridge, { enableRpcEndpoint: true });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const port = (server.address() as net.AddressInfo).port;
  const allowPorts = new Set([port]);

  try {
    // 1. /healthz works without auth
    const health = await netsecFetch(`http://127.0.0.1:${port}/healthz`, {}, { allowLoopbackPortsForTest: allowPorts });
    assert.equal(health.status, 200);
    assert.equal(health.json<{ healthy: boolean }>().healthy, true);

    const rpcBody = JSON.stringify({ jsonrpc: JSONRPC_VERSION, id: 1, method: WireMethod.ToolList, params: {} });

    // 2. Unauthenticated /rpc rejected with 401
    const unauth = await netsecFetch(
      `http://127.0.0.1:${port}/rpc`,
      { method: "POST", body: rpcBody },
      { allowLoopbackPortsForTest: allowPorts },
    );
    assert.equal(unauth.status, 401);

    // 3. Bearer token accepted
    const bearerOk = await netsecFetch(
      `http://127.0.0.1:${port}/rpc`,
      {
        method: "POST",
        headers: { Authorization: `Bearer ${token}` },
        body: rpcBody,
      },
      { allowLoopbackPortsForTest: allowPorts },
    );
    assert.equal(bearerOk.status, 200);
    assert.equal(bearerOk.json<Frame>().id, 1);

    // 4. HMAC-SHA256 signature accepted without token
    const sig = signHmacSha256(hmacSecret, rpcBody);
    const hmacOk = await netsecFetch(
      `http://127.0.0.1:${port}/rpc`,
      {
        method: "POST",
        headers: { [HEADER_RPC_SIGNATURE]: sig },
        body: rpcBody,
      },
      { allowLoopbackPortsForTest: allowPorts },
    );
    assert.equal(hmacOk.status, 200);

    // 5. Tampered HMAC rejected
    const hmacBad = await netsecFetch(
      `http://127.0.0.1:${port}/rpc`,
      {
        method: "POST",
        headers: { [HEADER_RPC_SIGNATURE]: "sha256=0000" },
        body: rpcBody,
      },
      { allowLoopbackPortsForTest: allowPorts },
    );
    assert.equal(hmacBad.status, 401);
  } finally {
    server.close();
  }
});

test("Wire Reverse WS full-duplex handshake, inbound tool.list, and outbound event.emit", async () => {
  let seenTokenHeader = "";
  let seenEventEmit: unknown = null;
  const openServerSockets: net.Socket[] = [];

  const wsServer = http.createServer();
  wsServer.on("upgrade", (req, socket) => {
    seenTokenHeader = String(req.headers[HEADER_PLUGIN_TOKEN.toLowerCase()] ?? "");
    const key = req.headers["sec-websocket-key"];
    const accept = crypto
      .createHash("sha1")
      .update(`${key}258EAFA5-E914-47DA-95CA-C5AB0DC85B11`)
      .digest("base64");
    socket.write(
      [
        "HTTP/1.1 101 Switching Protocols",
        "Upgrade: websocket",
        "Connection: Upgrade",
        `Sec-WebSocket-Accept: ${accept}`,
        "\r\n",
      ].join("\r\n"),
    );

    openServerSockets.push(socket as net.Socket);
    let buf: Buffer = Buffer.alloc(0);
    socket.on("data", (chunk: Buffer) => {
      buf = Buffer.concat([buf, chunk]);
      const decoded = decodeWsClientFrames(buf);
      buf = decoded.rest;
      for (const txt of decoded.frames) {
        const frame = JSON.parse(txt) as Frame;
        if (frame.method === WireMethod.PluginRegister) {
          socket.write(
            encodeWsTextFrame(
              JSON.stringify({
                jsonrpc: JSONRPC_VERSION,
                id: frame.id,
                result: { accepted: true, plugin_slug: "ext-js-connectors", protocol_version: "fdbase.wire/v2" },
              }),
            ),
          );
        } else if (frame.method === WireMethod.EventEmit) {
          seenEventEmit = frame.params;
          socket.write(
            encodeWsTextFrame(
              JSON.stringify({
                jsonrpc: JSONRPC_VERSION,
                id: frame.id,
                result: {
                  accepted: true,
                  event_id: "evt-1",
                  event_type: (frame.params as { event_type: string }).event_type,
                  emitted_at: new Date().toISOString(),
                },
              }),
            ),
          );
        }
      }
    });
  });

  await new Promise<void>((resolve) => wsServer.listen(0, "127.0.0.1", resolve));
  const port = (wsServer.address() as net.AddressInfo).port;
  const bridge = new WireBridge({ slug: "ext-js-connectors", transport: "reverse_ws" });

  try {
    const conn = await connectReverseWS(bridge, `ws://127.0.0.1:${port}/api/v1/ext/wire/ws`, "ws-tok-999");
    assert.equal(seenTokenHeader, "ws-tok-999");
    assert.equal(conn.registerResult.accepted, true);

    const ack = await bridge.emitEvent({
      event_type: "ext.ext-js-connectors.trigger.fired",
      payload: { hello: "ws" },
    });
    assert.equal(ack.accepted, true);
    assert.deepEqual((seenEventEmit as { payload: unknown }).payload, { hello: "ws" });

    conn.close();
  } finally {
    for (const s of openServerSockets) {
      s.destroy();
    }
    wsServer.close();
  }
});

test("Wire UDS 4-byte big-endian framed transport registers and handles bidirectional RPC", async () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "fdb-uds-"));
  const sockPath = path.join(tmpDir, "wire.sock");
  let sawRegisterSlug = "";
  let healthRespPromiseResolve: ((frame: Frame) => void) | null = null;
  const healthRespPromise = new Promise<Frame>((resolve) => {
    healthRespPromiseResolve = resolve;
  });

  const server = net.createServer((sock) => {
    let buf = Buffer.alloc(0);
    sock.on("data", (chunk: Buffer) => {
      buf = Buffer.concat([buf, chunk]);
      while (buf.byteLength >= 4) {
        const size = buf.readUInt32BE(0);
        if (buf.byteLength < 4 + size) break;
        const payload = buf.subarray(4, 4 + size);
        buf = buf.subarray(4 + size);
        const frame = JSON.parse(payload.toString("utf8")) as Frame;
        if (frame.method === WireMethod.PluginRegister) {
          sawRegisterSlug = (frame.params as { plugin_slug: string }).plugin_slug;
          const resp = Buffer.from(
            JSON.stringify({
              jsonrpc: JSONRPC_VERSION,
              id: frame.id,
              result: { accepted: true, plugin_slug: sawRegisterSlug, protocol_version: "fdbase.wire/v2" },
            }),
            "utf8",
          );
          sock.write(encodeLengthPrefixedFrame(resp));

          // Send inbound Host -> Plugin plugin.health request
          const req = Buffer.from(
            JSON.stringify({ jsonrpc: JSONRPC_VERSION, id: 77, method: WireMethod.PluginHealth, params: {} }),
            "utf8",
          );
          sock.write(encodeLengthPrefixedFrame(req));
        } else if (frame.id === 77) {
          healthRespPromiseResolve?.(frame);
        }
      }
    });
  });

  await new Promise<void>((resolve) => server.listen(sockPath, resolve));
  const bridge = new WireBridge({ slug: "ext-js-connectors", transport: "unix_socket" });

  try {
    const conn = await dialUDS(bridge, sockPath);
    assert.equal(sawRegisterSlug, "ext-js-connectors");
    assert.equal(conn.registerResult?.accepted, true);

    const healthFrame = await healthRespPromise;
    assert.equal((healthFrame.result as { healthy: boolean }).healthy, true);

    conn.close();
  } finally {
    server.close();
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("netsecFetch strips auth/cookie headers on cross-origin redirect and converts POST->302/303 to GET", async () => {
  let targetReqMethod = "";
  let targetReqBody = "";
  let targetReqHeaders: http.IncomingHttpHeaders = {};

  const destServer = http.createServer((req, res) => {
    targetReqMethod = req.method ?? "";
    targetReqHeaders = req.headers;
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      targetReqBody = Buffer.concat(chunks).toString("utf8");
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ reached: true }));
    });
  });

  await new Promise<void>((resolve) => destServer.listen(0, "127.0.0.1", resolve));
  const destPort = (destServer.address() as net.AddressInfo).port;

  const srcServer = http.createServer((req, res) => {
    const status = req.url === "/303" ? 303 : 302;
    res.writeHead(status, { location: `http://127.0.0.1:${destPort}/final` });
    res.end();
  });

  await new Promise<void>((resolve) => srcServer.listen(0, "127.0.0.1", resolve));
  const srcPort = (srcServer.address() as net.AddressInfo).port;
  const allowPorts = new Set([srcPort, destPort]);

  try {
    // POST -> 302 cross-origin (different port = different origin)
    const resp302 = await netsecFetch(
      `http://127.0.0.1:${srcPort}/302`,
      {
        method: "POST",
        headers: {
          Authorization: "Bearer super-secret-oauth-token",
          "Proxy-Authorization": "Basic c2VjcmV0",
          Cookie: "sid=secret-cookie",
          "X-Api-Key": "api-secret",
          "X-Custom": "safe-header",
        },
        body: JSON.stringify({ secret: "body" }),
      },
      { allowLoopbackPortsForTest: allowPorts },
    );
    assert.equal(resp302.status, 200);
    assert.equal(targetReqMethod, "GET", "POST -> 302 must switch to GET");
    assert.equal(targetReqBody, "", "POST -> 302 must clear request body");
    assert.equal(targetReqHeaders["authorization"], undefined, "Authorization must be stripped cross-origin");
    assert.equal(targetReqHeaders["proxy-authorization"], undefined, "Proxy-Authorization must be stripped cross-origin");
    assert.equal(targetReqHeaders["cookie"], undefined, "Cookie must be stripped cross-origin");
    assert.equal(targetReqHeaders["x-api-key"], undefined, "X-Api-Key must be stripped cross-origin");
    assert.equal(targetReqHeaders["x-custom"], "safe-header");

    // PUT -> 303 cross-origin
    const resp303 = await netsecFetch(
      `http://127.0.0.1:${srcPort}/303`,
      {
        method: "PUT",
        headers: { Authorization: "Bearer another-secret" },
        body: "payload",
      },
      { allowLoopbackPortsForTest: allowPorts },
    );
    assert.equal(resp303.status, 200);
    assert.equal(targetReqMethod, "GET", "PUT -> 303 must switch to GET");
    assert.equal(targetReqBody, "");
    assert.equal(targetReqHeaders["authorization"], undefined);
  } finally {
    srcServer.close();
    destServer.close();
  }
});

test("sanitizeCredentialsForConnector strips camelCase, snake_case, suffixed secrets, and nested arrays", () => {
  const sanitized = sanitizeCredentialsForConnector({
    access_token: "ok-snake",
    accessToken: "ok-camel",
    client_secret: "drop-1",
    clientSecret: "drop-2",
    oauthClientSecret: "drop-3",
    google_client_secret: "drop-4",
    refresh_token: "drop-5",
    refreshToken: "drop-6",
    vendorRefreshToken: "drop-7",
    nested: {
      clientSecret: "drop-nested",
      token: "keep-nested",
    },
    accounts: [
      { id: "a1", refreshToken: "drop-arr-1", clientSecret: "drop-arr-2", label: "keep" },
      [{ oauth_refresh_token: "drop-deep-arr", ok: true }],
    ],
  });

  assert.equal(sanitized["access_token"], "ok-snake");
  assert.equal(sanitized["accessToken"], "ok-camel");
  assert.equal(sanitized["client_secret"], undefined);
  assert.equal(sanitized["clientSecret"], undefined);
  assert.equal(sanitized["oauthClientSecret"], undefined);
  assert.equal(sanitized["google_client_secret"], undefined);
  assert.equal(sanitized["refresh_token"], undefined);
  assert.equal(sanitized["refreshToken"], undefined);
  assert.equal(sanitized["vendorRefreshToken"], undefined);
  assert.deepEqual(sanitized["nested"], { token: "keep-nested" });
  assert.deepEqual(sanitized["accounts"], [{ id: "a1", label: "keep" }, [{ ok: true }]]);
});

test("parseCliArgs supports both FDBASE_JS_* and FDBASE_JS_CONNECTORS_* deploy env vars", () => {
  const compat = parseCliArgs([], {
    FDBASE_JS_CONNECTORS_DATA_DIR: "/mnt/js-data",
    FDBASE_JS_CONNECTORS_PORT: "9092",
  });
  assert.equal(compat.httpListen, "0.0.0.0:9092");
  assert.deepEqual(compat.packageDirs, ["/mnt/js-data/packages"]);

  const explicit = parseCliArgs([], {
    FDBASE_JS_DATA_DIR: "/var/lib/explicit",
    FDBASE_JS_CONNECTORS_DATA_DIR: "/mnt/ignored",
    FDBASE_JS_HTTP_LISTEN: "127.0.0.1:8100",
    FDBASE_JS_CONNECTORS_PORT: "9092",
  });
  assert.equal(explicit.httpListen, "127.0.0.1:8100");
  assert.deepEqual(explicit.packageDirs, ["/var/lib/explicit/packages"]);
});
