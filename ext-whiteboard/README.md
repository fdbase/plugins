# Dual-Mode Collaborative Whiteboard (`ext-whiteboard`)

Pure Apache-2.0, 100% offline (`egressDomains: []`) FDBase L2 sidecar plugin combining two complementary visual workspaces in a single zero-third-party-Go-dependency binary:

1. **Mode A — Freehand Sketch (`.excalidraw`, Excalidraw-compatible)**:
   - Standard Excalidraw JSON compatibility (`rectangle`, `diamond`, `ellipse`, `arrow`, `line`, `text`, `freedraw`, `frame`, `link` carrying `fdb://` URIs).
   - Full single-key shortcuts (`V` Select, `R` Rectangle, `D` Diamond, `O` Ellipse, `A` Arrow, `L` Line, `P` Pen/Freedraw, `T` Text, `H` Pan, `F` Frame, `Cmd/Ctrl+Z/Y` Undo/Redo, `Delete` Delete selected).
   - Marquee multi-selection & batch dragging, floating right-side style inspector (stroke width, solid/dashed/dotted stroke style, fill opacity slider, hand-drawn roughness `0–3` slider), 20px grid snap toggle, offline 2x PNG export (`canvas.toDataURL`), vector SVG export, and pure-Go **Mermaid (`flowchart`/`graph` `TD|LR|RL|BT` + `subgraph`) → Editable `.excalidraw`** converter.
2. **Mode B — Spatial Knowledge Canvas (`.fdbboard.json`, `schema: "fdb.board/v1"`, XYFlow-style)**:
   - Infinite pan/zoom canvas with synchronized dot-grid alignment background, bottom-left interactive **Minimap** (click/drag viewport panning), zoom controls (`+`/`-`/`100%`/`Fit View`).
   - Port-anchor drag-to-connect handles on every node card, floating quick-create node palette (`note` / `fdb://` `doc_ref` / `table_ref` / `slide_ref` / `entity` / `frame`), grouping `frames[]`, canonical `#frame:<frameId>` anchors, and double-click `open_resource_drawer` deep linking.
3. **Optional `ExternalCanvasMountAdapter` (`ext-whiteboard/ui/adapter.js`)**:
   - Ships with an instant zero-dependency built-in dual canvas (`< 35 KiB` gzip total), while exposing `ExternalCanvasMountAdapter` to mount optional local self-hosted MIT `@excalidraw/excalidraw` or MIT `@xyflow/react` bundles (`window.__FDBASE_WHITEBOARD_EXCALIDRAW_FACTORY__` / `window.__FDBASE_WHITEBOARD_XYFLOW_FACTORY__`) with bidirectional `fdb.board/v1 ↔ XYFlow` conversion and Tone UI theme sync.

## AI Agent Tools

| Tool | Risk | Access | Description |
| --- | --- | --- | --- |
| `whiteboard.create_board` | `L1` | Read/Write | Create and validate a `.excalidraw` or `.fdbboard.json` board. |
| `whiteboard.from_mermaid` | `L0` | Read-only | Convert Mermaid flowchart/architecture syntax into editable `.excalidraw` elements with automatic layered layout and subgraph frames. |
| `whiteboard.upsert_nodes` | `L1` | Read/Write | Upsert frames, positioned nodes (`fdb://` URI validated), and directed edges on a `.fdbboard.json` spatial canvas. |
| `whiteboard.export_svg` | `L0` | Read-only | Export an XSS-free, zero-external-link vector SVG snapshot using system CJK sans-serif fonts. |
| `whiteboard.render_tone_ir` | `L0` | Read-only | Compile board metrics, frame anchors, and `fdb://` references into canonical FDBase L1 `tone.blocks/v1` for zero-WebView mobile clients. |

## HTTP Routes & Embedded UI

- `GET /apps/ext-whiteboard` & `GET /apps/ext-whiteboard/*` — Embedded Tone UI v1.3 dual-mode workbench (`< 35 KiB` gzip total, zero CDN, zero `fetch()`, zero `document.cookie`, zero `innerHTML`, zero hardcoded `#hex`).
- `GET /api/v1/ext/routes/ext-whiteboard/healthz` — Sidecar health and board count.
- `GET /api/v1/ext/routes/ext-whiteboard/boards` — List boards (pre-seeded with offline dual-mode demos).
- `POST /api/v1/ext/routes/ext-whiteboard/boards` — Create a new board.
- `GET /api/v1/ext/routes/ext-whiteboard/boards/{id}` — Fetch board payload.
- `PUT /api/v1/ext/routes/ext-whiteboard/boards/{id}` — Save updated board payload.
- `GET /api/v1/ext/routes/ext-whiteboard/boards/{id}/svg` — Download SVG snapshot (`image/svg+xml`).
- `POST /api/v1/ext/routes/ext-whiteboard/from-mermaid` — Convert Mermaid text to `.excalidraw`.
- `POST /api/v1/ext/routes/ext-whiteboard/upsert-nodes` — Upsert spatial canvas nodes/frames/edges.
- `POST /api/v1/ext/routes/ext-whiteboard/export-svg` — Render SVG snapshot from board ID or inline payload.
- `GET|POST /api/v1/ext/routes/ext-whiteboard/mobile-view` — Return L1 `tone.blocks/v1` JSON for mobile zero-WebView fallback.

## Optional Local Self-Hosted External Canvas Mount (MIT)

```js
// Optional: supply local self-hosted MIT bundles (zero CDN, zero tldraw)
window.__FDBASE_WHITEBOARD_EXCALIDRAW_FACTORY__ = ({ container, initialData, theme, onChange }) => mountLocalExcalidraw(...);
window.__FDBASE_WHITEBOARD_XYFLOW_FACTORY__ = ({ container, nodes, edges, theme, onChange, onNodeDoubleClick }) => mountLocalXYFlow(...);
```

## Local Standalone Preview

```bash
go run ./ext-whiteboard -standalone-addr 127.0.0.1:8787
# Open http://127.0.0.1:8787/apps/ext-whiteboard/
```

## Security & Compliance

- **License**: 100% Apache-2.0 (zero tldraw, zero MPL/GPL/AGPL, zero commercial keys or watermarks).
- **Offline**: `permissions.egressDomains: []`; zero remote fonts or CDN calls.
- **Sandbox**: Strictly compatible with `sandbox="allow-scripts allow-forms"` (`MessageChannel` `api_proxy` & `open_resource_drawer`, zero `allow-same-origin` requirement).
