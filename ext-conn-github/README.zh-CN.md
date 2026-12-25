# GitHub Issues 与项目

把 GitHub Issues 与 Projects v2 双向同步到 FDBase 统一工作项，让研发进度、评论讨论和审批流保持实时一致。

## 能做什么
- 按增量游标同步 GitHub Issues，自动映射规范状态、优先级、负责人与完整血缘信息。
- 实时接收 GitHub Webhook（`issues` 与 `issue_comment`），严格校验 `X-Hub-Signature-256` 签名并自动防回环。
- 支持受 FDBase 审批治理的双向写回：新建 Issue、更新状态/标签/指派人/里程碑、追加评论以及更新 Projects v2 字段。

## 怎么启用与配置
1. 在 GitHub 生成 Fine-grained PAT（或 GitHub App 安装令牌），授予目标仓库的 **Issues（读写）** 与可选 **Projects（读写）** 权限。
2. 在 GitHub 仓库或组织设置中创建 Webhook，指向 FDBase 连接器 Webhook 地址并配置强随机密钥。
3. 在 FDBase 后台「设置 → 应用商店」启用「GitHub Issues 与项目」，填入仓库 `owner`/`repo` 以及加密保存的 Token 和 Webhook Secret。
4. *（GitHub Enterprise 私有化说明）* 如使用自建 GHE，请填写 HTTPS 格式的 `ghe_base_url`，并在部署侧出网白名单中显式放行该精确域名。

## 权限与联网说明
- **联网范围**：默认仅连接 GitHub 官方接口 `api.github.com`（GHE 仅允许管理员显式登记的精确 HTTPS 域名）。
- **数据安全**：Token 与 Webhook Secret 由 FDBase Vault 加密保管、全链路零明文日志，高危写回必须经过人工审批。
