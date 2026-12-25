# Discord

将 FDBase 接入 Discord 服务器，方便分布式与海外团队在频道里随时查数据、收提醒、点按钮审批。

## 能做什么
- 在 Discord 频道或私信里直接提问，获取带数据来源的回答。
- 关键业务变更自动发送带操作按钮的审批消息，管理员可直接同意或退回。
- 频道回答自动匹配成员共同权限，防止私密资料串味。

## 怎么启用与配置
1. 在 Discord Developer Portal 创建应用并开启 Bot，获取 `Bot Token` 与 `Public Key`。
2. 在 FDBase 后台「设置 → 应用商店」启用「Discord」并填入凭据。
3. 邀请 Bot 进入指定服务器频道即可使用。

## 权限与联网说明
- **联网范围**：仅连接 Discord 官方接口 `discord.com`、`gateway.discord.gg`、`cdn.discordapp.com`。
- **数据安全**：Token 加密托管在本地服务器，绝不明文暴露。
