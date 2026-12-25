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
  sanitizeExplicitSpaceId,
  type InvocationContextMeta,
} from "../../wire/host-rpc.ts";
import type { NetsecConfig } from "../../wire/netsec-fetch.ts";
import type { ConnectorExecutor, WireBridge } from "../../wire/server.ts";
import { loadVettedModule, type DiscoveredPackage } from "../../package-loader.ts";
import { installN8nModuleHook } from "./module-hook.ts";
import type { INodeExecutionData, INodeRef } from "./clean-n8n-workflow.ts";
import {
  N8nExecuteContext,
  type ICredentialTypeDefinition,
} from "./execute-functions.ts";
import {
  executeDeclarativeRoutingNode,
  type DeclarativeNodeDescription,
} from "./routing-node.ts";
import {
  buildN8nCredentialSchema,
  buildN8nInputSchema,
  canonicalN8nEventType,
  canonicalN8nToolName,
} from "./schema.ts";

export { canonicalN8nEventType, canonicalN8nToolName };

export class UnsupportedLangChainNodeError extends Error {
  readonly nodeName: string;
  readonly reason: string;

  constructor(nodeName: string, reason: string) {
    super(
      `Unsupported LangChain/AI node "${nodeName}": ${reason}. ` +
        `AI Agent, LLM, Memory, and VectorStore supplyData() nodes cannot cross process boundaries; ` +
        `use native FDBase LLM/Agent/MCP nodes instead.`,
    );
    this.name = "UnsupportedLangChainNodeError";
    this.nodeName = nodeName;
    this.reason = reason;
  }
}

export interface N8nNodeDescription extends DeclarativeNodeDescription {
  readonly version?: number | readonly number[];
  readonly description?: string;
  readonly group?: readonly string[];
  readonly inputs?: unknown;
  readonly outputs?: unknown;
  readonly polling?: boolean;
}

export interface N8nNodeInstance {
  readonly description: N8nNodeDescription;
  execute?(this: N8nExecuteContext): Promise<INodeExecutionData[][] | null>;
  poll?(this: N8nExecuteContext): Promise<INodeExecutionData[][] | null>;
  supplyData?(...args: unknown[]): Promise<unknown>;
  methods?: {
    readonly loadOptions?: Record<
      string,
      (this: N8nExecuteContext) => Promise<Array<{ name: string; value: string; description?: string }>>
    >;
    readonly listSearch?: Record<
      string,
      (
        this: N8nExecuteContext,
        filter?: string,
      ) => Promise<{ results: Array<{ name: string; value: string; description?: string }> }>
    >;
  };
}

interface RegisteredN8nNode {
  readonly packageName: string;
  readonly nodeInstance: N8nNodeInstance;
  readonly isDeclarative: boolean;
}

export interface N8nPackageLoadResult {
  readonly tools: FDBaseToolSpec[];
  readonly triggers: FDBaseTriggerSpec[];
  readonly rejectedNodes: Array<{ name: string; reason: string }>;
}

export interface N8nShimAdapterOptions {
  readonly pluginSlug?: string;
  readonly netsec?: NetsecConfig;
}

/**
 * Inspects an instantiated community node and detects unsupported LangChain
 * supplyData() or ai_* connection types (explicitly out-of-scope for Tier D shim).
 */
export function detectLangChainNodeReason(node: N8nNodeInstance): string | null {
  if (typeof node.supplyData === "function") {
    return "implements supplyData() (in-process LangChain object provider)";
  }
  const desc = node.description;
  const checkConnections = (val: unknown, label: string): string | null => {
    if (typeof val === "string") {
      if (/\bai_[a-zA-Z0-9_]+/.test(val)) {
        return `declares AI connection "${val}" in ${label}`;
      }
      return null;
    }
    if (Array.isArray(val)) {
      for (const entry of val) {
        if (typeof entry === "string" && entry.toLowerCase().startsWith("ai_")) {
          return `declares AI connection "${entry}" in ${label}`;
        }
        if (entry && typeof entry === "object") {
          const t = (entry as { type?: unknown }).type;
          if (typeof t === "string" && t.toLowerCase().startsWith("ai_")) {
            return `declares AI connection "${t}" in ${label}`;
          }
        }
      }
    }
    return null;
  };

  return checkConnections(desc.inputs, "inputs") ?? checkConnections(desc.outputs, "outputs");
}

/**
 * Engine 2: 100% clean-room Apache-2.0 n8n Community Shim Adapter.
 * Loads MIT/Apache-2.0 n8n-nodes-* packages, projects them to n8n__<pkg>__<node>,
 * and executes Programmatic, Declarative, and Polling nodes safely over Wire v2.
 */
export class N8nCommunityAdapter implements ConnectorExecutor {
  private readonly pluginSlug: string;
  private readonly netsecCfg?: NetsecConfig;
  private readonly credentials = new Map<string, ICredentialTypeDefinition>();
  private readonly nodes = new Map<string, RegisteredN8nNode>();
  private readonly triggers = new Map<string, RegisteredN8nNode>();

  constructor(opts: N8nShimAdapterOptions = {}) {
    this.pluginSlug = opts.pluginSlug ?? DEFAULT_PLUGIN_SLUG;
    this.netsecCfg = opts.netsec;
  }

  async loadCommunityPackage(
    pkg: DiscoveredPackage,
    bridge: WireBridge,
    opts: { throwOnUnsupportedNode?: boolean } = {},
  ): Promise<N8nPackageLoadResult> {
    installN8nModuleHook();

    const tools: FDBaseToolSpec[] = [];
    const triggers: FDBaseTriggerSpec[] = [];
    const rejectedNodes: Array<{ name: string; reason: string }> = [];

    for (const credRel of pkg.metadata.n8n?.credentials ?? []) {
      const mod = await loadVettedModule(pkg, credRel, { beforeLoadN8n: installN8nModuleHook });
      const credInst = instantiateExport<ICredentialTypeDefinition>(mod, (o) => typeof o["name"] === "string");
      if (credInst) {
        this.credentials.set(credInst.name, credInst);
      }
    }

    for (const nodeRel of pkg.metadata.n8n?.nodes ?? []) {
      const mod = await loadVettedModule(pkg, nodeRel, { beforeLoadN8n: installN8nModuleHook });
      const nodeInst = instantiateExport<N8nNodeInstance>(
        mod,
        (o) => Boolean(o["description"] && typeof o["description"] === "object"),
      );
      if (!nodeInst) continue;

      const lcReason = detectLangChainNodeReason(nodeInst);
      if (lcReason) {
        const nodeName = nodeInst.description.name || nodeRel;
        if (opts.throwOnUnsupportedNode) {
          throw new UnsupportedLangChainNodeError(nodeName, lcReason);
        }
        rejectedNodes.push({ name: nodeName, reason: lcReason });
        continue;
      }

      const registered = this.registerNodeInstance(pkg.metadata.name, nodeInst, bridge);
      if (registered.tool) tools.push(registered.tool);
      if (registered.trigger) triggers.push(registered.trigger);
    }

    return { tools, triggers, rejectedNodes };
  }

  registerNodeInstance(
    packageName: string,
    nodeInst: N8nNodeInstance,
    bridge: WireBridge,
  ): { tool?: FDBaseToolSpec; trigger?: FDBaseTriggerSpec } {
    const lcReason = detectLangChainNodeReason(nodeInst);
    if (lcReason) {
      throw new UnsupportedLangChainNodeError(nodeInst.description.name || "unknown", lcReason);
    }

    const desc = nodeInst.description;
    const canonicalName = canonicalN8nToolName(packageName, desc.name);
    const { inputSchema, dynamicOptions } = buildN8nInputSchema(desc.properties ?? []);
    const credSchema = buildN8nCredentialSchema(desc.credentials, this.credentials);
    const isPolling = typeof nodeInst.poll === "function" || Boolean(desc.polling);
    const isDeclarative = typeof nodeInst.execute !== "function" && !isPolling;

    if (isPolling) {
      const spec: FDBaseTriggerSpec = {
        name: canonicalName,
        event_type: canonicalN8nEventType(this.pluginSlug, packageName, desc.name),
        title: desc.displayName || desc.name,
        description: desc.description || desc.displayName || desc.name,
        ecosystem: "n8n_community",
        package_name: packageName,
        connector_id: desc.name,
        trigger_name: desc.name,
        trigger_kind: "polling",
        input_schema: inputSchema,
        ...(credSchema ? { credential_schema: credSchema } : {}),
        ...(dynamicOptions.length > 0 ? { dynamic_options: dynamicOptions } : {}),
      };
      this.triggers.set(canonicalName, { packageName, nodeInstance: nodeInst, isDeclarative: false });
      bridge.registerTrigger(spec, this);
      return { trigger: spec };
    }

    const spec: FDBaseToolSpec = {
      name: canonicalName,
      title: desc.displayName || desc.name,
      description: desc.description || desc.displayName || desc.name,
      plugin_slug: this.pluginSlug,
      ecosystem: "n8n_community",
      category: desc.group?.[0] ?? "community",
      risk_level: "L1",
      required_scopes: ["workflow:execute"],
      input_schema: inputSchema,
      ...(credSchema ? { credential_schema: credSchema } : {}),
      ...(dynamicOptions.length > 0 ? { dynamic_options: dynamicOptions } : {}),
      package_name: packageName,
      connector_id: desc.name,
      action_name: desc.name,
    };
    this.nodes.set(canonicalName, { packageName, nodeInstance: nodeInst, isDeclarative });
    bridge.registerTool(spec, this);
    return { tool: spec };
  }

  async invokeTool(
    spec: FDBaseToolSpec,
    params: ToolInvokeParams,
    caller: HostCaller | null,
  ): Promise<ToolInvokeResult> {
    const entry = this.nodes.get(spec.name);
    if (!entry) {
      throw new Error(`n8n community node "${spec.name}" is not registered`);
    }

    const args = params.arguments ?? {};
    const rawItems = args["__items__"];
    const inputItems: INodeExecutionData[] = Array.isArray(rawItems)
      ? (rawItems as INodeExecutionData[])
      : [{ json: args }];

    const meta: InvocationContextMeta = {
      runToken: params.run_token ?? "",
      orgId: params.org_id || params.principal?.org_id || "",
      spaceId: sanitizeExplicitSpaceId(params.space_id),
      userId: params.principal?.user_id,
      credentialId: params.credential_id,
      credentialSlot: params.credential_slot,
    };

    const hostRpc = caller ? new HostRpcClient(caller, this.netsecCfg) : null;
    const attachments: AttachmentRef[] = [];
    const nodeRef: INodeRef = {
      name: entry.nodeInstance.description.displayName || entry.nodeInstance.description.name,
      type: spec.name,
      typeVersion: Array.isArray(entry.nodeInstance.description.version)
        ? entry.nodeInstance.description.version[0]
        : (entry.nodeInstance.description.version ?? 1),
      parameters: args,
    };

    const ctx = new N8nExecuteContext({
      node: nodeRef,
      parameters: args,
      nodeProperties: entry.nodeInstance.description.properties,
      inputItems,
      credentials: params.credentials ?? {},
      credentialRegistry: this.credentials,
      continueOnFail: Boolean(args["__continueOnFail__"]),
      hostRpc,
      meta,
      kvScopeKey: buildKvScopeKey("n8n", spec.name, meta.spaceId),
      netsec: this.netsecCfg,
      attachments,
    });

    await ctx.hydrateStaticData("node");

    let output: INodeExecutionData[][] | null;
    if (typeof entry.nodeInstance.execute === "function") {
      output = await entry.nodeInstance.execute.call(ctx);
    } else if (entry.isDeclarative) {
      output = await executeDeclarativeRoutingNode(ctx, entry.nodeInstance.description, args);
    } else {
      throw new Error(`n8n community node "${spec.name}" defines neither execute() nor declarative routing`);
    }

    await ctx.flushStaticData();

    const firstBranch = output?.[0] ?? [];
    const jsonRows = firstBranch.map((item) => item.json);
    const data = jsonRows.length === 1 ? jsonRows[0] : jsonRows;
    return {
      content: JSON.stringify(data),
      data: { items: firstBranch, json: data },
      ...(attachments.length > 0 ? { attachments } : {}),
    };
  }

  async fetchOptions(
    spec: FDBaseToolSpec,
    params: ToolOptionsParams,
    caller: HostCaller | null,
  ): Promise<ToolOptionsResult> {
    const entry = this.nodes.get(spec.name);
    if (!entry) {
      throw new Error(`n8n community node "${spec.name}" is not registered`);
    }
    const prop = entry.nodeInstance.description.properties?.find((p) => p.name === params.field_name);
    const methodName = prop?.typeOptions?.loadOptionsMethod;
    const loaderFn = methodName ? entry.nodeInstance.methods?.loadOptions?.[methodName] : undefined;

    if (!loaderFn) {
      const staticOpts: OptionItem[] = (prop?.options ?? []).map((o) => ({
        label: String(o.name ?? o.value),
        value: String(o.value),
        ...(o.description ? { description: o.description } : {}),
      }));
      return { options: staticOpts, has_more: false };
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
    const ctx = new N8nExecuteContext({
      node: { name: entry.nodeInstance.description.name, type: spec.name },
      parameters: params.current_params ?? {},
      nodeProperties: entry.nodeInstance.description.properties,
      inputItems: [{ json: params.current_params ?? {} }],
      credentials: params.credentials ?? {},
      credentialRegistry: this.credentials,
      hostRpc,
      meta,
      kvScopeKey: buildKvScopeKey("n8n", spec.name, meta.spaceId),
      netsec: this.netsecCfg,
      attachments: [],
    });

    const loaded = await loaderFn.call(ctx);
    return {
      options: (loaded ?? []).map((item) => ({
        label: String(item.name ?? item.value),
        value: String(item.value),
        ...(item.description ? { description: item.description } : {}),
      })),
      has_more: false,
    };
  }

  async enableTrigger(
    spec: FDBaseTriggerSpec,
    params: TriggerLifecycleParams,
  ): Promise<TriggerLifecycleResult> {
    return {
      ok: true,
      trigger_id: params.trigger_id,
      state: { status: "enabled", event_type: spec.event_type },
      message: "n8n community trigger enabled",
    };
  }

  async disableTrigger(
    spec: FDBaseTriggerSpec,
    params: TriggerLifecycleParams,
  ): Promise<TriggerLifecycleResult> {
    return {
      ok: true,
      trigger_id: params.trigger_id,
      state: { status: "disabled", event_type: spec.event_type },
      message: "n8n community trigger disabled",
    };
  }

  async pollTrigger(
    spec: FDBaseTriggerSpec,
    params: TriggerPollParams,
    caller: HostCaller | null,
  ): Promise<TriggerPollResult> {
    const entry = this.triggers.get(spec.name);
    if (!entry || typeof entry.nodeInstance.poll !== "function") {
      throw new Error(`n8n community polling trigger "${spec.name}" is not registered`);
    }

    const meta: InvocationContextMeta = {
      runToken: params.run_token ?? "",
      orgId: params.org_id ?? "",
      spaceId: sanitizeExplicitSpaceId(params.space_id),
      credentialId: params.credential_id,
      credentialSlot: params.credential_slot,
    };
    const hostRpc = caller ? new HostRpcClient(caller, this.netsecCfg) : null;
    const ctx = new N8nExecuteContext({
      node: { name: entry.nodeInstance.description.name, type: spec.name },
      parameters: params.config ?? {},
      nodeProperties: entry.nodeInstance.description.properties,
      inputItems: [{ json: {} }],
      credentials: params.credentials ?? {},
      credentialRegistry: this.credentials,
      hostRpc,
      meta,
      kvScopeKey: buildKvScopeKey("n8n-tr", `${spec.name}:${params.trigger_id}`, meta.spaceId),
      netsec: this.netsecCfg,
      attachments: [],
      staticDataSeed: params.cursor_state,
    });

    const polled = await entry.nodeInstance.poll.call(ctx);
    const nextCursor = await ctx.flushStaticData();
    const items = polled?.[0] ?? [];
    const nowIso = new Date().toISOString();

    const events: TriggerPollEvent[] = items.map((item, idx) => ({
      event_type: spec.event_type,
      dedupe_key: `${params.trigger_id}:${crypto
        .createHash("sha256")
        .update(JSON.stringify(item.json) + ":" + idx)
        .digest("hex")
        .slice(0, 16)}`,
      occurred_at: nowIso,
      payload: item.json,
    }));

    return { events, next_cursor: nextCursor, has_more: false };
  }
}

function instantiateExport<T>(
  mod: Record<string, unknown>,
  predicate: (obj: Record<string, unknown>) => boolean,
): T | null {
  for (const val of Object.values(mod)) {
    if (typeof val === "function") {
      try {
        const inst = new (val as new () => Record<string, unknown>)();
        if (inst && typeof inst === "object" && predicate(inst)) {
          return inst as T;
        }
      } catch {
        // Not a zero-arg class constructor.
      }
    } else if (val && typeof val === "object" && predicate(val as Record<string, unknown>)) {
      return val as T;
    }
  }
  return null;
}
