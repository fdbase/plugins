# Notion

把团队沉淀在 Notion 里的页面、知识库和数据库高保真同步到 FDBase，同时内置离线 Notion 导出 ZIP 安全导入工具，让零散笔记与数据库一键成为可查可算的业务资产。

## 能做什么
- **全块树高保真 API 同步**：递归渲染 Notion 页面为 `.fdbdoc.md`（CommonMark Directives），完整支持标题、正文、有序/无序列表、`to_do` 待办、`toggle`（`:::toggle`）、`callout`（`:::callout`）、GFM `table`/`table_row`、`column_list`/`column`（`:::columns`/`::::column`）、`quote`、`code`、行内与块级 `equation`（`$`/`$$`）、`divider`、`image`、`bookmark`/`embed`/`link_preview`、`child_database`（`:::embed`）及富文本样式。
- **Notion 离线导出 ZIP 导入（`notion.import_zip`）**：
  - 严格防护 Zip-Slip（拒 `..`/绝对路径）、Zip-Bomb（总解压字节与压缩比上限）与符号链接，并支持 Notion 大空间嵌套子 ZIP 解包。
  - 自动剥离目录与文件名末尾 32 位十六进制 ID，并确定性处理重名消歧。
  - 自动重写 `.md` 内 URL 编码（含中文路径）的相对互链与图片路径，同步产出反链映射清单（`backlinks`）。
  - 自动识别 Notion 导出的数据库 `.csv` 文件，推断列类型并关联同行子页目录，输出结构化 `table_imports[]` 供一键入库 `ext-tables`。
- 仅同步你明确授权给集成的页面，绝不越界读取其他私人笔记。

## 怎么启用与配置
1. 在 Notion Integrations 页面创建一个内部集成，获取 `Internal Integration Secret`。
2. 在 Notion 里把需要同步的页面或数据库分享给该集成。
3. 在 FDBase 后台「设置 → 应用商店」启用「Notion」并填入密钥即可；离线迁移可直接调用 `notion.import_zip` 工具。

## 权限与联网说明
- **联网范围**：仅连接 Notion 官方接口 `api.notion.com` 与附件域 `prod-files-secure.s3.us-west-2.amazonaws.com`（内置 SSRF 与域名白名单护栏）；`notion.import_zip` 全程纯离线执行。
- **数据安全**：只读取显式分享的页面，密钥加密保存在你自己的服务器中。
