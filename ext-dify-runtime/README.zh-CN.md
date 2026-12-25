# Dify 插件运行时（`ext-dify-runtime`）

FDBase 生产级 Tier D（`container`）插件运行时，通过 **FDBase `ext/wire` v2** 协议安全运行
`.difypkg` 格式插件包（Tools、Triggers 与 Datasources），**零 PostgreSQL / 零 Redis 依赖**。

> **独立 Apache-2.0 实现**：本运行时为纯 Apache-2.0 独立实现，不包含 `langgenius/dify`
> 主仓任何代码。第三方归属与修改说明见 [THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md)。

## 核心能力

- **`.difypkg` 安全解包与 Schema 映射（`internal/difypkg`）**：
  - 强制拦截路径穿越（`..`、绝对路径、重复路径）、符号链接与 ZIP Bomb（文件数、单文件体积、
    总解压体积与压缩比上限），支持可选 RSA-SHA256 签名校验。
  - 自动解析 `manifest.yaml`、`provider/*.yaml`、`tools/*.yaml`、`events/*.yaml` 与
    `datasources/*.yaml`，将参数与凭据映射为 FDBase `ToolSpec`
    （`dify__<provider>__<tool>`、`ecosystem: "dify"`、`input_schema`、`credential_schema`）。
- **基于 `uv` 的隔离 `.venv` 管理（`internal/venv`）**：
  - 在非 root UID `10002` 可写目录 `/var/lib/fdbase-dify/` 下为每个插件维护独立 Python 3.12 `.venv`，
    具备超时、包白/黑名单与磁盘配额保护。
  - 支持气隙离线模式：配置 `FDBASE_DIFY_WHEELHOUSE_DIR` 后自动切换
    `uv sync --offline --no-index --find-links ...`。
- **全双工 NDJSON 进程池与 LRU 空闲休眠（`internal/runner`）**：
  - 完整兼容 `dify_plugin` SDK 的 stdin/stdout NDJSON 事件流（`heartbeat`/`log`/`error`/`session`/
    `request`/`backwards_response`），支持单进程多会话并发复用。
  - 默认空闲 `180s` 自动休眠回收常驻 Python 子进程并限制最大常驻数（默认 `8`），彻底防 OOM。
  - 强制最小环境变量白名单与 `netsec` SSRF 代理注入，绝不透传宿主机密钥或暴露 `.master.key`。
- **宿主反调与 `ext/wire` v2 桥接（`internal/backcall`、`internal/wirebridge`）**：
  - `session.storage`（`get`/`set`/`del`/`exist`）→ `host.kv.{get,set,delete}`
  - `session.model`（`llm`/`llm_structured_output`）→ `host.llm.invoke`
  - `session.file`（`upload_file`）→ ≤ 4 MiB 走 `host.file.upload_inline`，> 4 MiB 走两段式
    `host.file.presign_upload` + 流式 HTTP PUT + `host.file.commit`
  - OAuth2 401 过期 → 调 `host.credential.refresh`（Sidecar 永不接触 `client_secret`/`refresh_token`）
  - 完整支持 `plugin.register`/`plugin.health`/`tool.list`/`tool.invoke`/`tool.options`/
    `trigger.{enable,disable,poll}` 与 `event.emit`。

## 本地编译与测试

`ext-dify-runtime` 使用独立子 `go.mod`（零 `replace` 指令），不污染主仓 `go.mod`：

```bash
cd ext-dify-runtime
CGO_ENABLED=0 go vet ./...
go test -race -count=1 ./...
```

## 容器部署（Tier D，glibc + UID `10002`）

```bash
docker build -t ghcr.io/fdbase/ext-dify-runtime:0.1.0 ./ext-dify-runtime

docker run --rm \
  --user 10002:10002 \
  --cap-drop ALL \
  --security-opt no-new-privileges:true \
  --read-only \
  --pids-limit 256 \
  -v fdbase-dify-data:/var/lib/fdbase-dify \
  -v /path/to/wheelhouse:/var/cache/fdbase-wheels:ro \
  -e FDBASE_PLUGIN_TOKEN="<token>" \
  -e FDBASE_DIFY_HTTP_PROXY="http://fdbase-netsec:3128" \
  -e FDBASE_DIFY_HTTPS_PROXY="http://fdbase-netsec:3128" \
  ghcr.io/fdbase/ext-dify-runtime:0.1.0 \
    -transport reverse_ws \
    -endpoint ws://fdbase:8080/api/v1/ext/wire/ws
```
