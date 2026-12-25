# Dual-Mode Collaborative Whiteboard (`ext-whiteboard`)

Pure Apache-2.0, 100% offline (`egressDomains: []`) FDBase L2 sidecar plugin combining two complementary visual workspaces in a single zero-third-party-Go-dependency binary:

1. **Mode A — Freehand Sketch (`.excalidraw`)**: Standard Excalidraw JSON compatibility (`rectangle`, `diamond`, `ellipse`, `arrow`, `line`, `text`, `freedraw`, `frame`, `link` carrying `fdb://` URIs), hand-drawn vs. crisp vector style toggle, and a pure-Go **Mermaid (`flowchart`/`graph` `TD|LR|RL|BT` + `subgraph`) → Editable `.excalidraw`** auto-layout converter.
2. **Mode B — Spatial Knowledge Canvas (`.fdbboard.json`, `schema: "fdb.board/v1"`)**: Infinite pan/zoom canvas with grouping `frames[]`, positioned cards (`note`, `doc_ref`, `table_ref`, `slide_ref`, `entity`) linking to canonical `fdb://` resources, directed edges, and canonical `#frame:<frameId>` anchors (`fdb://<space>/vfs/file/<relPath>#frame:<frameId>`).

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

## Local Standalone Preview

```bash
go run ./ext-whiteboard -standalone-addr 127.0.0.1:8787
# Open http://127.0.0.1:8787/apps/ext-whiteboard/
```

## Security & Compliance

- **License**: 100% Apache-2.0 (zero tldraw, zero MPL/GPL/AGPL, zero commercial keys or watermarks).
- **Offline**: `permissions.egressDomains: []`; zero remote fonts or CDN calls.
- **Sandbox**: Strictly compatible with `sandbox="allow-scripts allow-forms"` (`MessageChannel` `api_proxy` & `open_resource_drawer`, zero `allow-same-origin` requirement).
