# WPS 文档中台适配器（`ext-office-wps`）

基于 Apache-2.0 协议的轻量级薄回调适配器，将 FDBase 文档空间对接至企业自备的 **WPS 文档中台（WebOffice）**，实现 Office、PDF 与 OFD 公文格式的在线预览与多人协同编辑。

> **零商业二进制捆绑**：本插件仅包含开源协议适配代码，不含任何 WPS 商业引擎；客户需自行部署并获得 WPS 文档中台授权。

## 能做什么
- 注册 `space.previewTab` iframe 预览槽位，覆盖 `.docx/.doc/.xlsx/.xls/.pptx/.ppt/.pdf/.ofd`，支持 Web 与桌面端，移动端自动展示降级卡片。
- 完整实现 WPS 文档中台 v3 回调接口：文件元信息 `/v3/3rd/files/{file_id}`、短期下载流 `/download`、读写/打印/导出权限 `/permission`、保存回写 `/upload` 及用户信息 `/v3/3rd/users`。
- 所有回调接口强制双重校验：`X-Weboffice-Token` 签名令牌与 `WPS-4` HMAC-SHA256 请求签名。
- 默认只读预览（`allow_edit: false`）；开启编辑后，仅可写令牌允许通过 `/upload` 转发回写至 FDBase `vfs-stream`，并携带 `X-Expected-SHA256` 乐观锁防止覆盖冲突。
- 提供 `office.wps_session` 与 `office.wps_status` 工具。

## 怎么启用与配置
1. 在企业自建的 WPS 文档中台控制台创建应用，获取 `app_id` 与 `app_secret`。
2. 在 WPS 文档中台配置回调域名指向本插件的回调服务地址（`callback_base_url`）。
3. 在 FDBase 后台「设置 → 应用商店」启用「WPS 文档中台」，填写 `wps_endpoint`、`app_id`、`app_secret` 与 `callback_base_url`，按需开启 `allow_edit` 与 `watermark_enabled`。

## 权限与安全说明
- `app_secret` 标记为 `x-secret: true`，仅加密存储在 FDBase L1 密钥库中，日志与报错全量脱敏。
- 文件下载通过短期签名票据流式代理，不向浏览器或外部引擎暴露 FDBase 内部插件密钥。
- 保存回写接口严格校验可写令牌与全局编辑开关，防止越权写入。
