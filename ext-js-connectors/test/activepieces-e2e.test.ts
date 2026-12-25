// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import assert from "node:assert/strict";
import fs from "node:fs";
import http from "node:http";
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
  type TriggerLifecycleResult,
  type TriggerPollResult,
} from "../src/wire/protocol.ts";
import { bootstrapRuntime } from "../src/index.ts";

function createActivepiecesFixture(rootDir: string, apiBaseUrl: string): string {
  const pkgDir = path.join(rootDir, "@activepieces", "piece-acme");
  fs.mkdirSync(pkgDir, { recursive: true });
  fs.writeFileSync(
    path.join(pkgDir, "package.json"),
    JSON.stringify(
      {
        name: "@activepieces/piece-acme",
        version: "0.4.2",
        license: "MIT",
        main: "index.cjs",
      },
      null,
      2,
    ),
    "utf8",
  );
  fs.writeFileSync(path.join(pkgDir, "LICENSE"), "MIT License\nCopyright (c) 2026 Acme", "utf8");

  const code = `
const API_BASE = ${JSON.stringify(apiBaseUrl)};

const acmePiece = {
  name: "acme",
  displayName: "Acme SaaS",
  description: "MIT Activepieces connector fixture for E2E verification",
  categories: ["productivity"],
  auth: {
    type: "OAUTH2",
    displayName: "Acme OAuth2",
    required: true,
    authUrl: "https://auth.acme.test/oauth/authorize",
    tokenUrl: "https://auth.acme.test/oauth/token",
    scope: ["read", "write"]
  },
  actions() {
    return {
      sync_record: {
        name: "sync_record",
        displayName: "Sync Record",
        description: "Tests KV store, small/large file upload split, and all Property types",
        props: {
          title: { type: "SHORT_TEXT", displayName: "Title", required: true },
          priority: { type: "NUMBER", displayName: "Priority", defaultValue: 1 },
          urgent: { type: "CHECKBOX", displayName: "Urgent", defaultValue: false },
          status: {
            type: "STATIC_DROPDOWN",
            displayName: "Status",
            options: { options: [{ label: "Open", value: "open" }, { label: "Closed", value: "closed" }] }
          },
          project_id: {
            type: "DROPDOWN",
            displayName: "Project",
            required: true,
            async options(propsValue, ctx) {
              const all = [
                { label: "Alpha Platform", value: "proj-alpha", description: "Core" },
                { label: "Beta Billing", value: "proj-beta", description: "Finance" }
              ];
              const q = (ctx.searchValue || "").toLowerCase();
              return {
                disabled: false,
                options: q ? all.filter((o) => o.label.toLowerCase().includes(q)) : all
              };
            }
          },
          metadata: { type: "JSON", displayName: "Metadata" },
          labels: { type: "OBJECT", displayName: "Labels" },
          tags: { type: "ARRAY", displayName: "Tags" },
          attachment: { type: "FILE", displayName: "Attachment" }
        },
        async run(ctx) {
          // Verify long-lived secrets were stripped
          const leakedSecret = Boolean(ctx.auth && (ctx.auth.client_secret || ctx.auth.refresh_token));
          await ctx.store.put("last_title", ctx.propsValue.title);
          const storedTitle = await ctx.store.get("last_title");
          await ctx.store.put("ephemeral", "temp");
          await ctx.store.delete("ephemeral");
          const deletedVal = await ctx.store.get("ephemeral");

          const smallUri = await ctx.files.write({
            fileName: "summary.txt",
            data: Buffer.from("small-report-payload", "utf8")
          });

          const bigBytes = Number(ctx.propsValue.largeBytes || 0);
          let largeUri = null;
          if (bigBytes > 0) {
            largeUri = await ctx.files.write({
              fileName: "archive.bin",
              data: Buffer.alloc(bigBytes, 0x42)
            });
          }

          return {
            leakedSecret,
            storedTitle,
            deletedVal,
            smallUri,
            largeUri,
            project: ctx.propsValue.project_id
          };
        }
      },
      oauth_call: {
        name: "oauth_call",
        displayName: "OAuth2 Protected Call",
        description: "Calls upstream API; triggers 401 refresh retry once",
        props: {
          endpoint: { type: "SHORT_TEXT", displayName: "Endpoint", defaultValue: "/protected" }
        },
        async run(ctx) {
          const resp = await ctx.fetch(API_BASE + (ctx.propsValue.endpoint || "/protected"), {
            method: "GET",
            headers: { Authorization: "Bearer " + ctx.auth.access_token }
          });
          if (!resp.ok) {
            const err = new Error("Upstream HTTP " + resp.status);
            err.status = resp.status;
            throw err;
          }
          return resp.json();
        }
      }
    };
  },
  triggers() {
    return {
      new_issue: {
        name: "new_issue",
        displayName: "New Issue",
        description: "Polling trigger emitting new Acme issues",
        type: "POLLING",
        props: {
          repo: { type: "SHORT_TEXT", displayName: "Repo", required: true }
        },
        async onEnable(ctx) {
          await ctx.store.put("enabled_repo", ctx.propsValue.repo);
          return { subscription_id: "sub-acme-001" };
        },
        async onDisable(ctx) {
          await ctx.store.delete("enabled_repo");
        },
        async run(ctx) {
          const lastSeq = (await ctx.store.get("cursor_seq")) || 0;
          const nextSeq = Number(lastSeq) + 1;
          await ctx.store.put("cursor_seq", nextSeq);
          return [
            { id: "iss-" + nextSeq, title: "Issue #" + nextSeq, repo: ctx.propsValue.repo }
          ];
        }
      }
    };
  }
};

module.exports = { acmePiece };
`;
  fs.writeFileSync(path.join(pkgDir, "index.cjs"), code, "utf8");
  return pkgDir;
}

test("Activepieces MIT E2E: schema projection, KV, inline & >4MiB presigned files, Dropdown options, 401 refresh, Polling Trigger & space_id guard", async () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "fdb-ap-e2e-"));
  let presignedUploadedBytes = 0;
  let oauthAttempts = 0;

  // Local mock upstream SaaS + Presigned PUT server
  const mockServer = http.createServer((req, res) => {
    if (req.url === "/protected") {
      oauthAttempts += 1;
      if (req.headers["authorization"] === "Bearer fresh-oauth-token") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ ok: true, user: "alice", attempt: oauthAttempts }));
        return;
      }
      res.writeHead(401, { "content-type": "application/json" });
      res.end(JSON.stringify({ error: "token_expired" }));
      return;
    }

    if (req.url === "/presign-upload" && req.method === "PUT") {
      const chunks: Buffer[] = [];
      req.on("data", (c: Buffer) => chunks.push(c));
      req.on("end", () => {
        presignedUploadedBytes = Buffer.concat(chunks).byteLength;
        res.writeHead(200);
        res.end("uploaded");
      });
      return;
    }

    res.writeHead(404);
    res.end();
  });

  await new Promise<void>((resolve) => mockServer.listen(0, "127.0.0.1", resolve));
  const port = (mockServer.address() as net.AddressInfo).port;
  const baseUrl = `http://127.0.0.1:${port}`;

  try {
    createActivepiecesFixture(tmpDir, baseUrl);

    const rt = await bootstrapRuntime({
      packageDirs: [tmpDir],
      netsec: { allowLoopbackPortsForTest: new Set([port]) },
    });

    assert.equal(rt.rejectedPackages.length, 0);

    // In-memory mock Host-RPC backend tracking all 13 primitives
    const kvStore = new Map<string, string>();
    const capturedSpaceIds: Array<{ method: string; spaceId: string | undefined }> = [];
    const emittedEvents: unknown[] = [];
    let inlineUploads = 0;
    let presignUploads = 0;
    let commitUploads = 0;
    let refreshCalls = 0;

    const mockHostCaller: HostCaller = {
      async callHost<TResult>(method: string, params: unknown): Promise<TResult> {
        const p = (params ?? {}) as Record<string, unknown>;
        if (method.startsWith("host.kv.")) {
          capturedSpaceIds.push({ method, spaceId: p["space_id"] as string | undefined });
        }
        switch (method) {
          case WireMethod.HostKVSet:
            kvStore.set(`${p["scope_key"]}:${p["key"]}`, String(p["value_b64"] ?? ""));
            return { key: p["key"], size_bytes: 1 } as TResult;
          case WireMethod.HostKVGet: {
            const v = kvStore.get(`${p["scope_key"]}:${p["key"]}`);
            return (v !== undefined ? { found: true, key: p["key"], value_b64: v } : { found: false }) as TResult;
          }
          case WireMethod.HostKVDelete: {
            const existed = kvStore.delete(`${p["scope_key"]}:${p["key"]}`);
            return { deleted: existed } as TResult;
          }
          case WireMethod.HostFileUploadInline:
            inlineUploads += 1;
            return {
              uri: `fdb://blobs/inline-${inlineUploads}`,
              filename: p["filename"],
              mime_type: p["mime_type"],
              size_bytes: Buffer.from(String(p["content_b64"]), "base64").byteLength,
              sha256: p["sha256"],
            } as TResult;
          case WireMethod.HostFilePresignUpload:
            presignUploads += 1;
            return {
              upload_id: `upl-${presignUploads}`,
              upload_url: `${baseUrl}/presign-upload`,
              method: "PUT",
            } as TResult;
          case WireMethod.HostFileCommit:
            commitUploads += 1;
            return {
              uri: `fdb://blobs/presigned-${commitUploads}`,
              mime_type: "application/octet-stream",
              size_bytes: p["size_bytes"],
              sha256: p["sha256"],
            } as TResult;
          case WireMethod.HostCredentialRefresh:
            refreshCalls += 1;
            return {
              credential_id: p["credential_id"],
              access_token: "fresh-oauth-token",
              token_type: "Bearer",
            } as TResult;
          case WireMethod.EventEmit:
            emittedEvents.push(p);
            return {
              accepted: true,
              event_id: `ev-${emittedEvents.length}`,
              event_type: p["event_type"],
              emitted_at: new Date().toISOString(),
            } as TResult;
          default:
            throw new Error(`unexpected host call: ${method}`);
        }
      },
    };
    rt.bridge.setHostCaller(mockHostCaller);

    // 1. tool.list schema mapping verification
    const listOut = await rt.bridge.dispatch(WireMethod.ToolList, {});
    const listed = listOut.result as ToolListResult;
    const syncTool = listed.tools.find((t) => t.name === "ap__acme__sync_record");
    assert.ok(syncTool, "ap__acme__sync_record must be registered");
    assert.equal(syncTool.ecosystem, "activepieces");
    assert.deepEqual(syncTool.dynamic_options, ["project_id"]);
    assert.ok(syncTool.credential_schema?.["x-oauth2"], "OAuth2 credential_schema must be projected");
    const props = (syncTool.input_schema?.["properties"] ?? {}) as Record<string, Record<string, unknown>>;
    assert.equal(props["title"]?.["type"], "string");
    assert.equal(props["priority"]?.["type"], "number");
    assert.equal(props["urgent"]?.["type"], "boolean");
    assert.deepEqual(props["status"]?.["enum"], ["open", "closed"]);
    assert.equal(props["project_id"]?.["x-dynamic-options"], true);
    assert.equal(props["metadata"]?.["type"], "object");
    assert.equal(props["labels"]?.["type"], "object");
    assert.equal(props["tags"]?.["type"], "array");
    assert.equal(props["attachment"]?.["x-fdbase-type"], "file");

    // 2. tool.options dynamic dropdown
    const optOut = await rt.bridge.dispatch(WireMethod.ToolOptions, {
      tool_name: "ap__acme__sync_record",
      field_name: "project_id",
      search: "beta",
      run_token: "rt-1",
    });
    const opts = optOut.result as ToolOptionsResult;
    assert.equal(opts.options.length, 1);
    assert.equal(opts.options[0]?.value, "proj-beta");

    // 3. tool.invoke: KV + <=4MiB inline + >4MiB presigned upload + space_id NOT substituted from space_slug
    const largeSize = INLINE_FILE_MAX_BYTES + 128 * 1024;
    const invOut = await rt.bridge.dispatch(WireMethod.ToolInvoke, {
      tool_name: "ap__acme__sync_record",
      arguments: { title: "Q4 Report", project_id: "proj-alpha", largeBytes: largeSize },
      credentials: {
        access_token: "tok-1",
        client_secret: "SUPER-SECRET-MUST-NOT-LEAK",
        refresh_token: "REFRESH-MUST-NOT-LEAK",
      },
      run_token: "rt-ap-1",
      space_slug: "engineering-slug",
      principal: { org_id: "org-1", space_slug: "engineering-slug", user_id: "u-1" },
    });
    const invRes = invOut.result as ToolInvokeResult;
    assert.equal(invRes.is_error, undefined);
    const data = invRes.data as Record<string, unknown>;
    assert.equal(data["leakedSecret"], false, "client_secret/refresh_token must be stripped");
    assert.equal(data["storedTitle"], "Q4 Report");
    assert.equal(data["deletedVal"], null);
    assert.equal(data["smallUri"], "fdb://blobs/inline-1");
    assert.equal(data["largeUri"], "fdb://blobs/presigned-1");
    assert.equal(inlineUploads, 1);
    assert.equal(presignUploads, 1);
    assert.equal(commitUploads, 1);
    assert.equal(presignedUploadedBytes, largeSize);
    assert.equal(invOut.attachments?.length, 2);

    // Ensure space_id was NEVER populated with "engineering-slug"
    assert.ok(capturedSpaceIds.length > 0);
    for (const c of capturedSpaceIds) {
      assert.equal(c.spaceId, undefined, `${c.method} must not substitute space_slug for space_id`);
    }

    // 4. OAuth2 401 automatic host.credential.refresh + retry once
    const oauthOut = await rt.bridge.dispatch(WireMethod.ToolInvoke, {
      tool_name: "ap__acme__oauth_call",
      arguments: { endpoint: "/protected" },
      credentials: { access_token: "expired-token" },
      credential_id: "cred-oauth-1",
      credential_slot: "default",
      run_token: "rt-oauth-1",
    });
    const oauthRes = oauthOut.result as ToolInvokeResult;
    assert.equal(oauthRes.is_error, undefined);
    assert.equal(refreshCalls, 1);
    assert.equal(oauthAttempts, 2);
    assert.equal((oauthRes.data as { user: string }).user, "alice");

    // 5. Polling Trigger lifecycle: enable -> poll -> disable + event.emit
    const enOut = await rt.bridge.dispatch(WireMethod.TriggerEnable, {
      workflow_id: "wf-1",
      trigger_id: "tr-1",
      trigger_name: "ap__acme__new_issue",
      config: { repo: "fdbase/plugins" },
      run_token: "rt-tr-1",
      space_id: "0195f000-0000-7000-8000-000000000099",
    });
    const enRes = enOut.result as TriggerLifecycleResult;
    assert.equal(enRes.ok, true);
    assert.equal(enRes.subscription_id, "sub-acme-001");

    const pollOut = await rt.bridge.dispatch(WireMethod.TriggerPoll, {
      workflow_id: "wf-1",
      trigger_id: "tr-1",
      trigger_name: "ap__acme__new_issue",
      config: { repo: "fdbase/plugins" },
      cursor_state: { cursor_seq: 5 },
      run_token: "rt-tr-1",
      space_id: "0195f000-0000-7000-8000-000000000099",
    });
    const pollRes = pollOut.result as TriggerPollResult;
    assert.equal(pollRes.events.length, 1);
    assert.equal(pollRes.events[0]?.event_type, "ext.ext-js-connectors.activepieces.acme.new_issue");
    assert.equal((pollRes.events[0]?.payload as { id: string }).id, "iss-6");
    assert.equal(pollRes.next_cursor?.["cursor_seq"], 6);
    assert.equal(emittedEvents.length, 1);

    const disOut = await rt.bridge.dispatch(WireMethod.TriggerDisable, {
      workflow_id: "wf-1",
      trigger_id: "tr-1",
      trigger_name: "ap__acme__new_issue",
      run_token: "rt-tr-1",
    });
    assert.equal((disOut.result as TriggerLifecycleResult).ok, true);
  } finally {
    mockServer.close();
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});
