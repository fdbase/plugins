// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import {
  DEFAULT_PLUGIN_SLUG,
  DEFAULT_PLUGIN_VERSION,
  RpcErrorCode,
  WIRE_PROTOCOL_VERSION,
  WireMethod,
  type AttachmentRef,
  type EventEmitParams,
  type EventEmitResult,
  type FDBaseToolSpec,
  type FDBaseTriggerSpec,
  type HealthStatus,
  type HostCaller,
  type RegisterParams,
  type RegisterResult,
  type ToolInvokeParams,
  type ToolInvokeResult,
  type ToolListResult,
  type ToolOptionsParams,
  type ToolOptionsResult,
  type TriggerLifecycleParams,
  type TriggerLifecycleResult,
  type TriggerPollParams,
  type TriggerPollResult,
} from "./protocol.ts";
import type { BridgeDispatcher, DispatchOutput } from "./client.ts";
import { sanitizeExplicitSpaceId } from "./host-rpc.ts";
import {
  createWireHttpServer,
  signHmacSha256,
  verifyHttpRpcAuth,
  type HttpServerOptions,
} from "./http-server.ts";

export { createWireHttpServer, signHmacSha256, verifyHttpRpcAuth, type HttpServerOptions };

export interface ConnectorExecutor {
  invokeTool(
    spec: FDBaseToolSpec,
    params: ToolInvokeParams,
    caller: HostCaller | null,
  ): Promise<ToolInvokeResult>;
  fetchOptions(
    spec: FDBaseToolSpec,
    params: ToolOptionsParams,
    caller: HostCaller | null,
  ): Promise<ToolOptionsResult>;
  enableTrigger?(
    spec: FDBaseTriggerSpec,
    params: TriggerLifecycleParams,
    caller: HostCaller | null,
  ): Promise<TriggerLifecycleResult>;
  disableTrigger?(
    spec: FDBaseTriggerSpec,
    params: TriggerLifecycleParams,
    caller: HostCaller | null,
  ): Promise<TriggerLifecycleResult>;
  pollTrigger?(
    spec: FDBaseTriggerSpec,
    params: TriggerPollParams,
    caller: HostCaller | null,
  ): Promise<TriggerPollResult>;
}

export interface WireBridgeConfig {
  readonly slug?: string;
  readonly version?: string;
  readonly transport?: string;
  readonly token?: string;
  readonly hmacSecret?: string;
  readonly manifest?: Record<string, unknown>;
  readonly hostCaller?: HostCaller;
  readonly maxConcurrency?: number;
}

interface ActiveTriggerState {
  readonly spec: FDBaseTriggerSpec;
  readonly workflowId: string;
  readonly triggerId: string;
  readonly config?: Record<string, unknown>;
  readonly webhookUrl?: string;
  readonly enabledAt: string;
}

/**
 * Central ext/wire v2 bridge coordinating tool/trigger registries, Activepieces
 * and n8n adapters, and Host-RPC outbound calls.
 */
export class WireBridge implements BridgeDispatcher, HostCaller {
  readonly slug: string;
  readonly version: string;
  readonly transport: string;
  readonly token: string;
  readonly hmacSecret: string;
  private readonly manifest?: Record<string, unknown>;

  private hostCaller: HostCaller | null;
  private readonly tools = new Map<string, { spec: FDBaseToolSpec; executor: ConnectorExecutor }>();
  private readonly triggers = new Map<string, { spec: FDBaseTriggerSpec; executor: ConnectorExecutor }>();
  private readonly activeTriggers = new Map<string, ActiveTriggerState>();
  private invocationsTotal = 0;

  constructor(cfg: WireBridgeConfig = {}) {
    this.slug = cfg.slug?.trim() || DEFAULT_PLUGIN_SLUG;
    this.version = cfg.version?.trim() || DEFAULT_PLUGIN_VERSION;
    this.transport = cfg.transport?.trim() || "reverse_ws";
    this.token = cfg.token?.trim() || "";
    this.hmacSecret = cfg.hmacSecret?.trim() || "";
    this.manifest = cfg.manifest;
    this.hostCaller = cfg.hostCaller ?? null;
  }

  setHostCaller(caller: HostCaller | null): void {
    this.hostCaller = caller;
  }

  getHostCaller(): HostCaller | null {
    return this.hostCaller;
  }

  async callHost<TResult = unknown>(
    method: string,
    params: unknown,
    timeoutMs?: number,
  ): Promise<TResult> {
    if (!this.hostCaller) {
      throw new Error("wire bridge: no active host wire connection");
    }
    return this.hostCaller.callHost<TResult>(method, params, timeoutMs);
  }

  registerTool(spec: FDBaseToolSpec, executor: ConnectorExecutor): void {
    this.tools.set(spec.name, {
      spec: { ...spec, plugin_slug: this.slug },
      executor,
    });
  }

  registerTrigger(spec: FDBaseTriggerSpec, executor: ConnectorExecutor): void {
    this.triggers.set(spec.name, { spec, executor });
  }

  listTools(): FDBaseToolSpec[] {
    return Array.from(this.tools.values(), (entry) => entry.spec);
  }

  listTriggers(): FDBaseTriggerSpec[] {
    return Array.from(this.triggers.values(), (entry) => entry.spec);
  }

  async emitEvent(evt: EventEmitParams): Promise<EventEmitResult> {
    const prefix = `ext.${this.slug}.`;
    if (!evt.event_type.startsWith(prefix)) {
      throw new Error(`wire bridge: event_type "${evt.event_type}" must start with "${prefix}"`);
    }
    const cleanEvt: EventEmitParams = {
      ...evt,
      ...(evt.space_id ? { space_id: sanitizeExplicitSpaceId(evt.space_id) } : {}),
    };
    return this.callHost<EventEmitResult>(WireMethod.EventEmit, cleanEvt);
  }

  registerPayload(): RegisterParams {
    let manifestCopy: Record<string, unknown> | undefined;
    if (this.manifest) {
      manifestCopy = structuredClone(this.manifest);
      const eventsObj = manifestCopy["events"] as { emits?: string[] } | undefined;
      if (eventsObj && Array.isArray(eventsObj.emits)) {
        const seen = new Set(eventsObj.emits);
        for (const tr of this.listTriggers()) {
          if (tr.event_type && !seen.has(tr.event_type)) {
            seen.add(tr.event_type);
            eventsObj.emits.push(tr.event_type);
          }
        }
      }
    }

    return {
      plugin_slug: this.slug,
      version: this.version,
      transport: this.transport,
      capabilities: [
        "fdb.tool.provider",
        "cap.activepieces.runtime/v1",
        "cap.n8n.community.shim/v1",
        WireMethod.ToolList,
        WireMethod.ToolInvoke,
        WireMethod.ToolCall,
        WireMethod.ToolOptions,
        WireMethod.TriggerEnable,
        WireMethod.TriggerDisable,
        WireMethod.TriggerPoll,
        WireMethod.EventEmit,
        WireMethod.PluginHealth,
        WireMethod.HostLLMInvoke,
      ],
      tools: this.listTools(),
      manifest: manifestCopy,
      metadata: {
        runtime: "node22-native-ts",
        engines: "activepieces,n8n_community",
      },
    };
  }

  healthStatus(): HealthStatus {
    return {
      healthy: true,
      state: "ready",
      message: "js connectors runtime ready",
      checked_at: new Date().toISOString(),
      details: {
        slug: this.slug,
        version: this.version,
        tools: String(this.tools.size),
        triggers: String(this.triggers.size),
        active_triggers: String(this.activeTriggers.size),
        invocations_total: String(this.invocationsTotal),
      },
    };
  }

  async dispatch(method: string, params: unknown): Promise<DispatchOutput> {
    switch (method) {
      case WireMethod.Handshake:
      case WireMethod.PluginRegister: {
        const res: RegisterResult = {
          accepted: true,
          plugin_slug: this.slug,
          protocol_version: WIRE_PROTOCOL_VERSION,
        };
        return { result: res };
      }

      case WireMethod.Health:
      case WireMethod.PluginHealth:
        return { result: this.healthStatus() };

      case WireMethod.ToolList: {
        const res: ToolListResult = {
          tools: this.listTools(),
          triggers: this.listTriggers(),
        };
        return { result: res };
      }

      case WireMethod.ToolInvoke:
      case WireMethod.ToolCall:
        return this.handleToolInvoke(params);

      case WireMethod.ToolOptions:
        return this.handleToolOptions(params);

      case WireMethod.TriggerEnable:
        return this.handleTriggerEnable(params);

      case WireMethod.TriggerDisable:
        return this.handleTriggerDisable(params);

      case WireMethod.TriggerPoll:
        return this.handleTriggerPoll(params);

      default:
        return {
          error: {
            code: RpcErrorCode.MethodNotFound,
            message: `method "${method}" not supported by ${this.slug}`,
          },
        };
    }
  }

  private async handleToolInvoke(rawParams: unknown): Promise<DispatchOutput> {
    if (!rawParams || typeof rawParams !== "object") {
      return { error: { code: RpcErrorCode.InvalidParams, message: "invalid tool.invoke params" } };
    }
    const params = rawParams as ToolInvokeParams;
    const toolName = typeof params.tool_name === "string" ? params.tool_name.trim() : "";
    if (!toolName) {
      return { error: { code: RpcErrorCode.InvalidParams, message: "tool_name is required" } };
    }

    const entry = this.tools.get(toolName);
    if (!entry) {
      return { error: { code: RpcErrorCode.MethodNotFound, message: `unknown tool "${toolName}"` } };
    }

    this.invocationsTotal += 1;
    try {
      const normalizedParams: ToolInvokeParams = {
        ...params,
        tool_name: toolName,
        space_id: sanitizeExplicitSpaceId(params.space_id),
      };
      const result = await entry.executor.invokeTool(entry.spec, normalizedParams, this.hostCaller);
      const attachments: AttachmentRef[] | undefined = result.attachments;
      const wireResult: ToolInvokeResult = {
        ...(result.content !== undefined ? { content: result.content } : {}),
        ...(result.data !== undefined ? { data: result.data } : {}),
        ...(result.is_error ? { is_error: true } : {}),
      };
      return { result: wireResult, attachments };
    } catch (err) {
      const msg = err instanceof Error ? err.message : String(err);
      return {
        result: {
          content: msg,
          is_error: true,
        } satisfies ToolInvokeResult,
      };
    }
  }

  private async handleToolOptions(rawParams: unknown): Promise<DispatchOutput> {
    if (!rawParams || typeof rawParams !== "object") {
      return { error: { code: RpcErrorCode.InvalidParams, message: "invalid tool.options params" } };
    }
    const params = rawParams as ToolOptionsParams;
    const toolName = typeof params.tool_name === "string" ? params.tool_name.trim() : "";
    const fieldName = typeof params.field_name === "string" ? params.field_name.trim() : "";
    if (!toolName || !fieldName) {
      return {
        error: { code: RpcErrorCode.InvalidParams, message: "tool_name and field_name are required" },
      };
    }

    const entry = this.tools.get(toolName);
    if (!entry) {
      return { error: { code: RpcErrorCode.MethodNotFound, message: `unknown tool "${toolName}"` } };
    }

    try {
      const normalizedParams: ToolOptionsParams = {
        ...params,
        tool_name: toolName,
        field_name: fieldName,
        space_id: sanitizeExplicitSpaceId(params.space_id),
      };
      const result = await entry.executor.fetchOptions(entry.spec, normalizedParams, this.hostCaller);
      return { result };
    } catch (err) {
      return {
        error: {
          code: RpcErrorCode.InternalError,
          message: err instanceof Error ? err.message : String(err),
        },
      };
    }
  }

  private async handleTriggerEnable(rawParams: unknown): Promise<DispatchOutput> {
    if (!rawParams || typeof rawParams !== "object") {
      return { error: { code: RpcErrorCode.InvalidParams, message: "invalid trigger.enable params" } };
    }
    const params = rawParams as TriggerLifecycleParams;
    const triggerId = typeof params.trigger_id === "string" ? params.trigger_id.trim() : "";
    if (!triggerId) {
      return { error: { code: RpcErrorCode.InvalidParams, message: "trigger_id is required" } };
    }

    const triggerName = typeof params.trigger_name === "string" ? params.trigger_name.trim() : "";
    const entry = this.triggers.get(triggerName);
    const normalizedParams: TriggerLifecycleParams = {
      ...params,
      trigger_id: triggerId,
      space_id: sanitizeExplicitSpaceId(params.space_id),
    };

    let result: TriggerLifecycleResult = {
      ok: true,
      trigger_id: triggerId,
      state: {
        status: "enabled",
        event_type: entry?.spec.event_type ?? `ext.${this.slug}.trigger.fired`,
      },
      message: "trigger enabled",
    };

    if (entry?.executor.enableTrigger) {
      try {
        result = await entry.executor.enableTrigger(entry.spec, normalizedParams, this.hostCaller);
      } catch (err) {
        return {
          error: {
            code: RpcErrorCode.InternalError,
            message: err instanceof Error ? err.message : String(err),
          },
        };
      }
    }

    if (entry) {
      this.activeTriggers.set(triggerId, {
        spec: entry.spec,
        workflowId: params.workflow_id,
        triggerId,
        config: params.config,
        webhookUrl: params.webhook_url,
        enabledAt: new Date().toISOString(),
      });
    }

    return { result };
  }

  private async handleTriggerDisable(rawParams: unknown): Promise<DispatchOutput> {
    if (!rawParams || typeof rawParams !== "object") {
      return { error: { code: RpcErrorCode.InvalidParams, message: "invalid trigger.disable params" } };
    }
    const params = rawParams as TriggerLifecycleParams;
    const triggerId = typeof params.trigger_id === "string" ? params.trigger_id.trim() : "";
    if (!triggerId) {
      return { error: { code: RpcErrorCode.InvalidParams, message: "trigger_id is required" } };
    }

    const active = this.activeTriggers.get(triggerId);
    this.activeTriggers.delete(triggerId);
    const triggerName = (params.trigger_name?.trim() || active?.spec.name || "").trim();
    const entry = this.triggers.get(triggerName);
    const normalizedParams: TriggerLifecycleParams = {
      ...params,
      trigger_id: triggerId,
      space_id: sanitizeExplicitSpaceId(params.space_id),
    };

    if (entry?.executor.disableTrigger) {
      try {
        const res = await entry.executor.disableTrigger(entry.spec, normalizedParams, this.hostCaller);
        return { result: res };
      } catch (err) {
        return {
          error: {
            code: RpcErrorCode.InternalError,
            message: err instanceof Error ? err.message : String(err),
          },
        };
      }
    }

    return {
      result: {
        ok: true,
        trigger_id: triggerId,
        state: {
          status: "disabled",
          ...(active?.spec.event_type ? { event_type: active.spec.event_type } : {}),
        },
        message: "trigger disabled",
      } satisfies TriggerLifecycleResult,
    };
  }

  private async handleTriggerPoll(rawParams: unknown): Promise<DispatchOutput> {
    if (!rawParams || typeof rawParams !== "object") {
      return { error: { code: RpcErrorCode.InvalidParams, message: "invalid trigger.poll params" } };
    }
    const params = rawParams as TriggerPollParams;
    const active = params.trigger_id ? this.activeTriggers.get(params.trigger_id) : undefined;
    const triggerName = (params.trigger_name?.trim() || active?.spec.name || "").trim();
    const entry = this.triggers.get(triggerName);
    if (!entry || !entry.executor.pollTrigger) {
      return {
        error: {
          code: RpcErrorCode.MethodNotFound,
          message: `unknown polling trigger "${triggerName || params.trigger_id}"`,
        },
      };
    }

    const normalizedParams: TriggerPollParams = {
      ...params,
      config: params.config ?? active?.config,
      space_id: sanitizeExplicitSpaceId(params.space_id),
    };

    try {
      const pollRes = await entry.executor.pollTrigger(entry.spec, normalizedParams, this.hostCaller);
      const prefix = `ext.${this.slug}.`;
      const events = (pollRes.events ?? []).slice(
        0,
        params.max_events && params.max_events > 0 ? params.max_events : undefined,
      );

      for (const evt of events) {
        if (!evt.event_type.startsWith(prefix)) {
          evt.event_type = entry.spec.event_type || `${prefix}trigger.fired`;
        }
        if (this.hostCaller) {
          await this.emitEvent({
            event_type: evt.event_type,
            org_id: params.org_id,
            ...(normalizedParams.space_id ? { space_id: normalizedParams.space_id } : {}),
            subject_uri: evt.subject_uri,
            dedupe_key: evt.dedupe_key,
            payload: evt.payload,
            run_token: params.run_token,
          });
        }
      }

      return {
        result: {
          events,
          next_cursor: pollRes.next_cursor ?? params.cursor_state,
          has_more:
            Boolean(pollRes.has_more) ||
            Boolean(params.max_events && params.max_events > 0 && (pollRes.events?.length ?? 0) > params.max_events),
        } satisfies TriggerPollResult,
      };
    } catch (err) {
      return {
        error: {
          code: RpcErrorCode.InternalError,
          message: err instanceof Error ? err.message : String(err),
        },
      };
    }
  }
}
