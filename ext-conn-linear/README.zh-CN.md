# Linear

把 Linear 的议题、迭代周期（Cycle）和评论双向同步到 FDBase 统一工作项，并支持受审批治理的 GraphQL 写回。

## 能做什么
- 按 `updatedAt` 增量游标分页同步 Linear 议题，自动映射规范状态、优先级、负责人、迭代周期与完整血缘字段。
- 实时接收 Linear Webhook（`Issue` 与 `Comment`），严格校验 `Linear-Signature` 签名与 `webhookTimestamp` 防重放窗口，并自动识别 Origin Tag 防回环。
- 支持受 FDBase 审批治理的写回操作：新建议题、更新议题、发表评论以及调整所属迭代周期。

## 怎么启用与配置
1. 在 Linear「Settings → API」创建 Personal API Key（或配置 OAuth 2.0 令牌）。
2. 在 Linear 创建 Webhook 指向 FDBase 连接器 Webhook 地址，并复制 Webhook Signing Secret。
3. 在 FDBase 后台「设置 → 应用商店」启用「Linear」，填入加密保存的 API Key 与 Webhook Secret（可选按 `team_id` 或 `team_key` 过滤团队）。

## 权限与联网说明
- **联网范围**：仅通过 HTTPS（TLS 1.2+）连接 Linear 官方接口 `api.linear.app`。
- **数据安全**：API Key 与 Webhook Secret 全部由 FDBase Vault 加密管理且零明文日志，高危写回走人工审批闭环。
