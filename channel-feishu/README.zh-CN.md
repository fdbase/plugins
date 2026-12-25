# 飞书 / Lark（`channel-feishu`）

FDBase 官方进程外飞书 / Lark 机器人通道插件（Sidecar）。

## 能做什么
- 通过飞书开放平台 `tenant_access_token` 鉴权，内置线程安全缓存与过期自动刷新重试。
- 支持通过 `/open-apis/im/v1/messages` 发送纯文本、富文本（`post`）与交互式卡片 2.0（`interactive`），并支持 `PATCH /open-apis/im/v1/messages/{message_id}` 原地更新审批卡片状态。
- 完整支持飞书事件回调 `X-Lark-Signature` 常量时间 SHA256 验签、可选 AES-256-CBC 密文解密、`url_verification` 握手与 `<= 32B` 审批回调令牌校验。

## 怎么启用与配置
1. 在飞书开放平台创建企业自建应用，获取 `App ID`、`App Secret`、`Verification Token` 与 `Encrypt Key`。
2. 在 FDBase 后台「设置 → 应用商店」启用「飞书」并填写凭据。
3. 在飞书应用后台将事件订阅与卡片回调地址配置为 FDBase 回调网关地址。

## 权限与联网说明
- **联网范围**：仅连接 `open.feishu.cn` 与 `open.larksuite.com`。
- **数据安全**：`app_secret`、`verification_token`、`encrypt_key` 均标记 `x-secret: true` 由 L1 Vault 加密托管，所有日志与报错自动脱敏。
