// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import Module from "node:module";
import path from "node:path";
import { fileURLToPath } from "node:url";

const CLEAN_SHIM_PATH = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  "clean-n8n-workflow.ts",
);

const HARD_BLOCKED_EXACT: ReadonlySet<string> = new Set([
  "n8n-core",
  "n8n-nodes-base",
  "n8n",
  "n8n-cli",
]);

const HARD_BLOCKED_PREFIXES: readonly string[] = [
  "n8n-core/",
  "n8n-nodes-base/",
  "@n8n/",
];

type ResolveFilenameFn = (
  request: string,
  parent: unknown,
  isMain: boolean,
  options?: unknown,
) => string;

interface PatchableModuleCtor {
  _resolveFilename: ResolveFilenameFn;
}

let originalResolveFilename: ResolveFilenameFn | null = null;

export class BlockedProprietaryModuleError extends Error {
  readonly requestedModule: string;

  constructor(requestedModule: string) {
    super(
      `Clean-room compliance hook blocked proprietary/SUL module import "${requestedModule}"`,
    );
    this.name = "BlockedProprietaryModuleError";
    this.requestedModule = requestedModule;
  }
}

export function isCleanShimRedirectTarget(request: string): boolean {
  const normalized = request.trim();
  return normalized === "n8n-workflow" || normalized.startsWith("n8n-workflow/");
}

export function isHardBlockedModuleRequest(request: string): boolean {
  const normalized = request.trim().toLowerCase();
  if (HARD_BLOCKED_EXACT.has(normalized)) {
    return true;
  }
  return HARD_BLOCKED_PREFIXES.some((prefix) => normalized.startsWith(prefix));
}

/**
 * Installs a Node Module._resolveFilename hook that transparently redirects
 * require('n8n-workflow') inside MIT community packages to our 100% clean-room
 * Apache-2.0 shim while hard-blocking proprietary/SUL packages.
 */
export function installN8nModuleHook(): void {
  if (originalResolveFilename !== null) {
    return;
  }
  const modCtor = Module as unknown as PatchableModuleCtor;
  originalResolveFilename = modCtor._resolveFilename;
  const orig = originalResolveFilename;

  modCtor._resolveFilename = function patchedResolveFilename(
    this: unknown,
    request: string,
    parent: unknown,
    isMain: boolean,
    options?: unknown,
  ): string {
    if (typeof request === "string") {
      if (isCleanShimRedirectTarget(request)) {
        return CLEAN_SHIM_PATH;
      }
      if (isHardBlockedModuleRequest(request)) {
        throw new BlockedProprietaryModuleError(request);
      }
    }
    return orig.call(this, request, parent, isMain, options);
  };
}

export function uninstallN8nModuleHook(): void {
  if (originalResolveFilename === null) {
    return;
  }
  const modCtor = Module as unknown as PatchableModuleCtor;
  modCtor._resolveFilename = originalResolveFilename;
  originalResolveFilename = null;
}

export function isN8nModuleHookInstalled(): boolean {
  return originalResolveFilename !== null;
}

export function getCleanN8nWorkflowPath(): string {
  return CLEAN_SHIM_PATH;
}
