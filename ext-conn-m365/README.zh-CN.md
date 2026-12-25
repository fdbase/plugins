# Microsoft 365 企业云盘连接器（`ext-conn-m365`）

符合 `cap.kb.connector/v1` 协议的企业知识库连接器，通过 Microsoft Graph 增量同步 OneDrive 与 SharePoint 文档库至 FDBase，并完整镜像继承原有文档权限。

## 能做什么
- 使用 Microsoft Entra ID（Azure AD）OAuth2 Client Credentials 鉴权，内置令牌缓存与过期自动刷新。
- 基于 Microsoft Graph `/v1.0/drives/{drive-id}/root/delta` 实现增量游标同步，完整支持 `@odata.nextLink` 分页、`@odata.deltaLink` 游标持久化与删除感知。
- 采用零 Base64 `AttachmentRef` 流式引用拉取 Office、PDF 等附件内容，避免大文件内存膨胀。
- 自动拉取 `/items/{id}/permissions` 外部权限，将成员、邮箱、安全组与组织共享映射为 FDBase ACL 主体。

## 怎么启用与配置
1. 在 Microsoft Entra ID 门户注册企业应用，授予 `Files.Read.All` 与 `Sites.Read.All` 应用权限（完成管理员同意），创建并记录 `tenant_id`、`client_id` 与 `client_secret`。
2. 在 FDBase 后台「设置 → 应用商店」启用「Microsoft 365 企业云盘」，填入凭据以及目标 `drive_id`（或 `site_id`）。
3. 可按需设置 `root_path` 限定同步子目录，默认开启 `sync_acl` 镜像外部权限。

## 权限与联网说明
- **联网范围**：严格限定为 `graph.microsoft.com` 与 `login.microsoftonline.com`。
- **数据安全**：只读访问授权范围内的文档库；`client_secret` 与 OAuth 令牌由 FDBase L1 密钥库加密托管，日志与错误信息全量脱敏。
