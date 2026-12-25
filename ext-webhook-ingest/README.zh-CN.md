# 通用语音 Webhook 与 Omi 硬件接入 (`ext-webhook-ingest`)

本插件是遵循 **ADR-0011 Step 2** 的 100% 纯软件 FDBase `ext/wire` v2 Sidecar 插件（Apache-2.0，零硬件固件代码）：
- 提供标准化入站 HTTP Webhook 接收器，原生适配 **Omi 开源蓝牙设备/App** 及各类第三方录音 App / 录音笔中转桥接；
- 内置 **Tier 1 Ed25519 纯 JSON 声明式设备说明卡**（`devices/omi-ble-v1.json`）及纯 Go `crypto/ed25519` 规范化 JSON 签名与验签库（仓内严禁包含任何真实私钥）；
- 将标准化会话、音频/文本分段、64 位十六进制 `sha256` 与纯 Go `env32:v1` 32 桶能量包络指纹投递至 FDBase Step 2 会议控制面（`POST /api/v1/meetings/capture-sessions`、`.../segments`、`.../finalize`）。

## 入站 Webhook 端点

| 方法与路径 | 用途 | 载荷上限 |
| :--- | :--- | :--- |
| `POST /webhooks/omi/memory` | 接收 Omi 记忆/会话 Webhook（`transcript_segments` / `segments`、`structured`），按 `source_type: "omi_ble"` 投递并完成会话 | `<= 4 MiB` |
| `POST /webhooks/omi/transcript` | 接收 Omi 实时转录分段（`session_id`、`segments[]`、可选 `finalize`），按 `source_type: "omi_ble"` 增量投递 | `<= 4 MiB` |
| `POST /webhooks/generic/audio` | 接收通用 multipart 或二进制音频（`WAV`/`FLAC`/`OGG`/`MP3`/`M4A`），校验魔数、计算 `sha256` 与 `env32:v1`（WAV/PCM） | `<= 256 MiB` |
| `POST /webhooks/generic/transcript` | 接收通用第三方录音 App / 自定义中转 JSON 分段，按 `source_type: "webhook"` 投递 | `<= 4 MiB` |
| `GET /healthz`、`GET /health` | 健康检查与脱敏运行统计 | — |

## 安全与防滥用护栏

1. **默认 Fail-Closed 鉴权**：开启 `require_auth=true` 时，必须通过恒定时间 HMAC-SHA256 验签（`X-FDBase-Signature` / `X-Omi-Signature`，使用 `hmac.Equal` 校验 `<timestamp>.<body>` 并强制 `X-FDBase-Timestamp` `±300s` 防重放窗口）或已配置的 Bearer Token。所有密钥仅通过 FDBase L1 Vault 环境变量注入，日志与报错零明文泄露。
2. **幂等去重缓存**：基于 `delivery_id` 与载荷 `sha256` 的有界 FIFO 幂等缓存，拦截重复推送。
3. **音频魔数校验**：仅放行真实字节头匹配的 `WAV`/`FLAC`/`OGG`/`MP3`/`M4A`，拒绝伪造 `Content-Type` 的非音频文件（返回 `415`）。
4. **SSRF 防护**：拦截非 `http(s)` 协议、云元数据地址（`169.254.169.254`、`100.100.100.200`、`fd00:ec2::254`、`metadata.google.internal`）、未授权内网/回环回源及 DNS Rebinding。

## `ext/wire` v2 标准工具

- `webhook_ingest.status`：查询插件状态、监听地址、脱敏安全配置、设备卡数量与投递统计。
- `webhook_ingest.list_device_cards`：列出内置与外部加载的 Tier 1 纯 JSON 设备说明卡。
- `webhook_ingest.verify_device_card`：校验设备卡 Schema、计算规范化 JSON 摘要并验证 Ed25519 签名。
- `webhook_ingest.ingest_test_payload`：通过 Wire 工具测试 Omi / 通用文本 / WAV 载荷解析、`env32:v1` 指纹计算及可选实时投递。

## 开源许可

Apache License 2.0（纯软件实现，零硬件固件代码）。
