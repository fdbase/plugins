// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const EXT_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

const FORBIDDEN_MANIFEST_AND_DOCKER_TOKENS = [
  "n8n-workflow",
  "n8n-core",
  "n8n-nodes-base",
  "@n8n/n8n-nodes-langchain",
  "LicenseRef-n8n-sustainable-use",
  "Sustainable Use License",
];

function collectTsFiles(dir: string): string[] {
  const out: string[] = [];
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      out.push(...collectTsFiles(full));
    } else if (entry.isFile() && entry.name.endsWith(".ts")) {
      out.push(full);
    }
  }
  return out;
}

test("CI zero-SUL guard: package.json, lockfile, and Dockerfile contain ZERO forbidden n8n/SUL dependencies", () => {
  const filesToScan = ["package.json", "pnpm-lock.yaml", "package-lock.json", "Dockerfile"];

  for (const rel of filesToScan) {
    const full = path.join(EXT_ROOT, rel);
    if (!fs.existsSync(full)) {
      if (rel === "package.json" || rel === "Dockerfile") {
        assert.fail(`Required compliance file missing: ${rel}`);
      }
      continue;
    }
    const text = fs.readFileSync(full, "utf8");
    for (const forbidden of FORBIDDEN_MANIFEST_AND_DOCKER_TOKENS) {
      assert.equal(
        text.toLowerCase().includes(forbidden.toLowerCase()),
        false,
        `COMPLIANCE VIOLATION: ${rel} must NEVER reference forbidden token "${forbidden}"`,
      );
    }
  }

  const pkg = JSON.parse(fs.readFileSync(path.join(EXT_ROOT, "package.json"), "utf8")) as {
    license?: string;
    dependencies?: Record<string, string>;
  };
  assert.equal(pkg.license, "Apache-2.0");
  assert.deepEqual(Object.keys(pkg.dependencies ?? {}), [], "runtime dependencies must stay zero");
});

test("CI zero-SUL guard: src/ has zero imports of proprietary n8n packages, Apache-2.0 headers, and <= 550 LOC per file", () => {
  const srcFiles = collectTsFiles(path.join(EXT_ROOT, "src"));
  assert.ok(srcFiles.length >= 10, `expected >= 10 TypeScript source files, got ${srcFiles.length}`);

  const forbiddenImportRe =
    /(?:^|\n)\s*(?:import\b[^;\n]*?from\s*['"]|require\s*\(\s*['"]|import\s*\(\s*['"])(?:n8n-workflow|n8n-core|n8n-nodes-base|@n8n\/)/;

  for (const file of srcFiles) {
    const rel = path.relative(EXT_ROOT, file);
    const content = fs.readFileSync(file, "utf8");
    const lines = content.split("\n");

    assert.ok(
      lines.length <= 550,
      `Modularity budget violation: ${rel} has ${lines.length} LOC (max 550)`,
    );
    assert.ok(
      content.includes("Licensed under the Apache License, Version 2.0."),
      `Missing Apache-2.0 header in ${rel}`,
    );
    assert.equal(
      forbiddenImportRe.test(content),
      false,
      `COMPLIANCE VIOLATION: ${rel} imports a forbidden proprietary/SUL n8n module`,
    );
    assert.equal(
      /^\s*\/\/.*Sustainable Use License/im.test(content),
      false,
      `COMPLIANCE VIOLATION: ${rel} contains SUL license header`,
    );
  }
});

test("Tier D Dockerfile compliance: Debian glibc node:22-slim, UID/GID 10002 fdbase-agent, read-only ready", () => {
  const dockerfile = fs.readFileSync(path.join(EXT_ROOT, "Dockerfile"), "utf8");
  assert.match(dockerfile, /FROM\s+node:22-slim/i);
  assert.equal(/alpine/i.test(dockerfile.split("\n").filter((l) => !l.trim().startsWith("#")).join("\n")), false);
  assert.match(dockerfile, /groupadd\s+--gid\s+10002\s+fdbase-agent/);
  assert.match(dockerfile, /useradd\s+--uid\s+10002\s+--gid\s+10002/);
  assert.match(dockerfile, /COREPACK_HOME=\/usr\/local\/share\/corepack/);
  assert.match(dockerfile, /chmod -R a\+rX "\$\{COREPACK_HOME\}"/);
  assert.match(dockerfile, /\/var\/lib\/fdbase-js-connectors/);
  assert.match(dockerfile, /\/var\/cache\/fdbase-js-connectors/);
  assert.match(dockerfile, /^USER\s+10002:10002$/m);
});
