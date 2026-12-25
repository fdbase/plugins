# Feishu Docs

Sync your team's Feishu / Lark documents and wikis into FDBase automatically with high-fidelity DocX block-tree rendering while preserving original access permissions.

## What it does
- Incrementally syncs Feishu docs and wiki spaces via the DocX `/blocks` API (paginated full block-tree reconstruction) with automatic fallback to `/raw_content` (marked `fallback: "raw_content"` in metadata) for legacy documents or restricted tenant scopes.
- Compiles rich Feishu blocks into `.fdbdoc.md` / CommonMark Directives: Page, Headings 1–9, Text, nested Bullet/Ordered lists, Todo checklists, Code blocks (with Feishu language mapping), Quotes, **Callouts** (`:::callout{tone="..."}`), **Multi-Column Grids** (`:::columns`/`::::column`), **Collapsible Toggle/Fold** blocks (`:::toggle{summary="..."}`), GFM **Tables**, Dividers, Images/Files (safe placeholders + asset metadata & `AttachmentRef` streaming), Bitable/Sheet/Board embeds (`:::embed`), and inline formatting (bold, italic, strikethrough, inline code, safe links, equations).
- Mirrors existing user and department permissions so restricted docs stay restricted.
- Grounds AI answers with citations to the original Feishu pages (supports both Feishu and Lark).

## Setup
1. Create a self-built app in the Feishu Open Platform with read access to Docs & Wiki (`docx:document:readonly`, `wiki:wiki:readonly`, `drive:drive:readonly`) and copy its `App ID` and `App Secret`.
2. Open **Settings → Store** in FDBase, enable **Feishu Docs**, and enter your credentials.
3. Select the wiki spaces you want to sync.

## Permissions & Network
- **Network access**: Only connects to `open.feishu.cn` and `open.larksuite.com` (strict SSRF & egress host allowlist enforcement).
- **Data safety**: Read-only access within authorized spaces; secrets stay encrypted on your server.
