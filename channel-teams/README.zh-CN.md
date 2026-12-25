# Microsoft Teams

将 FDBase 接入 Microsoft Teams，适合使用 Microsoft 365 办公的企业团队在沟通与会议间隙直接处理业务。

## 能做什么
- 在 Teams 聊天和频道中随时查找客户、订单与内部制度文档。
- 重要审批自动以交互卡片推送给负责人，一键拍板并同步更新业务表。
- 严格遵循企业岗位权限，敏感字段自动隐藏。

## 怎么启用与配置
1. 在 Azure / Teams 开发者中心注册机器人，获取 `App ID` 与 `App Password`。
2. 在 FDBase 后台「设置 → 应用商店」启用「Microsoft Teams」并填入凭据。
3. 在 Teams 中添加该应用即可开始使用。

## 权限与联网说明
- **联网范围**：仅连接微软官方接口 `login.microsoftonline.com`、`smba.trafficmanager.net`、`api.botframework.com`。
- **数据安全**：密钥加密保存在企业私有服务器，不经过第三方中转。
