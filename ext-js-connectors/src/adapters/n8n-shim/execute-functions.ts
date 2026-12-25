// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import type { AttachmentRef } from "../../wire/protocol.ts";
import {
  HostRpcClient,
  isUnauthorizedHttpOrError,
  sanitizeCredentialsForConnector,
  type InvocationContextMeta,
} from "../../wire/host-rpc.ts";
import { createNetsecFetch, type NetsecConfig, type NetsecFetchFn } from "../../wire/netsec-fetch.ts";
import {
  BINARY_ENCODING,
  NodeApiError,
  NodeOperationError,
  type IBinaryData,
  type IDataObject,
  type INodeExecutionData,
  type INodeRef,
  type IPairedItemData,
} from "./clean-n8n-workflow.ts";
import {
  applyCredentialAuth,
  buildTargetUrl,
  getByDotPath,
  hasHeaderCaseInsensitive,
  normalizeLegacyOptions,
  parseResponseBody,
  type ICredentialAuthenticate,
  type ICredentialAuthenticateGeneric,
  type ICredentialTypeDefinition,
  type N8nHttpRequestOptions,
  type N8nNodeProperty,
} from "./http-helpers.ts";

export {
  getByDotPath,
  type ICredentialAuthenticate,
  type ICredentialAuthenticateGeneric,
  type ICredentialTypeDefinition,
  type N8nHttpRequestOptions,
  type N8nNodeProperty,
};

export interface ExecuteContextOptions {
  readonly node: INodeRef;
  readonly parameters: Record<string, unknown>;
  readonly nodeProperties?: readonly N8nNodeProperty[];
  readonly inputItems: INodeExecutionData[];
  readonly credentials: Record<string, unknown>;
  readonly credentialRegistry?: ReadonlyMap<string, ICredentialTypeDefinition>;
  readonly continueOnFail?: boolean;
  readonly hostRpc: HostRpcClient | null;
  readonly meta: InvocationContextMeta;
  readonly kvScopeKey: string;
  readonly netsec?: NetsecConfig;
  readonly attachments: AttachmentRef[];
  readonly staticDataSeed?: Record<string, unknown>;
}

/**
 * Clean-room Tier 1/2 IExecuteFunctions / IPollFunctions / ILoadOptionsFunctions
 * context bridging community n8n-nodes-* executions onto FDBase Wire v2.
 */
export class N8nExecuteContext {
  private readonly node: INodeRef;
  private readonly parameters: Record<string, unknown>;
  private readonly propertyDefaults: Map<string, unknown>;
  private readonly inputItems: INodeExecutionData[];
  private credentials: Record<string, unknown>;
  private readonly credentialRegistry: ReadonlyMap<string, ICredentialTypeDefinition>;
  private readonly continueOnFailFlag: boolean;
  private readonly hostRpc: HostRpcClient | null;
  private readonly meta: InvocationContextMeta;
  private readonly kvScopeKey: string;
  private readonly fetchFn: NetsecFetchFn;
  private readonly attachments: AttachmentRef[];
  private readonly binaryBufferCache = new Map<string, Buffer>();
  private readonly staticDataMap = new Map<string, Record<string, unknown>>();
  private readonly dirtyStaticTypes = new Set<string>();

  readonly logger = {
    debug: (_msg: string, _meta?: Record<string, unknown>) => {},
    info: (_msg: string, _meta?: Record<string, unknown>) => {},
    warn: (_msg: string, _meta?: Record<string, unknown>) => {},
    error: (_msg: string, _meta?: Record<string, unknown>) => {},
  };

  readonly helpers: {
    httpRequest: (options: N8nHttpRequestOptions) => Promise<unknown>;
    httpRequestWithAuthentication: (
      credentialType: string,
      options: N8nHttpRequestOptions,
    ) => Promise<unknown>;
    request: (uriOrOptions: string | N8nHttpRequestOptions, extra?: N8nHttpRequestOptions) => Promise<unknown>;
    requestWithAuthentication: (
      credentialType: string,
      options: N8nHttpRequestOptions,
    ) => Promise<unknown>;
    requestOAuth2: (credentialType: string, options: N8nHttpRequestOptions) => Promise<unknown>;
    prepareBinaryData: (
      binaryData: Buffer | Uint8Array | string,
      filePath?: string,
      mimeType?: string,
    ) => Promise<IBinaryData>;
    assertBinaryData: (itemIndex: number, propertyName: string) => IBinaryData;
    getBinaryDataBuffer: (itemIndex: number, propertyName: string) => Promise<Buffer>;
    returnJsonArray: (jsonData: IDataObject | IDataObject[]) => INodeExecutionData[];
    constructExecutionMetaData: (
      inputData: INodeExecutionData[],
      options: { itemData: IPairedItemData | IPairedItemData[] },
    ) => INodeExecutionData[];
    copyInputItems: (items: INodeExecutionData[], properties: string[]) => IDataObject[];
  };

  constructor(opts: ExecuteContextOptions) {
    this.node = opts.node;
    this.parameters = opts.parameters;
    this.propertyDefaults = new Map<string, unknown>();
    for (const p of opts.nodeProperties ?? []) {
      if (p.default !== undefined) {
        this.propertyDefaults.set(p.name, p.default);
      }
    }
    this.inputItems = opts.inputItems.length > 0 ? opts.inputItems : [{ json: {} }];
    this.credentials = sanitizeCredentialsForConnector(opts.credentials);
    this.credentialRegistry = opts.credentialRegistry ?? new Map();
    this.continueOnFailFlag = Boolean(opts.continueOnFail);
    this.hostRpc = opts.hostRpc;
    this.meta = opts.meta;
    this.kvScopeKey = opts.kvScopeKey;
    this.fetchFn = createNetsecFetch(opts.netsec);
    this.attachments = opts.attachments;

    if (opts.staticDataSeed) {
      this.staticDataMap.set("node", { ...opts.staticDataSeed });
    }

    this.helpers = {
      httpRequest: (reqOpts) => this.doHttpRequest(reqOpts),
      httpRequestWithAuthentication: (credType, reqOpts) =>
        this.doAuthenticatedHttpRequest(credType, reqOpts, false),
      request: (uriOrOpts, extra) => this.doLegacyRequest(uriOrOpts, extra),
      requestWithAuthentication: (credType, reqOpts) =>
        this.doAuthenticatedHttpRequest(credType, normalizeLegacyOptions(reqOpts), false),
      requestOAuth2: (credType, reqOpts) =>
        this.doAuthenticatedHttpRequest(credType, reqOpts, true),
      prepareBinaryData: (data, filePath, mimeType) =>
        this.doPrepareBinaryData(data, filePath, mimeType),
      assertBinaryData: (itemIndex, propertyName) =>
        this.doAssertBinaryData(itemIndex, propertyName),
      getBinaryDataBuffer: (itemIndex, propertyName) =>
        this.doGetBinaryDataBuffer(itemIndex, propertyName),
      returnJsonArray: (jsonData) => {
        const list = Array.isArray(jsonData) ? jsonData : [jsonData];
        return list.map((entry) => ({
          json: entry && typeof entry === "object" ? entry : { data: entry },
        }));
      },
      constructExecutionMetaData: (inputData, { itemData }) =>
        inputData.map((item) => ({ ...item, pairedItem: itemData })),
      copyInputItems: (items, properties) =>
        items.map((item) => {
          const out: IDataObject = {};
          for (const key of properties) {
            out[key] = getByDotPath(item.json, key);
          }
          return out;
        }),
    };
  }

  async hydrateStaticData(type: "node" | "global" = "node"): Promise<void> {
    if (this.staticDataMap.has(type) || !this.hostRpc) {
      return;
    }
    try {
      const buf = await this.hostRpc.kvGet(this.meta, this.kvScopeKey, `static:${type}`);
      if (buf) {
        const parsed = JSON.parse(buf.toString("utf8")) as unknown;
        if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
          this.staticDataMap.set(type, parsed as Record<string, unknown>);
        }
      }
    } catch {
      // Ignore missing key on initial run.
    }
  }

  async flushStaticData(): Promise<Record<string, unknown>> {
    const nodeData = this.staticDataMap.get("node") ?? {};
    if (this.hostRpc) {
      for (const type of this.dirtyStaticTypes) {
        const data = this.staticDataMap.get(type);
        if (data) {
          await this.hostRpc.kvSet(this.meta, this.kvScopeKey, `static:${type}`, JSON.stringify(data));
        }
      }
    }
    return nodeData;
  }

  getInputData(_inputIndex = 0, _connectionType = "main"): INodeExecutionData[] {
    return this.inputItems;
  }

  getNodeParameter(parameterName: string, _itemIndex = 0, fallbackValue?: unknown): unknown {
    const val = getByDotPath(this.parameters, parameterName);
    if (val !== undefined) {
      return val;
    }
    if (fallbackValue !== undefined) {
      return fallbackValue;
    }
    const topName = parameterName.split(".")[0] ?? parameterName;
    if (this.propertyDefaults.has(parameterName)) {
      return this.propertyDefaults.get(parameterName);
    }
    if (topName === parameterName && this.propertyDefaults.has(topName)) {
      return this.propertyDefaults.get(topName);
    }
    return undefined;
  }

  async getCredentials(type: string, _itemIndex = 0): Promise<Record<string, unknown>> {
    const nested = this.credentials[type];
    if (nested && typeof nested === "object" && !Array.isArray(nested)) {
      return sanitizeCredentialsForConnector(nested as Record<string, unknown>);
    }
    return { ...this.credentials };
  }

  continueOnFail(): boolean {
    return this.continueOnFailFlag;
  }

  getNode(): INodeRef {
    return this.node;
  }

  getMode(): string {
    return "trigger";
  }

  getTimezone(): string {
    return "UTC";
  }

  getWorkflowStaticData(type: string): Record<string, unknown> {
    const key = type === "global" ? "global" : "node";
    this.dirtyStaticTypes.add(key);
    let data = this.staticDataMap.get(key);
    if (!data) {
      data = {};
      this.staticDataMap.set(key, data);
    }
    return data;
  }

  private async doLegacyRequest(
    uriOrOptions: string | N8nHttpRequestOptions,
    extra?: N8nHttpRequestOptions,
  ): Promise<unknown> {
    const merged: N8nHttpRequestOptions =
      typeof uriOrOptions === "string"
        ? { ...(extra ?? {}), url: uriOrOptions }
        : { ...uriOrOptions, ...(extra ?? {}) };
    return this.doHttpRequest(normalizeLegacyOptions(merged));
  }

  private async doAuthenticatedHttpRequest(
    credentialType: string,
    options: N8nHttpRequestOptions,
    forceOAuth2Bearer: boolean,
  ): Promise<unknown> {
    const credDef = this.credentialRegistry.get(credentialType);
    const executeWithCurrentCreds = async (): Promise<unknown> => {
      const creds = await this.getCredentials(credentialType);
      const prepared = await applyCredentialAuth(creds, credDef, options, forceOAuth2Bearer);
      return this.doHttpRequest(prepared, credDef?.allowedDomains);
    };

    try {
      return await executeWithCurrentCreds();
    } catch (err) {
      if (
        isUnauthorizedHttpOrError(err) &&
        this.hostRpc &&
        (this.meta.credentialId || this.meta.credentialSlot)
      ) {
        const refreshed = await this.hostRpc.refreshCredential(this.meta);
        const tokenField = refreshed.token_field?.trim() || "access_token";
        const updated = {
          ...this.credentials,
          [tokenField]: refreshed.access_token,
          access_token: refreshed.access_token,
        };
        if (this.credentials[credentialType] && typeof this.credentials[credentialType] === "object") {
          updated[credentialType] = {
            ...(this.credentials[credentialType] as Record<string, unknown>),
            [tokenField]: refreshed.access_token,
            access_token: refreshed.access_token,
          };
        }
        this.credentials = updated;
        return executeWithCurrentCreds();
      }
      throw err;
    }
  }

  private async doHttpRequest(
    options: N8nHttpRequestOptions,
    allowedDomains?: readonly string[],
  ): Promise<unknown> {
    const targetUrl = buildTargetUrl(options.baseURL, options.url ?? options.uri ?? "", options.qs);
    const headers: Record<string, string> = {};
    if (options.headers) {
      for (const [k, v] of Object.entries(options.headers)) {
        if (v !== undefined && v !== null) {
          headers[k] = String(v);
        }
      }
    }
    if (options.auth?.username !== undefined) {
      const b64 = Buffer.from(`${options.auth.username}:${options.auth.password ?? ""}`).toString("base64");
      headers["Authorization"] = `Basic ${b64}`;
    }

    let body: Buffer | string | undefined;
    if (options.body !== undefined && options.body !== null) {
      if (Buffer.isBuffer(options.body) || options.body instanceof Uint8Array) {
        body = Buffer.from(options.body);
      } else if (typeof options.body === "string") {
        body = options.body;
      } else {
        body = JSON.stringify(options.body);
        if (!hasHeaderCaseInsensitive(headers, "content-type")) {
          headers["Content-Type"] = "application/json";
        }
      }
    }

    const resp = await this.fetchFn(targetUrl, {
      method: (options.method ?? "GET").toUpperCase(),
      headers,
      body,
      timeoutMs: options.timeout,
      allowedDomains,
    });

    const parsedBody = parseResponseBody(resp.body, resp.headers["content-type"], options);
    if (!resp.ok && !options.ignoreHttpStatusErrors) {
      throw new NodeApiError(
        this.node,
        {
          httpCode: String(resp.status),
          statusCode: resp.status,
          message: `HTTP ${resp.status} ${resp.statusText || "Request Failed"}`,
          description:
            typeof parsedBody === "string"
              ? parsedBody.slice(0, 500)
              : JSON.stringify(parsedBody).slice(0, 500),
        },
        { httpCode: String(resp.status) },
      );
    }

    if (options.returnFullResponse || options.resolveWithFullResponse) {
      return {
        statusCode: resp.status,
        statusMessage: resp.statusText,
        headers: resp.headers,
        body: parsedBody,
      };
    }
    return parsedBody;
  }

  private async doPrepareBinaryData(
    binaryData: Buffer | Uint8Array | string,
    filePath?: string,
    mimeType?: string,
  ): Promise<IBinaryData> {
    const buf =
      typeof binaryData === "string" ? Buffer.from(binaryData, "utf8") : Buffer.from(binaryData);
    const fileName = filePath ? filePath.split(/[\\/]/).pop() || "file.bin" : "file.bin";
    const resolvedMime = mimeType || "application/octet-stream";

    if (this.hostRpc) {
      const uploaded = await this.hostRpc.uploadFile(this.meta, {
        filename: fileName,
        mimeType: resolvedMime,
        data: buf,
      });
      this.attachments.push(uploaded.attachment);
      this.binaryBufferCache.set(uploaded.uri, buf);
      return {
        data: "",
        id: uploaded.uri,
        mimeType: uploaded.mimeType,
        fileName: uploaded.filename,
        fileSize: String(uploaded.sizeBytes),
        fdbaseAttachment: uploaded.attachment,
      };
    }

    const key = `mem://${fileName}:${this.binaryBufferCache.size}`;
    this.binaryBufferCache.set(key, buf);
    return {
      data: buf.byteLength <= 65_536 ? buf.toString(BINARY_ENCODING) : "",
      id: key,
      mimeType: resolvedMime,
      fileName,
      fileSize: String(buf.byteLength),
    };
  }

  private doAssertBinaryData(itemIndex: number, propertyName: string): IBinaryData {
    const item = this.inputItems[itemIndex];
    const bin = item?.binary?.[propertyName];
    if (!bin) {
      throw new NodeOperationError(
        this.node,
        `Item ${itemIndex} does not contain binary property "${propertyName}"`,
        { itemIndex },
      );
    }
    return bin;
  }

  private async doGetBinaryDataBuffer(itemIndex: number, propertyName: string): Promise<Buffer> {
    const bin = this.doAssertBinaryData(itemIndex, propertyName);
    if (bin.id && this.binaryBufferCache.has(bin.id)) {
      return this.binaryBufferCache.get(bin.id)!;
    }
    if (bin.data) {
      return Buffer.from(bin.data, BINARY_ENCODING);
    }
    if (bin.fdbaseAttachment?.stream_url) {
      const resp = await this.fetchFn(bin.fdbaseAttachment.stream_url, { method: "GET" });
      if (!resp.ok) {
        throw new NodeOperationError(
          this.node,
          `Failed to stream binary attachment "${propertyName}" (HTTP ${resp.status})`,
          { itemIndex },
        );
      }
      return resp.body;
    }
    throw new NodeOperationError(
      this.node,
      `Binary property "${propertyName}" has no readable buffer or stream_url`,
      { itemIndex },
    );
  }
}
