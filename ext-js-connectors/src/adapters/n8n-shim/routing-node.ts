// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import type { IDataObject, INodeExecutionData } from "./clean-n8n-workflow.ts";
import {
  getByDotPath,
  type N8nExecuteContext,
  type N8nHttpRequestOptions,
  type N8nNodeProperty,
} from "./execute-functions.ts";

export interface N8nRequestDefaults {
  readonly baseURL?: string;
  readonly url?: string;
  readonly method?: string;
  readonly headers?: Record<string, string>;
  readonly qs?: Record<string, unknown>;
}

export interface N8nPostReceiveAction {
  readonly type: string;
  readonly properties?: Record<string, unknown>;
}

export type N8nPostReceiveItem =
  | N8nPostReceiveAction
  | ((
      this: N8nExecuteContext,
      items: INodeExecutionData[],
      responseData: { statusCode: number; headers: Record<string, string>; body: unknown },
    ) => Promise<INodeExecutionData[]> | INodeExecutionData[]);

export type N8nPreSendHook = (
  this: N8nExecuteContext,
  requestOptions: N8nHttpRequestOptions,
) => Promise<N8nHttpRequestOptions> | N8nHttpRequestOptions;

export interface N8nPropertyRouting {
  readonly request?: {
    readonly method?: string;
    readonly url?: string;
    readonly baseURL?: string;
    readonly headers?: Record<string, string>;
    readonly qs?: Record<string, unknown>;
    readonly body?: Record<string, unknown> | unknown;
    readonly encoding?: "arraybuffer" | "buffer" | "text" | null;
  };
  readonly send?: {
    readonly type?: "body" | "query";
    readonly property?: string;
    readonly value?: unknown;
    readonly preSend?: readonly N8nPreSendHook[];
  };
  readonly output?: {
    readonly postReceive?: readonly N8nPostReceiveItem[];
  };
}

export interface DeclarativeNodeDescription {
  readonly name: string;
  readonly displayName?: string;
  readonly requestDefaults?: N8nRequestDefaults;
  readonly properties?: readonly N8nNodeProperty[];
  readonly credentials?: readonly { readonly name: string; readonly required?: boolean }[];
}

interface TemplateScope {
  readonly parameters: Record<string, unknown>;
  readonly value?: unknown;
  readonly json?: Record<string, unknown>;
  readonly credentials?: Record<string, unknown>;
}

/**
 * Safe clean-room template evaluator supporting n8n declarative routing
 * expressions (={{ $parameter.id }}, =/items/{{$parameter["id"]}}, ={{$value}})
 * without eval() or new Function().
 */
export function evaluateRoutingValue(raw: unknown, scope: TemplateScope): unknown {
  if (typeof raw === "string") {
    const trimmed = raw.trim();
    if (!trimmed.startsWith("=")) {
      return raw;
    }
    const exprBody = trimmed.slice(1);
    // Single pure expression: ={{ ... }}
    const pureMatch = /^\{\{\s*([^}]+?)\s*\}\}$/.exec(exprBody.trim());
    if (pureMatch?.[1]) {
      return resolveSingleExpr(pureMatch[1].trim(), scope);
    }
    // Interpolated string: =/v1/items/{{$parameter.id}}
    return exprBody.replace(/\{\{\s*([^}]+?)\s*\}\}/g, (_m, inner: string) => {
      const val = resolveSingleExpr(inner.trim(), scope);
      return val !== undefined && val !== null ? String(val) : "";
    });
  }

  if (Array.isArray(raw)) {
    return raw.map((item) => evaluateRoutingValue(item, scope));
  }
  if (raw && typeof raw === "object") {
    const out: Record<string, unknown> = {};
    for (const [k, v] of Object.entries(raw as Record<string, unknown>)) {
      out[k] = evaluateRoutingValue(v, scope);
    }
    return out;
  }
  return raw;
}

function resolveSingleExpr(expr: string, scope: TemplateScope): unknown {
  if (expr === "$value") {
    return scope.value;
  }
  if (expr.startsWith("$parameter.")) {
    return getByDotPath(scope.parameters, expr.slice("$parameter.".length));
  }
  const paramBracket = /^\$parameter\[['"]([^'"]+)['"]\]$/.exec(expr);
  if (paramBracket?.[1]) {
    return getByDotPath(scope.parameters, paramBracket[1]);
  }
  if (expr.startsWith("$json.") && scope.json) {
    return getByDotPath(scope.json, expr.slice("$json.".length));
  }
  if (expr.startsWith("$credentials.") && scope.credentials) {
    return getByDotPath(scope.credentials, expr.slice("$credentials.".length));
  }
  // Simple string literal concatenation: '/items/' + $parameter.id
  if (expr.includes("+")) {
    const parts = expr.split("+").map((p) => p.trim());
    return parts
      .map((part) => {
        if ((part.startsWith("'") && part.endsWith("'")) || (part.startsWith('"') && part.endsWith('"'))) {
          return part.slice(1, -1);
        }
        const resolved = resolveSingleExpr(part, scope);
        return resolved !== undefined && resolved !== null ? String(resolved) : "";
      })
      .join("");
  }
  if ((expr.startsWith("'") && expr.endsWith("'")) || (expr.startsWith('"') && expr.endsWith('"'))) {
    return expr.slice(1, -1);
  }
  return expr;
}

/**
 * Executes a Declarative-style community node (requestDefaults + property routing)
 * for each input item using N8nExecuteContext (netsec-guarded HTTP + 401 refresh).
 */
export async function executeDeclarativeRoutingNode(
  ctx: N8nExecuteContext,
  description: DeclarativeNodeDescription,
  parameters: Record<string, unknown>,
): Promise<INodeExecutionData[][]> {
  const inputItems = ctx.getInputData();
  const credName = description.credentials?.[0]?.name;
  const creds = credName ? await ctx.getCredentials(credName) : {};
  const allOutput: INodeExecutionData[] = [];

  for (let itemIndex = 0; itemIndex < inputItems.length; itemIndex += 1) {
    const inputItem = inputItems[itemIndex]!;
    const baseScope: TemplateScope = {
      parameters,
      json: inputItem.json,
      credentials: creds,
    };

    const reqOpts: N8nHttpRequestOptions = {
      method: description.requestDefaults?.method ?? "GET",
      baseURL: description.requestDefaults?.baseURL
        ? String(evaluateRoutingValue(description.requestDefaults.baseURL, baseScope))
        : undefined,
      url: description.requestDefaults?.url
        ? String(evaluateRoutingValue(description.requestDefaults.url, baseScope))
        : "",
      headers: evaluateStringRecord(description.requestDefaults?.headers, baseScope),
      qs: description.requestDefaults?.qs
        ? (evaluateRoutingValue(description.requestDefaults.qs, baseScope) as Record<string, unknown>)
        : {},
      returnFullResponse: true,
    };

    const preSendHooks: N8nPreSendHook[] = [];
    const postReceiveSteps: N8nPostReceiveItem[] = [];

    for (const prop of description.properties ?? []) {
      const paramValue = ctx.getNodeParameter(prop.name, itemIndex);
      const propScope: TemplateScope = { ...baseScope, value: paramValue };

      // 1. Property-level routing.
      if (prop.routing) {
        applyRoutingBlock(reqOpts, prop.routing as N8nPropertyRouting, propScope, paramValue, preSendHooks, postReceiveSteps);
      }

      // 2. Option-level routing (e.g. resource / operation selector options).
      if (prop.options && paramValue !== undefined) {
        const matched = prop.options.find((o) => o.value === paramValue) as
          | ({ routing?: N8nPropertyRouting } & { value: unknown })
          | undefined;
        if (matched?.routing) {
          applyRoutingBlock(reqOpts, matched.routing, propScope, paramValue, preSendHooks, postReceiveSteps);
        }
      }
    }

    let finalReq = reqOpts;
    for (const hook of preSendHooks) {
      finalReq = await hook.call(ctx, finalReq);
    }

    const fullResp = (credName
      ? await ctx.helpers.httpRequestWithAuthentication(credName, finalReq)
      : await ctx.helpers.httpRequest(finalReq)) as {
      statusCode: number;
      headers: Record<string, string>;
      body: unknown;
    };

    let items = normalizeBodyToItems(fullResp.body, itemIndex);
    for (const step of postReceiveSteps) {
      if (typeof step === "function") {
        items = await step.call(ctx, items, fullResp);
      } else {
        items = await applyBuiltinPostReceive(ctx, items, fullResp, step, itemIndex);
      }
    }
    allOutput.push(...items);
  }

  return [allOutput];
}

function applyRoutingBlock(
  reqOpts: N8nHttpRequestOptions,
  routing: N8nPropertyRouting,
  scope: TemplateScope,
  paramValue: unknown,
  preSendHooks: N8nPreSendHook[],
  postReceiveSteps: N8nPostReceiveItem[],
): void {
  if (routing.request) {
    if (routing.request.method) {
      reqOpts.method = String(evaluateRoutingValue(routing.request.method, scope));
    }
    if (routing.request.baseURL) {
      reqOpts.baseURL = String(evaluateRoutingValue(routing.request.baseURL, scope));
    }
    if (routing.request.url) {
      reqOpts.url = String(evaluateRoutingValue(routing.request.url, scope));
    }
    if (routing.request.headers) {
      reqOpts.headers = {
        ...(reqOpts.headers ?? {}),
        ...evaluateStringRecord(routing.request.headers, scope),
      };
    }
    if (routing.request.qs) {
      reqOpts.qs = {
        ...(reqOpts.qs ?? {}),
        ...(evaluateRoutingValue(routing.request.qs, scope) as Record<string, unknown>),
      };
    }
    if (routing.request.body !== undefined) {
      const evaluated = evaluateRoutingValue(routing.request.body, scope);
      if (
        reqOpts.body &&
        typeof reqOpts.body === "object" &&
        !Array.isArray(reqOpts.body) &&
        evaluated &&
        typeof evaluated === "object" &&
        !Array.isArray(evaluated)
      ) {
        reqOpts.body = { ...(reqOpts.body as Record<string, unknown>), ...(evaluated as Record<string, unknown>) };
      } else {
        reqOpts.body = evaluated;
      }
    }
    if (routing.request.encoding !== undefined) {
      reqOpts.encoding = routing.request.encoding;
    }
  }

  if (routing.send) {
    const val = routing.send.value !== undefined ? evaluateRoutingValue(routing.send.value, scope) : paramValue;
    if (val !== undefined && routing.send.property) {
      if (routing.send.type === "query") {
        reqOpts.qs = { ...(reqOpts.qs ?? {}), [routing.send.property]: val };
      } else if (routing.send.type === "body") {
        const current =
          reqOpts.body && typeof reqOpts.body === "object" && !Array.isArray(reqOpts.body)
            ? (reqOpts.body as Record<string, unknown>)
            : {};
        reqOpts.body = { ...current, [routing.send.property]: val };
      }
    }
    if (Array.isArray(routing.send.preSend)) {
      preSendHooks.push(...routing.send.preSend);
    }
  }

  if (Array.isArray(routing.output?.postReceive)) {
    postReceiveSteps.push(...routing.output.postReceive);
  }
}

function evaluateStringRecord(
  rec: Record<string, string> | undefined,
  scope: TemplateScope,
): Record<string, string> {
  const out: Record<string, string> = {};
  if (!rec) {
    return out;
  }
  for (const [k, v] of Object.entries(rec)) {
    const evalVal = evaluateRoutingValue(v, scope);
    if (evalVal !== undefined && evalVal !== null) {
      out[k] = String(evalVal);
    }
  }
  return out;
}

function normalizeBodyToItems(body: unknown, itemIndex: number): INodeExecutionData[] {
  if (Array.isArray(body)) {
    return body.map((entry) => ({
      json: entry && typeof entry === "object" ? (entry as IDataObject) : { data: entry },
      pairedItem: { item: itemIndex },
    }));
  }
  if (body && typeof body === "object" && !Buffer.isBuffer(body)) {
    return [{ json: body as IDataObject, pairedItem: { item: itemIndex } }];
  }
  return [{ json: { data: body }, pairedItem: { item: itemIndex } }];
}

async function applyBuiltinPostReceive(
  ctx: N8nExecuteContext,
  items: INodeExecutionData[],
  fullResp: { statusCode: number; headers: Record<string, string>; body: unknown },
  action: N8nPostReceiveAction,
  itemIndex: number,
): Promise<INodeExecutionData[]> {
  const props = action.properties ?? {};
  switch (action.type) {
    case "rootProperty": {
      const propName = typeof props["property"] === "string" ? props["property"] : "";
      if (!propName) return items;
      const out: INodeExecutionData[] = [];
      for (const item of items) {
        const extracted = getByDotPath(item.json, propName);
        if (Array.isArray(extracted)) {
          for (const elem of extracted) {
            out.push({
              json: elem && typeof elem === "object" ? (elem as IDataObject) : { data: elem },
              pairedItem: { item: itemIndex },
            });
          }
        } else if (extracted && typeof extracted === "object") {
          out.push({ json: extracted as IDataObject, pairedItem: { item: itemIndex } });
        }
      }
      return out;
    }

    case "limit": {
      const maxResults = Number(props["maxResults"] ?? 0);
      return maxResults > 0 ? items.slice(0, maxResults) : items;
    }

    case "set": {
      const value = props["value"];
      if (value && typeof value === "object") {
        return items.map((item) => ({ ...item, json: value as IDataObject }));
      }
      return items;
    }

    case "setKeyValue": {
      const outProps = props as Record<string, unknown>;
      return items.map((item) => ({
        ...item,
        json: { ...item.json, ...outProps },
      }));
    }

    case "binaryData": {
      const dataProp = typeof props["dataProperty"] === "string" ? props["dataProperty"] : "data";
      const buf = Buffer.isBuffer(fullResp.body)
        ? fullResp.body
        : Buffer.from(typeof fullResp.body === "string" ? fullResp.body : JSON.stringify(fullResp.body), "utf8");
      const mime = fullResp.headers["content-type"]?.split(";")[0]?.trim() || "application/octet-stream";
      const bin = await ctx.helpers.prepareBinaryData(buf, "download.bin", mime);
      return [{ json: {}, binary: { [dataProp]: bin }, pairedItem: { item: itemIndex } }];
    }

    default:
      return items;
  }
}
