# 飞书项目

打通飞书项目（Meego）的需求、缺陷与任务工作项，在 FDBase 内实现增量物化同步、实时事件接入与带工作流节点守卫的双向写回。

## 能做什么
- 自动换取并内存缓存短期 `plugin_token`（过期前自动刷新，绝不落盘）。
- 基于增量游标拉取飞书项目工作项，保留不可变 `work_item_id` 与完整五血缘，完成状态/优先级/身份与自定义字段双向映射。
- 校验飞书项目 Webhook 签名与防重放时间窗，识别 Origin Tag 防止回环；写回支持新建、更新、节点流转与评论，节点流转前先查询工作流允许流转并硬拒非法跳转。

## 怎么启用与配置
1. 在飞书项目开放平台创建插件并获取 `Plugin ID`、`Plugin Secret` 与目标空间的 `project_key`。
2. 在 FDBase 后台「设置 → 应用商店」启用「飞书项目」，填写插件凭据、操作人 `user_key` 与可选的 Webhook 密钥。
3. 配置需要同步的工作项类型（如需求、缺陷、任务），保存后即可自动同步。

## 权限与联网说明
- **联网范围**：仅通过 HTTPS TLS 连接 `project.feishu.cn`、`open.feishu.cn` 与 `open.larksuite.com`，并内置严格 SSRF 防护。
- **数据安全**：`plugin_secret`、`webhook_encrypt_key` 与 `webhook_verification_token` 均标为 `x-secret: true` 由 L1 Vault 加密托管；换取的 `plugin_token` 仅存内存、全程脱敏、绝不落盘或写入日志。
