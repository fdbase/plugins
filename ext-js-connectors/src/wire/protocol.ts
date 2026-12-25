// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

/**
 * Byte-compatible FDBase ext/wire v2 JSON-RPC 2.0 protocol definitions.
 * Mirrors fdbase/server/pkg/extsdk & ext-dify-runtime/internal/wirebridge/protocol.go.
 */

export const JSONRPC_VERSION = "2.0" as const;
export const WIRE_PROTOCOL_VERSION = "fdbase.wire/v2" as const;
export const HEADER_PLUGIN_TOKEN = "X-FDBase-Plugin-Token" as const;
export const HEADER_RPC_SIGNATURE = "X-FDBase-Signature" as const;
export const DEFAULT_MAX_FRAME_SIZE = 16 * 1024 * 1024; // 16 MiB
export const INLINE_FILE_MAX_BYTES = 4 * 1024 * 1024; // 4 MiB
export const MAX_KV_VALUE_BYTES = 1 * 1024 * 1024; // 1 MiB
export const MAX_KV_SCOPE_KEY_LEN = 128;

export const DEFAULT_PLUGIN_SLUG = "ext-js-connectors" as const;
export const DEFAULT_PLUGIN_VERSION = "0.1.0" as const;

export const WireMethod = {
  PluginRegister: "plugin.register",
  PluginHealth: "plugin.health",
  Handshake: "handshake",
  Health: "health",

  ToolList: "tool.list",
  ToolInvoke: "tool.invoke",
  ToolCall: "tool.call",
  ToolOptions: "tool.options",

  TriggerEnable: "trigger.enable",
  TriggerDisable: "trigger.disable",
  TriggerPoll: "trigger.poll",

  EventEmit: "event.emit",
  RPCCancel: "rpc.cancel",

  HostKVGet: "host.kv.get",
  HostKVSet: "host.kv.set",
  HostKVDelete: "host.kv.delete",

  HostFileUploadInline: "host.file.upload_inline",
  HostFilePresignUpload: "host.file.presign_upload",
  HostFileCommit: "host.file.commit",

  HostLLMInvoke: "host.llm.invoke",
  HostCredentialRefresh: "host.credential.refresh",
} as const;

export const RpcErrorCode = {
  ParseError: -32700,
  InvalidRequest: -32600,
  MethodNotFound: -32601,
  InvalidParams: -32602,
  InternalError: -32603,
  Canceled: -32800,
} as const;

export interface RPCError {
  code: number;
  message: string;
  data?: unknown;
}

export class WireRPCError extends Error {
  readonly code: number;
  readonly data?: unknown;

  constructor(code: number, message: string, data?: unknown) {
    super(`wire rpc error ${code}: ${message}`);
    this.name = "WireRPCError";
    this.code = code;
    this.data = data;
  }

  toJSON(): RPCError {
    const out: RPCError = { code: this.code, message: this.message };
    if (this.data !== undefined) {
      out.data = this.data;
    }
    return out;
  }
}

export interface AttachmentRef {
  uri?: string;
  stream_url?: string;
  uds_path?: string;
  mime_type?: string;
  size_bytes?: number;
  sha256?: string;
  expires_at?: string;
}

export interface Frame {
  jsonrpc: string;
  id?: number;
  method?: string;
  params?: unknown;
  result?: unknown;
  error?: RPCError;
  attachments?: AttachmentRef[];
}

export interface Principal {
  org_id?: string;
  space_slug?: string;
  user_id?: string;
  role?: string;
  scopes?: string[];
}

export type ConnectorEcosystem = "activepieces" | "n8n_community";

export interface FDBaseToolSpec {
  name: string;
  title?: string;
  description: string;
  plugin_slug?: string;
  ecosystem: ConnectorEcosystem;
  category?: string;
  risk_level?: string;
  read_only?: boolean;
  required_scopes?: string[];
  input_schema?: Record<string, unknown>;
  output_schema?: Record<string, unknown>;
  credential_schema?: Record<string, unknown>;
  dynamic_options?: string[];
  package_name?: string;
  connector_id?: string;
  action_name?: string;
}

export interface FDBaseTriggerSpec {
  name: string;
  event_type: string;
  title?: string;
  description: string;
  ecosystem: ConnectorEcosystem;
  package_name: string;
  connector_id: string;
  trigger_name: string;
  trigger_kind: "polling" | "webhook";
  input_schema?: Record<string, unknown>;
  output_schema?: Record<string, unknown>;
  credential_schema?: Record<string, unknown>;
  dynamic_options?: string[];
}

export interface RegisterParams {
  plugin_slug: string;
  version: string;
  transport: string;
  capabilities?: string[];
  tools?: FDBaseToolSpec[];
  manifest?: Record<string, unknown>;
  metadata?: Record<string, string>;
}

export interface RegisterResult {
  accepted: boolean;
  plugin_slug: string;
  protocol_version: string;
}

export interface HealthStatus {
  healthy: boolean;
  state: string;
  message: string;
  checked_at: string;
  details?: Record<string, string>;
}

export interface ToolListResult {
  tools: FDBaseToolSpec[];
  triggers?: FDBaseTriggerSpec[];
}

export interface ToolInvokeParams {
  tool_name: string;
  arguments?: Record<string, unknown>;
  credentials?: Record<string, unknown>;
  credential_id?: string;
  credential_slot?: string;
  run_token?: string;
  principal?: Principal;
  org_id?: string;
  space_id?: string;
  space_slug?: string;
  trace_id?: string;
}

export interface ToolInvokeResult {
  content?: string;
  data?: unknown;
  is_error?: boolean;
  attachments?: AttachmentRef[];
}

export interface ToolOptionsParams {
  tool_name: string;
  field_name: string;
  current_params?: Record<string, unknown>;
  credentials?: Record<string, unknown>;
  credential_id?: string;
  credential_slot?: string;
  search?: string;
  cursor?: string;
  principal?: Principal;
  run_token?: string;
  org_id?: string;
  space_id?: string;
  space_slug?: string;
}

export interface OptionItem {
  label: string;
  value: string;
  description?: string;
  icon?: string;
}

export interface ToolOptionsResult {
  options: OptionItem[];
  next_cursor?: string;
  has_more?: boolean;
}

export interface TriggerLifecycleParams {
  workflow_id: string;
  trigger_id: string;
  trigger_name?: string;
  org_id?: string;
  space_id?: string;
  space_slug?: string;
  config?: Record<string, unknown>;
  webhook_url?: string;
  credentials?: Record<string, unknown>;
  credential_id?: string;
  credential_slot?: string;
  run_token?: string;
}

export interface TriggerLifecycleResult {
  ok: boolean;
  trigger_id: string;
  subscription_id?: string;
  state?: Record<string, unknown>;
  message?: string;
}

export interface TriggerPollParams {
  workflow_id: string;
  trigger_id: string;
  trigger_name?: string;
  org_id?: string;
  space_id?: string;
  space_slug?: string;
  config?: Record<string, unknown>;
  cursor_state?: Record<string, unknown>;
  credentials?: Record<string, unknown>;
  credential_id?: string;
  credential_slot?: string;
  max_events?: number;
  run_token?: string;
}

export interface TriggerPollEvent {
  event_type: string;
  dedupe_key?: string;
  subject_uri?: string;
  occurred_at?: string;
  payload?: unknown;
}

export interface TriggerPollResult {
  events: TriggerPollEvent[];
  next_cursor?: Record<string, unknown>;
  has_more?: boolean;
}

export interface EventEmitParams {
  event_type: string;
  org_id?: string;
  space_id?: string;
  subject_uri?: string;
  dedupe_key?: string;
  depth?: number;
  payload?: unknown;
  run_token?: string;
}

export interface EventEmitResult {
  accepted: boolean;
  event_id: string;
  event_type: string;
  emitted_at: string;
}

export interface HostKVParams {
  run_token: string;
  space_id?: string;
  scope_key?: string;
  key: string;
  value_b64?: string;
  ttl_sec?: number;
}

export interface HostKVResult {
  found?: boolean;
  deleted?: boolean;
  key?: string;
  value_b64?: string;
  size_bytes?: number;
  expires_at?: string;
  updated_at?: string;
}

export interface HostFileUploadInlineParams {
  run_token: string;
  space_id?: string;
  filename: string;
  mime_type: string;
  content_b64: string;
  sha256?: string;
}

export interface HostFilePresignParams {
  run_token: string;
  space_id?: string;
  filename: string;
  mime_type: string;
  size_bytes: number;
  sha256?: string;
  ttl_sec?: number;
}

export interface HostFilePresignResult {
  upload_id: string;
  upload_url: string;
  method?: string;
  headers?: Record<string, string>;
  blob_key?: string;
  expires_at?: string;
}

export interface HostFileCommitParams {
  run_token: string;
  upload_id: string;
  sha256?: string;
  size_bytes?: number;
}

export interface HostFileUploadResult {
  uri: string;
  blob_key?: string;
  filename?: string;
  mime_type: string;
  size_bytes: number;
  sha256: string;
  created_at?: string;
  url?: string;
  stream_url?: string;
}

export interface HostLLMMessage {
  role: string;
  content: string;
  name?: string;
}

export interface HostLLMInvokeParams {
  run_token: string;
  model_hint?: string;
  messages: HostLLMMessage[];
  response_schema?: Record<string, unknown>;
  json_mode?: boolean;
  max_tokens?: number;
  temperature?: number;
  depth?: number;
}

export interface HostLLMUsage {
  prompt_tokens?: number;
  completion_tokens?: number;
  total_tokens?: number;
  model?: string;
  provider_slug?: string;
}

export interface HostLLMInvokeResult {
  content: string;
  finish_reason?: string;
  usage?: HostLLMUsage;
  model?: string;
  structured_output?: Record<string, unknown>;
}

export interface HostCredentialRefreshParams {
  run_token: string;
  credential_id?: string;
  credential_slot?: string;
  force_refresh?: boolean;
}

export interface CredentialRefreshResult {
  credential_id?: string;
  access_token: string;
  token_type?: string;
  expires_at?: string;
  scope?: string;
  token_field?: string;
}

export interface HostCaller {
  callHost<TResult = unknown>(method: string, params: unknown, timeoutMs?: number): Promise<TResult>;
}
