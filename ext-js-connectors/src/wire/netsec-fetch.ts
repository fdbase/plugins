// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import dns from "node:dns/promises";
import http from "node:http";
import https from "node:https";
import net from "node:net";
import tls from "node:tls";
import { classifyBlockedIp, normalizeHost } from "./ip-guard.ts";

export { classifyBlockedIp };

export class NetsecBlockedError extends Error {
  readonly url: string;
  readonly reason: string;

  constructor(url: string, reason: string) {
    super(`netsec blocked outbound request to ${url}: ${reason}`);
    this.name = "NetsecBlockedError";
    this.url = url;
    this.reason = reason;
  }
}

export interface NetsecConfig {
  readonly httpProxy?: string;
  readonly httpsProxy?: string;
  readonly noProxy?: string;
  readonly timeoutMs?: number;
  readonly maxRedirects?: number;
  readonly maxResponseBytes?: number;
  readonly allowedDomains?: readonly string[];
  /**
   * Test-only escape hatch permitting loopback requests strictly to specific
   * local mock server ports (never allows 169.254.169.254, private RFC1918,
   * ULA/NAT64/mapped IPv6, or .master.key paths).
   */
  readonly allowLoopbackPortsForTest?: ReadonlySet<number>;
}

export interface NetsecRequestInit {
  readonly method?: string;
  readonly headers?: Record<string, string>;
  readonly body?: string | Buffer | Uint8Array;
  readonly timeoutMs?: number;
  readonly followRedirects?: boolean;
  readonly allowedDomains?: readonly string[];
}

export interface NetsecResponse {
  readonly status: number;
  readonly statusText: string;
  readonly headers: Record<string, string>;
  readonly body: Buffer;
  readonly url: string;
  readonly ok: boolean;
  text(): string;
  json<T = unknown>(): T;
}

export interface PinnedAddress {
  readonly address: string;
  readonly family: 4 | 6;
}

export interface SafeUrlValidation {
  readonly url: URL;
  readonly pinnedAddress?: PinnedAddress;
}

const BLOCKED_HOSTNAMES: ReadonlySet<string> = new Set([
  "localhost",
  "localhost.localdomain",
  "ip6-localhost",
  "ip6-loopback",
  "metadata.google.internal",
  "metadata.goog",
  "metadata",
  "instance-data",
  "instance-data.ec2.internal",
]);

const CROSS_ORIGIN_SENSITIVE_HEADERS: readonly string[] = [
  "authorization",
  "proxy-authorization",
  "cookie",
  "x-api-key",
];

function isAllowedTestLoopback(urlObj: URL, cfg?: NetsecConfig): boolean {
  if (!cfg?.allowLoopbackPortsForTest || cfg.allowLoopbackPortsForTest.size === 0) {
    return false;
  }
  const host = normalizeHost(urlObj.hostname);
  if (host !== "127.0.0.1" && host !== "localhost" && host !== "::1") {
    return false;
  }
  const port = Number(urlObj.port || (urlObj.protocol === "https:" ? 443 : 80));
  return cfg.allowLoopbackPortsForTest.has(port);
}

function matchesAllowedDomain(hostname: string, patterns: readonly string[]): boolean {
  const host = normalizeHost(hostname);
  for (const raw of patterns) {
    const pat = raw.trim().toLowerCase().replace(/\.+$/, "");
    if (!pat || pat === "*") continue;
    if (pat.startsWith("*.")) {
      const suffix = pat.slice(1);
      if (host.endsWith(suffix) && host.length > suffix.length) return true;
    } else if (host === pat) {
      return true;
    }
  }
  return false;
}

function decodeURIComponentSafe(input: string): string {
  try {
    return decodeURIComponent(input);
  } catch {
    return input;
  }
}

/**
 * Validates an outbound URL against SSRF, private/metadata IPv4/IPv6 ranges,
 * .master.key path exfiltration, protocol restrictions, and optional domain
 * allowlists. Returns a DNS-pinned IP for direct non-proxy connections to
 * eliminate DNS rebinding TOCTOU.
 */
export async function assertSafeOutboundUrl(
  rawUrl: string,
  cfg?: NetsecConfig,
  extraAllowedDomains?: readonly string[],
  skipDnsLookup = false,
): Promise<SafeUrlValidation> {
  if (/\.master\.key/i.test(rawUrl)) {
    throw new NetsecBlockedError(rawUrl, "forbidden reference to .master.key");
  }

  let parsed: URL;
  try {
    parsed = new URL(rawUrl);
  } catch {
    throw new NetsecBlockedError(rawUrl, "malformed URL");
  }

  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
    throw new NetsecBlockedError(rawUrl, `disallowed protocol "${parsed.protocol}"`);
  }

  const host = normalizeHost(parsed.hostname);
  if (!host) {
    throw new NetsecBlockedError(rawUrl, "empty hostname");
  }

  if (/\.master\.key/i.test(decodeURIComponentSafe(parsed.pathname + parsed.search))) {
    throw new NetsecBlockedError(rawUrl, "forbidden .master.key path segment");
  }

  const loopbackTestAllowed = isAllowedTestLoopback(parsed, cfg);

  if (!loopbackTestAllowed) {
    if (BLOCKED_HOSTNAMES.has(host) || host.endsWith(".localhost") || host.endsWith(".internal")) {
      throw new NetsecBlockedError(rawUrl, `forbidden local/metadata hostname "${host}"`);
    }

    const ipReason = classifyBlockedIp(host);
    if (ipReason) {
      throw new NetsecBlockedError(rawUrl, `blocked IP literal ${host} (${ipReason})`);
    }
  }

  const domainList = extraAllowedDomains?.length ? extraAllowedDomains : cfg?.allowedDomains;
  if (domainList && domainList.length > 0 && !loopbackTestAllowed) {
    if (!matchesAllowedDomain(host, domainList)) {
      throw new NetsecBlockedError(rawUrl, `host "${host}" is not in credential allowed_domains`);
    }
  }

  let pinnedAddress: PinnedAddress | undefined;
  if (!loopbackTestAllowed && !skipDnsLookup && net.isIP(host) === 0) {
    try {
      const addrs = await dns.lookup(host, { all: true });
      for (const addr of addrs) {
        const dnsReason = classifyBlockedIp(addr.address);
        if (dnsReason) {
          throw new NetsecBlockedError(rawUrl, `DNS resolved to blocked address ${addr.address} (${dnsReason})`);
        }
      }
      if (addrs[0] && (addrs[0].family === 4 || addrs[0].family === 6)) {
        pinnedAddress = { address: addrs[0].address, family: addrs[0].family };
      }
    } catch (err) {
      if (err instanceof NetsecBlockedError) {
        throw err;
      }
    }
  }

  return { url: parsed, pinnedAddress };
}

export function resolveProxyForUrl(target: URL, cfg?: NetsecConfig): URL | null {
  const noProxyRaw = cfg?.noProxy ?? process.env["NO_PROXY"] ?? process.env["no_proxy"] ?? "";
  if (noProxyRaw.trim()) {
    const host = normalizeHost(target.hostname);
    for (const entry of noProxyRaw.split(",")) {
      const item = entry.trim().toLowerCase().replace(/^\./, "");
      if (!item) continue;
      if (item === host || host.endsWith("." + item)) {
        return null;
      }
    }
  }

  const proxyStr =
    target.protocol === "https:"
      ? cfg?.httpsProxy ?? process.env["HTTPS_PROXY"] ?? process.env["https_proxy"] ?? ""
      : cfg?.httpProxy ?? process.env["HTTP_PROXY"] ?? process.env["http_proxy"] ?? "";
  if (!proxyStr.trim()) {
    return null;
  }
  try {
    return new URL(proxyStr.trim());
  } catch {
    return null;
  }
}

function assertHeadersSafe(url: string, headers: Record<string, string>): void {
  for (const [k, v] of Object.entries(headers)) {
    if (/\.master\.key/i.test(k) || /\.master\.key/i.test(v)) {
      throw new NetsecBlockedError(url, `forbidden .master.key reference in header "${k}"`);
    }
  }
}

function toResponse(
  status: number,
  statusText: string,
  rawHeaders: http.IncomingHttpHeaders,
  body: Buffer,
  finalUrl: string,
): NetsecResponse {
  const headers: Record<string, string> = {};
  for (const [k, v] of Object.entries(rawHeaders)) {
    if (Array.isArray(v)) {
      headers[k.toLowerCase()] = v.join(", ");
    } else if (typeof v === "string") {
      headers[k.toLowerCase()] = v;
    }
  }
  return {
    status,
    statusText,
    headers,
    body,
    url: finalUrl,
    ok: status >= 200 && status < 300,
    text: () => body.toString("utf8"),
    json: <T = unknown>() => JSON.parse(body.toString("utf8")) as T,
  };
}

function buildPinnedLookup(pinned?: PinnedAddress): http.RequestOptions["lookup"] {
  if (!pinned) {
    return undefined;
  }
  return ((
    _hostname: string,
    options: unknown,
    callback?: (err: NodeJS.ErrnoException | null, address: unknown, family?: number) => void,
  ) => {
    const cb = typeof options === "function" ? (options as typeof callback) : callback;
    const opts = typeof options === "object" && options !== null ? (options as { all?: boolean }) : {};
    if (!cb) return;
    if (opts.all) {
      cb(null, [{ address: pinned.address, family: pinned.family }]);
    } else {
      cb(null, pinned.address, pinned.family);
    }
  }) as unknown as http.RequestOptions["lookup"];
}

async function sendSingleRequest(
  target: URL,
  proxy: URL | null,
  pinnedAddress: PinnedAddress | undefined,
  method: string,
  headers: Record<string, string>,
  body: Buffer | undefined,
  timeoutMs: number,
  maxResponseBytes: number,
): Promise<NetsecResponse> {
  if (proxy && target.protocol === "https:") {
    return sendViaHttpsConnectProxy(target, proxy, method, headers, body, timeoutMs, maxResponseBytes);
  }

  return new Promise<NetsecResponse>((resolve, reject) => {
    const isHttps = !proxy && target.protocol === "https:";
    const mod = isHttps ? https : http;
    const reqHeaders: Record<string, string> = { ...headers };
    if (proxy) {
      reqHeaders["host"] = target.host;
      if (proxy.username || proxy.password) {
        const auth = Buffer.from(`${decodeURIComponent(proxy.username)}:${decodeURIComponent(proxy.password)}`).toString("base64");
        reqHeaders["proxy-authorization"] = `Basic ${auth}`;
      }
    }
    if (body && reqHeaders["content-length"] === undefined) {
      reqHeaders["content-length"] = String(body.byteLength);
    }

    const req = mod.request(
      {
        hostname: proxy ? proxy.hostname : target.hostname,
        port: proxy ? Number(proxy.port || 80) : Number(target.port || (isHttps ? 443 : 80)),
        path: proxy ? target.href : `${target.pathname}${target.search}`,
        method,
        headers: reqHeaders,
        timeout: timeoutMs,
        ...(proxy ? {} : { lookup: buildPinnedLookup(pinnedAddress) }),
      },
      (res) => collectIncomingResponse(res, target.href, maxResponseBytes, resolve, reject),
    );

    req.on("timeout", () => req.destroy(new Error(`outbound HTTP request timed out after ${timeoutMs}ms`)));
    req.on("error", reject);
    if (body) req.write(body);
    req.end();
  });
}

async function sendViaHttpsConnectProxy(
  target: URL,
  proxy: URL,
  method: string,
  headers: Record<string, string>,
  body: Buffer | undefined,
  timeoutMs: number,
  maxResponseBytes: number,
): Promise<NetsecResponse> {
  const tunnelSocket = await new Promise<net.Socket>((resolve, reject) => {
    const connectHeaders: Record<string, string> = {
      host: `${target.hostname}:${target.port || 443}`,
    };
    if (proxy.username || proxy.password) {
      const auth = Buffer.from(`${decodeURIComponent(proxy.username)}:${decodeURIComponent(proxy.password)}`).toString("base64");
      connectHeaders["proxy-authorization"] = `Basic ${auth}`;
    }
    const connectReq = http.request({
      hostname: proxy.hostname,
      port: Number(proxy.port || 80),
      method: "CONNECT",
      path: `${target.hostname}:${target.port || 443}`,
      headers: connectHeaders,
      timeout: timeoutMs,
    });
    connectReq.on("connect", (res, socket) => {
      if (res.statusCode !== 200) {
        socket.destroy();
        reject(new Error(`netsec proxy CONNECT failed with HTTP ${res.statusCode ?? 0}`));
        return;
      }
      resolve(socket);
    });
    connectReq.on("timeout", () => connectReq.destroy(new Error(`proxy CONNECT timed out after ${timeoutMs}ms`)));
    connectReq.on("error", reject);
    connectReq.end();
  });

  const tlsSocket = tls.connect({ socket: tunnelSocket, servername: target.hostname });

  return new Promise<NetsecResponse>((resolve, reject) => {
    const reqHeaders: Record<string, string> = { ...headers, host: target.host };
    if (body && reqHeaders["content-length"] === undefined) {
      reqHeaders["content-length"] = String(body.byteLength);
    }
    const req = https.request(
      {
        createConnection: () => tlsSocket,
        hostname: target.hostname,
        port: Number(target.port || 443),
        path: `${target.pathname}${target.search}`,
        method,
        headers: reqHeaders,
        timeout: timeoutMs,
      },
      (res) => collectIncomingResponse(res, target.href, maxResponseBytes, resolve, reject),
    );
    req.on("timeout", () => req.destroy(new Error(`proxied HTTPS request timed out after ${timeoutMs}ms`)));
    req.on("error", reject);
    if (body) req.write(body);
    req.end();
  });
}

function collectIncomingResponse(
  res: http.IncomingMessage,
  finalUrl: string,
  maxBytes: number,
  resolve: (value: NetsecResponse) => void,
  reject: (err: Error) => void,
): void {
  const chunks: Buffer[] = [];
  let total = 0;
  res.on("data", (chunk: Buffer) => {
    total += chunk.byteLength;
    if (total > maxBytes) {
      res.destroy(new Error(`outbound response exceeded max size ${maxBytes} bytes`));
      return;
    }
    chunks.push(chunk);
  });
  res.on("end", () => {
    resolve(toResponse(res.statusCode ?? 0, res.statusMessage ?? "", res.headers, Buffer.concat(chunks), finalUrl));
  });
  res.on("error", reject);
}

/**
 * Executes an outbound HTTP/HTTPS request strictly enforced by local SSRF
 * IPv4/IPv6/metadata/.master.key checks, DNS pinning, cross-origin redirect
 * credential stripping, and HTTP_PROXY / HTTPS_PROXY routing.
 */
export async function netsecFetch(
  rawUrl: string,
  init: NetsecRequestInit = {},
  cfg?: NetsecConfig,
): Promise<NetsecResponse> {
  const timeoutMs = init.timeoutMs ?? cfg?.timeoutMs ?? 30_000;
  const maxRedirects = init.followRedirects === false ? 0 : (cfg?.maxRedirects ?? 5);
  const maxResponseBytes = cfg?.maxResponseBytes ?? 32 * 1024 * 1024;
  let currentMethod = (init.method ?? "GET").toUpperCase();

  let currentHeaders: Record<string, string> = {};
  if (init.headers) {
    for (const [k, v] of Object.entries(init.headers)) {
      currentHeaders[k.toLowerCase()] = String(v);
    }
  }
  assertHeadersSafe(rawUrl, currentHeaders);

  let currentBody: Buffer | undefined;
  if (init.body !== undefined) {
    currentBody = typeof init.body === "string" ? Buffer.from(init.body, "utf8") : Buffer.from(init.body);
  }

  let currentUrl = rawUrl;
  for (let hop = 0; hop <= maxRedirects; hop += 1) {
    let preliminary: URL;
    try {
      preliminary = new URL(currentUrl);
    } catch {
      throw new NetsecBlockedError(currentUrl, "malformed URL");
    }
    const proxy = isAllowedTestLoopback(preliminary, cfg) ? null : resolveProxyForUrl(preliminary, cfg);
    const { url: target, pinnedAddress } = await assertSafeOutboundUrl(
      currentUrl,
      cfg,
      init.allowedDomains,
      proxy !== null,
    );

    const resp = await sendSingleRequest(
      target,
      proxy,
      pinnedAddress,
      currentMethod,
      currentHeaders,
      currentBody,
      timeoutMs,
      maxResponseBytes,
    );
    const loc = resp.headers["location"];
    if (
      loc &&
      hop < maxRedirects &&
      (resp.status === 301 || resp.status === 302 || resp.status === 303 || resp.status === 307 || resp.status === 308)
    ) {
      let nextUrl: URL;
      try {
        nextUrl = new URL(loc, target);
      } catch {
        throw new NetsecBlockedError(loc, "malformed redirect Location URL");
      }

      // Strip sensitive auth/cookie headers on cross-origin redirects to prevent token theft.
      if (nextUrl.origin !== target.origin) {
        const nextHeaders: Record<string, string> = { ...currentHeaders };
        for (const sensitive of CROSS_ORIGIN_SENSITIVE_HEADERS) {
          delete nextHeaders[sensitive];
        }
        currentHeaders = nextHeaders;
      }

      // RFC 9110: 303 (or 301/302 on POST) converts to GET without request body.
      if (
        resp.status === 303 ||
        ((resp.status === 301 || resp.status === 302) && currentMethod === "POST")
      ) {
        currentMethod = "GET";
        currentBody = undefined;
        delete currentHeaders["content-length"];
        delete currentHeaders["content-type"];
      }

      currentUrl = nextUrl.href;
      continue;
    }
    return resp;
  }

  throw new NetsecBlockedError(rawUrl, `exceeded max redirects (${maxRedirects})`);
}

export type NetsecFetchFn = (url: string, init?: NetsecRequestInit) => Promise<NetsecResponse>;

export function createNetsecFetch(cfg?: NetsecConfig): NetsecFetchFn {
  return (url: string, init?: NetsecRequestInit) => netsecFetch(url, init, cfg);
}
