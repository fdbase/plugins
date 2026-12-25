# AI 声明式演示文稿（`ext-slides`）

面向 FDBase 的 AI 原生声明式卡片流演示文稿引擎（对齐 `fdb.docir/v2` `DeckPayload`）。支持可视化卡片流编辑与 `---` 分页 Markdown 源码双向同步、全屏演讲放映模式、纯 Go 可编辑 `.pptx` 导出，以及移动端零 WebView L1 Tone IR 原生阅读。

## 核心能力
- **9 种工业级语义版式原语**：内置 `cover`、`section`、`two-col`、`three-col`、`metric-strip`、`timeline`、`split-media`、`quote`、`table-focus`，彻底告别绝对坐标重叠与“AI 废片”。
- **`.fdbslides.json` ↔ Markdown 双向无损互转**：支持 `---` 分页、YAML Frontmatter 与演讲者备注注释，既方便 AI Agent 精准 Patch 单张卡片，也支持工程师与业务人员自由切换编辑。
- **极轻内嵌工作台（`< 30 KiB` gzip）**：100% 消费宿主 Tone UI v1.3 语义 CSS 变量并同步明暗主题；支持左侧卡片大纲 + 主舞台所见即所得编辑、实时 Markdown 源码双向视图、全屏 Presenter 演讲模式（方向键/空格翻页、`Esc` 网格总览、演讲者备注面板、一键导出 `.pptx` / `.slides.md`）。
- **纯 Go 可编辑 `.pptx` 导出**：零外部重依赖，按语义版式原语精准定位标题、副标题、多栏、指标卡、原生 DrawingML 表格与演讲者备注，严防 XML 注入。
- **移动端零 WebView 降级**：声明 `platforms: ["web", "desktop"]` 与 `mobile_fallback: "tone_ir"`，实时编译为 FDBase 标准 `tone.blocks/v1` L1 Tone IR 积木。
- **5 个 AI Agent 工具**：`slides.create_deck`、`slides.patch_card`、`slides.convert_markdown`、`slides.export_pptx`、`slides.render_tone_ir`。

## 启用方式
1. 在 FDBase「设置 → 应用商店」中安装并启用 **AI 声明式演示文稿（`ext-slides`）**。
2. 在任意空间中打开 `.fdbslides.json` 或 `.slides.md` 文件即可在「卡片流演示」标签页中编辑与放映，也可直接访问 `/apps/ext-slides`。
3. 通过 AI 对话调用 `slides.create_deck`、`slides.patch_card` 与 `slides.export_pptx` 自动化生成与更新汇报材料。

## 权限与安全说明
- **开源协议**：纯 `Apache-2.0`，零 GPL/AGPL/商业授权依赖。
- **联网范围**：完全离线运行（`egressDomains: []`），前端零外链 CDN 与外部字体请求。
- **沙箱隔离**：独立非特权 Sidecar 进程经 `ext/wire` v2 通信；前端运行于 `SandboxedSlotIframe`（`sandbox="allow-scripts allow-forms"`），通过 `MessageChannel` `api_proxy` 安全读写文件，无 Cookie 暴露。
