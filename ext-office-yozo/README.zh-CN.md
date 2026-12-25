# 永中 DCS 文档预览适配器（`ext-office-yozo`）

基于 Apache-2.0 协议的轻量级薄适配器，将 FDBase 文档空间对接至企业自备的 **永中 DCS 文档转换服务**，支持 Office、OFD、UOF（标文通）与 PDF 的高清在线预览与动态水印。

> **零商业二进制捆绑**：本插件仅调用客户自备的永中 DCS REST 转换接口，不包含任何商业转换引擎。

## 能做什么
- 注册 `space.previewTab` 只读 iframe 预览槽位，覆盖 `.docx/.doc/.xlsx/.xls/.pptx/.ppt/.ofd/.uof/.pdf`，全端支持 Web、桌面端与移动端。
- 通过 `io.Pipe` 流式读取 FDBase `vfs-stream` 并直接上传至永中 DCS，避免大文件整包驻留内存。
- 支持高清 HTML（`html_hd`）、PDF（`pdf`）与标准 HTML（`html_standard`）预览模式，支持动态水印（`watermark_enabled` / `watermark_text`，支持 `{user}` 占位符）。
- 基于文件 `SHA-256` 与转换参数自动缓存预览结果 URL，命中缓存即刻打开。
- 内置 SSRF / 域名安全校验与全链路密钥脱敏。
- 提供 `office.yozo_preview` 与 `office.yozo_status` 工具。

## 怎么启用与配置
1. 准备企业内网或专有云部署的永中 DCS 服务地址（`dcs_endpoint`）与访问密钥（`api_key`）。
2. 在 FDBase 后台「设置 → 应用商店」启用「永中 DCS 文档预览」，填入服务地址、密钥、转换模式及水印配置即可使用。

## 权限与安全说明
- 严格只读（`vfs:read`），绝不修改原始文档。
- `api_key` 标记为 `x-secret: true`，由 FDBase L1 密钥库加密托管，日志与报错全量脱敏。
- 对 `dcs_endpoint` 与转换返回的预览地址均执行 SSRF、协议与域名合法性检查。
