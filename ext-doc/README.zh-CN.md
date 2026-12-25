# 富块文档工作台（`ext-doc`）

面向 FDBase 的纯 Apache-2.0 飞书/Notion 级富块文档插件（对齐 `fdb.docir/v2` `DocumentPayload`）。采用「扁平 Block Map + Base62 Fractional Indexing ⇄ 无损双向 `.fdbdoc.md`（GFM + CommonMark Directives）」双层表征架构，内置块级乐观锁与三方无冲突自动合并、轻量所见即所得嵌套富块工作台，以及移动端零 WebView L1 Tone IR 原生渲染。

## 核心能力
- **Hybrid 双层表征与 `.fdbdoc.md` 无损往返**：普通正文保持 100% 纯净 GFM Markdown；嵌套高亮块（`:::callout`）、多栏布局（`:::columns` / `::::column`）、嵌套折叠块（`:::toggle`）、资源嵌入卡（`:::embed`）及按需块锚点（`<!-- #blk_xxx -->`）与 `fdb.docir/v2` 确定性双向互转。
- **Base62 Fractional Indexing 与标准块锚点 URI**：同父块下 $O(1)$ 插入/拖拽重排，统一输出 `fdb://<space>/vfs/file/<relPath>#block:<blk_id>`，无缝复用 FDBase 主仓 `mod-collab` 划词评论与块级反链总线。
- **纯 Go `y-protocols` 二进制帧透明中继、Hot/Cold 状态机与多副本 HA 集群总线**：
  - 仅解析外层 `y-protocols` varuint 消息类型（`0 = Sync`［`0=Step1`、`1=Step2`、`2=Update`］、`1 = Awareness`、`2 = Auth`、`3 = QueryAwareness`），绝不在服务端拼装脆弱的 CRDT 树，严格单帧 `2 MiB` 上限并透明中继二进制载荷。
  - **权限纵深守卫**：`viewer` 仅可接收广播与发送只读 Awareness / Sync Step 1，发送 `Sync Update`（`[0, 2, ...]`）或 `Sync Step 2` 写帧将被硬拒绝并回传 `y-protocols/auth`（`[2, 0, ...]`）帧；`RevokeMember(roomID, userID)` 支持毫秒级踢断并关闭连接（WS `4403`）。
  - **零 Redis 多副本 HA 集群总线（`CollabClusterBus`，遵循 FDBase PG17 宪法）**：
    - `InMemoryClusterBus`：支持多节点 HA 并发压测与进程内多副本验证。
    - `PGListenNotifyBus`：通过注入标准 SQL/Notify 回调零外部驱动依赖接入 PG17 `LISTEN/NOTIFY`，严格校验单条 `NOTIFY` 载荷 `≤ 7,500 B`（兼容 PG17 8KB 限制），超大帧自动卸载至 `app_doc` 快照存储（`AppDocSnapshotStore`）并广播紧凑指针；附带 `origin_node_id` 彻底防回环，并实时广播跨节点 `revoke` 事件以 WS `4403` 踢断远端副本会话。
  - **Hot CRDT / Cold `.fdbdoc.md` 生命周期**：首位成员入房进入 `HOT` 并选举首个 `editor` 为 `Leader`；维护有界增量缓存队列供新成员回放并触发 Leader `Sync Step 1`；支持带乐观锁校验的 Leader 物化落盘（`POST /collab/materialize` / `POST /collab/rooms/{roomID}/materialize`），全员离线超过空闲超时（默认 `30s`）自动触发 `FlushCallback` 冷退至 `COLD` 并彻底释放房间内存。
  - **深度 `y-protocols` 前端协同与 `@lexical/yjs` 挂载适配器**：
    - 完整实现客户端 lib0 `y-protocols` 二进制编解码（`SyncStep1`/`SyncStep2`/`SyncUpdate`/`Awareness`/`QueryAwareness`/`Auth` 拒绝帧解析）、断线指数退避自动重连 + State Vector 同步恢复（收到 `4403` 撤权自动熔断停连）、实时远端协作者光标与活跃块高亮标记，以及 Tone UI 协同连接状态栏。
    - 提供清晰正交的 `LexicalYjsMountAdapter`（`window.__FDBASE_EXT_DOC_ADAPTERS__`）外部引擎挂载契约：当宿主或定制构建提供 MIT `@lexical/yjs` + `yjs` 资产时可一键接管画布，默认零依赖离线富块编辑器开箱极速可用，离线时自动无报错回退 Mode A（快照 + 乐观锁 + 块级三方合并）。
- **块级乐观锁与三方无冲突自动合并**：按 `blk_id` 与 `version` 精准判定冲突——多人修改不同块自动无冲突合并，同块并发冲突输出结构化冲突项（`base` / `ours` / `theirs`）供人工抉择。
- **极轻内嵌富块前端（`< 35 KiB` gzip）**：100% 消费 Tone UI v1.3 `--tone-*` 语义变量并同步明暗主题；支持 Heading 1–3、段落、嵌套 Callout、嵌套 Toggle、多栏 Columns、任务 Checklist、代码块、表格与资源嵌入卡所见即所得编辑，配备左侧拖拽手柄、`/` 斜杠命令菜单（带 CJK IME 组合守卫）、右侧实时大纲 TOC、Visual ↔ `.fdbdoc.md` 源码双视图同步以及块级评论抽屉联动。
- **移动端零 WebView 降级**：声明 `platforms: ["web", "desktop"]` 与 `mobile_fallback: "tone_ir"`，确定性编译并清洗为 FDBase 标准 `tone.blocks/v1` L1 Tone IR 积木。
- **5 个 AI Agent 工具**：`doc.read_blocks`、`doc.patch_blocks`、`doc.convert_markdown`、`doc.get_outline`、`doc.render_tone_ir`。

## 启用方式
1. 在 FDBase「设置 → 应用商店」中安装并启用 **富块文档工作台（`ext-doc`）**。
2. 在任意空间中打开 `.fdbdoc.md` 或 `.md` 文件即可在「富块文档」标签页内可视化编辑，也可直接访问 `/apps/ext-doc`。
3. 通过 AI 对话调用 `doc.get_outline`、`doc.read_blocks` 与 `doc.patch_blocks` 实现低 Token 精准块级读写。

## 权限与安全说明
- **开源协议**：纯 `Apache-2.0`（`CGO_ENABLED=0`，仅依赖 Go 标准库、`extsdk` 与 ISC 协议 `github.com/coder/websocket`，零 GPL/AGPL/商业授权组件）。
- **联网范围**：严格离线运行（`egressDomains: []`），前端零外链 CDN 与外部字体请求。
- **沙箱隔离**：独立非特权 Sidecar 进程经 `ext/wire` v2 通信；前端运行于 `SandboxedSlotIframe`（`sandbox="allow-scripts allow-forms"`），全量走 `MessageChannel` `api_proxy` 与安全 DOM API（零 `fetch`/`innerHTML`/`eval`/`document.cookie`）。
