# 企业微信（`channel-wecom`）

FDBase 官方进程外企业微信通道插件（Sidecar）。

## 能做什么
- 通过企业微信 `/cgi-bin/gettoken` 获取并缓存 `access_token`，支持过期错误码（`40001`/`40014`/`42001`）自动刷新重试。
- 支持通过 `/cgi-bin/message/send` 推送 `text`、`markdown`、`textcard` 及交互式 `template_card`，并支持 `/cgi-bin/message/update_template_card` 原地更新审批卡片。
- 内置企业微信官方 `msg_signature` 常量时间 SHA1 验签与 AES-256-CBC（32 字节 PKCS#7 填充 + `corp_id` 严格比对）加解密，支持 GET `echostr` 回调校验及 POST XML/JSON 事件与审批按钮回传（强制 `<= 32B` 回调令牌）。

## 怎么启用与配置
1. 在企业微信管理后台创建自建应用，获取 `CorpID`、`AgentId`、`Secret` 以及接收消息回调的 `Token` 与 `EncodingAESKey`。
2. 在 FDBase 后台「设置 → 应用商店」启用「企业微信」并填写凭据。
3. 将企业微信应用的接收消息回调地址指向 FDBase 回调网关。

## 权限与联网说明
- **联网范围**：仅连接 `qyapi.weixin.qq.com`。
- **数据安全**：`secret`、`token`、`encoding_aes_key` 均标记 `x-secret: true` 由 L1 Vault 托管，所有日志与报错自动脱敏。
