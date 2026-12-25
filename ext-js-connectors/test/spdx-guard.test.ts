// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import {
  assertPackageSpdxCompliant,
  auditPackageTree,
  evaluateSpdxExpression,
  SpdxViolationError,
} from "../src/spdx-guard.ts";
import { scanConnectorDirectories } from "../src/package-loader.ts";

function makeTempDir(prefix: string): string {
  return fs.mkdtempSync(path.join(os.tmpdir(), prefix));
}

function writePkg(
  dir: string,
  pkgJson: Record<string, unknown>,
  licenseText?: string,
): void {
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, "package.json"), JSON.stringify(pkgJson, null, 2), "utf8");
  if (licenseText !== undefined) {
    fs.writeFileSync(path.join(dir, "LICENSE"), licenseText, "utf8");
  }
}

test("evaluateSpdxExpression allows permissive OSI licenses and compound expressions", () => {
  const allowed = [
    "MIT",
    "Apache-2.0",
    "ISC",
    "BSD-2-Clause",
    "BSD-3-Clause",
    "0BSD",
    "BlueOak-1.0.0",
    "CC0-1.0",
    "Unlicense",
    "MIT OR Apache-2.0",
    "(MIT AND BSD-3-Clause)",
    "MIT OR GPL-3.0-only",
    "(Apache-2.0 AND ISC) OR MIT",
  ];
  for (const expr of allowed) {
    const res = evaluateSpdxExpression(expr);
    assert.equal(res.allowed, true, `expected "${expr}" to be allowed, got: ${res.reason}`);
  }
});

test("evaluateSpdxExpression hard-rejects SUL, LicenseRef-n8n-*, GPL/AGPL/SSPL, SEE-LICENSE, and unknown", () => {
  const blocked = [
    "",
    "LicenseRef-n8n-sustainable-use",
    "MIT OR LicenseRef-n8n-sustainable-use",
    "SUL",
    "GPL-3.0-only",
    "AGPL-3.0-or-later",
    "SSPL-1.0",
    "MIT AND GPL-3.0-only",
    "SEE LICENSE IN LICENSE.md",
    "SEE-LICENSE",
    "UNLICENSED",
    "Proprietary-1.0",
    "Apache-2.0 WITH LLVM-exception",
  ];
  for (const expr of blocked) {
    const res = evaluateSpdxExpression(expr);
    assert.equal(res.allowed, false, `expected "${expr}" to be rejected`);
  }
});

test("auditPackageTree passes clean MIT/Apache-2.0 package with permissive transitive tree", () => {
  const root = makeTempDir("fdb-spdx-ok-");
  try {
    const pkgDir = path.join(root, "@activepieces", "piece-clean");
    writePkg(
      pkgDir,
      {
        name: "@activepieces/piece-clean",
        version: "1.0.0",
        license: "MIT",
        dependencies: { "helper-a": "^1.0.0" },
      },
      "MIT License\nPermission is hereby granted, free of charge...",
    );
    writePkg(path.join(pkgDir, "node_modules", "helper-a"), {
      name: "helper-a",
      version: "1.0.0",
      license: "MIT AND BSD-3-Clause",
      dependencies: { "helper-b": "^2.0.0" },
    });
    writePkg(path.join(pkgDir, "node_modules", "helper-a", "node_modules", "helper-b"), {
      name: "helper-b",
      version: "2.0.0",
      license: "Apache-2.0",
    });

    const report = assertPackageSpdxCompliant(pkgDir);
    assert.equal(report.allowed, true);
    assert.equal(report.auditedPackages.length, 3);
    assert.equal(report.violations.length, 0);
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});

test("auditPackageTree rejects direct SUL, hidden transitive SUL/GPL, spoofed LICENSE, and blacklisted packages", () => {
  const root = makeTempDir("fdb-spdx-bad-");
  try {
    // 1. Direct SUL package
    const directSul = path.join(root, "n8n-nodes-direct-sul");
    writePkg(directSul, {
      name: "n8n-nodes-direct-sul",
      version: "1.0.0",
      license: "LicenseRef-n8n-sustainable-use",
    });
    assert.throws(() => assertPackageSpdxCompliant(directSul), SpdxViolationError);

    // 2. Hidden transitive SUL dependency under an MIT root
    const hiddenSul = path.join(root, "n8n-nodes-hidden-sul");
    writePkg(hiddenSul, {
      name: "n8n-nodes-hidden-sul",
      version: "1.0.0",
      license: "MIT",
      dependencies: { "innocent-mid": "^1.0.0" },
    });
    writePkg(path.join(hiddenSul, "node_modules", "innocent-mid"), {
      name: "innocent-mid",
      version: "1.0.0",
      license: "ISC",
      dependencies: { "deep-sul": "^1.0.0" },
    });
    writePkg(path.join(hiddenSul, "node_modules", "innocent-mid", "node_modules", "deep-sul"), {
      name: "deep-sul",
      version: "1.0.0",
      license: "LicenseRef-n8n-sustainable-use",
    });
    const sulReport = auditPackageTree(hiddenSul);
    assert.equal(sulReport.allowed, false);
    assert.ok(sulReport.violations.some((v) => v.packageName === "deep-sul"));

    // 3. Hidden transitive GPL-3.0-only dependency
    const hiddenGpl = path.join(root, "piece-hidden-gpl");
    writePkg(hiddenGpl, {
      name: "@activepieces/piece-hidden-gpl",
      version: "1.0.0",
      license: "MIT",
      dependencies: { "copyleft-leaf": "^1.0.0" },
    });
    writePkg(path.join(hiddenGpl, "node_modules", "copyleft-leaf"), {
      name: "copyleft-leaf",
      version: "1.0.0",
      license: "GPL-3.0-only",
    });
    const gplReport = auditPackageTree(hiddenGpl);
    assert.equal(gplReport.allowed, false);
    assert.ok(gplReport.violations.some((v) => v.packageName === "copyleft-leaf"));

    // 4. Spoofed MIT package.json whose LICENSE file contains Sustainable Use License
    const spoofed = path.join(root, "n8n-nodes-spoofed");
    writePkg(
      spoofed,
      { name: "n8n-nodes-spoofed", version: "1.0.0", license: "MIT" },
      "Sustainable Use License Version 1.0\nYou may use this software only for internal business...",
    );
    const spoofReport = auditPackageTree(spoofed);
    assert.equal(spoofReport.allowed, false);
    assert.ok(spoofReport.violations.some((v) => v.reason.includes("Sustainable Use License")));

    // 5. Runtime dependency on forbidden n8n-workflow
    const badDep = path.join(root, "n8n-nodes-bad-dep");
    writePkg(badDep, {
      name: "n8n-nodes-bad-dep",
      version: "1.0.0",
      license: "MIT",
      dependencies: { "n8n-workflow": "^1.0.0" },
    });
    const depReport = auditPackageTree(badDep);
    assert.equal(depReport.allowed, false);
    assert.ok(depReport.violations.some((v) => v.packageName === "n8n-workflow"));

    // 6. scanConnectorDirectories separates accepted MIT from rejected SUL/GPL
    const okPkg = path.join(root, "n8n-nodes-good");
    writePkg(okPkg, {
      name: "n8n-nodes-good",
      version: "1.0.0",
      license: "MIT",
      n8n: { nodes: [] },
    });
    const scan = scanConnectorDirectories([root]);
    assert.equal(scan.accepted.length, 1);
    assert.equal(scan.accepted[0]?.metadata.name, "n8n-nodes-good");
    assert.ok(scan.rejected.length >= 4);
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});
