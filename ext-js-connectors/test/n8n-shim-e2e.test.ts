// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import assert from "node:assert/strict";
import fs from "node:fs";
import http from "node:http";
import { createRequire } from "node:module";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import {
  INLINE_FILE_MAX_BYTES,
  WireMethod,
  type HostCaller,
  type ToolInvokeResult,
  type ToolListResult,
  type ToolOptionsResult,
  type TriggerPollResult,
} from "../src/wire/protocol.ts";
import { bootstrapRuntime } from "../src/index.ts";
import {
  BlockedProprietaryModuleError,
  installN8nModuleHook,
} from "../src/adapters/n8n-shim/module-hook.ts";
import { UnsupportedLangChainNodeError } from "../src/adapters/n8n-shim/loader.ts";
import { inspectConnectorPackage } from "../src/package-loader.ts";
import { WireBridge } from "../src/wire/server.ts";
import { N8nCommunityAdapter } from "../src/adapters/n8n-shim/loader.ts";

function createN8nCommunityFixture(rootDir: string, apiBaseUrl: string): string {
  const pkgDir = path.join(rootDir, "n8n-nodes-acme");
  fs.mkdirSync(path.join(pkgDir, "dist", "nodes"), { recursive: true });
  fs.mkdirSync(path.join(pkgDir, "dist", "credentials"), { recursive: true });

  fs.writeFileSync(
    path.join(pkgDir, "package.json"),
    JSON.stringify(
      {
        name: "n8n-nodes-acme",
        version: "1.2.0",
        license: "MIT",
        keywords: ["n8n-community-node-package"],
        peerDependencies: { "n8n-workflow": "*" },
        n8n: {
          credentials: ["dist/credentials/AcmeOAuth2Api.credentials.js"],
          nodes: [
            "dist/nodes/AcmeAction.node.js",
            "dist/nodes/AcmeDeclarative.node.js",
            "dist/nodes/AcmeLegacy.node.js",
            "dist/nodes/AcmePollTrigger.node.js",
            "dist/nodes/AcmeLangChainAgent.node.js",
            "dist/nodes/AcmeAiTool.node.js",
          ],
        },
      },
      null,
      2,
    ),
    "utf8",
  );
  fs.writeFileSync(path.join(pkgDir, "LICENSE"), "MIT License\nCopyright (c) 2026 Community Author", "utf8");

  // Credential definition
  fs.writeFileSync(
    path.join(pkgDir, "dist", "credentials", "AcmeOAuth2Api.credentials.js"),
    `
class AcmeOAuth2Api {
  constructor() {
    this.name = "acmeOAuth2Api";
    this.displayName = "Acme OAuth2 API";
    this.extends = ["oAuth2Api"];
    this.properties = [
      { name: "access_token", displayName: "Access Token", type: "string", typeOptions: { password: true }, required: true }
    ];
  }
}
module.exports = { AcmeOAuth2Api };
`,
    "utf8",
  );

  // 1. Programmatic node actually calling require('n8n-workflow')!
  fs.writeFileSync(
    path.join(pkgDir, "dist", "nodes", "AcmeAction.node.js"),
    `
const { NodeOperationError, NodeApiError, jsonParse, deepCopy, NodeConnectionTypes, BINARY_ENCODING } = require("n8n-workflow");
const API_BASE = ${JSON.stringify(apiBaseUrl)};

class AcmeAction {
  constructor() {
    this.description = {
      name: "acmeAction",
      displayName: "Acme Action",
      version: 1,
      description: "Programmatic CJS community node testing n8n-workflow shim",
      group: ["transform"],
      inputs: [NodeConnectionTypes.Main],
      outputs: [NodeConnectionTypes.Main],
      credentials: [{ name: "acmeOAuth2Api", required: true }],
      properties: [
        { name: "mode", displayName: "Mode", type: "string", default: "oauth" },
        { name: "options.label", displayName: "Nested Label", type: "string", default: "default-label" },
        { name: "channel", displayName: "Channel", type: "options", typeOptions: { loadOptionsMethod: "getChannels" } }
      ]
    };
    this.methods = {
      loadOptions: {
        async getChannels() {
          return [
            { name: "General", value: "ch-general", description: "Main channel" },
            { name: "Alerts", value: "ch-alerts" }
          ];
        }
      }
    };
  }

  async execute() {
    const items = this.getInputData();
    const mode = this.getNodeParameter("mode", 0);
    const nestedLabel = this.getNodeParameter("options.label", 0, "fallback");
    const creds = await this.getCredentials("acmeOAuth2Api");

    if (mode === "ssrf") {
      await this.helpers.httpRequest({ url: "http://169.254.169.254/latest/meta-data/", method: "GET" });
      return [[]];
    }

    if (mode === "binary") {
      const sizeBytes = Number(this.getNodeParameter("binarySize", 0, 64));
      const payload = Buffer.alloc(sizeBytes, 0x5a);
      const bin = await this.helpers.prepareBinaryData(payload, "export.bin", "application/octet-stream");
      const outItem = { json: { uploaded: true, encoding: BINARY_ENCODING }, binary: { report: bin } };
      // Also verify getBinaryDataBuffer roundtrip on input item
      items[0].binary = { report: bin };
      const roundtrip = await this.helpers.getBinaryDataBuffer(0, "report");
      outItem.json.roundtripBytes = roundtrip.byteLength;
      return [[outItem]];
    }

    const staticData = this.getWorkflowStaticData("node");
    staticData.runs = Number(staticData.runs || 0) + 1;

    const apiResp = await this.helpers.httpRequestWithAuthentication("acmeOAuth2Api", {
      method: "GET",
      url: API_BASE + "/v1/me"
    });

    const parsed = jsonParse('{"parsedOk":true}');
    const cloned = deepCopy({ nestedLabel, parsed, leaked: Boolean(creds.client_secret || creds.refresh_token) });

    if (!apiResp || !apiResp.ok) {
      throw new NodeOperationError(this.getNode(), "unexpected api response");
    }

    return [
      this.helpers.constructExecutionMetaData(
        this.helpers.returnJsonArray({
          ...cloned,
          apiResp,
          staticRuns: staticData.runs,
          errClassOk: typeof NodeApiError === "function"
        }),
        { itemData: { item: 0 } }
      )
    ];
  }
}
module.exports = { AcmeAction };
`,
    "utf8",
  );

  // 2. Declarative routing node (no execute() method!)
  fs.writeFileSync(
    path.join(pkgDir, "dist", "nodes", "AcmeDeclarative.node.js"),
    `
const { NodeConnectionTypes } = require("n8n-workflow");
const API_BASE = ${JSON.stringify(apiBaseUrl)};

class AcmeDeclarative {
  constructor() {
    this.description = {
      name: "acmeDeclarative",
      displayName: "Acme Declarative",
      version: 1,
      description: "Declarative routing community node",
      inputs: [NodeConnectionTypes.Main],
      outputs: [NodeConnectionTypes.Main],
      requestDefaults: {
        baseURL: API_BASE,
        headers: { "X-Client": "n8n-clean-shim" }
      },
      properties: [
        {
          name: "operation",
          type: "options",
          default: "listItems",
          options: [
            {
              name: "List Items",
              value: "listItems",
              routing: {
                request: {
                  method: "GET",
                  url: "=/v1/orgs/{{$parameter.orgSlug}}/items"
                },
                output: {
                  postReceive: [
                    { type: "rootProperty", properties: { property: "data.items" } },
                    { type: "limit", properties: { maxResults: 2 } }
                  ]
                }
              }
            }
          ]
        },
        {
          name: "orgSlug",
          type: "string",
          default: "acme-corp"
        },
        {
          name: "filter",
          type: "string",
          default: "active",
          routing: {
            send: { type: "query", property: "status" }
          }
        }
      ]
    };
  }
}
module.exports = { AcmeDeclarative };
`,
    "utf8",
  );

  // 3. Legacy helpers.request node
  fs.writeFileSync(
    path.join(pkgDir, "dist", "nodes", "AcmeLegacy.node.js"),
    `
const API_BASE = ${JSON.stringify(apiBaseUrl)};
class AcmeLegacy {
  constructor() {
    this.description = {
      name: "acmeLegacy",
      displayName: "Acme Legacy HTTP",
      version: 1,
      description: "Uses deprecated helpers.request(uri, opts)",
      inputs: ["main"],
      outputs: ["main"],
      properties: [{ name: "q", type: "string", default: "hello" }]
    };
  }
  async execute() {
    const q = this.getNodeParameter("q", 0);
    const full = await this.helpers.request({
      uri: API_BASE + "/v1/legacy",
      qs: { q },
      json: true,
      resolveWithFullResponse: true
    });
    return [this.helpers.returnJsonArray({ statusCode: full.statusCode, echoed: full.body.q })];
  }
}
module.exports = { AcmeLegacy };
`,
    "utf8",
  );

  // 4. Polling trigger node
  fs.writeFileSync(
    path.join(pkgDir, "dist", "nodes", "AcmePollTrigger.node.js"),
    `
class AcmePollTrigger {
  constructor() {
    this.description = {
      name: "acmePollTrigger",
      displayName: "Acme Poll Trigger",
      version: 1,
      polling: true,
      inputs: [],
      outputs: ["main"],
      properties: []
    };
  }
  async poll() {
    const sd = this.getWorkflowStaticData("node");
    sd.sinceId = Number(sd.sinceId || 10) + 1;
    return [[{ json: { recordId: sd.sinceId, source: "n8n-poll" } }]];
  }
}
module.exports = { AcmePollTrigger };
`,
    "utf8",
  );

  // 5. Unsupported LangChain supplyData node (MUST be rejected!)
  fs.writeFileSync(
    path.join(pkgDir, "dist", "nodes", "AcmeLangChainAgent.node.js"),
    `
const { NodeConnectionTypes } = require("n8n-workflow");
class AcmeLangChainAgent {
  constructor() {
    this.description = {
      name: "acmeLangChainModel",
      displayName: "Acme LangChain Chat Model",
      version: 1,
      inputs: [],
      outputs: [NodeConnectionTypes.AiLanguageModel],
      properties: []
    };
  }
  async supplyData() {
    return { response: { invoke: () => "nope" } };
  }
}
module.exports = { AcmeLangChainAgent };
`,
    "utf8",
  );

  // 6. Unsupported AI connection node without supplyData (declares ai_tool)
  fs.writeFileSync(
    path.join(pkgDir, "dist", "nodes", "AcmeAiTool.node.js"),
    `
const { NodeConnectionTypes } = require("n8n-workflow");
class AcmeAiTool {
  constructor() {
    this.description = {
      name: "acmeAiTool",
      displayName: "Acme AI Tool",
      version: 1,
      inputs: [NodeConnectionTypes.AiTool],
      outputs: [NodeConnectionTypes.AiTool],
      properties: []
    };
  }
  async execute() { return [[]]; }
}
module.exports = { AcmeAiTool };
`,
    "utf8",
  );

  return pkgDir;
}

test("n8n Community Clean-Room Shim E2E: require('n8n-workflow') hook, Programmatic, Declarative, Legacy, 401 refresh, Binary >4MiB AttachmentRef, LangChain rejection, SSRF block & space_id guard", async () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "fdb-n8n-e2e-"));
  let oauthCalls = 0;
  let presignedPutBytes = 0;

  const mockApi = http.createServer((req, res) => {
    const u = new URL(req.url ?? "/", "http://127.0.0.1");
    if (u.pathname === "/v1/me") {
      oauthCalls += 1;
      if (req.headers["authorization"] === "Bearer renewed-n8n-token") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ ok: true, account: "acme-bot", call: oauthCalls }));
        return;
      }
      res.writeHead(401, { "content-type": "application/json" });
      res.end(JSON.stringify({ error: "unauthorized" }));
      return;
    }

    if (u.pathname === "/v1/orgs/acme-corp/items") {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(
        JSON.stringify({
          data: {
            items: [
              { id: 1, status: u.searchParams.get("status"), hdr: req.headers["x-client"] },
              { id: 2, status: u.searchParams.get("status") },
              { id: 3, status: u.searchParams.get("status") },
            ],
          },
        }),
      );
      return;
    }

    if (u.pathname === "/v1/legacy") {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ q: u.searchParams.get("q") }));
      return;
    }

    if (u.pathname === "/put-binary" && req.method === "PUT") {
      const chunks: Buffer[] = [];
      req.on("data", (c: Buffer) => chunks.push(c));
      req.on("end", () => {
        presignedPutBytes = Buffer.concat(chunks).byteLength;
        res.writeHead(200);
        res.end("ok");
      });
      return;
    }

    res.writeHead(404);
    res.end();
  });

  await new Promise<void>((resolve) => mockApi.listen(0, "127.0.0.1", resolve));
  const port = (mockApi.address() as net.AddressInfo).port;
  const baseUrl = `http://127.0.0.1:${port}`;

  try {
    const pkgDir = createN8nCommunityFixture(tmpDir, baseUrl);

    // Verify module hook hard-blocks proprietary n8n-nodes-base & @n8n/*
    installN8nModuleHook();
    const req = createRequire(import.meta.url);
    assert.throws(() => req("n8n-nodes-base"), BlockedProprietaryModuleError);
    assert.throws(() => req("@n8n/n8n-nodes-langchain"), BlockedProprietaryModuleError);

    // Verify strict LangChain throw mode
    const vetted = inspectConnectorPackage(pkgDir);
    const strictBridge = new WireBridge();
    const strictAdapter = new N8nCommunityAdapter();
    await assert.rejects(
      () => strictAdapter.loadCommunityPackage(vetted, strictBridge, { throwOnUnsupportedNode: true }),
      UnsupportedLangChainNodeError,
    );

    // Bootstrap runtime (collects rejected LangChain nodes while registering valid ones)
    const rt = await bootstrapRuntime({
      packageDirs: [tmpDir],
      netsec: { allowLoopbackPortsForTest: new Set([port]) },
    });

    assert.equal(rt.rejectedPackages.length, 0);
    assert.equal(rt.rejectedNodes.length, 2, "Both supplyData and ai_tool LangChain nodes must be rejected");
    assert.ok(rt.rejectedNodes.some((n) => n.name === "acmeLangChainModel"));
    assert.ok(rt.rejectedNodes.some((n) => n.name === "acmeAiTool"));

    const kv = new Map<string, string>();
    const kvSpaceIds: Array<string | undefined> = [];
    let refreshCount = 0;
    let presignCount = 0;

    const mockHostCaller: HostCaller = {
      async callHost<TResult>(method: string, params: unknown): Promise<TResult> {
        const p = (params ?? {}) as Record<string, unknown>;
        if (method === WireMethod.HostKVSet) {
          kvSpaceIds.push(p["space_id"] as string | undefined);
          kv.set(`${p["scope_key"]}:${p["key"]}`, String(p["value_b64"] ?? ""));
          return { key: p["key"], size_bytes: 1 } as TResult;
        }
        if (method === WireMethod.HostKVGet) {
          const val = kv.get(`${p["scope_key"]}:${p["key"]}`);
          return (val ? { found: true, key: p["key"], value_b64: val } : { found: false }) as TResult;
        }
        if (method === WireMethod.HostCredentialRefresh) {
          refreshCount += 1;
          return { access_token: "renewed-n8n-token", token_type: "Bearer" } as TResult;
        }
        if (method === WireMethod.HostFileUploadInline) {
          return {
            uri: "fdb://blobs/n8n-inline-1",
            filename: p["filename"],
            mime_type: p["mime_type"],
            size_bytes: Buffer.from(String(p["content_b64"]), "base64").byteLength,
            sha256: p["sha256"],
          } as TResult;
        }
        if (method === WireMethod.HostFilePresignUpload) {
          presignCount += 1;
          return {
            upload_id: "n8n-upl-1",
            upload_url: `${baseUrl}/put-binary`,
            method: "PUT",
          } as TResult;
        }
        if (method === WireMethod.HostFileCommit) {
          return {
            uri: "fdb://blobs/n8n-presigned-1",
            mime_type: "application/octet-stream",
            size_bytes: p["size_bytes"],
            sha256: p["sha256"],
          } as TResult;
        }
        if (method === WireMethod.EventEmit) {
          return { accepted: true, event_id: "ev-n8n-1", event_type: p["event_type"], emitted_at: new Date().toISOString() } as TResult;
        }
        throw new Error(`unexpected host call: ${method}`);
      },
    };
    rt.bridge.setHostCaller(mockHostCaller);

    // 1. tool.list check: LangChain nodes absent, 3 tools + 1 polling trigger registered
    const listed = (await rt.bridge.dispatch(WireMethod.ToolList, {})).result as ToolListResult;
    const toolNames = listed.tools.map((t) => t.name).sort();
    assert.deepEqual(toolNames, [
      "n8n__acme__acmeaction",
      "n8n__acme__acmedeclarative",
      "n8n__acme__acmelegacy",
    ]);
    assert.equal(listed.tools[0]?.ecosystem, "n8n_community");

    // 2. Programmatic action: 401 refresh, dot-path param, secret stripping, staticData KV, space_id guard
    const progOut = await rt.bridge.dispatch(WireMethod.ToolInvoke, {
      tool_name: "n8n__acme__acmeaction",
      arguments: { mode: "oauth", options: { label: "custom-nested" } },
      credentials: {
        access_token: "stale-token",
        client_secret: "SECRET-MUST-BE-STRIPPED",
        refresh_token: "REFRESH-MUST-BE-STRIPPED",
      },
      credential_id: "cred-n8n-1",
      run_token: "rt-n8n-1",
      space_slug: "sales-slug",
      principal: { org_id: "org-1", space_slug: "sales-slug" },
    });
    const progRes = progOut.result as ToolInvokeResult;
    assert.equal(progRes.is_error, undefined, `unexpected error: ${progRes.content}`);
    const progJson = (progRes.data as { json: Record<string, unknown> }).json;
    assert.equal(progJson["nestedLabel"], "custom-nested");
    assert.equal(progJson["leaked"], false);
    assert.equal(progJson["staticRuns"], 1);
    assert.equal(progJson["errClassOk"], true);
    assert.equal(refreshCount, 1);
    assert.equal(oauthCalls, 2);
    assert.deepEqual(kvSpaceIds, [undefined], "space_slug must NEVER be substituted into space_id");

    // 3. Explicit UUID space_id is preserved verbatim
    const wantUuid = "0195f000-0000-7000-8000-000000000077";
    await rt.bridge.dispatch(WireMethod.ToolInvoke, {
      tool_name: "n8n__acme__acmeaction",
      arguments: { mode: "oauth" },
      credentials: { access_token: "renewed-n8n-token" },
      run_token: "rt-n8n-2",
      space_id: ` ${wantUuid} `,
      space_slug: "sales-slug",
    });
    assert.equal(kvSpaceIds[1], wantUuid);

    // 4. Declarative Routing node (URL template, query send, postReceive rootProperty + limit)
    const declOut = await rt.bridge.dispatch(WireMethod.ToolInvoke, {
      tool_name: "n8n__acme__acmedeclarative",
      arguments: { operation: "listItems", orgSlug: "acme-corp", filter: "active" },
      run_token: "rt-decl-1",
    });
    const declRes = declOut.result as ToolInvokeResult;
    assert.equal(declRes.is_error, undefined, `declarative failed: ${declRes.content}`);
    const declRows = (declRes.data as { json: Array<Record<string, unknown>> }).json;
    assert.equal(declRows.length, 2, "postReceive limit=2 must cap 3 items to 2");
    assert.equal(declRows[0]?.["status"], "active");
    assert.equal(declRows[0]?.["hdr"], "n8n-clean-shim");

    // 5. Legacy helpers.request node
    const legOut = await rt.bridge.dispatch(WireMethod.ToolInvoke, {
      tool_name: "n8n__acme__acmelegacy",
      arguments: { q: "legacy-works" },
      run_token: "rt-leg-1",
    });
    const legRes = legOut.result as ToolInvokeResult;
    assert.equal(legRes.is_error, undefined);
    assert.deepEqual((legRes.data as { json: unknown }).json, { statusCode: 200, echoed: "legacy-works" });

    // 6. Binary AttachmentRef upload (> 4 MiB presign + PUT + commit) & getBinaryDataBuffer roundtrip
    const bigBytes = INLINE_FILE_MAX_BYTES + 64 * 1024;
    const binOut = await rt.bridge.dispatch(WireMethod.ToolInvoke, {
      tool_name: "n8n__acme__acmeaction",
      arguments: { mode: "binary", binarySize: bigBytes },
      run_token: "rt-bin-1",
    });
    const binRes = binOut.result as ToolInvokeResult;
    assert.equal(binRes.is_error, undefined, `binary failed: ${binRes.content}`);
    assert.equal(presignCount, 1);
    assert.equal(presignedPutBytes, bigBytes);
    assert.equal(binOut.attachments?.length, 1);
    assert.equal(binOut.attachments?.[0]?.uri, "fdb://blobs/n8n-presigned-1");
    assert.equal((binRes.data as { json: { roundtripBytes: number } }).json.roundtripBytes, bigBytes);

    // 7. SSRF 169.254.169.254 blocked inside community node
    const ssrfOut = await rt.bridge.dispatch(WireMethod.ToolInvoke, {
      tool_name: "n8n__acme__acmeaction",
      arguments: { mode: "ssrf" },
      run_token: "rt-ssrf-1",
    });
    const ssrfRes = ssrfOut.result as ToolInvokeResult;
    assert.equal(ssrfRes.is_error, true);
    assert.match(ssrfRes.content ?? "", /netsec blocked outbound request/i);

    // 8. Dynamic loadOptions -> tool.options
    const optOut = await rt.bridge.dispatch(WireMethod.ToolOptions, {
      tool_name: "n8n__acme__acmeaction",
      field_name: "channel",
      run_token: "rt-opt-1",
    });
    const optRes = optOut.result as ToolOptionsResult;
    assert.equal(optRes.options.length, 2);
    assert.equal(optRes.options[0]?.value, "ch-general");

    // 9. Polling trigger -> trigger.poll
    const pollOut = await rt.bridge.dispatch(WireMethod.TriggerPoll, {
      workflow_id: "wf-n8n-1",
      trigger_id: "tr-n8n-1",
      trigger_name: "n8n__acme__acmepolltrigger",
      cursor_state: { sinceId: 20 },
      run_token: "rt-poll-1",
    });
    const pollRes = pollOut.result as TriggerPollResult;
    assert.equal(pollRes.events.length, 1);
    assert.equal((pollRes.events[0]?.payload as { recordId: number }).recordId, 21);
    assert.equal(pollRes.next_cursor?.["sinceId"], 21);
  } finally {
    mockApi.close();
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});
