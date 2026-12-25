# 飞书多维表格

零停机接入飞书与 Lark 多维表格：先用「影子只读投影」1 分钟起跑，按需开启「HITL 审批受控双向写回」，业务成熟后随时一键转为 FDBase 原生 PostgreSQL 表，彻底拿回数据主权。

## 能做什么
- **自动 Schema 发现（兼容知识库链接）**：直接粘贴飞书多维表格链接（`/base/{app_token}`）或知识库节点链接（`/wiki/{node_token}`），自动解析字段类型、单/多选选项与配色、跨表关联与只读系统列。
- **增量同步与实时事件防回环**：结合 `records/search` 水位线增量分页（500 条/页）、`drive.file.bitable_record_changed_v1` 实时变更事件与 `records/batch_get`（100 条/批），内置 30 秒 Hash 回环抑制缓存杜绝双向死循环。
- **20+ 全量字段双向转换与附件受控转存**：完整支持文本/数字/货币/单多选/日期/人员（`union_id`）/超链接/关联/地理/群组与公式系统列；写回前强制剥离只读列（`19`/`20`/`1001`–`1005`）；附件经 `drive/v1/medias/{file_token}/download` 限并发与配额流式转存，绝不直存 2 小时过期的 `tmp_url`。
- **HITL 审批写回与精准限流**：强制校验非空 `approval_id` 与幂等 `request_id`，写回前校验 `source_checksum` 防止覆盖最新人工编辑，支持两阶段 `upload_all` 附件上传与 500 条/批合并写回，内置 15/8 QPS 双令牌桶及 429/`99991400` 精准退避。

## 怎么启用与配置
1. 在飞书或 Lark 开放平台创建企业自建应用，开通最小只读权限 `bitable:app:readonly`、`drive:drive:readonly`、`contact:user.id:readonly`（如需开启写回，追加 `bitable:app` 与 `drive:drive`），获取 `App ID` 与 `App Secret`。
2. 在 FDBase 后台「设置 → 应用商店」启用「飞书多维表格」，将凭据加密保存至 L1 Vault。
3. 粘贴飞书多维表格或知识库链接，执行自动 Schema 发现并启动增量投影同步。

## 权限与联网说明
- **联网范围**：严格锁死飞书与 Lark 官方域名 `open.feishu.cn`、`open.larksuite.com`，内置私网/元数据 SSRF 阻断、防 DNS 重绑定与禁止跨源重定向保护。
- **数据安全**：凭据由企业本地 L1 Vault 托管；任何外部写回均不可绕过 HITL 审批。
