# 双模协作白板插件（`ext-whiteboard`）

纯 Apache-2.0、100% 离线（`egressDomains: []`）、零新增第三方 Go 依赖的 FDBase L2 Sidecar 协作白板插件，在单一静态二进制内同时交付两种互补画布形态：

1. **模式 A — 自由草图（`.excalidraw`，对齐 Excalidraw 交互）**：
   - 兼容标准 Excalidraw JSON（`rectangle`/`diamond`/`ellipse`/`arrow`/`line`/`text`/`freedraw`/`frame` 及承载 `fdb://` 的 `link`）。
   - 完整单键快捷键：`V` 选择、`R` 矩形、`D` 菱形、`O` 椭圆、`A` 箭头、`L` 直线、`P` 画笔、`T` 文本、`H` 平移、`F` 分组、`Cmd/Ctrl+Z/Y` 撤销重做、`Delete` 删除选中。
   - 支持框选多选与批量拖拽移动、右侧浮动属性面板（线宽/虚实线/填充透明度/手绘粗糙度 `0–3` 滑块）、20px 网格吸附开关、离线 2x PNG（Canvas `toDataURL`）与安全矢量 SVG 导出，以及纯 Go **Mermaid（`flowchart`/`graph` `TD|LR|RL|BT` + `subgraph`）→ 原生可编辑 `.excalidraw` 转换器**。
2. **模式 B — 空间知识画布（`.fdbboard.json`，`schema: "fdb.board/v1"`，对齐 XYFlow 交互）**：
   - 无限缩放平移画布与随视口同步的点阵对齐背景网格、左下角交互式 **Minimap 实时小地图**（支持点击与拖拽定位视口）、缩放控制条（`+`/`-`/`100%`/`Fit View`）。
   - 节点卡片左右端口锚点拖拽连线、左上角节点类型快创面板（笔记 / `fdb://` 文档卡 / 多维表卡 / 演示卡 / 本体实体卡 / 分组 Frame）、规范 `#frame:<frameId>` 锚点协议与双击唤起宿主 `open_resource_drawer`。
3. **可选 `ExternalCanvasMountAdapter` 桥接层（`ext-whiteboard/ui/adapter.js`）**：
   - 默认零依赖双模画布开箱极速可用（总 gzip `< 35 KiB`）；同时提供 `ExternalCanvasMountAdapter` 统一接口，支持可选挂载本地自托管 MIT `@excalidraw/excalidraw` 或 MIT `@xyflow/react` 资产包，内置 `fdb.board/v1 ↔ XYFlow` 双向结构转换与 Tone UI 主题同步。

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

## 可选本地自托管 MIT 外部画布集成

```js
// 可选：由本地自托管 MIT 资产包注入（零外链 CDN、零 tldraw）
window.__FDBASE_WHITEBOARD_EXCALIDRAW_FACTORY__ = ({ container, initialData, theme, onChange }) => mountLocalExcalidraw(...);
window.__FDBASE_WHITEBOARD_XYFLOW_FACTORY__ = ({ container, nodes, edges, theme, onChange, onNodeDoubleClick }) => mountLocalXYFlow(...);
```

## 本地独立预览

```bash
go run ./ext-whiteboard -standalone-addr 127.0.0.1:8787
# 浏览器打开 http://127.0.0.1:8787/apps/ext-whiteboard/
```

## 合规与安全基线

- **开源合规**：100% Apache-2.0（零 tldraw 商业授权/水印、零 MPL/GPL/AGPL 传染协议）。
- **纯离线运行**：`permissions.egressDomains: []`，零外链字体与外部 CDN。
- **零沙箱放宽**：100% 适配 `sandbox="allow-scripts allow-forms"`（经 `MessageChannel` `api_proxy` / `open_resource_drawer` 通信，无需 `allow-same-origin`）。
