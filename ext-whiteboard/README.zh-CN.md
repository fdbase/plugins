# 双模协作白板插件（`ext-whiteboard`）

纯 Apache-2.0、100% 离线（`egressDomains: []`）、零新增第三方 Go 依赖的 FDBase L2 Sidecar 协作白板插件，在单一静态二进制内同时交付两种互补画布形态：

1. **模式 A — 自由草图（`.excalidraw`）**：兼容标准 Excalidraw JSON（支持 `rectangle`/`diamond`/`ellipse`/`arrow`/`line`/`text`/`freedraw`/`frame` 及承载 `fdb://` 的 `link`），支持手绘感与工整矢量风切换，并内置纯 Go **Mermaid（`flowchart`/`graph` `TD|LR|RL|BT` + `subgraph`）→ 原生可编辑 `.excalidraw` 自动布局转换器**。
2. **模式 B — 空间知识画布（`.fdbboard.json`，`schema: "fdb.board/v1"`）**：支持无限画布缩放平移、分组 `frames[]`、定位卡片（`note`/`doc_ref`/`table_ref`/`slide_ref`/`entity`）、定向连线、规范 `fdb://<space>/vfs/file/<relPath>#frame:<frameId>` 锚点协议与双击唤起宿主 `open_resource_drawer` 跳转。

## AI Agent 工具列表

| 工具名 | 风险等级 | 读写属性 | 功能说明 |
| --- | --- | --- | --- |
| `whiteboard.create_board` | `L1` | 读写 | 创建并校验 `.excalidraw` 自由草图或 `.fdbboard.json` 空间知识画布。 |
| `whiteboard.from_mermaid` | `L0` | 只读 | 将 Mermaid 流程图/架构图（支持 `TD|LR|RL|BT`、多种节点形状、带标签连线与 `subgraph` 分组）自动布局转换为可编辑 `.excalidraw` 元素树。 |
| `whiteboard.upsert_nodes` | `L1` | 读写 | 增量写入或更新 `.fdbboard.json` 空间画布中的分组 Frame、定位节点（严格校验 `fdb://` URI）与连线。 |
| `whiteboard.export_svg` | `L0` | 只读 | 将 `.excalidraw` 或 `.fdbboard.json` 渲染为防 XSS、零外链、使用系统 CJK 无衬线字体栈的矢量 SVG 快照。 |
| `whiteboard.render_tone_ir` | `L0` | 只读 | 将画布摘要、Frame 分组清单与 `fdb://` 引用节点编译为 FDBase 标准 L1 `tone.blocks/v1`，供移动端零 WebView 原生浏览与评论。 |

## HTTP 路由与内嵌前端

- `GET /apps/ext-whiteboard` 与 `GET /apps/ext-whiteboard/*` — 内嵌轻量 Tone UI v1.3 双模白板前端（总 gzip 严格 `< 35 KiB`，零外链 CDN、零 `fetch()`、零 `document.cookie`、零 `innerHTML`、零硬编码 `#hex`）。
- `GET /api/v1/ext/routes/ext-whiteboard/healthz` — 插件健康状态与画布统计。
- `GET /api/v1/ext/routes/ext-whiteboard/boards` — 列出当前画布（内置双模式离线示例）。
- `POST /api/v1/ext/routes/ext-whiteboard/boards` — 创建画布。
- `GET /api/v1/ext/routes/ext-whiteboard/boards/{id}` — 读取画布详情。
- `PUT /api/v1/ext/routes/ext-whiteboard/boards/{id}` — 保存画布修改。
- `GET /api/v1/ext/routes/ext-whiteboard/boards/{id}/svg` — 下载矢量 SVG 快照（`image/svg+xml`）。
- `POST /api/v1/ext/routes/ext-whiteboard/from-mermaid` — Mermaid 转 `.excalidraw`。
- `POST /api/v1/ext/routes/ext-whiteboard/upsert-nodes` — 批量写入/更新空间画布节点与连线。
- `POST /api/v1/ext/routes/ext-whiteboard/export-svg` — 导出安全矢量 SVG 快照。
- `GET|POST /api/v1/ext/routes/ext-whiteboard/mobile-view` — 返回移动端 L1 `tone.blocks/v1` 降级视图。

## 本地独立预览

```bash
go run ./ext-whiteboard -standalone-addr 127.0.0.1:8787
# 浏览器打开 http://127.0.0.1:8787/apps/ext-whiteboard/
```

## 合规与安全基线

- **开源合规**：100% Apache-2.0（零 tldraw 商业授权/水印、零 MPL/GPL/AGPL 传染协议）。
- **纯离线运行**：`permissions.egressDomains: []`，零外链字体与外部 CDN。
- **零沙箱放宽**：100% 适配 `sandbox="allow-scripts allow-forms"`（经 `MessageChannel` `api_proxy` / `open_resource_drawer` 通信，无需 `allow-same-origin`）。
