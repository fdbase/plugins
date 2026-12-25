# Notion

Automatically sync selected Notion pages and databases into FDBase with full block-tree fidelity, or import offline Notion Markdown & CSV export ZIP archives safely.

## What it does
- **Full Block-Tree API Sync**: Recursively renders Notion pages into `.fdbdoc.md` / CommonMark Directives, supporting headings, paragraphs, bullet/numbered lists, `to_do` checklists, `toggle` (`:::toggle`), `callout` (`:::callout`), GFM `table`/`table_row`, `column_list`/`column` (`:::columns`/`::::column`), `quote`, `code`, inline and block `equation` (`$`/`$$`), `divider`, `image`, `bookmark`/`embed`/`link_preview`, `child_database` (`:::embed`), and rich-text annotations.
- **Offline Notion Export ZIP Importer (`notion.import_zip`)**:
  - Enforces strict Zip-Slip, Zip-Bomb (total decompressed size & compression ratio caps), and symlink rejection guardrails, including safe unpacking of nested Notion export ZIPs.
  - Strips trailing 32-character Notion hex IDs from folders and filenames with deterministic collision disambiguation.
  - Rewrites URL-encoded (including CJK) relative Markdown and asset links and produces a structured `backlinks` graph.
  - Automatically detects exported Notion database `.csv` files, infers column types from sample rows, links companion subpage folders, and outputs structured `table_imports[]` for one-click `ext-tables` ingestion.
- Only accesses pages you explicitly share with the integration.

## Setup
1. Create an internal integration in Notion and copy the `Internal Integration Secret`.
2. Share the pages or databases you want to sync with that integration in Notion.
3. Open **Settings → Store** in FDBase, enable **Notion**, and paste the secret.

## Permissions & Network
- **Network access**: Only connects to `api.notion.com` and `prod-files-secure.s3.us-west-2.amazonaws.com` (strict SSRF & egress allowlist). `notion.import_zip` runs 100% offline.
- **Data safety**: Read-only sync for shared pages; tokens stay encrypted on your server.
