# 企业邮箱（`channel-email`）

FDBase 官方进程外企业邮箱（SMTP/IMAP & XOAUTH2）通道插件（Sidecar）。

## 能做什么
- 支持 Gmail、Microsoft 365 及通用企业邮局的 RFC 7628 SASL `XOAUTH2` 鉴权（自动 `refresh_token` 刷新与缓存）以及 TLS 应用密码鉴权。
- 通过 IMAPS 轮询未读邮件（`UID SEARCH UNSEEN` + `UID FETCH BODY.PEEK[]`），解析 RFC 5322 与 MIME 多段邮件正文、附件及回复线程（`References` / `In-Reply-To`），并自动识别 `/批准`、`/驳回`、`/approve`、`/reject` 审批回复口令。
- 通过 TLS SMTP（`STARTTLS` 或隐式 TLS）发送支持线程关联的 `multipart/alternative` 回复及带 HMAC 签名 PWA 链接的审批邮件卡片。

## 怎么启用与配置
1. 选择 `provider_preset`（`gmail`、`microsoft365` 或 `generic`），配置 OAuth2 凭据或应用密码。
2. 在 FDBase 后台「设置 → 应用商店」启用「企业邮箱」并填写配置。
3. 如需在审批邮件中附带一键签名审批链接，配置 `pwa_base_url` 与 `pwa_sign_secret`。

## 权限与联网说明
- **联网范围**：强制 TLS >= 1.2 及 OAuth2/邮局域名白名单与 SSRF 防护。
- **数据安全**：密码、OAuth2 密钥、刷新令牌与签名密钥均标记 `x-secret: true` 由 L1 Vault 加密托管，内置邮件头 CRLF 注入防护与错误脱敏。
