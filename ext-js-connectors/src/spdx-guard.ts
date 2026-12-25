// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import fs from "node:fs";
import path from "node:path";
import {
  ALLOWED_OSI_LICENSES,
  evaluateSpdxExpression,
  extractLicenseString,
  type SpdxEvaluation,
} from "./spdx-expr.ts";

export { ALLOWED_OSI_LICENSES, evaluateSpdxExpression, type SpdxEvaluation };

/**
 * Hard-blocked package names (exact matches and scope prefixes).
 * Proprietary / Sustainable Use License packages are never allowed in runtime
 * dependencies or installed node_modules trees.
 */
export const FORBIDDEN_EXACT_PACKAGES: ReadonlySet<string> = new Set([
  "n8n-workflow",
  "n8n-core",
  "n8n-nodes-base",
  "n8n",
  "n8n-cli",
]);

export const FORBIDDEN_PACKAGE_PREFIXES: readonly string[] = [
  "@n8n/",
];

const POISON_LICENSE_FILE_PATTERNS: readonly { pattern: RegExp; reason: string }[] = [
  { pattern: /sustainable\s+use\s+license/i, reason: "Sustainable Use License (SUL) detected in LICENSE file" },
  { pattern: /licenseref-n8n/i, reason: "LicenseRef-n8n detected in LICENSE file" },
  { pattern: /n8n\s+enterprise\s+license/i, reason: "n8n Enterprise License detected in LICENSE file" },
  { pattern: /gnu\s+affero\s+general\s+public\s+license/i, reason: "AGPL detected in LICENSE file" },
  { pattern: /gnu\s+general\s+public\s+license/i, reason: "GPL detected in LICENSE file" },
  { pattern: /server\s+side\s+public\s+license/i, reason: "SSPL detected in LICENSE file" },
  { pattern: /business\s+source\s+license/i, reason: "BSL detected in LICENSE file" },
];

export interface AuditedPackage {
  readonly name: string;
  readonly version: string;
  readonly dir: string;
  readonly license: string;
  readonly licenseFiles: readonly string[];
  readonly isRoot: boolean;
}

export interface SpdxViolation {
  readonly packageName: string;
  readonly packageDir: string;
  readonly license: string;
  readonly reason: string;
}

export interface SpdxAuditReport {
  readonly allowed: boolean;
  readonly rootDir: string;
  readonly auditedPackages: readonly AuditedPackage[];
  readonly violations: readonly SpdxViolation[];
}

export class SpdxViolationError extends Error {
  readonly report: SpdxAuditReport;

  constructor(message: string, report: SpdxAuditReport) {
    super(message);
    this.name = "SpdxViolationError";
    this.report = report;
  }
}

export function isForbiddenPackageName(pkgName: string): boolean {
  const normalized = pkgName.trim().toLowerCase();
  if (!normalized) {
    return false;
  }
  if (FORBIDDEN_EXACT_PACKAGES.has(normalized)) {
    return true;
  }
  return FORBIDDEN_PACKAGE_PREFIXES.some((prefix) => normalized.startsWith(prefix));
}

function inspectLicenseFiles(pkgDir: string): { files: string[]; violation?: string } {
  let entries: fs.Dirent[];
  try {
    entries = fs.readdirSync(pkgDir, { withFileTypes: true });
  } catch {
    return { files: [] };
  }
  const files: string[] = [];
  for (const entry of entries) {
    if (!entry.isFile()) {
      continue;
    }
    if (!/^(license|licence|copying|notice)(\.[a-z0-9_-]+)?$/i.test(entry.name)) {
      continue;
    }
    files.push(entry.name);
    if (/^notice/i.test(entry.name)) {
      continue;
    }
    try {
      const text = fs.readFileSync(path.join(pkgDir, entry.name), "utf8").slice(0, 32_768);
      for (const rule of POISON_LICENSE_FILE_PATTERNS) {
        if (rule.pattern.test(text)) {
          return { files, violation: `${entry.name}: ${rule.reason}` };
        }
      }
    } catch {
      return { files, violation: `unable to read ${entry.name} for compliance inspection` };
    }
  }
  return { files };
}

function readPackageJson(pkgDir: string): Record<string, unknown> | null {
  const pkgPath = path.join(pkgDir, "package.json");
  if (!fs.existsSync(pkgPath)) {
    return null;
  }
  try {
    const parsed = JSON.parse(fs.readFileSync(pkgPath, "utf8")) as unknown;
    return parsed && typeof parsed === "object" && !Array.isArray(parsed)
      ? (parsed as Record<string, unknown>)
      : null;
  } catch {
    return null;
  }
}

function listNodeModulesPackages(nodeModulesDir: string): string[] {
  if (!fs.existsSync(nodeModulesDir)) {
    return [];
  }
  const found: string[] = [];
  let entries: fs.Dirent[];
  try {
    entries = fs.readdirSync(nodeModulesDir, { withFileTypes: true });
  } catch {
    return found;
  }
  for (const entry of entries) {
    if (entry.name.startsWith(".")) {
      continue;
    }
    const full = path.join(nodeModulesDir, entry.name);
    if (entry.name.startsWith("@")) {
      try {
        const scoped = fs.readdirSync(full, { withFileTypes: true });
        for (const sub of scoped) {
          if (sub.name.startsWith(".")) continue;
          const subPath = path.join(full, sub.name);
          if (fs.existsSync(path.join(subPath, "package.json"))) {
            found.push(subPath);
          }
        }
      } catch {
        // Ignore unreadable scope directory.
      }
    } else if (fs.existsSync(path.join(full, "package.json"))) {
      found.push(full);
    }
  }
  return found;
}

function resolveDependencyDir(fromDir: string, depName: string, stopRoot: string): string | null {
  let current = fromDir;
  const resolvedStop = path.resolve(stopRoot);
  while (true) {
    const candidate = path.join(current, "node_modules", depName);
    if (fs.existsSync(path.join(candidate, "package.json"))) {
      return candidate;
    }
    const parent = path.dirname(current);
    if (parent === current || !path.resolve(current).startsWith(resolvedStop)) {
      break;
    }
    current = parent;
  }
  return null;
}

/**
 * Recursively audits a package directory and its entire transitive node_modules
 * dependency graph before any JavaScript module is loaded.
 */
export function auditPackageTree(rootPackageDir: string, extraSearchRoot?: string): SpdxAuditReport {
  const absRoot = path.resolve(rootPackageDir);
  const stopRoot = extraSearchRoot ? path.resolve(extraSearchRoot) : absRoot;
  const auditedPackages: AuditedPackage[] = [];
  const violations: SpdxViolation[] = [];
  const visited = new Set<string>();
  const queue: Array<{ dir: string; isRoot: boolean }> = [{ dir: absRoot, isRoot: true }];

  while (queue.length > 0) {
    const item = queue.shift()!;
    let realDir: string;
    try {
      realDir = fs.realpathSync(item.dir);
    } catch {
      violations.push({
        packageName: path.basename(item.dir),
        packageDir: item.dir,
        license: "",
        reason: "package directory does not exist or is unreadable",
      });
      continue;
    }
    if (visited.has(realDir)) continue;
    visited.add(realDir);

    const pkg = readPackageJson(realDir);
    if (!pkg) {
      violations.push({
        packageName: path.basename(realDir),
        packageDir: realDir,
        license: "",
        reason: "missing or invalid package.json",
      });
      continue;
    }

    const pkgName = typeof pkg["name"] === "string" ? pkg["name"].trim() : path.basename(realDir);
    const pkgVersion = typeof pkg["version"] === "string" ? pkg["version"].trim() : "0.0.0";
    const rawLicense = pkg["license"] ?? pkg["licenses"];
    const licenseStr = extractLicenseString(rawLicense);
    const licenseCheck = evaluateSpdxExpression(rawLicense);
    const fileAudit = inspectLicenseFiles(realDir);

    auditedPackages.push({
      name: pkgName,
      version: pkgVersion,
      dir: realDir,
      license: licenseStr,
      licenseFiles: fileAudit.files,
      isRoot: item.isRoot,
    });

    if (isForbiddenPackageName(pkgName)) {
      violations.push({
        packageName: pkgName,
        packageDir: realDir,
        license: licenseStr,
        reason: `forbidden proprietary/SUL package "${pkgName}" is hard-blocked`,
      });
    }
    if (!licenseCheck.allowed) {
      violations.push({
        packageName: pkgName,
        packageDir: realDir,
        license: licenseStr,
        reason: licenseCheck.reason ?? `disallowed license "${licenseStr}"`,
      });
    }
    if (fileAudit.violation) {
      violations.push({
        packageName: pkgName,
        packageDir: realDir,
        license: licenseStr,
        reason: fileAudit.violation,
      });
    }

    for (const depField of ["dependencies", "optionalDependencies"] as const) {
      const deps = pkg[depField];
      if (!deps || typeof deps !== "object" || Array.isArray(deps)) continue;
      for (const depName of Object.keys(deps as Record<string, unknown>)) {
        if (isForbiddenPackageName(depName)) {
          violations.push({
            packageName: depName,
            packageDir: realDir,
            license: "",
            reason: `package "${pkgName}" declares forbidden runtime dependency "${depName}" in ${depField}`,
          });
          continue;
        }
        const resolved = resolveDependencyDir(realDir, depName, stopRoot);
        if (resolved) queue.push({ dir: resolved, isRoot: false });
      }
    }

    for (const nestedDir of listNodeModulesPackages(path.join(realDir, "node_modules"))) {
      queue.push({ dir: nestedDir, isRoot: false });
    }
  }

  return { allowed: violations.length === 0, rootDir: absRoot, auditedPackages, violations };
}

/**
 * Throws SpdxViolationError if the package or any transitive dependency fails
 * the OSI permissive license check or matches the forbidden package denylist.
 */
export function assertPackageSpdxCompliant(rootPackageDir: string, extraSearchRoot?: string): SpdxAuditReport {
  const report = auditPackageTree(rootPackageDir, extraSearchRoot);
  if (!report.allowed) {
    const summary = report.violations.map((v) => `${v.packageName}: ${v.reason}`).join("; ");
    throw new SpdxViolationError(`SPDX compliance gate rejected ${rootPackageDir}: ${summary}`, report);
  }
  return report;
}
