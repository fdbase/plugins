// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import fs from "node:fs";
import path from "node:path";
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";
import {
  auditPackageTree,
  SpdxViolationError,
  type SpdxAuditReport,
} from "./spdx-guard.ts";

export type ConnectorKind = "activepieces" | "n8n_community";

export interface PackageMetadata {
  readonly name: string;
  readonly version: string;
  readonly license: string;
  readonly dir: string;
  readonly kind: ConnectorKind;
  readonly main?: string;
  readonly n8n?: {
    readonly nodes?: readonly string[];
    readonly credentials?: readonly string[];
  };
}

export interface DiscoveredPackage {
  readonly metadata: PackageMetadata;
  readonly audit: SpdxAuditReport;
}

export interface RejectedPackage {
  readonly dir: string;
  readonly name: string;
  readonly reason: string;
  readonly audit?: SpdxAuditReport;
}

export interface PackageScanResult {
  readonly accepted: readonly DiscoveredPackage[];
  readonly rejected: readonly RejectedPackage[];
}

export interface LoadModuleOptions {
  readonly beforeLoadN8n?: () => void;
}

function readPackageJson(dir: string): Record<string, unknown> | null {
  const pkgPath = path.join(dir, "package.json");
  if (!fs.existsSync(pkgPath)) {
    return null;
  }
  try {
    const raw = JSON.parse(fs.readFileSync(pkgPath, "utf8")) as unknown;
    return raw && typeof raw === "object" && !Array.isArray(raw)
      ? (raw as Record<string, unknown>)
      : null;
  } catch {
    return null;
  }
}

export function classifyConnectorPackage(pkg: Record<string, unknown>): ConnectorKind | null {
  const name = typeof pkg["name"] === "string" ? pkg["name"].trim() : "";
  const n8nMeta = pkg["n8n"];
  if (n8nMeta && typeof n8nMeta === "object" && !Array.isArray(n8nMeta)) {
    const rec = n8nMeta as Record<string, unknown>;
    if (Array.isArray(rec["nodes"]) || Array.isArray(rec["credentials"])) {
      return "n8n_community";
    }
  }
  if (/^(?:@[^/]+\/)?n8n-nodes-/.test(name)) {
    return "n8n_community";
  }
  if (name.startsWith("@activepieces/piece-") || /^piece-/.test(name)) {
    return "activepieces";
  }
  const apMeta = pkg["activepieces"];
  if (apMeta && typeof apMeta === "object") {
    return "activepieces";
  }
  const keywords = pkg["keywords"];
  if (Array.isArray(keywords)) {
    const lower = keywords.map((k) => String(k).toLowerCase());
    if (lower.includes("activepieces-piece") || lower.includes("activepieces")) {
      return "activepieces";
    }
    if (lower.includes("n8n-community-node-package")) {
      return "n8n_community";
    }
  }
  return null;
}

function collectCandidatePackageDirs(rootDir: string): string[] {
  const absRoot = path.resolve(rootDir);
  if (!fs.existsSync(absRoot)) {
    return [];
  }
  const candidates: string[] = [];
  const seen = new Set<string>();

  const addIfPackage = (dir: string): boolean => {
    const pkgPath = path.join(dir, "package.json");
    if (!fs.existsSync(pkgPath)) {
      return false;
    }
    const pkg = readPackageJson(dir);
    if (!pkg || !classifyConnectorPackage(pkg)) {
      return false;
    }
    const real = fs.realpathSync(dir);
    if (!seen.has(real)) {
      seen.add(real);
      candidates.push(real);
    }
    return true;
  };

  // Case 1: rootDir itself is a connector package.
  if (addIfPackage(absRoot)) {
    return candidates;
  }

  // Case 2: rootDir contains packages, scoped folders (@scope/pkg), or node_modules/.
  const searchRoots = [absRoot];
  const nm = path.join(absRoot, "node_modules");
  if (fs.existsSync(nm)) {
    searchRoots.push(nm);
  }
  const pkgsSub = path.join(absRoot, "packages");
  if (fs.existsSync(pkgsSub)) {
    searchRoots.push(pkgsSub);
  }

  for (const base of searchRoots) {
    let entries: fs.Dirent[];
    try {
      entries = fs.readdirSync(base, { withFileTypes: true });
    } catch {
      continue;
    }
    for (const entry of entries) {
      if (entry.name.startsWith(".") || entry.name === "node_modules") {
        continue;
      }
      const child = path.join(base, entry.name);
      if (!entry.isDirectory() && !entry.isSymbolicLink()) {
        continue;
      }
      if (entry.name.startsWith("@")) {
        try {
          const scopedEntries = fs.readdirSync(child, { withFileTypes: true });
          for (const sub of scopedEntries) {
            if (sub.name.startsWith(".")) {
              continue;
            }
            addIfPackage(path.join(child, sub.name));
          }
        } catch {
          // Ignore unreadable scope folder.
        }
      } else {
        addIfPackage(child);
      }
    }
  }

  return candidates;
}

/**
 * Inspects and SPDX-verifies a single local connector package directory without executing it.
 */
export function inspectConnectorPackage(pkgDir: string, searchRoot?: string): DiscoveredPackage {
  const absDir = path.resolve(pkgDir);
  const audit = auditPackageTree(absDir, searchRoot ?? absDir);
  if (!audit.allowed) {
    const summary = audit.violations.map((v) => `${v.packageName}: ${v.reason}`).join("; ");
    throw new SpdxViolationError(`SPDX gate blocked package at ${absDir}: ${summary}`, audit);
  }

  const pkg = readPackageJson(absDir);
  if (!pkg) {
    throw new Error(`Invalid package.json at ${absDir}`);
  }
  const kind = classifyConnectorPackage(pkg);
  if (!kind) {
    throw new Error(`Package "${String(pkg["name"] ?? absDir)}" is neither an Activepieces piece nor an n8n community package`);
  }

  const n8nRaw = pkg["n8n"];
  let n8nMeta: PackageMetadata["n8n"];
  if (n8nRaw && typeof n8nRaw === "object" && !Array.isArray(n8nRaw)) {
    const rec = n8nRaw as Record<string, unknown>;
    n8nMeta = {
      nodes: Array.isArray(rec["nodes"]) ? rec["nodes"].map(String) : undefined,
      credentials: Array.isArray(rec["credentials"]) ? rec["credentials"].map(String) : undefined,
    };
  }

  return {
    metadata: {
      name: typeof pkg["name"] === "string" ? pkg["name"] : path.basename(absDir),
      version: typeof pkg["version"] === "string" ? pkg["version"] : "0.0.0",
      license: typeof pkg["license"] === "string" ? pkg["license"] : "",
      dir: fs.realpathSync(absDir),
      kind,
      main: typeof pkg["main"] === "string" ? pkg["main"] : undefined,
      n8n: n8nMeta,
    },
    audit,
  };
}

/**
 * Scans one or more offline/local directories or npm cache roots.
 * Every discovered package MUST pass the transitive SPDX gate before being returned.
 */
export function scanConnectorDirectories(dirs: readonly string[]): PackageScanResult {
  const accepted: DiscoveredPackage[] = [];
  const rejected: RejectedPackage[] = [];
  const seen = new Set<string>();

  for (const rawDir of dirs) {
    const trimmed = rawDir.trim();
    if (!trimmed) {
      continue;
    }
    const candidates = collectCandidatePackageDirs(trimmed);
    for (const candidateDir of candidates) {
      if (seen.has(candidateDir)) {
        continue;
      }
      seen.add(candidateDir);
      const pkg = readPackageJson(candidateDir);
      const pkgName = typeof pkg?.["name"] === "string" ? pkg["name"] : path.basename(candidateDir);
      try {
        accepted.push(inspectConnectorPackage(candidateDir, trimmed));
      } catch (err) {
        if (err instanceof SpdxViolationError) {
          rejected.push({
            dir: candidateDir,
            name: pkgName,
            reason: err.message,
            audit: err.report,
          });
        } else {
          rejected.push({
            dir: candidateDir,
            name: pkgName,
            reason: err instanceof Error ? err.message : String(err),
          });
        }
      }
    }
  }

  return { accepted, rejected };
}

/**
 * Safely imports an already-vetted JS/TS/CJS/ESM entry file inside a package.
 * Prevents path traversal outside the package directory.
 */
export async function loadVettedModule(
  pkg: DiscoveredPackage,
  relEntry?: string,
  opts?: LoadModuleOptions,
): Promise<Record<string, unknown>> {
  if (!pkg.audit.allowed) {
    throw new SpdxViolationError(
      `Refusing to load unvetted package ${pkg.metadata.name}`,
      pkg.audit,
    );
  }
  if (pkg.metadata.kind === "n8n_community" && opts?.beforeLoadN8n) {
    opts.beforeLoadN8n();
  }

  const targetRel = relEntry ?? pkg.metadata.main ?? "index.js";
  const resolvedEntry = path.resolve(pkg.metadata.dir, targetRel);
  const pkgRootPrefix = pkg.metadata.dir.endsWith(path.sep)
    ? pkg.metadata.dir
    : pkg.metadata.dir + path.sep;
  if (resolvedEntry !== pkg.metadata.dir && !resolvedEntry.startsWith(pkgRootPrefix)) {
    throw new Error(`Entry path "${targetRel}" escapes package root "${pkg.metadata.dir}"`);
  }

  const ext = path.extname(resolvedEntry).toLowerCase();
  const pkgJson = readPackageJson(pkg.metadata.dir);
  const isEsm = ext === ".mjs" || (ext === ".js" && pkgJson?.["type"] === "module") || ext === ".ts";

  if (!isEsm) {
    const req = createRequire(path.join(pkg.metadata.dir, "package.json"));
    // Clear cache for deterministic reload in tests/hot-reload.
    const resolved = req.resolve(resolvedEntry);
    delete req.cache[resolved];
    const mod = req(resolved) as unknown;
    return normalizeModuleExports(mod);
  }

  const mod = (await import(pathToFileURL(resolvedEntry).href)) as unknown;
  return normalizeModuleExports(mod);
}

function normalizeModuleExports(mod: unknown): Record<string, unknown> {
  if (mod && typeof mod === "object") {
    return mod as Record<string, unknown>;
  }
  return { default: mod };
}
