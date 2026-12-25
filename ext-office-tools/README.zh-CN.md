# Office 文档工具集

专为 FDBase AI Agent 打造的纯离线（`egressDomains: []`）、100% 宽松许可（Apache-2.0 / BSD-3-Clause）双向 Office 与 PDF 转换引擎。支持 90/10 入站保真分诊、Word/PPT 企业母版注入、基于 `excelize/v2` 的 Excel 模板渲染与 `fdb.docir/v2` 工作簿 IR 抽取，以及安全沙盒化的 Typst 出版级 PDF 渲染桥接，全程内置 Zip-Bomb、Zip-Slip、XXE 与 Typst 注入防护。

## 工具清单

| 工具名 | 风险等级 | 权限 | 说明 |
| --- | --- | --- | --- |
| `office.inspect_template` | `L0` | 只读 | 解析 `.docx` / `.xlsx` / `.pptx` 中所有 `{{var}}`、`{{#rows}}...{{/rows}}`、`{{#if flag}}` 与 `{{{slot}}}` 占位符，自动合并被 Word/PPT 拆散的 XML 文本节点。 |
| `office.inspect_fidelity` | `L0` | 只读 | 90/10 入站分诊探针：确定性扫描 VBA 宏、数字签章、ActiveX/OLE 嵌入、SmartArt/DrawingML 复杂度、合并单元格密度与公式密度，输出 `FidelityReport`（`wash_and_live` 或 `wopi_fallback`）。同时暴露 Wire HTTP `POST /inspect-fidelity`。 |
| `office.fill_docx_template` | `L1` | 写操作 | 套打 `.docx` 正文、页眉与页脚，支持明细表行循环复制、条件块（`{{#if flag}}...{{/if}}`）以及继承母版 `styles.xml` 的结构化标题/段落/列表/Callout 块注入。 |
| `office.render_xlsx_report` | `L1` | 写操作 | 底层全面升级为 `github.com/xuri/excelize/v2`（BSD-3-Clause），支持从零生成或基于企业 `.xlsx` 母版填充（保留母版样式/列宽/表头），写入强类型值、数字格式、原生公式、合并单元格与多工作表。 |
| `office.extract_workbook_ir` | `L0` | 只读 | 将 `.xlsx` 提取为与 `fdb.docir/v2` 对齐的 `Workbook` JSON 结构（含 Sheet 名、冻结窗格、合并区域、列宽与类型推断、强类型单元格值、公式原文、缓存值与数字格式）。 |
| `office.build_pptx` | `L1` | 写操作 | 纯离线从零生成 16:9 标准 `.pptx` 演示文稿，包含封面页、多页要点内容页与演讲者备注。 |
| `office.fill_pptx_template` | `L1` | 写操作 | 基于现有企业 `.pptx` 母版模板进行占位符替换（跨拆散 `<a:r><a:t>` 合并），并支持追加复用了母版主题与 `slideLayout` 的语义卡片幻灯片（`content`/`cover`/`section`/`two_col`/`metric_strip`/`quote`）。 |
| `office.render_pdf_typst` | `L1` | 写操作 | 将 Markdown 或 `fdb.docir/v2` Document IR 确定性转译为安全 `.typ` 排版源码（含企业页眉页脚、标题层级、表格、代码块、Callout，严防 `#read`/`#image` 任意文件读取）；环境含 `typst` CLI 时在隔离 `--root` 临时目录编译返回 PDF，未装时优雅返回 `typst_available: false` 与安全 `.typ` 源码及安装指引。 |
| `office.render_preset_doc` | `L1` | 写操作 | 内置 4 套企业母版预设引擎（`corp_standard` 企业规范文档、`gov_redhead` 红头公文规范、`bid_proposal` 政企投标书、`financial_brief` 季度经营财报简报），一键输出安全 Typst `.typ` 源码与标准 `.docx` 母版。 |
| `office.watermark_pdf` | `L1` | 写操作 | 纯 Go（`CGO_ENABLED=0`、零 AGPL/PyMuPDF）ISO 32000 增量更新：不破坏原始 PDF 字节，写入确定性 `/FDBaseWatermark` 隐式盲水印指纹（HMAC-SHA256/SHA-256）及可选可见斜向文字水印，并支持 `action="extract"` 盲水印提取验真。 |
| `office.sign_document` | `L1` | 写操作 | 基于纯 Go `crypto/ed25519` + SHA-256 的文档防篡改签章（支持 `.pdf`/`.docx`/`.xlsx`/`.pptx`），输出独立可验证的 `.fdbseal.json` 凭证，并支持向 PDF 嵌入确定性增量 `/FDBaseSeal` 元数据。 |
| `office.verify_document` | `L0` | 只读 | 独立验真 `.fdbseal.json` 凭证或 PDF 内嵌 `/FDBaseSeal` 签章（篡改任意 1 字节即验真失败），同时自动提取并核验 PDF 隐式盲水印指纹。 |

## Wire HTTP 路由

除标准 AI Agent 工具外，插件通过 Wire v2 HTTP 路由（`/api/v1/ext/routes/ext-office-tools/*`）暴露以下接口：
- `GET /healthz`：就绪状态与 Typst CLI 可用性检查；
- `POST /inspect-fidelity`：90/10 入站分诊探针；
- `POST /extract-workbook-ir`：`fdb.docir/v2` 工作簿 IR 提取；
- `POST /render-pdf-typst`：Typst 安全转译与 PDF 渲染；
- `POST /render-preset-doc`：4 套企业公文/标书/财报母版生成（`.typ` + `.docx`）；
- `POST /watermark-pdf`：ISO 32000 PDF 可见水印与隐式盲水印写入/提取；
- `POST /sign-document`：Ed25519 + SHA-256 防篡改签章；
- `POST /verify-document`：独立文档签章验真与盲水印核验。

## 双模式数据面（VFS 流式 & Base64 直传）

- **FDBase VFS 流式模式（生产推荐）**：传入 `vfs_stream_url` 流式读取空间模板/原件，传入 `vfs_output_url`（可选 `expected_sha256` 附带 `X-Expected-SHA256` 乐观锁头）直接 `PUT` 写回空间文件，避免大文件占满 Agent 上下文。
- **Base64 直传模式**：直接传入 `content_base64`（或 `template_base64`）并在结果中返回 `content_base64` 与 `sha256`。

## 安全与开源合规

- **纯离线零外网（`egressDomains: []`）**：绝不访问任何外网域名；可选 Typst CLI 通过无 shell `exec.CommandContext` + `--root <隔离临时目录>` + 超时控制 + 脱敏环境变量运行。
- **纵深防护**：`SafeZipArchive`（防 Zip-Bomb 条目数/体积/压缩比上限与 Zip-Slip 路径穿越）、严格 XML 1.0 转义与 `<!DOCTYPE`/`<!ENTITY` XXE 拦截、Typst 静态安全审计严禁 `#read`/`#image`/`#include`/`#import`/`#plugin`/`#eval`。
- **100% 宽松许可**：插件代码为 **Apache-2.0**，`github.com/xuri/excelize/v2` 为 **BSD-3-Clause**，可选 Typst CLI 为 **Apache-2.0**，零 GPL/AGPL/商业授权依赖。
