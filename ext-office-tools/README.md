# Office Tools

Fully offline (`egressDomains: []`), Apache-2.0 / BSD-3-Clause bidirectional OOXML & PDF conversion engine for FDBase AI Agents. Provides 90/10 inbound fidelity triage, Word and PowerPoint corporate master template injection, `excelize/v2`-backed Excel generation/template filling & `fdb.docir/v2` workbook IR extraction, and a sandboxed Typst PDF rendering bridge—all over `ext/wire` v2 with Zip-Bomb, Zip-Slip, XXE, and Typst injection guardrails.

## Tools

| Tool | Risk Level | Access | Description |
| --- | --- | --- | --- |
| `office.inspect_template` | `L0` | Read-only | Extracts deduplicated `{{var}}`, `{{#rows}}...{{/rows}}`, `{{#if flag}}`, and `{{{slot}}}` placeholders from `.docx`, `.xlsx`, and `.pptx` templates (coalescing split XML runs). |
| `office.inspect_fidelity` | `L0` | Read-only | Deterministically scans `.docx`/`.xlsx`/`.pptx` for VBA macros, digital signatures, ActiveX/OLE embeddings, SmartArt/DrawingML complexity, and merged-cell/formula density, outputting a `FidelityReport` (`wash_and_live` vs `wopi_fallback`). Also exposed over Wire HTTP `POST /inspect-fidelity`. |
| `office.fill_docx_template` | `L1` | Write | Fills `.docx` body, headers, footers, repeating table rows, conditional blocks (`{{#if flag}}...{{/if}}`), and structured paragraph/list/callout blocks inheriting the master's `styles.xml`. |
| `office.render_xlsx_report` | `L1` | Write | Powered by `github.com/xuri/excelize/v2` (BSD-3-Clause). Generates or template-fills multi-sheet `.xlsx` workbooks with preserved master styles/widths, typed values, custom number formats, native formulas, merged cells, frozen headers, and auto-filters. |
| `office.extract_workbook_ir` | `L0` | Read-only | Extracts `.xlsx` workbooks into the `fdb.docir/v2` `Workbook` JSON envelope (sheet names, freeze panes, merged ranges, column hints, typed cells, formulas, cached values, and number formats). |
| `office.build_pptx` | `L1` | Write | Generates 16:9 `.pptx` decks from scratch with a cover slide, bulleted content slides, and speaker notes. |
| `office.fill_pptx_template` | `L1` | Write | Replaces `{{placeholder}}` tokens in an existing corporate `.pptx` master (across split `<a:r><a:t>` runs) and appends semantic card slides (`content`, `cover`, `section`, `two_col`, `metric_strip`, `quote`) reusing the master's theme and `slideLayout`. |
| `office.render_pdf_typst` | `L1` | Write | Deterministically transpiles Markdown or `fdb.docir/v2` Document IR into injection-hardened `.typ` source and compiles to PDF via an isolated `--root` Typst CLI subprocess when available (or gracefully returns `typst_available: false` + safe `.typ` source & install guide). |
| `office.render_preset_doc` | `L1` | Write | Renders 4 built-in corporate master presets (`corp_standard`, `gov_redhead`, `bid_proposal`, `financial_brief`) into injection-hardened Typst (`.typ`) source and/or valid OOXML `.docx` master documents. |
| `office.watermark_pdf` | `L1` | Write | Pure-Go (`CGO_ENABLED=0`) ISO 32000 Incremental Update watermarking: embeds deterministic `/FDBaseWatermark` blind fingerprints (HMAC-SHA256/SHA-256) and optional visible diagonal text overlays without modifying original PDF bytes; also supports `action="extract"`. |
| `office.sign_document` | `L1` | Write | Pure-Go `crypto/ed25519` + SHA-256 tamper-evident sealing for `.pdf`/`.docx`/`.xlsx`/`.pptx`, producing standalone `.fdbseal.json` credentials and optional embedded ISO 32000 `/FDBaseSeal` PDF incremental metadata. |
| `office.verify_document` | `L0` | Read-only | Independently verifies detached `.fdbseal.json` credentials or embedded PDF `/FDBaseSeal` envelopes (rejecting any 1-byte tampering) and extracts/verifies embedded PDF blind watermarks. |

## Wire HTTP Routes

In addition to AI Agent Tools, `ext-office-tools` serves Wire v2 HTTP routes under `/api/v1/ext/routes/ext-office-tools/`:
- `GET /healthz` — sidecar readiness & Typst CLI availability status.
- `POST /inspect-fidelity` — 90/10 inbound fidelity triage (`FidelityReport`).
- `POST /extract-workbook-ir` — `fdb.docir/v2` workbook IR extraction.
- `POST /render-pdf-typst` — safe Typst PDF rendering / `.typ` transpilation.
- `POST /render-preset-doc` — corporate master preset generation (`.typ` + `.docx`).
- `POST /watermark-pdf` — ISO 32000 PDF visible & blind watermark injection / extraction.
- `POST /sign-document` — Ed25519 + SHA-256 tamper-evident document signing.
- `POST /verify-document` — independent Ed25519 seal & blind watermark verification.

## Dual I/O Modes (VFS Streaming & Direct Base64)

Every file-processing tool supports both:
- **FDBase VFS Streaming** (recommended for production): pass `vfs_stream_url` to read templates/inputs and `vfs_output_url` (+ optional `expected_sha256` for `X-Expected-SHA256` optimistic locking) to `PUT` generated Office/PDF files directly back into FDBase Spaces without inflating LLM context.
- **Direct Base64 Payload**: pass `content_base64` (or `template_base64`) for inputs and receive `content_base64` + `sha256` in outputs.

## Key Examples

### 1. `office.inspect_fidelity` (90/10 Triage)

```json
{
  "filename": "signed-contract.docx",
  "vfs_stream_url": "http://127.0.0.1:8080/api/v1/ext/vfs-stream/tkt_abc123"
}
```

Returns:
```json
{
  "format": "docx",
  "recommended_route": "wopi_fallback",
  "score": 50,
  "detected_features": ["digital_signature"],
  "warnings": [
    {
      "code": "digital_signature",
      "severity": "blocker",
      "message": "Document contains OOXML digital signatures (_xmlsignatures); modifying or washing will invalidate legal signatures. Route to WOPI/read-only vault.",
      "part": "_xmlsignatures/sig1.xml",
      "count": 1
    }
  ]
}
```

### 2. `office.extract_workbook_ir` (`fdb.docir/v2`)

```json
{
  "filename": "q4-quotation.xlsx",
  "vfs_stream_url": "http://127.0.0.1:8080/api/v1/ext/vfs-stream/tkt_xlsx_1",
  "evaluate_formulas": true
}
```

### 3. `office.render_pdf_typst` (Safe Typst Bridge)

```json
{
  "filename": "q4-policy.pdf",
  "title": "Q4 Quotation Policy",
  "header_text": "FDBase Internal",
  "footer_text": "Confidential",
  "markdown": "# Approval Tiers\n\n> [!WARNING] Discounts above **15%** require director sign-off.\n\n| Tier | Max Discount |\n| --- | --- |\n| Sales | 10% |\n| Director | 20% |"
}
```

## Security, Privacy & Open-Source Licensing

- **100% Offline (`egressDomains: []`)**: Zero outbound internet calls; optional Typst CLI runs locally with `--root <isolated-tmpdir>`, no shell (`exec.CommandContext`), strict timeout, and scrubbed environment variables.
- **Defense-in-Depth**: `SafeZipArchive` (Zip-Bomb ratio/count/size limits & Zip-Slip rejection), strict XML 1.0 escaping + `<!DOCTYPE`/`<!ENTITY` XXE blocking, and static Typst source verification rejecting `#read`/`#image`/`#include`/`#import`/`#plugin`/`#eval`.
- **100% Permissive Licenses**: Plugin code is **Apache-2.0**; `github.com/xuri/excelize/v2` is **BSD-3-Clause**; optional Typst CLI is **Apache-2.0**. Zero GPL, AGPL, or commercial dependencies.
