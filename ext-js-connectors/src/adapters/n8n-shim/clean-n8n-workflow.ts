// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

/**
 * 100% clean-room Apache-2.0 runtime shim for the minimal public surface
 * imported via require('n8n-workflow') by MIT/Apache-2.0 community packages.
 * Contains ZERO upstream source code or proprietary dependencies.
 */

export const BINARY_ENCODING = "base64" as const;

export const NodeConnectionTypes = {
  Main: "main",
  AiAgent: "ai_agent",
  AiChain: "ai_chain",
  AiDocument: "ai_document",
  AiEmbedding: "ai_embedding",
  AiLanguageModel: "ai_languageModel",
  AiMemory: "ai_memory",
  AiOutputParser: "ai_outputParser",
  AiRetriever: "ai_retriever",
  AiReranker: "ai_reranker",
  AiTextSplitter: "ai_textSplitter",
  AiTool: "ai_tool",
  AiVectorStore: "ai_vectorStore",
} as const;

/** Legacy alias expected by older community packages. */
export const NodeConnectionType = NodeConnectionTypes;

export interface INodeRef {
  readonly id?: string;
  readonly name: string;
  readonly type: string;
  readonly typeVersion?: number;
  readonly parameters?: Record<string, unknown>;
}

export interface ApplicationErrorOptions {
  readonly level?: "warning" | "error" | "fatal" | "info";
  readonly tags?: Record<string, string>;
  readonly extra?: Record<string, unknown>;
  readonly cause?: unknown;
}

export class ApplicationError extends Error {
  readonly level: string;
  readonly tags: Record<string, string>;
  readonly extra: Record<string, unknown>;

  constructor(message: string, options: ApplicationErrorOptions = {}) {
    super(message, options.cause !== undefined ? { cause: options.cause } : undefined);
    this.name = "ApplicationError";
    this.level = options.level ?? "error";
    this.tags = options.tags ?? {};
    this.extra = options.extra ?? {};
  }
}

export interface NodeOperationErrorOptions {
  readonly message?: string;
  readonly description?: string;
  readonly itemIndex?: number;
  readonly level?: "warning" | "error" | "fatal";
  readonly context?: Record<string, unknown>;
}

export class NodeOperationError extends ApplicationError {
  readonly node: INodeRef;
  readonly description?: string;
  readonly context: Record<string, unknown>;

  constructor(
    node: INodeRef,
    error: Error | string | Record<string, unknown>,
    options: NodeOperationErrorOptions = {},
  ) {
    const resolvedMessage =
      options.message ??
      (typeof error === "string"
        ? error
        : error instanceof Error
          ? error.message
          : typeof error?.["message"] === "string"
            ? error["message"]
            : "Node operation failed");
    super(resolvedMessage, {
      level: options.level ?? "error",
      cause: error instanceof Error ? error : undefined,
    });
    this.name = "NodeOperationError";
    this.node = node;
    this.description = options.description;
    this.context = {
      ...(options.context ?? {}),
      ...(options.itemIndex !== undefined ? { itemIndex: options.itemIndex } : {}),
    };
  }
}

export interface NodeApiErrorOptions {
  readonly message?: string;
  readonly description?: string;
  readonly httpCode?: string | number;
  readonly itemIndex?: number;
}

export class NodeApiError extends ApplicationError {
  readonly node: INodeRef;
  readonly httpCode: string | null;
  readonly description?: string;
  readonly context: Record<string, unknown>;

  constructor(
    node: INodeRef,
    errorResponse: Record<string, unknown> | Error | string,
    options: NodeApiErrorOptions = {},
  ) {
    const rec =
      errorResponse && typeof errorResponse === "object"
        ? (errorResponse as Record<string, unknown>)
        : {};
    const statusRaw =
      options.httpCode ??
      rec["httpCode"] ??
      rec["statusCode"] ??
      rec["status"] ??
      (rec["response"] && typeof rec["response"] === "object"
        ? (rec["response"] as Record<string, unknown>)["status"]
        : undefined);
    const httpCode = statusRaw !== undefined && statusRaw !== null ? String(statusRaw) : null;

    const msg =
      options.message ??
      (typeof errorResponse === "string"
        ? errorResponse
        : errorResponse instanceof Error
          ? errorResponse.message
          : typeof rec["message"] === "string"
            ? rec["message"]
            : httpCode
              ? `Request failed with status code ${httpCode}`
              : "API request failed");

    super(msg, { cause: errorResponse instanceof Error ? errorResponse : undefined });
    this.name = "NodeApiError";
    this.node = node;
    this.httpCode = httpCode;
    this.description =
      options.description ??
      (typeof rec["description"] === "string" ? rec["description"] : undefined);
    this.context = options.itemIndex !== undefined ? { itemIndex: options.itemIndex } : {};
  }
}

export interface JsonParseOptions<T = unknown> {
  readonly fallbackValue?: T;
  readonly errorMessage?: string;
}

export function jsonParse<T = unknown>(jsonString: string, options?: JsonParseOptions<T>): T {
  try {
    return JSON.parse(jsonString) as T;
  } catch (err) {
    if (options && Object.prototype.hasOwnProperty.call(options, "fallbackValue")) {
      return options.fallbackValue as T;
    }
    const msg =
      options?.errorMessage ??
      `Failed to parse JSON: ${err instanceof Error ? err.message : String(err)}`;
    throw new ApplicationError(msg, { cause: err });
  }
}

export function deepCopy<T>(source: T, seen = new WeakMap<object, unknown>()): T {
  if (source === null || typeof source !== "object") {
    return source;
  }
  if (seen.has(source as object)) {
    return seen.get(source as object) as T;
  }
  if (Buffer.isBuffer(source)) {
    return Buffer.from(source) as unknown as T;
  }
  if (source instanceof Date) {
    return new Date(source.getTime()) as unknown as T;
  }
  if (source instanceof RegExp) {
    return new RegExp(source.source, source.flags) as unknown as T;
  }
  if (Array.isArray(source)) {
    const arr: unknown[] = [];
    seen.set(source, arr);
    for (const item of source) {
      arr.push(deepCopy(item, seen));
    }
    return arr as unknown as T;
  }
  const out: Record<string, unknown> = {};
  seen.set(source as object, out);
  for (const [k, v] of Object.entries(source as Record<string, unknown>)) {
    out[k] = deepCopy(v, seen);
  }
  return out as T;
}

export function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, Math.max(0, ms)));
}

export function isObjectEmpty(obj: unknown): boolean {
  if (!obj || typeof obj !== "object") {
    return true;
  }
  return Object.keys(obj as Record<string, unknown>).length === 0;
}

export interface IDataObject {
  [key: string]: unknown;
}

export interface IBinaryData {
  data: string;
  mimeType: string;
  fileName?: string;
  fileExtension?: string;
  fileSize?: string;
  id?: string;
  fdbaseAttachment?: {
    uri?: string;
    stream_url?: string;
    mime_type?: string;
    size_bytes?: number;
    sha256?: string;
  };
}

export interface IBinaryKeyData {
  [key: string]: IBinaryData;
}

export interface IPairedItemData {
  item: number;
  input?: number;
}

export interface INodeExecutionData {
  json: IDataObject;
  binary?: IBinaryKeyData;
  error?: Error;
  pairedItem?: IPairedItemData | IPairedItemData[] | number;
}
