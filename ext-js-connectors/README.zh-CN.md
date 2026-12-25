# JS 连接器运行时（`ext-js-connectors`）

FDBase 生产级 Tier D（`container`）Node 22 连接器运行时，通过 **FDBase `ext/wire` v2** 协议一宿双吃
**Activepieces 纯 MIT Pieces（`@activepieces/piece-*`）** 与 **100% 干净室自研的 MIT/Apache-2.0 社区
`n8n-nodes-*` 垫片**。

> **100% Apache-2.0 与零 SUL 承诺**：本运行时全部自研源码严格遵循 Apache-2.0，零重框架依赖，
> `package.json`、lockfile 与 `Dockerfile` 绝不包含 `n8n-workflow`、`n8n-core`、`n8n-nodes-base`、
> `@n8n/n8n-nodes-langchain` 或任何 `LicenseRef-n8n-sustainable-use`（SUL）依赖。详见
> [THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md)。

## 核心能力

- **全依赖树 SPDX 许可证门禁与包加载器（`src/spdx-guard.ts`、`src/package-loader.ts`）**：
  - 安装或加载任何 `@activepieces/piece-*` 或社区 `n8n-nodes-*` 包前，递归扫描包本身及其全部
    `node_modules` 传递依赖的 `package.json` `license` 表达式（支持 `OR`/`AND` 复合语法）与
    `LICENSE` 文件。
  - 仅放行 OSI 宽松许可（`MIT`、`Apache-2.0`、`ISC`、`BSD-2-Clause`、`BSD-3-Clause`、`0BSD`、
    `BlueOak-1.0.0`、`CC0-1.0`、`Unlicense`），硬拒绝 `SUL`、`LicenseRef-n8n-*`、`GPL`、`AGPL`、
    `SSPL`、`SEE-LICENSE`、未知许可与黑名单包名。
  - 支持离线本地目录与 npm/pnpm 缓存加载。
- **字节级对齐 FDBase `ext/wire` v2 双向桥接器（`src/wire/`）**：
  - 支持 Reverse WS、UDS 4 字节大端帧、以及带 Bearer / `X-FDBase-Plugin-Token` / HMAC-SHA256 鉴权的
    HTTP `/healthz` + `/rpc`。
  - 完整实现 13 个规范原语：`plugin.register`、`plugin.health`、`tool.{list,invoke,options}`、
    `trigger.{enable,disable,poll}`、`event.emit`、`host.kv.{get,set,delete}`、
    `host.file.{upload_inline,presign_upload,commit}`（≤ 4 MiB 内联 / > 4 MiB 两段式预签名上传，
    严守 16 MiB 帧上限）、`host.llm.invoke`、`host.credential.refresh`。
  - Sidecar 永不接触 `client_secret` / `refresh_token`，透传 `space_id` 仅使用显式 UUID，绝不以
    `space_slug` 冒充。
  - `src/wire/netsec-fetch.ts`：所有出站 HTTP 强制走 `HTTP_PROXY`/`HTTPS_PROXY`，并在本地叠加私网/
    回环/云元数据 IP（`127.0.0.1`、`169.254.169.254`、`10.x`、`172.16-31.x`、`192.168.x`、`::1`、
    `fc00::/7`）及 `.master.key` 拦截防 SSRF。
- **引擎 1：Activepieces MIT Adapter（`src/adapters/activepieces/`）**：
  - 将 `@activepieces/piece-*` 的 `Piece`、`Property.*`、`PieceAuth` 映射为 FDBase `ToolSpec`
    （`ap__<piece>__<action>`，`ecosystem: "activepieces"`，`input_schema`、`credential_schema`、
    `dynamic_options`）。
  - 执行 `action.run(ctx)`（含 OAuth2 401 自动 `host.credential.refresh` 重试一次、`store` → `host.kv.*`、
    `files.write` → `host.file.*`）、`Property.Dropdown` 动态下拉（`tool.options`）与 Trigger 生命周期
    （`onEnable`/`onDisable`/Polling `run`）。
- **引擎 2：n8n 社区 MIT 干净室垫片（`src/adapters/n8n-shim/`）**：
  - `module-hook.ts`：拦截 `Module._resolveFilename`，将社区包中的 `require('n8n-workflow')` 透明重定向
    至 100% 干净室自研的 `clean-n8n-workflow.ts`，并硬阻断 `n8n-core`/`n8n-nodes-base`/`@n8n/*`。
  - `execute-functions.ts` 与 `routing-node.ts`：完整实现 Tier 1/2 `IExecuteFunctions`（含新旧两代
    `helpers.httpRequest*` / `helpers.request*`、OAuth2 401 刷新、Binary `AttachmentRef` 上传、
    `getWorkflowStaticData` 映射 `host.kv.*`）与 Declarative `routing.request` / `output.postReceive`。
  - `loader.ts`：解析社区包 `package.json` `n8n.nodes`/`n8n.credentials`，映射为 `n8n__<pkg>__<node>`
    （`ecosystem: "n8n_community"`），显式检测并拒绝含 `supplyData` / `ai_*` 的 LangChain 节点。

## 本地校验与测试

```bash
cd ext-js-connectors
pnpm install
pnpm run typecheck
pnpm test
```

## 容器部署（Tier D，Debian glibc + UID `10002`）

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
