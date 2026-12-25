# Rich Block Document Studio (`ext-doc`)

Pure Apache-2.0 Feishu/Notion-grade rich block document plugin for FDBase (`fdb.docir/v2` `DocumentPayload`). Combines a flat Block Map + Base62 Fractional Indexing runtime with lossless bidirectional `.fdbdoc.md` (GFM + CommonMark Directives) serialization, block-level optimistic three-way merging, embedded Tone UI WYSIWYG editing, and zero-WebView L1 Tone IR mobile rendering.

## Key Capabilities
- **Hybrid Block Map ⇄ `.fdbdoc.md` Architecture**: Ordinary prose stays pure GFM Markdown; rich structures (`:::callout`, `:::columns` / `::::column`, `:::toggle`, `:::embed`) and on-demand block anchors (`<!-- #blk_xxx -->`) round-trip deterministically with 100% parity against `fdb.docir/v2`.
- **Base62 Fractional Indexing & Stable Block Anchors**: $O(1)$ block reordering and canonical `fdb://<space>/vfs/file/<relPath>#block:<blk_id>` URIs that integrate directly with FDBase `mod-collab` inline comments and backlinks.
- **Pure Go `y-protocols` Binary Frame Transparent Relay, Hot/Cold State Machine & Multi-Replica HA Bus**:
  - Relays opaque `y-protocols` binary frames (`0 = Sync` [`0=Step1`, `1=Step2`, `2=Update`], `1 = Awareness`, `2 = Auth`, `3 = QueryAwareness`) without server-side CRDT AST reconstruction, bounded to `2 MiB` per frame.
  - **Defense-in-Depth RBAC**: `viewer` sessions can receive Sync/Awareness broadcasts and send read-only Awareness / Sync Step 1, but `Sync Update` (`[0, 2, ...]`) and `Sync Step 2` (`[0, 1, ...]`) write frames are hard-rejected with `y-protocols/auth` (`[2, 0, ...]`); dynamic `RevokeMember(roomID, userID)` disconnects active sessions within milliseconds (WS close `4403`).
  - **Zero-Redis Multi-Replica HA Cluster Bus (`CollabClusterBus`)**:
    - `InMemoryClusterBus` for deterministic multi-replica testing and local clusters.
    - `PGListenNotifyBus` adhering to FDBase's PostgreSQL 17 constitution via injected SQL/Notify callbacks (zero external SQL driver dependencies): strictly bounds every `NOTIFY` payload at `≤ 7,500 B` (below PG17's 8 KB limit), automatically offloads larger frames to `app_doc` snapshot storage (`AppDocSnapshotStore`) via compact `snapshot_ref` pointers, filters self-echoes via `origin_node_id`, and broadcasts cross-node `revoke` events to immediately disconnect remote sessions (`4403`).
  - **Hot CRDT / Cold `.fdbdoc.md` Lifecycle**: Transitions to `HOT` on first join with deterministic Leader election (first `editor`), buffers bounded updates for joiner replay + Leader Sync Step 1 trigger, supports optimistic-locked Leader materialization (`POST /collab/materialize` & `POST /collab/rooms/{roomID}/materialize`), and automatically evicts empty rooms back to `COLD` after configurable idle timeout (default `30s`) with `FlushCallback`.
  - **Enhanced `y-protocols` Frontend & `@lexical/yjs` Mount Adapter**:
    - Full client-side lib0 `y-protocols` binary codec (`SyncStep1`/`SyncStep2`/`SyncUpdate`/`Awareness`/`QueryAwareness`/`Auth`), exponential-backoff auto-reconnect with state-vector sync recovery (hard-stopping on `4403` revocation), live remote collaborator cursor/active-block highlights, and a Tone UI connection status bar.
    - Exposes `LexicalYjsMountAdapter` (`window.__FDBASE_EXT_DOC_ADAPTERS__`) so host shells or custom builds providing MIT `@lexical/yjs` + `yjs` assets can take over the canvas cleanly, while keeping the zero-dependency offline rich block editor instant out of the box and gracefully degrading to Mode A (snapshot + optimistic lock + block-level three-way merge).
- **Block-Level Optimistic Locking & Three-Way Auto-Merge**: Concurrent edits to distinct blocks merge automatically without conflict; same-block collisions return structured conflict entries (`base` / `ours` / `theirs`) for safe resolution.
- **Lightweight Embedded Rich Block Workbench (`< 35 KiB` gzip)**: Nested WYSIWYG blocks (Headings 1–3, Paragraph, nested Callout, nested Toggle, multi-column Columns, Task Checklist, Code, Table, Resource Embed cards), left drag handle & block actions, `/` slash menu with CJK IME guards, live right-hand TOC outline, lossless Visual ↔ `.fdbdoc.md` Source sync, and block-level `open_resource_drawer` comment linkage.
- **Mobile Zero-WebView Fallback**: Compiles any document into XSS-sanitized FDBase `tone.blocks/v1` L1 Tone IR (`mobile_fallback: "tone_ir"`).
- **5 AI Agent Tools**: `doc.read_blocks`, `doc.patch_blocks`, `doc.convert_markdown`, `doc.get_outline`, and `doc.render_tone_ir`.

## Setup
1. Open **Settings → Store** in FDBase and install **Rich Block Document Studio** (`ext-doc`).
2. Open any `.fdbdoc.md` or `.md` file inside a Space to launch the **Block Document** preview tab, or visit `/apps/ext-doc` directly.
3. Ask the AI Agent to inspect outlines (`doc.get_outline`), read block slices (`doc.read_blocks`), or apply atomic block patches (`doc.patch_blocks`).

## Permissions & Network
- **License**: Pure `Apache-2.0` (`CGO_ENABLED=0`, using only Go stdlib, `extsdk`, and ISC-licensed `github.com/coder/websocket`; zero GPL/AGPL dependencies).
- **Network Access**: Strictly offline (`egressDomains: []`) with zero external CDN or font fetches.
- **Sandbox Security**: Runs as a non-root out-of-process sidecar over `ext/wire` v2; UI executes inside FDBase `SandboxedSlotIframe` (`sandbox="allow-scripts allow-forms"`) using `MessageChannel` `api_proxy`, safe DOM APIs (zero `innerHTML`/`eval`), and Tone UI v1.3 `--tone-*` tokens.
