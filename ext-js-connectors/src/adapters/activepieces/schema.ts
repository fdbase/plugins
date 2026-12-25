// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import {
  DEFAULT_PLUGIN_SLUG,
  type FDBaseToolSpec,
  type FDBaseTriggerSpec,
} from "../../wire/protocol.ts";
import {
  ActivepiecesPropertyType,
  type ActivepiecesAction,
  type ActivepiecesAuth,
  type ActivepiecesPiece,
  type ActivepiecesProperty,
  type ActivepiecesTrigger,
  type NormalizedPiece,
} from "./types.ts";

export function sanitizeIdent(raw: string): string {
  const cleaned = raw
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, "_")
    .replace(/^_+|_+$/g, "");
  return cleaned || "unnamed";
}

export function canonicalActivepiecesToolName(pieceName: string, actionName: string): string {
  const shortPiece = pieceName.replace(/^@activepieces\/piece-/, "").replace(/^piece-/, "");
  return `ap__${sanitizeIdent(shortPiece)}__${sanitizeIdent(actionName)}`;
}

export function canonicalActivepiecesEventType(
  pluginSlug: string,
  pieceName: string,
  triggerName: string,
): string {
  const shortPiece = pieceName.replace(/^@activepieces\/piece-/, "").replace(/^piece-/, "");
  return `ext.${pluginSlug}.activepieces.${sanitizeIdent(shortPiece)}.${sanitizeIdent(triggerName)}`;
}

/**
 * Extracts and normalizes an Activepieces Piece export from a loaded module.
 * Supports both class-style Piece (actions()/triggers() methods) and plain config objects.
 */
export function extractPieceFromModule(
  mod: Record<string, unknown>,
  fallbackName: string,
): NormalizedPiece | null {
  const candidates: unknown[] = [];
  if (mod["default"] && typeof mod["default"] === "object") {
    candidates.push(mod["default"]);
  }
  for (const val of Object.values(mod)) {
    if (val && typeof val === "object") {
      candidates.push(val);
    }
  }

  for (const cand of candidates) {
    const rec = cand as Record<string, unknown>;
    const hasActions = typeof rec["actions"] === "function" || isRecordOrArray(rec["actions"]);
    const hasTriggers = typeof rec["triggers"] === "function" || isRecordOrArray(rec["triggers"]);
    if (!hasActions && !hasTriggers) {
      continue;
    }
    const piece = cand as Partial<ActivepiecesPiece> & Record<string, unknown>;
    const name = typeof piece["name"] === "string" && piece["name"].trim()
      ? piece["name"].trim()
      : fallbackName;
    const displayName =
      typeof piece["displayName"] === "string" && piece["displayName"].trim()
        ? piece["displayName"].trim()
        : name;
    const description = typeof piece["description"] === "string" ? piece["description"] : displayName;
    const categories = Array.isArray(piece["categories"])
      ? piece["categories"].map(String)
      : ["saas"];

    const rawActions =
      typeof piece["actions"] === "function"
        ? (piece["actions"] as () => unknown)()
        : piece["actions"];
    const rawTriggers =
      typeof piece["triggers"] === "function"
        ? (piece["triggers"] as () => unknown)()
        : piece["triggers"];

    const actions = normalizeNamedCollection<ActivepiecesAction>(rawActions);
    const triggers = normalizeNamedCollection<ActivepiecesTrigger>(rawTriggers);
    if (actions.size === 0 && triggers.size === 0) {
      continue;
    }

    return {
      name,
      displayName,
      description,
      categories,
      auth: piece.auth,
      actions,
      triggers,
    };
  }

  return null;
}

function isRecordOrArray(v: unknown): boolean {
  return Boolean(v && typeof v === "object");
}

function normalizeNamedCollection<T extends { name: string }>(raw: unknown): Map<string, T> {
  const map = new Map<string, T>();
  if (!raw || typeof raw !== "object") {
    return map;
  }
  if (Array.isArray(raw)) {
    for (const item of raw) {
      if (item && typeof item === "object" && typeof (item as { name?: unknown }).name === "string") {
        const typed = item as T;
        map.set(typed.name, typed);
      }
    }
    return map;
  }
  for (const [k, v] of Object.entries(raw as Record<string, unknown>)) {
    if (v && typeof v === "object") {
      const typed = v as T;
      const key = typeof typed.name === "string" && typed.name ? typed.name : k;
      map.set(key, typed);
    }
  }
  return map;
}

/**
 * Converts Activepieces Property.* definitions into FDBase JSON Schema and
 * extracts dynamic dropdown field names for tool.options.
 */
export function buildActivepiecesInputSchema(
  props?: Record<string, ActivepiecesProperty>,
): { inputSchema: Record<string, unknown>; dynamicOptions: string[] } {
  const properties: Record<string, unknown> = {};
  const required: string[] = [];
  const dynamicOptions: string[] = [];

  if (props) {
    for (const [name, prop] of Object.entries(props)) {
      if (!prop || typeof prop !== "object") {
        continue;
      }
      const mapped = mapActivepiecesProperty(prop);
      if (prop.displayName) {
        mapped["title"] = prop.displayName;
      }
      if (prop.description) {
        mapped["description"] = prop.description;
      }
      if (prop.defaultValue !== undefined) {
        mapped["default"] = prop.defaultValue;
      }
      const upperType = (prop.type ?? "").toUpperCase();
      if (
        upperType === ActivepiecesPropertyType.DROPDOWN ||
        upperType === ActivepiecesPropertyType.MULTI_SELECT_DROPDOWN
      ) {
        mapped["x-dynamic-options"] = true;
        if (!dynamicOptions.includes(name)) {
          dynamicOptions.push(name);
        }
      }
      properties[name] = mapped;
      if (prop.required) {
        required.push(name);
      }
    }
  }

  const inputSchema: Record<string, unknown> = {
    type: "object",
    properties,
  };
  if (required.length > 0) {
    inputSchema["required"] = required;
  }
  return { inputSchema, dynamicOptions };
}

function mapActivepiecesProperty(prop: ActivepiecesProperty): Record<string, unknown> {
  const t = (prop.type ?? "SHORT_TEXT").toUpperCase();
  const staticOpts = extractStaticOptionValues(prop);

  switch (t) {
    case ActivepiecesPropertyType.NUMBER:
      return { type: "number" };
    case ActivepiecesPropertyType.CHECKBOX:
      return { type: "boolean" };
    case ActivepiecesPropertyType.STATIC_DROPDOWN:
      return staticOpts.length > 0 ? { type: "string", enum: staticOpts } : { type: "string" };
    case ActivepiecesPropertyType.STATIC_MULTI_SELECT_DROPDOWN:
      return {
        type: "array",
        items: staticOpts.length > 0 ? { type: "string", enum: staticOpts } : { type: "string" },
      };
    case ActivepiecesPropertyType.DROPDOWN:
      return { type: "string" };
    case ActivepiecesPropertyType.MULTI_SELECT_DROPDOWN:
      return { type: "array", items: { type: "string" } };
    case ActivepiecesPropertyType.JSON:
    case ActivepiecesPropertyType.OBJECT:
      return { type: "object" };
    case ActivepiecesPropertyType.ARRAY: {
      if (prop.properties && Object.keys(prop.properties).length > 0) {
        const nested = buildActivepiecesInputSchema(prop.properties);
        return { type: "array", items: nested.inputSchema };
      }
      return { type: "array" };
    }
    case ActivepiecesPropertyType.FILE:
      return { type: "object", "x-fdbase-type": "file" };
    case ActivepiecesPropertyType.DATE_TIME:
      return { type: "string", format: "date-time" };
    case ActivepiecesPropertyType.SECRET_TEXT:
      return { type: "string", format: "password", writeOnly: true, "x-secret": true };
    case ActivepiecesPropertyType.LONG_TEXT:
    case ActivepiecesPropertyType.SHORT_TEXT:
    case ActivepiecesPropertyType.MARKDOWN:
    default:
      return { type: "string" };
  }
}

function extractStaticOptionValues(prop: ActivepiecesProperty): unknown[] {
  if (!prop.options || typeof prop.options === "function") {
    return [];
  }
  const opts = prop.options.options;
  if (!Array.isArray(opts)) {
    return [];
  }
  return opts.map((o) => o.value).filter((v) => v !== undefined);
}

/**
 * Converts Activepieces PieceAuth into an FDBase Vault-compatible credential schema.
 */
export function buildActivepiecesCredentialSchema(
  auth?: ActivepiecesAuth,
): Record<string, unknown> | undefined {
  if (!auth || !auth.type || auth.type.toUpperCase() === "NONE") {
    return undefined;
  }

  const t = auth.type.toUpperCase();
  if (t === ActivepiecesPropertyType.SECRET_TEXT) {
    return {
      type: "object",
      properties: {
        secret_text: {
          type: "string",
          title: auth.displayName || "API Key",
          description: auth.description || "Secret token managed by FDBase Vault",
          format: "password",
          writeOnly: true,
          "x-secret": true,
        },
      },
      required: auth.required === false ? [] : ["secret_text"],
    };
  }

  if (t === ActivepiecesPropertyType.BASIC_AUTH) {
    return {
      type: "object",
      properties: {
        username: {
          type: "string",
          title: auth.username?.displayName || "Username",
          description: auth.username?.description,
        },
        password: {
          type: "string",
          title: auth.password?.displayName || "Password",
          description: auth.password?.description,
          format: "password",
          writeOnly: true,
          "x-secret": true,
        },
      },
      required: auth.required === false ? [] : ["username", "password"],
    };
  }

  if (t === ActivepiecesPropertyType.OAUTH2) {
    return {
      type: "object",
      properties: {
        access_token: {
          type: "string",
          title: "OAuth2 Access Token",
          format: "password",
          writeOnly: true,
          "x-secret": true,
        },
      },
      required: auth.required === false ? [] : ["access_token"],
      "x-oauth2": {
        supported: true,
        ...(auth.authUrl ? { auth_url: auth.authUrl } : {}),
        ...(auth.tokenUrl ? { token_url: auth.tokenUrl } : {}),
        ...(auth.scope ? { scope: auth.scope } : {}),
      },
    };
  }

  if (t === ActivepiecesPropertyType.CUSTOM_AUTH && auth.props) {
    const { inputSchema } = buildActivepiecesInputSchema(auth.props);
    return inputSchema;
  }

  return undefined;
}

export function projectPieceToSpecs(
  piece: NormalizedPiece,
  packageName: string,
  pluginSlug: string = DEFAULT_PLUGIN_SLUG,
): { tools: FDBaseToolSpec[]; triggers: FDBaseTriggerSpec[] } {
  const credentialSchema = buildActivepiecesCredentialSchema(piece.auth);
  const category = piece.categories[0] ?? "saas";
  const tools: FDBaseToolSpec[] = [];
  const triggers: FDBaseTriggerSpec[] = [];

  for (const [actionKey, action] of piece.actions) {
    const { inputSchema, dynamicOptions } = buildActivepiecesInputSchema(action.props);
    tools.push({
      name: canonicalActivepiecesToolName(piece.name, actionKey),
      title: action.displayName || actionKey,
      description: action.description || action.displayName || `${piece.displayName} ${actionKey}`,
      plugin_slug: pluginSlug,
      ecosystem: "activepieces",
      category,
      risk_level: "L1",
      required_scopes: ["workflow:execute"],
      input_schema: inputSchema,
      ...(credentialSchema && action.requireAuth !== false ? { credential_schema: credentialSchema } : {}),
      ...(dynamicOptions.length > 0 ? { dynamic_options: dynamicOptions } : {}),
      package_name: packageName,
      connector_id: piece.name,
      action_name: actionKey,
    });
  }

  for (const [triggerKey, trigger] of piece.triggers) {
    const { inputSchema, dynamicOptions } = buildActivepiecesInputSchema(trigger.props);
    const kind = (trigger.type ?? "POLLING").toUpperCase() === "WEBHOOK" ? "webhook" : "polling";
    triggers.push({
      name: canonicalActivepiecesToolName(piece.name, triggerKey),
      event_type: canonicalActivepiecesEventType(pluginSlug, piece.name, triggerKey),
      title: trigger.displayName || triggerKey,
      description: trigger.description || trigger.displayName || `${piece.displayName} ${triggerKey}`,
      ecosystem: "activepieces",
      package_name: packageName,
      connector_id: piece.name,
      trigger_name: triggerKey,
      trigger_kind: kind,
      input_schema: inputSchema,
      ...(credentialSchema ? { credential_schema: credentialSchema } : {}),
      ...(dynamicOptions.length > 0 ? { dynamic_options: dynamicOptions } : {}),
    });
  }

  return { tools, triggers };
}
