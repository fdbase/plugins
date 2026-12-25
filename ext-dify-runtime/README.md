# Dify Plugin Runtime (`ext-dify-runtime`)

Production-grade Tier D (`container`) runtime for FDBase that executes `.difypkg` plugin
packages (Tools, Triggers, and Datasources) over **FDBase `ext/wire` v2** with zero
PostgreSQL or Redis dependencies.

> **Independent Apache-2.0 Implementation**: `ext-dify-runtime` is an independent Go +
> Python 3.12 runtime under the Apache-2.0 license. It does not bundle or copy code from
> the `langgenius/dify` main repository. See [THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md).

## Key Capabilities

- **Safe `.difypkg` Unpacker & Schema Mapper (`internal/difypkg`)**:
  - Enforces strict ZIP path traversal guards (`..`, absolute paths, duplicate entries),
    symlink rejection, ZIP bomb limits (entry count, single-file cap, total uncompressed cap,
    and compression ratio), and optional RSA-SHA256 ZIP-comment signature verification.
  - Parses `manifest.yaml`, `provider/*.yaml`, `tools/*.yaml`, `events/*.yaml` (triggers),
    and `datasources/*.yaml`, mapping Dify parameters into FDBase `ToolSpec`
    (`dify__<provider>__<tool>`, `ecosystem: "dify"`, `input_schema`, `credential_schema`).
- **Isolated `uv` Virtual Environment Manager (`internal/venv`)**:
  - Creates per-plugin Python 3.12 `.venv` environments under UID `10002`-writable
    `/var/lib/fdbase-dify/` with timeout, package allowlist/denylist, and disk quota caps.
  - Supports air-gapped offline installation via `FDBASE_DIFY_WHEELHOUSE_DIR`
    (`uv sync --offline --no-index --find-links ...`).
- **Full-Duplex NDJSON Runner & LRU Idle Hibernation (`internal/runner`)**:
  - Multiplexes concurrent invocations over `dify_plugin` SDK NDJSON stdin/stdout streams
    (`heartbeat`, `log`, `error`, `session`, `request`, `backwards_response`).
  - Automatically hibernates idle Python subprocesses after `180s` (configurable) and caps
    warm resident processes (`max_warm_plugins`) to prevent OOM on compact hosts.
  - Enforces a minimal subprocess environment allowlist and binds `HTTP_PROXY`/`HTTPS_PROXY`
    to the host `netsec` SSRF guard. Never exposes host secrets or `.master.key`.
- **Host-RPC Backwards Invocation Bridge (`internal/backcall`, `internal/wirebridge`)**:
  - `session.storage` (`get`/`set`/`del`/`exist`) → `host.kv.{get,set,delete}`
  - `session.model` (`llm`/`llm_structured_output`) → `host.llm.invoke`
  - `session.file` (`upload_file`) → `host.file.upload_inline` (`<= 4 MiB`) or two-stage
    `host.file.presign_upload` + streaming HTTP PUT + `host.file.commit` (`> 4 MiB`)
  - OAuth2 `401` refresh → `host.credential.refresh` (sidecar never holds `client_secret`
    or `refresh_token`)
  - Triggers & Datasources → `trigger.{enable,disable,poll}`, `event.emit` (`ext.ext-dify-runtime.*`),
    and `tool.options`.

## Building & Testing

`ext-dify-runtime` maintains an independent Go module (`ext-dify-runtime/go.mod`) with zero
`replace` directives so root `fdbase/plugins` stays dependency-clean:

```bash
cd ext-dify-runtime
CGO_ENABLED=0 go vet ./...
go test -race -count=1 ./...
```

## Container Deployment (Tier D, UID `10002`)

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

## CLI Flags & Environment Variables

| Flag | Environment Variable | Default | Description |
| --- | --- | --- | --- |
| `-transport` | `FDBASE_WIRE_TRANSPORT` | `reverse_ws` | `reverse_ws` \| `unix_socket` \| `streamable_http` |
| `-endpoint` | `FDBASE_WIRE_ENDPOINT` | `ws://127.0.0.1:8080/api/v1/ext/wire/ws` | Host Reverse WS or HTTP endpoint |
| `-socket` | `FDBASE_WIRE_SOCKET` | `""` | Unix Domain Socket path (`unix_socket` mode) |
| `-http-listen` | `FDBASE_DIFY_HTTP_LISTEN` | `:8091` | Local HTTP address for `/healthz` and optional `/rpc` |
| `-data-dir` | `FDBASE_DIFY_DATA_DIR` | `/var/lib/fdbase-dify` | Writable directory for plugins, `.venv`, and `uv` cache |
| `-wheelhouse-dir` | `FDBASE_DIFY_WHEELHOUSE_DIR` | `""` | Offline wheelhouse directory for air-gapped `uv` sync |
| `-http-proxy` | `FDBASE_DIFY_HTTP_PROXY` | `""` | Mandatory `netsec` HTTP proxy injected into Python plugins |
| `-https-proxy` | `FDBASE_DIFY_HTTPS_PROXY` | `""` | Mandatory `netsec` HTTPS proxy injected into Python plugins |
| `-max-warm` | `FDBASE_DIFY_MAX_WARM` | `8` | Max warm Python plugin subprocesses in LRU pool |
| `-idle-ttl` | `FDBASE_DIFY_IDLE_TTL` | `180s` | Idle hibernation timeout for resident Python subprocesses |
| `-max-concurrency` | `FDBASE_DIFY_MAX_CONCURRENCY` | `16` | Global concurrent execution limit |
