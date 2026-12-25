// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

export interface ICredentialAuthenticateGeneric {
  readonly type: "generic";
  readonly properties: {
    readonly headers?: Record<string, string>;
    readonly qs?: Record<string, string>;
    readonly body?: Record<string, unknown>;
    readonly auth?: { readonly username?: string; readonly password?: string };
  };
}

export type ICredentialAuthenticate =
  | ICredentialAuthenticateGeneric
  | ((
      credentials: Record<string, unknown>,
      requestOptions: N8nHttpRequestOptions,
    ) => Promise<N8nHttpRequestOptions> | N8nHttpRequestOptions);

export interface ICredentialTypeDefinition {
  readonly name: string;
  readonly displayName?: string;
  readonly extends?: readonly string[];
  readonly properties?: readonly N8nNodeProperty[];
  readonly authenticate?: ICredentialAuthenticate;
  readonly allowedDomains?: readonly string[];
}

export interface N8nNodeProperty {
  readonly name: string;
  readonly displayName?: string;
  readonly type: string;
  readonly default?: unknown;
  readonly required?: boolean;
  readonly description?: string;
  readonly options?: readonly { readonly name?: string; readonly value: unknown; readonly description?: string }[];
  readonly typeOptions?: {
    readonly password?: boolean;
    readonly loadOptionsMethod?: string;
    readonly multipleValues?: boolean;
  };
  readonly routing?: Record<string, unknown>;
}

export interface N8nHttpRequestOptions {
  url?: string;
  uri?: string;
  baseURL?: string;
  method?: string;
  headers?: Record<string, string>;
  qs?: Record<string, unknown>;
  body?: unknown;
  json?: boolean;
  auth?: { username?: string; password?: string };
  timeout?: number;
  encoding?: "arraybuffer" | "buffer" | "text" | null;
  returnFullResponse?: boolean;
  resolveWithFullResponse?: boolean;
  ignoreHttpStatusErrors?: boolean;
  skipSslCertificateValidation?: boolean;
}

export function getByDotPath(obj: Record<string, unknown>, dotPath: string): unknown {
  if (Object.prototype.hasOwnProperty.call(obj, dotPath)) {
    return obj[dotPath];
  }
  const parts = dotPath.split(".");
  let cur: unknown = obj;
  for (const part of parts) {
    if (cur === null || cur === undefined || typeof cur !== "object") {
      return undefined;
    }
    cur = (cur as Record<string, unknown>)[part];
  }
  return cur;
}

export function normalizeLegacyOptions(opts: N8nHttpRequestOptions): N8nHttpRequestOptions {
  return {
    ...opts,
    url: opts.url ?? opts.uri,
    returnFullResponse: opts.returnFullResponse ?? opts.resolveWithFullResponse,
    encoding: opts.encoding === null ? "arraybuffer" : opts.encoding,
  };
}

export function buildTargetUrl(
  baseURL: string | undefined,
  rawUrl: string,
  qs?: Record<string, unknown>,
): string {
  let fullUrl: URL;
  if (/^https?:\/\//i.test(rawUrl)) {
    fullUrl = new URL(rawUrl);
  } else if (baseURL) {
    const normalizedBase = baseURL.endsWith("/") ? baseURL : baseURL + "/";
    const normalizedPath = rawUrl.startsWith("/") ? rawUrl.slice(1) : rawUrl;
    fullUrl = new URL(normalizedPath, normalizedBase);
  } else {
    fullUrl = new URL(rawUrl);
  }
  if (qs) {
    for (const [k, v] of Object.entries(qs)) {
      if (v === undefined || v === null) continue;
      if (Array.isArray(v)) {
        for (const elem of v) {
          fullUrl.searchParams.append(k, String(elem));
        }
      } else {
        fullUrl.searchParams.set(k, String(v));
      }
    }
  }
  return fullUrl.href;
}

export function hasHeaderCaseInsensitive(headers: Record<string, string>, name: string): boolean {
  const lower = name.toLowerCase();
  return Object.keys(headers).some((k) => k.toLowerCase() === lower);
}

export function parseResponseBody(
  buf: Buffer,
  contentType: string | undefined,
  options: N8nHttpRequestOptions,
): unknown {
  if (options.encoding === "arraybuffer" || options.encoding === "buffer" || options.encoding === null) {
    return buf;
  }
  const text = buf.toString("utf8");
  if (options.encoding === "text") {
    return text;
  }
  const isJson =
    options.json === true ||
    (contentType?.toLowerCase().includes("application/json") ?? false) ||
    (contentType?.toLowerCase().includes("+json") ?? false);
  if (isJson || text.startsWith("{") || text.startsWith("[")) {
    try {
      return JSON.parse(text) as unknown;
    } catch {
      return text;
    }
  }
  return text;
}

export async function applyCredentialAuth(
  creds: Record<string, unknown>,
  credDef: ICredentialTypeDefinition | undefined,
  options: N8nHttpRequestOptions,
  forceOAuth2Bearer: boolean,
): Promise<N8nHttpRequestOptions> {
  const cloned: N8nHttpRequestOptions = {
    ...options,
    headers: { ...(options.headers ?? {}) },
    qs: options.qs ? { ...options.qs } : undefined,
  };

  if (forceOAuth2Bearer || credDef?.extends?.includes("oAuth2Api")) {
    const token = String(creds["access_token"] ?? creds["accessToken"] ?? creds["token"] ?? "");
    if (token) {
      cloned.headers!["Authorization"] = `Bearer ${token}`;
    }
    return cloned;
  }

  if (typeof credDef?.authenticate === "function") {
    return credDef.authenticate(creds, cloned);
  }

  if (credDef?.authenticate?.type === "generic") {
    const props = credDef.authenticate.properties;
    if (props.headers) {
      for (const [k, tmpl] of Object.entries(props.headers)) {
        cloned.headers![k] = renderCredTemplate(tmpl, creds);
      }
    }
    if (props.qs) {
      cloned.qs = cloned.qs ?? {};
      for (const [k, tmpl] of Object.entries(props.qs)) {
        cloned.qs[k] = renderCredTemplate(tmpl, creds);
      }
    }
    if (props.auth) {
      cloned.auth = {
        username: props.auth.username ? renderCredTemplate(props.auth.username, creds) : undefined,
        password: props.auth.password ? renderCredTemplate(props.auth.password, creds) : undefined,
      };
    }
    return cloned;
  }

  const token = creds["access_token"] ?? creds["apiKey"] ?? creds["token"];
  if (typeof token === "string" && token && !hasHeaderCaseInsensitive(cloned.headers!, "authorization")) {
    cloned.headers!["Authorization"] = `Bearer ${token}`;
  }
  return cloned;
}

function renderCredTemplate(template: string, creds: Record<string, unknown>): string {
  const trimmed = template.trim();
  const body = trimmed.startsWith("=") ? trimmed.slice(1) : trimmed;
  return body.replace(/\{\{\s*([^}]+?)\s*\}\}/g, (_match, expr: string) => {
    const cleaned = expr.trim();
    const dotMatch = /^\$credentials\.([A-Za-z0-9_.-]+)$/.exec(cleaned);
    if (dotMatch?.[1]) {
      const val = getByDotPath(creds, dotMatch[1]);
      return val !== undefined && val !== null ? String(val) : "";
    }
    const bracketMatch = /^\$credentials\[['"]([^'"]+)['"]\]$/.exec(cleaned);
    if (bracketMatch?.[1]) {
      const val = creds[bracketMatch[1]];
      return val !== undefined && val !== null ? String(val) : "";
    }
    return "";
  });
}
