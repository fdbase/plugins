// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import crypto from "node:crypto";
import {
  DEFAULT_PLUGIN_SLUG,
  type AttachmentRef,
  type FDBaseToolSpec,
  type FDBaseTriggerSpec,
  type HostCaller,
  type OptionItem,
  type ToolInvokeParams,
  type ToolInvokeResult,
  type ToolOptionsParams,
  type ToolOptionsResult,
  type TriggerLifecycleParams,
  type TriggerLifecycleResult,
  type TriggerPollEvent,
  type TriggerPollParams,
  type TriggerPollResult,
} from "../../wire/protocol.ts";
import {
  buildKvScopeKey,
  HostRpcClient,
  isUnauthorizedHttpOrError,
  sanitizeCredentialsForConnector,
  sanitizeExplicitSpaceId,
  type InvocationContextMeta,
} from "../../wire/host-rpc.ts";
import { createNetsecFetch, type NetsecConfig } from "../../wire/netsec-fetch.ts";
import type { ConnectorExecutor, WireBridge } from "../../wire/server.ts";
import {
  ActivepiecesPropertyType,
  type ActivepiecesAction,
  type ActivepiecesAuth,
  type ActivepiecesFilesService,
  type ActivepiecesServerContext,
  type ActivepiecesStore,
  type ActivepiecesTrigger,
  type NormalizedPiece,
} from "./types.ts";
import { extractPieceFromModule, projectPieceToSpecs } from "./schema.ts";

interface RegisteredAction {
  readonly piece: NormalizedPiece;
  readonly action: ActivepiecesAction;
}

interface RegisteredTrigger {
  readonly piece: NormalizedPiece;
  readonly trigger: ActivepiecesTrigger;
}

export interface ActivepiecesAdapterOptions {
  readonly pluginSlug?: string;
  readonly serverApiUrl?: string;
  readonly serverPublicUrl?: string;
  readonly netsec?: NetsecConfig;
}

/**
 * Engine 1: Pure-MIT Activepieces Adapter implementing FDBase ext/wire v2
 * action invocation, Property.Dropdown dynamic options, and Trigger lifecycle.
 */
export class ActivepiecesAdapter implements ConnectorExecutor {
  private readonly pluginSlug: string;
  private readonly serverCtx: ActivepiecesServerContext;
  private readonly netsecCfg?: NetsecConfig;
  private readonly actions = new Map<string, RegisteredAction>();
  private readonly triggers = new Map<string, RegisteredTrigger>();
  private readonly fallbackKv = new Map<string, Map<string, unknown>>();

  constructor(opts: ActivepiecesAdapterOptions = {}) {
    this.pluginSlug = opts.pluginSlug ?? DEFAULT_PLUGIN_SLUG;
    this.serverCtx = {
      apiUrl: opts.serverApiUrl ?? "http://127.0.0.1:8080/api/v1",
      publicUrl: opts.serverPublicUrl ?? "http://127.0.0.1:8080",
      token: "",
    };
    this.netsecCfg = opts.netsec;
  }

  registerPieceModule(
    packageName: string,
    mod: Record<string, unknown>,
    bridge: WireBridge,
  ): { tools: FDBaseToolSpec[]; triggers: FDBaseTriggerSpec[] } {
    const piece = extractPieceFromModule(mod, packageName);
    if (!piece) {
      throw new Error(`Package "${packageName}" does not export a valid Activepieces Piece`);
    }
    return this.registerPiece(packageName, piece, bridge);
  }

  registerPiece(
    packageName: string,
    piece: NormalizedPiece,
    bridge: WireBridge,
  ): { tools: FDBaseToolSpec[]; triggers: FDBaseTriggerSpec[] } {
    const { tools, triggers } = projectPieceToSpecs(piece, packageName, this.pluginSlug);

    for (const spec of tools) {
      const action = piece.actions.get(spec.action_name ?? "");
      if (action) {
        this.actions.set(spec.name, { piece, action });
        bridge.registerTool(spec, this);
      }
    }
    for (const spec of triggers) {
      const trigger = piece.triggers.get(spec.trigger_name);
      if (trigger) {
        this.triggers.set(spec.name, { piece, trigger });
        bridge.registerTrigger(spec, this);
      }
    }

    return { tools, triggers };
  }

  async invokeTool(
    spec: FDBaseToolSpec,
    params: ToolInvokeParams,
    caller: HostCaller | null,
  ): Promise<ToolInvokeResult> {
    const entry = this.actions.get(spec.name);
    if (!entry) {
      throw new Error(`Activepieces action "${spec.name}" is not registered`);
    }

    const meta = buildInvocationMeta(params);
    const hostRpc = caller ? new HostRpcClient(caller, this.netsecCfg) : null;
    const scopeKey = buildKvScopeKey("ap", entry.piece.name, meta.spaceId);
    const attachments: AttachmentRef[] = [];
    const store = this.createStore(hostRpc, meta, scopeKey);
    const files = this.createFilesService(hostRpc, meta, attachments);
    const netsecFetch = createNetsecFetch(this.netsecCfg);

    let safeCreds = sanitizeCredentialsForConnector(params.credentials);
    const runOnce = async (creds: Record<string, unknown>): Promise<unknown> =>
      entry.action.run({
        auth: formatPieceAuthValue(entry.piece.auth, creds),
        propsValue: params.arguments ?? {},
        store,
        files,
        server: this.serverCtx,
        fetch: netsecFetch,
      });

    let output: unknown;
    try {
      output = await runOnce(safeCreds);
    } catch (err) {
      if (
        isUnauthorizedHttpOrError(err) &&
        hostRpc &&
        (meta.credentialId || meta.credentialSlot)
      ) {
        const refreshed = await hostRpc.refreshCredential(meta);
        const tokenField = refreshed.token_field?.trim() || "access_token";
        safeCreds = {
          ...safeCreds,
          [tokenField]: refreshed.access_token,
          access_token: refreshed.access_token,
        };
        output = await runOnce(safeCreds);
      } else {
        throw err;
      }
    }

    const content = typeof output === "string" ? output : JSON.stringify(output);
    return {
      content,
      data: output,
      ...(attachments.length > 0 ? { attachments } : {}),
    };
  }

  async fetchOptions(
    spec: FDBaseToolSpec,
    params: ToolOptionsParams,
    caller: HostCaller | null,
  ): Promise<ToolOptionsResult> {
    const entry = this.actions.get(spec.name);
    if (!entry) {
      throw new Error(`Activepieces action "${spec.name}" is not registered`);
    }
    const prop = entry.action.props?.[params.field_name];
    if (!prop) {
      throw new Error(`Field "${params.field_name}" not found on "${spec.name}"`);
    }

    const meta: InvocationContextMeta = {
      runToken: params.run_token ?? "",
      orgId: params.org_id || params.principal?.org_id || "",
      spaceId: sanitizeExplicitSpaceId(params.space_id),
      userId: params.principal?.user_id,
      credentialId: params.credential_id,
      credentialSlot: params.credential_slot,
    };
    const hostRpc = caller ? new HostRpcClient(caller, this.netsecCfg) : null;
    const scopeKey = buildKvScopeKey("ap", entry.piece.name, meta.spaceId);
    const store = this.createStore(hostRpc, meta, scopeKey);
    const files = this.createFilesService(hostRpc, meta, []);
    const netsecFetch = createNetsecFetch(this.netsecCfg);
    const safeCreds = sanitizeCredentialsForConnector(params.credentials);

    if (typeof prop.options === "function") {
      const state = await prop.options(params.current_params ?? {}, {
        searchValue: params.search,
        auth: formatPieceAuthValue(entry.piece.auth, safeCreds),
        store,
        files,
        server: this.serverCtx,
        fetch: netsecFetch,
      });
      const options: OptionItem[] = (state?.options ?? []).map((item) => ({
        label: String(item.label ?? ""),
        value: typeof item.value === "string" ? item.value : String(item.value ?? ""),
        ...(item.description ? { description: item.description } : {}),
      }));
      return { options, has_more: false };
    }

    const staticList = prop.options?.options ?? [];
    const filtered = params.search
      ? staticList.filter((o) => o.label.toLowerCase().includes(params.search!.toLowerCase()))
      : staticList;
    return {
      options: filtered.map((item) => ({
        label: String(item.label),
        value: typeof item.value === "string" ? item.value : String(item.value ?? ""),
      })),
      has_more: false,
    };
  }

  async enableTrigger(
    spec: FDBaseTriggerSpec,
    params: TriggerLifecycleParams,
    caller: HostCaller | null,
  ): Promise<TriggerLifecycleResult> {
    const entry = this.triggers.get(spec.name);
    if (!entry) {
      throw new Error(`Activepieces trigger "${spec.name}" is not registered`);
    }
    const meta: InvocationContextMeta = {
      runToken: params.run_token ?? "",
      orgId: params.org_id ?? "",
      spaceId: sanitizeExplicitSpaceId(params.space_id),
      credentialId: params.credential_id,
      credentialSlot: params.credential_slot,
    };
    const hostRpc = caller ? new HostRpcClient(caller, this.netsecCfg) : null;
    const scopeKey = buildKvScopeKey("ap-tr", `${entry.piece.name}:${params.trigger_id}`, meta.spaceId);
    const store = this.createStore(hostRpc, meta, scopeKey);
    const files = this.createFilesService(hostRpc, meta, []);
    const safeCreds = sanitizeCredentialsForConnector(params.credentials);

    let enableOutput: unknown;
    if (entry.trigger.onEnable) {
      enableOutput = await entry.trigger.onEnable({
        auth: formatPieceAuthValue(entry.piece.auth, safeCreds),
        propsValue: params.config ?? {},
        store,
        files,
        server: this.serverCtx,
        webhookUrl: params.webhook_url,
        fetch: createNetsecFetch(this.netsecCfg),
      });
    }

    const subId =
      enableOutput && typeof enableOutput === "object" && typeof (enableOutput as { subscription_id?: unknown }).subscription_id === "string"
        ? ((enableOutput as { subscription_id: string }).subscription_id)
        : undefined;

    return {
      ok: true,
      trigger_id: params.trigger_id,
      ...(subId ? { subscription_id: subId } : {}),
      state: {
        status: "enabled",
        event_type: spec.event_type,
      },
      message: "activepieces trigger enabled",
    };
  }

  async disableTrigger(
    spec: FDBaseTriggerSpec,
    params: TriggerLifecycleParams,
    caller: HostCaller | null,
  ): Promise<TriggerLifecycleResult> {
    const entry = this.triggers.get(spec.name);
    if (!entry) {
      throw new Error(`Activepieces trigger "${spec.name}" is not registered`);
    }
    const meta: InvocationContextMeta = {
      runToken: params.run_token ?? "",
      orgId: params.org_id ?? "",
      spaceId: sanitizeExplicitSpaceId(params.space_id),
      credentialId: params.credential_id,
      credentialSlot: params.credential_slot,
    };
    const hostRpc = caller ? new HostRpcClient(caller, this.netsecCfg) : null;
    const scopeKey = buildKvScopeKey("ap-tr", `${entry.piece.name}:${params.trigger_id}`, meta.spaceId);
    const store = this.createStore(hostRpc, meta, scopeKey);
    const files = this.createFilesService(hostRpc, meta, []);
    const safeCreds = sanitizeCredentialsForConnector(params.credentials);

    if (entry.trigger.onDisable) {
      await entry.trigger.onDisable({
        auth: formatPieceAuthValue(entry.piece.auth, safeCreds),
        propsValue: params.config ?? {},
        store,
        files,
        server: this.serverCtx,
        webhookUrl: params.webhook_url,
        fetch: createNetsecFetch(this.netsecCfg),
      });
    }

    return {
      ok: true,
      trigger_id: params.trigger_id,
      state: {
        status: "disabled",
        event_type: spec.event_type,
      },
      message: "activepieces trigger disabled",
    };
  }

  async pollTrigger(
    spec: FDBaseTriggerSpec,
    params: TriggerPollParams,
    caller: HostCaller | null,
  ): Promise<TriggerPollResult> {
    const entry = this.triggers.get(spec.name);
    if (!entry) {
      throw new Error(`Activepieces trigger "${spec.name}" is not registered`);
    }
    const meta: InvocationContextMeta = {
      runToken: params.run_token ?? "",
      orgId: params.org_id ?? "",
      spaceId: sanitizeExplicitSpaceId(params.space_id),
      credentialId: params.credential_id,
      credentialSlot: params.credential_slot,
    };
    const hostRpc = caller ? new HostRpcClient(caller, this.netsecCfg) : null;
    const scopeKey = buildKvScopeKey("ap-tr", `${entry.piece.name}:${params.trigger_id}`, meta.spaceId);
    const cursorMirror: Record<string, unknown> = { ...(params.cursor_state ?? {}) };
    const store = this.createStore(hostRpc, meta, scopeKey, cursorMirror);
    const files = this.createFilesService(hostRpc, meta, []);
    const safeCreds = sanitizeCredentialsForConnector(params.credentials);

    const rawItems = await entry.trigger.run({
      auth: formatPieceAuthValue(entry.piece.auth, safeCreds),
      propsValue: params.config ?? {},
      store,
      files,
      server: this.serverCtx,
      fetch: createNetsecFetch(this.netsecCfg),
    });

    const items = Array.isArray(rawItems) ? rawItems : [];
    const nowIso = new Date().toISOString();
    const events: TriggerPollEvent[] = items.map((item, idx) => {
      const rec = item && typeof item === "object" ? (item as Record<string, unknown>) : null;
      const explicitId = rec?.["id"] ?? rec?.["dedupe_key"] ?? rec?.["eventId"];
      const dedupeKey = explicitId
        ? `${params.trigger_id}:${String(explicitId)}`
        : `${params.trigger_id}:${crypto.createHash("sha256").update(JSON.stringify(item) + ":" + idx).digest("hex").slice(0, 16)}`;
      return {
        event_type: spec.event_type,
        dedupe_key: dedupeKey,
        occurred_at: nowIso,
        payload: item,
      };
    });

    return {
      events,
      next_cursor: cursorMirror,
      has_more: false,
    };
  }

  private createStore(
    hostRpc: HostRpcClient | null,
    meta: InvocationContextMeta,
    scopeKey: string,
    cursorMirror?: Record<string, unknown>,
  ): ActivepiecesStore {
    const getLocalBucket = (): Map<string, unknown> => {
      let bucket = this.fallbackKv.get(scopeKey);
      if (!bucket) {
        bucket = new Map<string, unknown>();
        this.fallbackKv.set(scopeKey, bucket);
      }
      return bucket;
    };

    return {
      put: async <T = unknown>(key: string, value: T): Promise<T> => {
        if (cursorMirror) {
          cursorMirror[key] = value;
        }
        if (hostRpc) {
          await hostRpc.kvSet(meta, scopeKey, key, JSON.stringify(value));
        } else {
          getLocalBucket().set(key, value);
        }
        return value;
      },
      get: async <T = unknown>(key: string): Promise<T | null> => {
        if (cursorMirror && Object.prototype.hasOwnProperty.call(cursorMirror, key)) {
          return cursorMirror[key] as T;
        }
        if (hostRpc) {
          const buf = await hostRpc.kvGet(meta, scopeKey, key);
          if (!buf) {
            return null;
          }
          const raw = buf.toString("utf8");
          try {
            return JSON.parse(raw) as T;
          } catch {
            return raw as unknown as T;
          }
        }
        const bucket = getLocalBucket();
        return bucket.has(key) ? (bucket.get(key) as T) : null;
      },
      delete: async (key: string): Promise<void> => {
        if (cursorMirror) {
          delete cursorMirror[key];
        }
        if (hostRpc) {
          await hostRpc.kvDelete(meta, scopeKey, key);
        } else {
          getLocalBucket().delete(key);
        }
      },
      append: async (key: string, value: string): Promise<string> => {
        const existing = await this.createStore(hostRpc, meta, scopeKey, cursorMirror).get<string>(key);
        const next = `${existing ?? ""}${value}`;
        await this.createStore(hostRpc, meta, scopeKey, cursorMirror).put(key, next);
        return next;
      },
    };
  }

  private createFilesService(
    hostRpc: HostRpcClient | null,
    meta: InvocationContextMeta,
    attachments: AttachmentRef[],
  ): ActivepiecesFilesService {
    return {
      write: async ({ fileName, data }) => {
        if (!hostRpc) {
          throw new Error("files.write requires an active FDBase host wire connection");
        }
        const buf = typeof data === "string" ? Buffer.from(data, "utf8") : Buffer.from(data);
        const uploaded = await hostRpc.uploadFile(meta, {
          filename: fileName,
          mimeType: inferMimeFromFilename(fileName),
          data: buf,
        });
        attachments.push(uploaded.attachment);
        return uploaded.url || uploaded.uri;
      },
    };
  }
}

function buildInvocationMeta(params: ToolInvokeParams): InvocationContextMeta {
  return {
    runToken: params.run_token ?? "",
    orgId: params.org_id || params.principal?.org_id || "",
    spaceId: sanitizeExplicitSpaceId(params.space_id),
    userId: params.principal?.user_id,
    credentialId: params.credential_id,
    credentialSlot: params.credential_slot,
  };
}

function formatPieceAuthValue(authDef: ActivepiecesAuth | undefined, creds: Record<string, unknown>): unknown {
  if (!authDef) {
    return creds;
  }
  const t = (authDef.type ?? "").toUpperCase();
  if (t === ActivepiecesPropertyType.SECRET_TEXT) {
    if (typeof creds["secret_text"] === "string") return creds["secret_text"];
    if (typeof creds["api_key"] === "string") return creds["api_key"];
    if (typeof creds["token"] === "string") return creds["token"];
    return creds;
  }
  if (t === ActivepiecesPropertyType.OAUTH2) {
    return {
      ...creds,
      access_token: creds["access_token"] ?? creds["token"] ?? "",
      data: creds["data"] ?? creds,
    };
  }
  return creds;
}

function inferMimeFromFilename(filename: string): string {
  const lower = filename.toLowerCase();
  if (lower.endsWith(".json")) return "application/json";
  if (lower.endsWith(".txt") || lower.endsWith(".log")) return "text/plain";
  if (lower.endsWith(".csv")) return "text/csv";
  if (lower.endsWith(".pdf")) return "application/pdf";
  if (lower.endsWith(".png")) return "image/png";
  if (lower.endsWith(".jpg") || lower.endsWith(".jpeg")) return "image/jpeg";
  if (lower.endsWith(".svg")) return "image/svg+xml";
  if (lower.endsWith(".zip")) return "application/zip";
  return "application/octet-stream";
}
