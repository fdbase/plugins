// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import type { ICredentialTypeDefinition, N8nNodeProperty } from "./http-helpers.ts";

function sanitizeIdent(raw: string): string {
  return (
    raw
      .trim()
      .toLowerCase()
      .replace(/[^a-z0-9_-]+/g, "_")
      .replace(/^_+|_+$/g, "") || "unnamed"
  );
}

export function canonicalN8nToolName(packageName: string, nodeName: string): string {
  const shortPkg = packageName.replace(/^@[^/]+\//, "").replace(/^n8n-nodes-/, "");
  return `n8n__${sanitizeIdent(shortPkg)}__${sanitizeIdent(nodeName)}`;
}

export function canonicalN8nEventType(pluginSlug: string, packageName: string, nodeName: string): string {
  const shortPkg = packageName.replace(/^@[^/]+\//, "").replace(/^n8n-nodes-/, "");
  return `ext.${pluginSlug}.n8n.${sanitizeIdent(shortPkg)}.${sanitizeIdent(nodeName)}`;
}

export function buildN8nInputSchema(
  props: readonly N8nNodeProperty[],
): { inputSchema: Record<string, unknown>; dynamicOptions: string[] } {
  const properties: Record<string, unknown> = {};
  const required: string[] = [];
  const dynamicOptions: string[] = [];

  for (const p of props) {
    if (!p.name) continue;
    const schema: Record<string, unknown> = mapN8nPropType(p);
    if (p.displayName) schema["title"] = p.displayName;
    if (p.description) schema["description"] = p.description;
    if (p.default !== undefined) schema["default"] = p.default;
    if (p.typeOptions?.loadOptionsMethod) {
      schema["x-dynamic-options"] = true;
      if (!dynamicOptions.includes(p.name)) {
        dynamicOptions.push(p.name);
      }
    }
    properties[p.name] = schema;
    if (p.required) {
      required.push(p.name);
    }
  }

  const inputSchema: Record<string, unknown> = { type: "object", properties };
  if (required.length > 0) {
    inputSchema["required"] = required;
  }
  return { inputSchema, dynamicOptions };
}

function mapN8nPropType(p: N8nNodeProperty): Record<string, unknown> {
  switch (p.type) {
    case "number":
      return { type: "number" };
    case "boolean":
      return { type: "boolean" };
    case "json":
    case "collection":
    case "fixedCollection":
      return { type: "object" };
    case "multiOptions":
      return {
        type: "array",
        items: {
          type: "string",
          ...(p.options?.length ? { enum: p.options.map((o) => o.value) } : {}),
        },
      };
    case "options":
      return {
        type: "string",
        ...(p.options?.length ? { enum: p.options.map((o) => o.value) } : {}),
      };
    default: {
      const out: Record<string, unknown> = { type: "string" };
      if (p.typeOptions?.password) {
        out["format"] = "password";
        out["writeOnly"] = true;
        out["x-secret"] = true;
      }
      return out;
    }
  }
}

export function buildN8nCredentialSchema(
  refs: readonly { readonly name: string; readonly required?: boolean }[] | undefined,
  registry: ReadonlyMap<string, ICredentialTypeDefinition>,
): Record<string, unknown> | undefined {
  if (!refs || refs.length === 0) {
    return undefined;
  }
  const properties: Record<string, unknown> = {};
  const required: string[] = [];
  let oauth2Supported = false;

  for (const ref of refs) {
    const def = registry.get(ref.name);
    if (!def) continue;
    if (def.extends?.includes("oAuth2Api")) {
      oauth2Supported = true;
    }
    for (const p of def.properties ?? []) {
      const field = mapN8nPropType(p);
      if (p.displayName) field["title"] = p.displayName;
      if (/(secret|token|password|key)/i.test(p.name)) {
        field["format"] = "password";
        field["writeOnly"] = true;
        field["x-secret"] = true;
      }
      properties[p.name] = field;
      if (p.required) required.push(p.name);
    }
  }

  const schema: Record<string, unknown> = { type: "object", properties };
  if (required.length > 0) schema["required"] = required;
  if (oauth2Supported) schema["x-oauth2"] = { supported: true };
  return schema;
}
