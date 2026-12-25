# 富块文档工作台（`ext-doc`）

面向 FDBase 的纯 Apache-2.0 飞书/Notion 级富块文档插件（对齐 `fdb.docir/v2` `DocumentPayload`）。采用「扁平 Block Map + Base62 Fractional Indexing ⇄ 无损双向 `.fdbdoc.md`（GFM + CommonMark Directives）」双层表征架构，内置块级乐观锁与三方无冲突自动合并、轻量所见即所得嵌套富块工作台，以及移动端零 WebView L1 Tone IR 原生渲染。

## 核心能力
- **Hybrid 双层表征与 `.fdbdoc.md` 无损往返**：普通正文保持 100% 纯净 GFM Markdown；嵌套高亮块（`:::callout`）、多栏布局（`:::columns` / `::::column`）、嵌套折叠块（`:::toggle`）、资源嵌入卡（`:::embed`）及按需块锚点（`<!-- #blk_xxx -->`）与 `fdb.docir/v2` 确定性双向互转。
- **Base62 Fractional Indexing 与标准块锚点 URI**：同父块下 $O(1)$ 插入/拖拽重排，统一输出 `fdb://<space>/vfs/file/<relPath>#block:<blk_id>`，无缝复用 FDBase 主仓 `mod-collab` 划词评论与块级反链总线。
- **块级乐观锁与三方无冲突自动合并**：按 `blk_id` 与 `version` 精准判定冲突——多人修改不同块自动无冲突合并，同块并发冲突输出结构化冲突项（`base` / `ours` / `theirs`）供人工抉择。
- **极轻内嵌富块前端（`< 35 KiB` gzip）**：100% 消费 Tone UI v1.3 `--tone-*` 语义变量并同步明暗主题；支持 Heading 1–3、段落、嵌套 Callout、嵌套 Toggle、多栏 Columns、任务 Checklist、代码块、表格与资源嵌入卡所见即所得编辑，配备左侧拖拽手柄、`/` 斜杠命令菜单（带 CJK IME 组合守卫）、右侧实时大纲 TOC、Visual ↔ `.fdbdoc.md` 源码双视图同步以及块级评论抽屉联动。
- **移动端零 WebView 降级**：声明 `platforms: ["web", "desktop"]` 与 `mobile_fallback: "tone_ir"`，确定性编译并清洗为 FDBase 标准 `tone.blocks/v1` L1 Tone IR 积木。
- **5 个 AI Agent 工具**：`doc.read_blocks`、`doc.patch_blocks`、`doc.convert_markdown`、`doc.get_outline`、`doc.render_tone_ir`。

## 启用方式
1. 在 FDBase「设置 → 应用商店」中安装并启用 **富块文档工作台（`ext-doc`）**。
2. 在任意空间中打开 `.fdbdoc.md` 或 `.md` 文件即可在「富块文档」标签页内可视化编辑，也可直接访问 `/apps/ext-doc`。
3. 通过 AI 对话调用 `doc.get_outline`、`doc.read_blocks` 与 `doc.patch_blocks` 实现低 Token 精准块级读写。

## 权限与安全说明
- **开源协议**：纯 `Apache-2.0`，零第三方 Go 依赖，零 GPL/AGPL/商业授权组件。
- **联网范围**：严格离线运行（`egressDomains: []`），前端零外链 CDN 与外部字体请求。
- **沙箱隔离**：独立非特权 Sidecar 进程经 `ext/wire` v2 通信；前端运行于 `SandboxedSlotIframe`（`sandbox="allow-scripts allow-forms"`），全量走 `MessageChannel` `api_proxy` 与安全 DOM API（零 `fetch`/`innerHTML`/`eval`/`document.cookie`）。
