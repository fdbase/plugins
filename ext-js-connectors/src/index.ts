// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import {
  DEFAULT_PLUGIN_SLUG,
  DEFAULT_PLUGIN_VERSION,
} from "./wire/protocol.ts";
import { createWireHttpServer, WireBridge } from "./wire/server.ts";
import { connectReverseWS, dialUDS } from "./wire/client.ts";
import type { NetsecConfig } from "./wire/netsec-fetch.ts";
import { loadVettedModule, scanConnectorDirectories, type RejectedPackage } from "./package-loader.ts";
import { ActivepiecesAdapter } from "./adapters/activepieces/runtime.ts";
import { installN8nModuleHook } from "./adapters/n8n-shim/module-hook.ts";
import { N8nCommunityAdapter } from "./adapters/n8n-shim/loader.ts";

export interface RuntimeBootstrapOptions {
  readonly transport?: string;
  readonly endpoint?: string;
  readonly socketPath?: string;
  readonly httpListen?: string;
  readonly token?: string;
  readonly hmacSecret?: string;
  readonly packageDirs?: readonly string[];
  readonly manifestPath?: string;
  readonly netsec?: NetsecConfig;
}

export interface BootstrappedRuntime {
  readonly bridge: WireBridge;
  readonly activepieces: ActivepiecesAdapter;
  readonly n8n: N8nCommunityAdapter;
  readonly rejectedPackages: readonly RejectedPackage[];
  readonly rejectedNodes: ReadonlyArray<{ packageName: string; name: string; reason: string }>;
}

/**
 * Bootstraps the dual-engine JS Connectors runtime:
 *  1. Installs clean-room Module._resolveFilename hook for n8n-workflow
 *  2. Audits all candidate connector packages via transitive SPDX gate
 *  3. Registers vetted Activepieces pieces and n8n community nodes onto WireBridge
 */
export async function bootstrapRuntime(
  opts: RuntimeBootstrapOptions = {},
): Promise<BootstrappedRuntime> {
  installN8nModuleHook();

  const manifest = loadManifest(opts.manifestPath);
  const slug =
    typeof manifest?.["slug"] === "string" && manifest["slug"].trim()
      ? manifest["slug"].trim()
      : DEFAULT_PLUGIN_SLUG;
  const version =
    typeof manifest?.["version"] === "string" && manifest["version"].trim()
      ? manifest["version"].trim()
      : DEFAULT_PLUGIN_VERSION;

  const bridge = new WireBridge({
    slug,
    version,
    transport: opts.transport ?? "reverse_ws",
    token: opts.token,
    hmacSecret: opts.hmacSecret,
    manifest,
  });

  const activepieces = new ActivepiecesAdapter({
    pluginSlug: slug,
    netsec: opts.netsec,
  });
  const n8n = new N8nCommunityAdapter({
    pluginSlug: slug,
    netsec: opts.netsec,
  });

  const scan = scanConnectorDirectories(opts.packageDirs ?? []);
  const rejectedNodes: Array<{ packageName: string; name: string; reason: string }> = [];

  for (const pkg of scan.accepted) {
    if (pkg.metadata.kind === "activepieces") {
      const mod = await loadVettedModule(pkg);
      activepieces.registerPieceModule(pkg.metadata.name, mod, bridge);
    } else if (pkg.metadata.kind === "n8n_community") {
      const loadRes = await n8n.loadCommunityPackage(pkg, bridge);
      for (const rej of loadRes.rejectedNodes) {
        rejectedNodes.push({
          packageName: pkg.metadata.name,
          name: rej.name,
          reason: rej.reason,
        });
      }
    }
  }

  return {
    bridge,
    activepieces,
    n8n,
    rejectedPackages: scan.rejected,
    rejectedNodes,
  };
}

function loadManifest(explicitPath?: string): Record<string, unknown> | undefined {
  const candidates = [
    explicitPath,
    "/etc/fdbase/fdbase-extension.json",
    path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "fdbase-extension.json"),
  ].filter((p): p is string => Boolean(p));

  for (const candidate of candidates) {
    if (fs.existsSync(candidate)) {
      try {
        return JSON.parse(fs.readFileSync(candidate, "utf8")) as Record<string, unknown>;
      } catch {
        // Ignore unreadable manifest fallback.
      }
    }
  }
  return undefined;
}

export function parseCliArgs(
  argv: readonly string[],
  env: NodeJS.ProcessEnv = process.env,
): RuntimeBootstrapOptions {
  const map = new Map<string, string>();
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i]!;
    if (arg.startsWith("--")) {
      const eq = arg.indexOf("=");
      if (eq >= 0) {
        map.set(arg.slice(2, eq), arg.slice(eq + 1));
      } else if (i + 1 < argv.length && !argv[i + 1]!.startsWith("--")) {
        map.set(arg.slice(2), argv[i + 1]!);
        i += 1;
      }
    }
  }

  const dataDir =
    map.get("data-dir") ??
    env["FDBASE_JS_DATA_DIR"] ??
    env["FDBASE_JS_CONNECTORS_DATA_DIR"] ??
    "/var/lib/fdbase-js-connectors";
  const cacheDir = map.get("offline-cache-dir") ?? env["FDBASE_JS_OFFLINE_CACHE_DIR"] ?? "";
  const extraPkgDir = map.get("packages-dir") ?? env["FDBASE_JS_PACKAGES_DIR"] ?? "";
  const fallbackPort = env["FDBASE_JS_CONNECTORS_PORT"]?.trim();
  const defaultHttpListen = fallbackPort ? `0.0.0.0:${fallbackPort}` : "0.0.0.0:8092";

  const packageDirs = [
    path.join(dataDir, "packages"),
    ...(cacheDir ? [cacheDir] : []),
    ...(extraPkgDir ? extraPkgDir.split(",").map((s) => s.trim()).filter(Boolean) : []),
  ];

  return {
    transport: map.get("transport") ?? env["FDBASE_WIRE_TRANSPORT"] ?? "reverse_ws",
    endpoint: map.get("endpoint") ?? env["FDBASE_WIRE_ENDPOINT"] ?? "ws://127.0.0.1:8080/api/v1/ext/wire/ws",
    socketPath: map.get("socket") ?? env["FDBASE_WIRE_SOCKET"] ?? "",
    httpListen: map.get("http-listen") ?? env["FDBASE_JS_HTTP_LISTEN"] ?? defaultHttpListen,
    token: map.get("token") ?? env["FDBASE_PLUGIN_TOKEN"] ?? "",
    hmacSecret: map.get("hmac-secret") ?? env["FDBASE_RPC_HMAC_SECRET"] ?? "",
    packageDirs,
    netsec: {
      httpProxy: env["HTTP_PROXY"] ?? env["http_proxy"] ?? "",
      httpsProxy: env["HTTPS_PROXY"] ?? env["https_proxy"] ?? "",
      noProxy: env["NO_PROXY"] ?? env["no_proxy"] ?? "",
    },
  };
}

function parseHostPort(listen: string): { host: string; port: number } {
  const idx = listen.lastIndexOf(":");
  if (idx < 0) {
    return { host: "0.0.0.0", port: Number(listen) || 8092 };
  }
  const host = listen.slice(0, idx) || "0.0.0.0";
  const port = Number(listen.slice(idx + 1)) || 8092;
  return { host, port };
}

async function runCli(): Promise<void> {
  const opts = parseCliArgs(process.argv.slice(2));
  const rt = await bootstrapRuntime(opts);

  const { host, port } = parseHostPort(opts.httpListen ?? "0.0.0.0:8092");
  const httpServer = createWireHttpServer(rt.bridge);
  await new Promise<void>((resolve) => httpServer.listen(port, host, resolve));

  let closeTransport: (() => void) | null = null;
  if (opts.transport === "reverse_ws" && opts.endpoint) {
    const conn = await connectReverseWS(rt.bridge, opts.endpoint, opts.token);
    closeTransport = () => conn.close();
  } else if (opts.transport === "unix_socket" && opts.socketPath) {
    const conn = await dialUDS(rt.bridge, opts.socketPath);
    closeTransport = () => conn.close();
  }

  const shutdown = (): void => {
    closeTransport?.();
    httpServer.close(() => process.exit(0));
  };
  process.once("SIGTERM", shutdown);
  process.once("SIGINT", shutdown);
}

const isMain =
  process.argv[1] !== undefined &&
  path.resolve(process.argv[1]) === path.resolve(fileURLToPath(import.meta.url));
if (isMain) {
  runCli().catch((err) => {
    console.error("ext-js-connectors fatal startup error:", err);
    process.exit(1);
  });
}
