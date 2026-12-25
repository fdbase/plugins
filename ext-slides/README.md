# AI Slides Deck (`ext-slides`)

AI-native declarative card-flow presentation engine for FDBase (`fdb.docir/v2` `DeckPayload`). Author presentations via structured semantic cards or bidirectional `---` paginated Markdown, present in fullscreen with speaker notes and grid overview, export editable `.pptx` decks in pure Go, and render natively on mobile with zero WebView via L1 Tone IR.

## Key Capabilities
- **9 Semantic Layout Primitives**: `cover`, `section`, `two-col`, `three-col`, `metric-strip`, `timeline`, `split-media`, `quote`, and `table-focus` — guaranteeing zero overlapping text and consistent visual hierarchy.
- **Lossless Bidirectional Markdown Sync**: Round-trip `.fdbslides.json` ↔ `.slides.md` (`---` slide separators + YAML frontmatter + speaker notes) for both human editors and AI Agents.
- **Embedded Tone UI Studio (`< 30 KiB` gzip)**: Left card outline + WYSIWYG 16:9 stage editor, live Markdown source view, and fullscreen Presenter mode (keyboard navigation, `Esc` grid overview, speaker notes drawer, one-click `.pptx` / `.slides.md` export).
- **Pure-Go Editable `.pptx` Export**: Generates standards-compliant OOXML `.pptx` archives with layout-aware positioning, native DrawingML tables, KPI metric cards, and speaker notes — zero external GPL/AGPL or commercial dependencies.
- **Mobile Zero-WebView Fallback**: Compiles any deck into FDBase `tone.blocks/v1` L1 Tone IR (`mobile_fallback: "tone_ir"`).
- **5 AI Agent Tools**: `slides.create_deck`, `slides.patch_card`, `slides.convert_markdown`, `slides.export_pptx`, and `slides.render_tone_ir`.

## Setup
1. Open **Settings → Store** in FDBase and install **AI Slides Deck** (`ext-slides`).
2. Open any `.fdbslides.json` or `.slides.md` file inside a Space to launch the **Slides Studio** preview tab, or open `/apps/ext-slides` directly.
3. Ask the AI Agent to generate or patch decks using `slides.create_deck` and `slides.patch_card`.

## Permissions & Network
- **License**: Pure `Apache-2.0` with zero GPL/AGPL or proprietary dependencies.
- **Network Access**: Strictly offline (`egressDomains: []`) with zero external CDN or font fetches.
- **Sandbox Security**: Runs as a non-root out-of-process sidecar over `ext/wire` v2; UI operates inside FDBase `SandboxedSlotIframe` (`sandbox="allow-scripts allow-forms"`) using `MessageChannel` `api_proxy` and Tone UI v1.3 CSS token inheritance.
