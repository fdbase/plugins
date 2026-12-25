// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import crypto from "node:crypto";
import path from "node:path";
import {
  INLINE_FILE_MAX_BYTES,
  MAX_KV_SCOPE_KEY_LEN,
  MAX_KV_VALUE_BYTES,
  WireMethod,
  type AttachmentRef,
  type CredentialRefreshResult,
  type HostCaller,
  type HostFileCommitParams,
  type HostFilePresignParams,
  type HostFilePresignResult,
  type HostFileUploadInlineParams,
  type HostFileUploadResult,
  type HostKVParams,
  type HostKVResult,
  type HostLLMInvokeParams,
  type HostLLMInvokeResult,
  type HostCredentialRefreshParams,
} from "./protocol.ts";
import { createNetsecFetch, type NetsecConfig, type NetsecFetchFn } from "./netsec-fetch.ts";

export interface InvocationContextMeta {
  readonly runToken: string;
  readonly orgId: string;
  /**
   * Explicit UUID space_id only. MUST NEVER be populated from human-readable space_slug!
   * When omitted, L1 HostRPCGateway derives SpaceID from the signed run_token.
   */
  readonly spaceId: string;
  readonly userId?: string;
  readonly credentialId?: string;
  readonly credentialSlot?: string;
}

export interface UploadedFileHandle {
  readonly uri: string;
  readonly url: string;
  readonly blobKey?: string;
  readonly streamUrl?: string;
  readonly filename: string;
  readonly mimeType: string;
  readonly sizeBytes: number;
  readonly sha256: string;
  readonly mode: "inline" | "presigned";
  readonly attachment: AttachmentRef;
}

function isForbiddenCredentialSecretKey(rawKey: string): boolean {
  const normalized = rawKey.trim().toLowerCase().replace(/[^a-z0-9]/g, "");
  return (
    normalized === "clientsecret" ||
    normalized === "refreshtoken" ||
    normalized.endsWith("clientsecret") ||
    normalized.endsWith("refreshtoken")
  );
}

function sanitizeCredentialValue(value: unknown): unknown {
  if (Array.isArray(value)) {
    return value.map((item) => sanitizeCredentialValue(item));
  }
  if (value && typeof value === "object") {
    return sanitizeCredentialsForConnector(value as Record<string, unknown>);
  }
  return value;
}

/**
 * Strips long-lived OAuth2 secrets (client_secret / clientSecret / refresh_token /
 * refreshToken and any suffixed variants, recursively across objects & arrays)
 * so UID 10002 connector code never receives or persists them.
 */
export function sanitizeCredentialsForConnector(
  creds?: Record<string, unknown>,
): Record<string, unknown> {
  if (!creds || typeof creds !== "object") {
    return {};
  }
  const out: Record<string, unknown> = {};
  for (const [k, v] of Object.entries(creds)) {
    if (isForbiddenCredentialSecretKey(k)) {
      continue;
    }
    out[k] = sanitizeCredentialValue(v);
  }
  return out;
}

/**
 * Preserves ONLY an explicit space_id (trimmed). Never falls back to space_slug.
 */
export function sanitizeExplicitSpaceId(spaceId?: string): string {
  return typeof spaceId === "string" ? spaceId.trim() : "";
}

export function buildKvScopeKey(namespace: string, connectorId: string, spaceId: string): string {
  const clean = (s: string): string => s.trim().replace(/\.\./g, "_").replace(/\0/g, "");
  const raw = `${clean(namespace)}:${clean(connectorId)}:${clean(spaceId)}`;
  if (raw.length <= MAX_KV_SCOPE_KEY_LEN) {
    return raw;
  }
  const digest = crypto.createHash("sha256").update(raw).digest("hex").slice(0, 32);
  return `${clean(namespace)}:sha256:${digest}`;
}

export function sanitizeWireFilename(raw?: string): string {
  const normalized = (raw ?? "").trim().replace(/\\/g, "/");
  const base = path.posix.basename(normalized);
  let clean = "";
  for (let i = 0; i < base.length; i += 1) {
    const code = base.charCodeAt(i);
    if (code < 0x20 || code === 0x7f || base[i] === "/" || base[i] === "\\") {
      continue;
    }
    clean += base[i];
  }
  clean = clean.replace(/\.\./g, "_").trim();
  if (!clean || clean === "." || clean === "..") {
    return "upload.bin";
  }
  return clean.slice(0, 255);
}

export function normalizeWireMimeType(raw?: string): string {
  let mt = (raw ?? "").trim();
  const semi = mt.indexOf(";");
  if (semi >= 0) {
    mt = mt.slice(0, semi).trim();
  }
  mt = mt.toLowerCase();
  if (!mt || mt.length > 128) {
    return "application/octet-stream";
  }
  if (!/^[a-z0-9][a-z0-9!#$&^_.+-]*\/[a-z0-9][a-z0-9!#$&^_.+-]*$/.test(mt)) {
    return "application/octet-stream";
  }
  return mt;
}

export function isUnauthorizedHttpOrError(err: unknown): boolean {
  if (!err) {
    return false;
  }
  if (typeof err === "object") {
    const rec = err as Record<string, unknown>;
    const status = rec["status"] ?? rec["statusCode"] ?? rec["httpCode"];
    if (status === 401 || status === "401") {
      return true;
    }
    const resp = rec["response"];
    if (resp && typeof resp === "object") {
      const rStatus = (resp as Record<string, unknown>)["status"];
      if (rStatus === 401 || rStatus === "401") {
        return true;
      }
    }
  }
  const msg = err instanceof Error ? err.message.toLowerCase() : String(err).toLowerCase();
  return msg.includes("401") || msg.includes("unauthorized") || msg.includes("token_expired");
}

/**
 * High-level Host-RPC client translating connector storage, binary uploads,
 * LLM invocations, and OAuth2 token refreshes into FDBase ext/wire v2 calls.
 */
export class HostRpcClient {
  private readonly caller: HostCaller;
  private readonly uploadFetch: NetsecFetchFn;

  constructor(caller: HostCaller, netsecCfg?: NetsecConfig) {
    this.caller = caller;
    this.uploadFetch = createNetsecFetch(netsecCfg);
  }

  async kvGet(ctx: InvocationContextMeta, scopeKey: string, key: string): Promise<Buffer | null> {
    const cleanKey = key.trim();
    if (!cleanKey) {
      throw new Error("host.kv.get: key is required");
    }
    const params: HostKVParams = {
      run_token: ctx.runToken,
      scope_key: scopeKey,
      key: cleanKey,
    };
    if (ctx.spaceId) {
      params.space_id = ctx.spaceId;
    }
    const res = await this.caller.callHost<HostKVResult>(WireMethod.HostKVGet, params);
    if (!res?.found || !res.value_b64) {
      return null;
    }
    return Buffer.from(res.value_b64, "base64");
  }

  async kvSet(
    ctx: InvocationContextMeta,
    scopeKey: string,
    key: string,
    value: Buffer | Uint8Array | string,
    ttlSec?: number,
  ): Promise<void> {
    const cleanKey = key.trim();
    if (!cleanKey) {
      throw new Error("host.kv.set: key is required");
    }
    const buf = typeof value === "string" ? Buffer.from(value, "utf8") : Buffer.from(value);
    if (buf.byteLength > MAX_KV_VALUE_BYTES) {
      throw new Error(`host.kv.set: value size ${buf.byteLength} exceeds limit ${MAX_KV_VALUE_BYTES}`);
    }
    const params: HostKVParams = {
      run_token: ctx.runToken,
      scope_key: scopeKey,
      key: cleanKey,
      value_b64: buf.toString("base64"),
    };
    if (ctx.spaceId) {
      params.space_id = ctx.spaceId;
    }
    if (ttlSec && ttlSec > 0) {
      params.ttl_sec = Math.floor(ttlSec);
    }
    await this.caller.callHost<HostKVResult>(WireMethod.HostKVSet, params);
  }

  async kvDelete(ctx: InvocationContextMeta, scopeKey: string, key: string): Promise<boolean> {
    const cleanKey = key.trim();
    if (!cleanKey) {
      throw new Error("host.kv.delete: key is required");
    }
    const params: HostKVParams = {
      run_token: ctx.runToken,
      scope_key: scopeKey,
      key: cleanKey,
    };
    if (ctx.spaceId) {
      params.space_id = ctx.spaceId;
    }
    const res = await this.caller.callHost<HostKVResult>(WireMethod.HostKVDelete, params);
    return Boolean(res?.deleted);
  }

  /**
   * Uploads binary content to FDBase L1 object storage, strictly respecting the
   * 4 MiB inline threshold to protect the 16 MiB ext/wire v2 frame limit:
   *  - <= 4 MiB: host.file.upload_inline
   *  - >  4 MiB: host.file.presign_upload -> HTTP PUT/POST (no redirects) -> host.file.commit
   */
  async uploadFile(
    ctx: InvocationContextMeta,
    opts: { filename: string; mimeType?: string; data: Buffer | Uint8Array },
  ): Promise<UploadedFileHandle> {
    const buf = Buffer.from(opts.data);
    const filename = sanitizeWireFilename(opts.filename);
    const mimeType = normalizeWireMimeType(opts.mimeType);
    const shaHex = crypto.createHash("sha256").update(buf).digest("hex");

    if (buf.byteLength <= INLINE_FILE_MAX_BYTES) {
      const params: HostFileUploadInlineParams = {
        run_token: ctx.runToken,
        filename,
        mime_type: mimeType,
        content_b64: buf.toString("base64"),
        sha256: shaHex,
      };
      if (ctx.spaceId) {
        params.space_id = ctx.spaceId;
      }
      const out = await this.caller.callHost<HostFileUploadResult>(WireMethod.HostFileUploadInline, params);
      return buildUploadHandle(out, filename, mimeType, buf.byteLength, shaHex, "inline");
    }

    const presignParams: HostFilePresignParams = {
      run_token: ctx.runToken,
      filename,
      mime_type: mimeType,
      size_bytes: buf.byteLength,
      sha256: shaHex,
    };
    if (ctx.spaceId) {
      presignParams.space_id = ctx.spaceId;
    }
    const presign = await this.caller.callHost<HostFilePresignResult>(
      WireMethod.HostFilePresignUpload,
      presignParams,
    );
    const uploadUrl = (presign?.upload_url ?? "").trim();
    if (!uploadUrl) {
      throw new Error("host.file.presign_upload returned empty upload_url");
    }
    const method = (presign.method ?? "PUT").trim().toUpperCase();
    if (method !== "PUT" && method !== "POST") {
      throw new Error(`host.file.presign_upload returned forbidden HTTP method "${method}"`);
    }

    const putHeaders: Record<string, string> = {
      "content-type": mimeType,
      ...(presign.headers ?? {}),
    };
    const putResp = await this.uploadFetch(uploadUrl, {
      method,
      headers: putHeaders,
      body: buf,
      followRedirects: false,
      timeoutMs: 60_000,
    });
    if (!putResp.ok) {
      throw new Error(`presigned upload failed with HTTP ${putResp.status}`);
    }

    const commitParams: HostFileCommitParams = {
      run_token: ctx.runToken,
      upload_id: presign.upload_id,
      sha256: shaHex,
      size_bytes: buf.byteLength,
    };
    const committed = await this.caller.callHost<HostFileUploadResult>(
      WireMethod.HostFileCommit,
      commitParams,
    );
    return buildUploadHandle(committed, filename, mimeType, buf.byteLength, shaHex, "presigned");
  }

  async invokeLLM(
    ctx: InvocationContextMeta,
    params: Omit<HostLLMInvokeParams, "run_token">,
  ): Promise<HostLLMInvokeResult> {
    return this.caller.callHost<HostLLMInvokeResult>(WireMethod.HostLLMInvoke, {
      ...params,
      run_token: ctx.runToken,
    });
  }

  async refreshCredential(
    ctx: InvocationContextMeta,
    override?: { credentialId?: string; credentialSlot?: string },
  ): Promise<CredentialRefreshResult> {
    const params: HostCredentialRefreshParams = {
      run_token: ctx.runToken,
      force_refresh: true,
    };
    const credId = override?.credentialId ?? ctx.credentialId;
    const credSlot = override?.credentialSlot ?? ctx.credentialSlot;
    if (credId) {
      params.credential_id = credId;
    }
    if (credSlot) {
      params.credential_slot = credSlot;
    }
    const out = await this.caller.callHost<CredentialRefreshResult>(
      WireMethod.HostCredentialRefresh,
      params,
    );
    if (!out?.access_token?.trim()) {
      throw new Error("host.credential.refresh returned empty access_token");
    }
    return out;
  }
}

function buildUploadHandle(
  out: HostFileUploadResult,
  filename: string,
  mimeType: string,
  sizeBytes: number,
  sha256: string,
  mode: "inline" | "presigned",
): UploadedFileHandle {
  const uri = out.uri || out.url || "";
  const url = out.url || out.uri || "";
  const attachment: AttachmentRef = {
    uri,
    stream_url: out.stream_url,
    mime_type: out.mime_type || mimeType,
    size_bytes: out.size_bytes || sizeBytes,
    sha256: out.sha256 || sha256,
  };
  return {
    uri,
    url,
    blobKey: out.blob_key,
    streamUrl: out.stream_url,
    filename: out.filename || filename,
    mimeType: out.mime_type || mimeType,
    sizeBytes: out.size_bytes || sizeBytes,
    sha256: out.sha256 || sha256,
    mode,
    attachment,
  };
}
