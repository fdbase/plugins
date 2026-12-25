# 腾讯会议导入插件（`ext-tencent-meeting`）

FDBase 官方外置 Sidecar 插件（`fdbase.ext/v2`，Apache-2.0），通过多条合规正向通道将腾讯会议逐字稿、AI 智能纪要、章节、待办与录制内容统一导入 FDBase Space 知识库与内置会议中心。

## 核心能力

- **五正零灰采集体系（零 Cookie 爬虫 / 零入会 Bot）**：
  1. **商业 / 企业版 OpenAPI + Webhook**：严格遵循官方 Go SDK 签名规范（HMAC-SHA256 Hex 后 Base64 + `X-TC-Registered: 1`），原生支持 **FDBase 统一 Webhook 网关**（`GET/POST /api/v1/webhooks/connectors/{token}` → Wire v2 `connector.ingest_webhook`，免 Nginx 反代）与独立 Webhook 端口（`:8091/webhook/wemeet`），覆盖 `GET` 校验纯文本回包、`POST` AES-256-CBC 解密、精确返回 `successfully received callback`、`trace_id` 幂等去重与 `<= 30` 天窗口补偿同步。
  2. **官方 `tmeet` CLI（OAuth2 + WSS 事件总线）**：基于 `tmeet event consume` 与 `tmeet record content --action minutes`（规避摘要 100 字截断），内置 `500246` 配额熔断器，严禁个人免费版轮询。
  3. **浏览器伴侣（Chrome MV3 + 油猴 `.user.js`）**：被动拦截云录制 WebAPI + 虚拟滚动 DOM 兜底，零腾讯 Cookie 出境，支持「禁止下载」页面租户策略门禁。
  4. **多格式文件与音视频导入**：纯 Go 四态确定性解析 `.docx`（正文 + 待办表格）、4 种 `.txt` 逐字稿、`.srt`、`.vtt`、`.pdf`，并支持可选 `ffmpeg` 抽音瘦身（16 kHz 单声道 32 kbps Opus）与超长录音 VAD 切片规划。
  5. **端侧双轨兜底与无损升级**：三层确定性去重键（`record_file_id` > `sharing_id` > 时间窗模糊键）与低精到高精无损升级（`10 -> 20 -> 30 -> 40 -> 50`），永久保留用户手动笔记与 `fdb_meeting_id`。
- **FDBase 双落点写入**：
  - **知识库落点**：提供 `cap.kb.connector/v1` 增量连接器（`intersection` fail-closed ACL + 32 MiB 附件红线）及可选 Space VFS Markdown 镜像（自动激活 Living KB Gardener P1 与向量检索）。
  - **会议中心落点**：以毫秒级 `format="json"` 写入内置会议中心，原生采用 `source: "tencent_meeting"`（兼容旧版 FDBase 自动降级 `im_import`），严格强制 `consent_ack: true` 及 `enable_cross_meeting_voiceprint: false`。
- **内嵌 Tone UI v1.3 工作台（`/apps/ext-tencent-meeting`）**：严格沙箱 iframe（gzip `<= 35 KiB`），全链路 `MessageChannel` `api_proxy`，大文件自动按 2 MiB 分片上传。

## 安全与合规护栏

- 强制非特权 `UID 10002:10002` 与只读根文件系统兼容；使用独立 PostgreSQL 17 Schema `app_tencent_meeting`（未配置 `FDBASE_PLUGIN_DATABASE_URL` 时自动降级内存/原子 JSON 存储）。
- 所有凭据字段均声明 `x-secret: true` 交由 L1 Vault 保管，数据库零明文密钥，日志与错误输出全链路脱敏。
- 出网 HTTP 强制 `SafeDialContext` 二次防 SSRF（阻断回环、RFC1918、`169.254.169.254`、`::1` 及跨白名单 30x 跳转）。
- 外部会议逐字稿经不可信文本清理与 `untrusted_meeting_transcript` 围栏隔离，防范 Prompt Injection。

## 快速开始

### 本机 / 裸机热装（Tier 2 `.fdbpkg`）

```bash
bash scripts/package-tier2.sh \
  --plugins ext-tencent-meeting \
  --targets linux/amd64,linux/arm64,darwin/arm64 \
  --version 0.2.0
```

### Docker 生产部署（Tier 3 Sidecar）

使用仓库 `Dockerfile` 构建 `ext-tencent-meeting` 目标（含静态 `ffmpeg`，`UID 10002`）或极简 `runtime-plugin` 目标，并配置 `FDBASE_WIRE_URL`、`FDBASE_PLUGIN_TOKEN`、`FDBASE_PLUGIN_DATABASE_URL`（可选）、`FDBASE_API_BASE_URL` 以及企业版 Webhook 监听地址 `WEMEET_WEBHOOK_ADDR`（如 `0.0.0.0:8091`）。
