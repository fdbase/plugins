# 本地语音转写与声纹引擎（`ext-local-asr`）

面向 FDBase 的隐私优先、纯离线本地语音转写、192 维 CAM++ 声纹分离、0.1 秒零 GPU 逐字稿重处理与词库自进化标准插件（`fdbase.asr/v1`，基于 `ext/wire` v2）。

`ext-local-asr` 是依附共享核心包 `local-asr`（`local_asr.service`）构建的极薄无状态 Python 适配壳，在同一套 RPC 契约下支持双形态部署：

- **形态 A — Mac / Mac mini Sidecar（Tier C，零常驻显存）**：常驻极轻量 wire 监听壳（`< 25 MB` 内存，零预加载模型），收到转写任务后按需拉起 Apple Silicon MLX `Qwen3-ASR-1.7B-8bit` + CoreML/ANE `senko`（`CAM++` 192d），结束后在 `finally` 中立即卸载模型归零显存（`idle_unload_sec=0`）。
- **形态 B — 企业 Linux GPU 容器（Tier D OCI）**：提供可插拔 PyTorch/vLLM `FireRedASR2S` / `Qwen3-ASR` + `3D-Speaker CAM++`（与 Mac 同构 `campp-192-v1` 192 维声纹空间）及可配 `idle_unload_sec` 闲置自动卸载，容器严格以非 root `USER 10002:10002`、`cap_drop: [ALL]` 与 `no-new-privileges:true` 运行。

## RPC 能力工具（`ext/wire` v2）

插件通过 `tool.list` 与 `tool.invoke`（兼容 `tool.call`）暴露 4 个只读（`L0`）能力工具，结果统一返回在 `ToolResult.data` 中：

| 工具名 | 风险等级 | 算力开销 | 说明 |
| --- | --- | --- | --- |
| `asr.transcribe` | `L0`（只读） | GPU / ANE | 校验 `audio_ticket_url` 仅限授权 FDBase 宿主 origin 后流式拉取 `/api/v1/ext/vfs-stream/{ticket}` 至 `0700` 临时文件，执行本地 ASR + 192d CAM++ 声纹匹配 + 动态 Top-24 热词与 `pypinyin` 纠偏，并在 `finally` 中立即删除临时音频。 |
| `asr.reprocess` | `L0`（只读） | 0 GPU（约 0.06s CPU） | 零模型加载、纯 CPU 重匹配 `speaker_centroids` 与最新多原型声纹库，应用人工 `speaker_overrides` 并重跑词库与同音纠偏，瞬间刷新全篇逐字稿。 |
| `asr.extract_voiceprint` | `L0`（只读） | ANE / GPU | 从授权 `audio_ticket_url` 流式截取指定片段（`start_sec`..`end_sec`），提取 L2 归一化 192 维 `embedding_192d`（`campp-192-v1`）、`quality_score` 与有效发言时长。 |
| `asr.evolve_diff` | `L0`（只读） | 0 GPU（< 0.05s CPU） | 对比原稿 `raw_text` 与人工校对稿 `edited_text`，挖掘同音/近音错词候选对推入租户待审词库队列。 |

## 形态 A：Mac / Mac mini 零常驻显存启动（Tier C Sidecar）

在 Apple Silicon 的 Python 3.12 虚拟环境中安装 `local-asr` 与 `ext-local-asr` 后启动：

```bash
# 1. 分别安装独立分发的 `local-asr` 核心引擎（源码或私有 wheel，未发布至 PyPI）
#    与 `ext-local-asr` wire v2 适配壳
pip install -e ./local-asr
pip install -e ./ext-local-asr

# （可选）无需安装 `local-asr` 即可运行纯协议/安全/Mock 单元测试：
pip install -e "./ext-local-asr[dev]" && pytest ext-local-asr/tests

# 2. 通过 Reverse WebSocket 启动零常驻显存 Sidecar
export FDBASE_PLUGIN_TOKEN="<Vault 签发的插件令牌>"
fdbase-ext-local-asr \
  --mode mac_sidecar \
  --transport reverse_ws \
  --endpoint ws://127.0.0.1:8080/api/v1/ext/wire/ws \
  --idle-unload-sec 0
```

如需改用 Streamable HTTP（`/api/v1/ext/wire/stream`）：

```bash
fdbase-ext-local-asr \
  --mode mac_sidecar \
  --transport streamable_http \
  --endpoint http://127.0.0.1:8080/api/v1/ext/wire/stream \
  --idle-unload-sec 0
```

按需开启本机环回 HTTP 探针（`/healthz`、`/health`、`/v1/models`、桌面端算力卸载 `/v1/asr/{transcribe,reprocess,extract_voiceprint,evolve_diff}` 与 OpenAI 兼容 `POST /v1/audio/transcriptions`）：

```bash
fdbase-ext-local-asr \
  --mode mac_sidecar \
  --enable-http-compat \
  --http-listen 127.0.0.1:18095
```

## 形态 B：Linux GPU 企业容器部署（Tier D OCI）

使用安全加固镜像（`USER 10002:10002`）与 `compose.local-asr-gpu.yml` 部署。
在容器内启用完整 GPU 推理时，请在镜像中额外安装 `local-asr` 核心包（源码或 wheel）、`pip install './ext-local-asr[gpu]'` 及对应 GPU 推理依赖（`fireredasr` / `vllm` / `torch` + `modelscope`）：

```bash
docker build -t ghcr.io/fdbase/ext-local-asr:0.9.0 ./ext-local-asr

# 生产环境建议按不可变 @sha256 摘要锁定镜像：
export FDBASE_EXT_LOCAL_ASR_IMAGE="ghcr.io/fdbase/ext-local-asr@sha256:<digest>"
export FDBASE_PLUGIN_TOKEN="<Vault 签发的插件令牌>"
export FDBASE_WIRE_ENDPOINT="ws://fdbase:8080/api/v1/ext/wire/ws"
export FDBASE_ALLOWED_HOST_ORIGINS="http://fdbase:8080"
docker compose -f ext-local-asr/compose.local-asr-gpu.yml up -d
```

支持的 Linux GPU 推理引擎（`FDBASE_ASR_LINUX_ENGINE`）：
- `firered_asr2s`：FireRedASR2S PyTorch 引擎
- `qwen3_asr_vllm`：vLLM 部署的 Qwen3-ASR-1.7B 引擎
- `qwen3_asr_pytorch`：原生 PyTorch Qwen3-ASR-1.7B 引擎

说话人分离默认采用 `3D-Speaker CAM++`（`campp-192-v1`），与 Mac 端 `senko` CoreML `CAM++` 保持 192 维同构声纹向量空间。

## 环境变量说明

| 变量名 | 默认值 | 说明 |
| --- | --- | --- |
| `FDBASE_WIRE_TRANSPORT` | `reverse_ws` | 传输协议：`reverse_ws` 或 `streamable_http`。 |
| `FDBASE_WIRE_ENDPOINT` | `ws://127.0.0.1:8080/api/v1/ext/wire/ws` | FDBase 控制面 `ext/wire` v2 接入地址。 |
| `FDBASE_PLUGIN_TOKEN` | *（空）* | 插件鉴权令牌（`X-FDBase-Plugin-Token` / `Authorization: Bearer`，`x-secret`）。 |
| `FDBASE_ALLOWED_HOST_ORIGINS` | *（自动从 endpoint 推导）* | 逗号分隔的已授权 FDBase 宿主 origin 白名单（防 SSRF）。 |
| `FDBASE_ASR_MODE` | `auto` | 部署形态：`auto`、`mac_sidecar` 或 `linux_gpu_oci`。 |
| `FDBASE_ASR_MODEL` | `Qwen3-ASR-1.7B-8bit` | ASR 模型标识。 |
| `FDBASE_ASR_LINUX_ENGINE` | `firered_asr2s` | Linux GPU 引擎：`firered_asr2s`、`qwen3_asr_vllm` 或 `qwen3_asr_pytorch`。 |
| `FDBASE_ASR_DIARIZER` | `auto` | 声纹分离引擎：`auto`、`senko_coreml` 或 `speaker3d_campp`。 |
| `FDBASE_ASR_IDLE_UNLOAD_SEC` | `0` | `0` 表示每次转写后立即卸载显存；`>0` 表示闲置 N 秒后自动卸载。 |
| `FDBASE_ASR_BATCH_SIZE` | `8` | 长度分桶批处理大小（`1..32`）。 |
| `FDBASE_ASR_MAX_AUDIO_BYTES` | `536870912` | 单次票据流式拉取音频体积上限（默认 512 MiB）。 |
| `FDBASE_ASR_ENABLE_HTTP_COMPAT` | `false` | 是否启用本机环回 `/healthz` 与 `/v1/audio/transcriptions`。 |
| `FDBASE_ASR_HTTP_LISTEN` | `127.0.0.1:18095` | 本机 HTTP 探针监听地址。 |
| `FDBASE_ASR_HTTP_API_TOKEN` | *（空）* | `/v1/audio/transcriptions` 可选 Bearer 令牌（`x-secret`）。 |

## 安全边界

- **严格 SSRF 防护**：`audio_ticket_url` 强制校验 scheme/host/port 命中 `allowed_host_origins` 白名单、路径前缀必须为 `/api/v1/ext/vfs-stream/`、禁止 `..` 路径穿越与 URL 内嵌凭据、拒绝云元数据/链路本地 IP，并彻底禁用 HTTP 重定向。
- **零拷贝流式拉取与 `0700` 临时文件清理**：音频以 64 KiB 分块流式写入 `0700` 私有目录中的 `0600` 临时文件，严格执行字节上限，无论正常结束或异常中断都在 `finally` 中立即物理删除，绝不留存敏感音频。
- **零宿主机越权与零外网出站**：清单声明 `egressDomains: []`、最小权限 `scopes: ["space:read"]`、全部凭据标注 `x-secret: true`，不读取 `.master.key` 或宿主机 `~/.config/local-asr/`；容器镜像以 `USER 10002:10002` + `cap_drop: [ALL]` + `no-new-privileges:true` 运行。
- **开源协议**：Apache-2.0。
