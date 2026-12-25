# Confluence

自动同步团队在 Confluence 中沉淀的项目文档、制度流程与操作手册，让 AI 问答始终基于最新资料。

## 能做什么
- 增量同步指定的 Confluence 空间与页面，文档更新后自动刷新，无需手工导入导出。
- AI 回答制度或项目问题时直接引用对应页面出处，方便人工核对。
- 支持 Confluence Cloud 与企业自建 Data Center 版本。

## 怎么启用与配置
1. 在 Atlassian 账号或企业 Confluence 中生成只读 `API Token`。
2. 在 FDBase 后台「设置 → 应用商店」启用「Confluence」，填写站点地址、账号与 Token。
3. 选择需要同步的空间即可自动开始同步。

## 权限与联网说明
- **联网范围**：仅连接 Atlassian 官方域名 `*.atlassian.net`、`api.atlassian.com`。
- **数据安全**：默认只读同步，不修改原 Confluence 页面，密钥本地加密保存。
