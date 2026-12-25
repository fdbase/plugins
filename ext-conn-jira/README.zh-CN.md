# Jira 项目管理

打通 Jira Cloud、Jira Data Center 与 JSM 工单，在 FDBase 内实现统一看板聚合、实时变更同步与受审批保护的双向写回。

## 能做什么
- 基于 JQL `updated >=` 游标增量同步工单，以不可变 `issue.id` 作为稳定主键并保留 `ENG-42` 等可读编号与完整血缘。
- 通过 HMAC-SHA256 验签实时接收 Jira Webhook 变更与评论，并通过 Origin Tag 自动识别回声防止同步回环。
- 支持审批门禁下的双向写回（新建、更新、状态流转、工单关联、评论）；流转前自动探测合法目标状态与必填字段，绝不盲目覆盖。

## 怎么启用与配置
1. 在 Atlassian 账号中生成 `API Token`（或在自建 Jira Data Center 中生成个人访问令牌 PAT），如需实时同步可在 Jira Webhook 中配置共享密钥。
2. 在 FDBase 后台「设置 → 应用商店」启用「Jira 项目管理」，填写站点地址、部署模式、账号邮箱（Cloud）以及加密凭据。
3. 按需填写要同步的项目代号或附加 JQL 条件，保存后即可开始同步。

## 权限与联网说明
- **联网范围**：默认仅允许访问 `*.atlassian.net` 与 `api.atlassian.com`。若接入内网自建 Jira Data Center，需由管理员在 `FDBASE_NETSEC_ALLOW_PRIVATE_HOSTS` 中显式登记精确主机名且强制使用 HTTPS TLS，严禁全局关闭 SSRF 防护。
- **数据安全**：`api_token` 与 `webhook_secret` 均标为 `x-secret: true` 由 L1 Vault 加密保存，仅在单次调用内存态透传并全程脱敏，不落盘、不进日志。
