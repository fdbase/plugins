# JS Connectors Runtime (`ext-js-connectors`)

Production-grade Tier D (`container`) Node 22 runtime for FDBase that hosts both **pure-MIT
Activepieces Pieces (`@activepieces/piece-*`)** and **MIT/Apache-2.0 community `n8n-nodes-*`
packages** via a 100% clean-room Apache-2.0 compatibility shim over **FDBase `ext/wire` v2**.

> **100% Apache-2.0 & Zero-SUL Guarantee**: All first-party code is Apache-2.0 with zero
> runtime framework dependencies and zero dependency on `n8n-workflow`, `n8n-core`,
> `n8n-nodes-base`, `@n8n/n8n-nodes-langchain`, or any `LicenseRef-n8n-sustainable-use` (SUL)
> package. See [THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md).

## Key Capabilities

- **Full Dependency-Tree SPDX Compliance Gate (`src/spdx-guard.ts`, `src/package-loader.ts`)**:
  - Recursively audits every package and all transitive dependencies under `node_modules`
    (parsing composite SPDX expressions such as `MIT OR Apache-2.0` and `MIT AND BSD-3-Clause`,
    plus `LICENSE` file inspection).
  - Only allows permissive OSI licenses (`MIT`, `Apache-2.0`, `ISC`, `BSD-2-Clause`,
    `BSD-3-Clause`, `0BSD`, `BlueOak-1.0.0`, `CC0-1.0`, `Unlicense`).
  - Hard-rejects blacklisted package names (`n8n-workflow`, `n8n-core`, `n8n-nodes-base`,
    `@n8n/*`) and any `SUL`, `LicenseRef-n8n-*`, `GPL`, `AGPL`, `SSPL`, `SEE-LICENSE`, or
    unknown licenses before any module is loaded.
  - Supports offline local directories and pre-populated npm/pnpm caches.
- **Byte-Exact FDBase `ext/wire` v2 Bridge (`src/wire/`)**:
  - Full-duplex Reverse WebSocket, Unix Domain Socket (4-byte big-endian framed), and
    authenticated HTTP (`/healthz` + `/rpc` with Bearer / `X-FDBase-Plugin-Token` / HMAC-SHA256).
  - Implements all 13 canonical Wire v2 primitives: `plugin.register`, `plugin.health`,
    `tool.{list,invoke,options}`, `trigger.{enable,disable,poll}`, `event.emit`,
    `host.kv.{get,set,delete}`, `host.file.{upload_inline,presign_upload,commit}` (`<= 4 MiB`
    inline vs `> 4 MiB` two-stage presigned upload within the 16 MiB frame ceiling),
    `host.llm.invoke`, and `host.credential.refresh`.
  - Never exposes `client_secret` or `refresh_token` to connector code, and never substitutes
    human-readable `space_slug` for UUID `space_id`.
  - `src/wire/netsec-fetch.ts`: Routes all outbound HTTP traffic through configured
    `HTTP_PROXY`/`HTTPS_PROXY` while locally blocking private/loopback/cloud-metadata IPs
    (`127.0.0.0/8`, `169.254.169.254`, `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `::1`,
    `fc00::/7`) and `.master.key` path references.
- **Engine 1 — Activepieces MIT Adapter (`src/adapters/activepieces/`)**:
  - Projects standard `@activepieces/piece-*` exports (`Piece{name, displayName, auth, actions(),
    triggers()}`) to FDBase `ToolSpec` (`ap__<piece>__<action>`, `ecosystem: "activepieces"`).
  - Maps `Property.*` (`ShortText`, `Number`, `Checkbox`, `StaticDropdown`, `Dropdown`, `Json`,
    `Object`, `Array`, `File`) to JSON Schema + `dynamic_options`, runs `action.run(ctx)` with
    `auth` (401 auto-refresh via `host.credential.refresh`), `store` (`host.kv.*`), `files.write`
    (`host.file.*`), `Property.Dropdown` (`tool.options`), and Trigger lifecycle (`onEnable`,
    `onDisable`, polling `run`).
- **Engine 2 — n8n Community Clean-Room Shim (`src/adapters/n8n-shim/`)**:
  - `module-hook.ts`: Intercepts `Module._resolveFilename` to redirect `require('n8n-workflow')`
    to our 100% clean-room `clean-n8n-workflow.ts` and hard-block `n8n-core`/`n8n-nodes-base`/`@n8n/*`.
  - `execute-functions.ts` & `routing-node.ts`: Tier 1/2 `IExecuteFunctions` (`getInputData`,
    `getNodeParameter` with dot-paths & defaults, `getCredentials`, `helpers.httpRequest*`,
    legacy `helpers.request*`, `helpers.requestOAuth2` with 401 refresh, `prepareBinaryData` /
    `getBinaryDataBuffer` via `host.file.*` `AttachmentRef`, `continueOnFail`,
    `getWorkflowStaticData` via `host.kv.*`) plus Declarative `routing.request` & `postReceive`.
  - `loader.ts`: Projects community `n8n-nodes-*` into `n8n__<pkg>__<node>`
    (`ecosystem: "n8n_community"`) and explicitly rejects LangChain `supplyData` / `ai_*` nodes.

## Development & Verification

```bash
cd ext-js-connectors
pnpm install
pnpm run typecheck
pnpm test
```

## Container Deployment (Tier D, Debian glibc + UID `10002`)

```bash
docker build -t ghcr.io/fdbase/ext-js-connectors:0.1.0 ./ext-js-connectors

docker run --rm \
  --user 10002:10002 \
  --cap-drop ALL \
  --security-opt no-new-privileges:true \
  --read-only \
  --pids-limit 256 \
  -v fdbase-js-data:/var/lib/fdbase-js-connectors \
  -v /path/to/offline-cache:/var/cache/fdbase-js-connectors:ro \
  -e FDBASE_PLUGIN_TOKEN="<token>" \
  -e HTTP_PROXY="http://fdbase-netsec:3128" \
  -e HTTPS_PROXY="http://fdbase-netsec:3128" \
  ghcr.io/fdbase/ext-js-connectors:0.1.0 \
    --transport reverse_ws \
    --endpoint ws://fdbase:8080/api/v1/ext/wire/ws
```
