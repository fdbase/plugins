# 企业邮箱（`channel-email`）

FDBase 官方进程外企业邮箱通道与合规线程外发插件（Sidecar，ADR-0014）。

## 能做什么
- 支持 Gmail、Microsoft 365 及通用企业邮局的 RFC 7628 SASL `XOAUTH2` 鉴权（自动 `refresh_token` 刷新与缓存）以及 TLS 应用密码鉴权。
- **受控线程回复外发（`channel_email.send_reply` 与 Ontology `send_threaded_reply`）**：
  - 完整支持多收件人 `to_emails` / `cc_emails`、标准 `In-Reply-To` 与完整 `References` 线程链（内置环检测与超长截断）、`X-FDBase-Outbound-ID` 防回环头，以及受控 CAS/VFS 附件流式拉取与 SHA-256 校验（绝不传 Base64）。
  - 强校验 L1 审批终态 `approval_id` 与 `approved_payload_hash`（防审批后二次篡改），并校验收件人白名单（新增外部收件人未显式二次确认时硬拒绝）。
  - 内置按线程与按收件人双维度出站防循环频控熔断器（默认 10 分钟内最多 5 封）与 `outbound_id` 幂等防重。
  - 外发成功后发射精简 CloudEvents v1.0 事件 `ext.channel-email.message.sent`（`<= 2 KiB`）供 `ext-mail-archive` 毫秒级预写归档合拢。
- **审批卡片与去重解耦开关**：
  - 支持发送带 HMAC 签名 PWA 链接的审批邮件卡片，识别 `/批准`、`/驳回`、`/approve`、`/reject` 回复口令。
  - 支持配置 `disable_imap_polling: true` 关闭独立 IMAP 轮询，改为消费 `ext.ext-mail-archive.approval_command.detected` 事件，避免与 `ext-mail-archive` 产生双重 IMAP 连接与邮局限流。

## 怎么启用与配置
1. 选择 `provider_preset`（`gmail`、`microsoft365` 或 `generic`），配置 OAuth2 凭据或应用密码。
2. 在 FDBase 后台「设置 → 应用商店」启用「企业邮箱」并填写配置。
3. 配置 `host_api_base_url` 用于 L1 审批终态核验与受控附件流式拉取；若已启用 `ext-mail-archive`，推荐开启 `disable_imap_polling: true`。
4. 如需在审批邮件中附带一键签名审批链接，配置 `pwa_base_url` 与 `pwa_sign_secret`。

## 权限与联网说明
- **联网范围**：强制 TLS >= 1.2、OAuth2/邮局域名白名单、SSRF 防护，以及附件流式拉取的同源受控路径前缀校验。
- **数据安全**：密码、OAuth2 密钥、刷新令牌与签名密钥均标记 `x-secret: true` 由 L1 Vault 加密托管，内置邮件头 CRLF 注入防护与错误脱敏。
