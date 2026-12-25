# Google Drive 云盘连接器（`ext-conn-gdrive`）

企业级云盘与知识库连接器（`cap.kb.connector/v1`），将 Google Drive 与共享云端硬盘增量同步到 FDBase，保留目录树结构与原权限。

## 能做什么
- 支持 Google OAuth2 `refresh_token` 换取与 Google Cloud Service Account RS256 JWT 签发（可选域级委派 `delegated_subject`），内置令牌缓存与 401 自动刷新重试。
- 通过 `/drive/v3/changes/startPageToken` 与 `/drive/v3/changes` 实现游标增量变更拉取、删除墓碑同步，以及按父级目录链还原相对路径。
- 通过零 Base64 `AttachmentRef` 流式拉取二进制文件（`/drive/v3/files/{id}?alt=media`），支持 Google Docs/Sheets/Slides 导出与 `/drive/v3/files/{id}/permissions` 权限镜像。

## 怎么启用与配置
1. 在 Google Cloud Console 创建具备 `drive.readonly` 权限的 OAuth2 凭据或 Service Account 密钥。
2. 在 FDBase 后台「设置 → 应用商店」启用「Google Drive 云盘」并填写对应凭据。
3. 可选指定 `drive_id` 同步特定共享云端硬盘，并保持开启 `sync_acl` 镜像源权限。

## 权限与联网说明
- **联网范围**：仅允许访问 `www.googleapis.com`、`oauth2.googleapis.com`、`drive.google.com`，内置 SSRF 与重定向拦截。
- **数据安全**：只读同步；`client_secret`、`refresh_token`、`access_token`、`service_account_private_key` 均标记 `x-secret: true` 由 L1 Vault 加密托管，所有报错与日志自动脱敏。
