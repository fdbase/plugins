# 飞书云盘连接器（`ext-conn-feishu-drive`）

企业级云盘连接器（`cap.kb.connector/v1`），将飞书 / Lark 云空间的文件夹与文件增量同步到 FDBase，并镜像文档权限。与 `ext-conn-feishu-docs`（知识库与文档）互补。

## 能做什么
- 通过飞书 `tenant_access_token`（或可选 OAuth2 `user_access_token`）鉴权，内置令牌缓存与过期自动刷新。
- 通过 `/open-apis/drive/v1/files` 广度优先遍历目录树，使用可恢复的不透明游标（文件夹队列、分页令牌与修改时间水位线），每轮仅输出上一轮之后修改的文件并保留目录路径。
- 以零 Base64 `AttachmentRef` 流式拉取二进制文件（`/open-apis/drive/v1/files/{token}/download`），内联 `docx` 文本，并将 `/open-apis/drive/v1/permissions/{token}/members` 的成员镜像为 FDBase ACL 主体。

## 怎么启用与配置
1. 在飞书开放平台创建企业自建应用，开通云空间只读权限（`drive:drive:readonly`），并将应用添加为目标文件夹的协作者。
2. 在 FDBase 后台「设置 → 应用商店」启用「飞书云盘」并填写 `app_id` 与 `app_secret`。
3. 可选配置 `root_folder_id` 限定同步目录，并保持开启 `sync_acl` 镜像源权限。

## 权限与联网说明
- **联网范围**：仅连接 `open.feishu.cn` 与 `open.larksuite.com`，内置 SSRF 与重定向拦截。
- **数据安全**：只读同步；`app_secret` 与 `user_access_token` 均标记 `x-secret: true` 由 L1 Vault 加密托管，所有日志与报错自动脱敏。
