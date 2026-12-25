# Office Tools

Zero-dependency, fully offline OOXML document engine for FDBase AI Agents. Inspect Office templates, fill Word contracts and quotations with repeating table rows, render multi-sheet Excel reports with live formulas, and generate PowerPoint decks—all over `ext/wire` v2 with built-in Zip-Bomb and XML injection guardrails.

## Tools

| Tool | Risk Level | Access | Description |
| --- | --- | --- | --- |
| `office.inspect_template` | `L0` | Read-only | Extracts deduplicated `{{var}}` and `{{#rows}}...{{/rows}}` placeholders from `.docx`, `.xlsx`, and `.pptx` templates (coalescing split Word XML runs). |
| `office.fill_docx_template` | `L1` | Write | Fills `.docx` body, headers, footers, and repeating table rows while preserving styles and formatting. |
| `office.render_xlsx_report` | `L1` | Write | Generates multi-sheet `.xlsx` workbooks with styled bold headers, frozen header rows, numbers, text, and Excel formulas (`=SUM(...)`). |
| `office.build_pptx` | `L1` | Write | Generates 16:9 `.pptx` decks with a cover slide, bulleted content slides, and speaker notes. |

## Dual I/O Modes (VFS Streaming & Direct Base64)

Every tool supports both:
- **FDBase VFS Streaming** (recommended for production): pass `vfs_stream_url` to read templates and `vfs_output_url` (+ optional `expected_sha256` for `X-Expected-SHA256` optimistic locking) to `PUT` generated Office files directly back into FDBase Spaces without inflating LLM context.
- **Direct Base64 Payload**: pass `content_base64` for inputs and receive `content_base64` + `sha256` in outputs for quick testing or local workflows.

## Tool Examples

### 1. `office.inspect_template`

**Input**
```json
{
  "filename": "export-quotation-template.docx",
  "vfs_stream_url": "http://127.0.0.1:8080/api/v1/ext/vfs-stream/tkt_abc123"
}
```

**Output**
```json
{
  "format": "docx",
  "variables": ["buyer_company", "currency", "quote_date", "quote_no", "total_amount"],
  "loops": [
    {
      "name": "items",
      "fields": ["amount", "qty", "sku", "unit_price"]
    }
  ],
  "parts_scanned": ["word/document.xml", "word/header1.xml", "word/footer1.xml"]
}
```

### 2. `office.fill_docx_template` (Foreign-Trade Quotation / Contract)

**Input**
```json
{
  "filename": "export-quotation-template.docx",
  "output_filename": "QT-2026-089-Acme.docx",
  "vfs_stream_url": "http://127.0.0.1:8080/api/v1/ext/vfs-stream/tkt_read_1",
  "vfs_output_url": "http://127.0.0.1:8080/api/v1/ext/vfs-stream/tkt_write_1",
  "expected_sha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
  "values": {
    "quote_no": "QT-2026-089",
    "quote_date": "2026-12-25",
    "buyer_company": "Acme Trading GmbH",
    "currency": "USD",
    "total_amount": "$14,250.00"
  },
  "tables": {
    "items": [
      {"sku": "BL-400", "qty": "500", "unit_price": "18.50", "amount": "9,250.00"},
      {"sku": "BL-650", "qty": "200", "unit_price": "25.00", "amount": "5,000.00"}
    ]
  }
}
```

**Output**
```json
{
  "filename": "QT-2026-089-Acme.docx",
  "mime_type": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
  "size_bytes": 18432,
  "sha256": "7b2f...",
  "uploaded": true,
  "replaced_count": 13,
  "tables_expanded": {"items": 2}
}
```

### 3. `office.render_xlsx_report` (Quotation & Financial Report)

**Input**
```json
{
  "filename": "q4-export-quotation.xlsx",
  "sheets": [
    {
      "name": "Quotation",
      "headers": ["SKU", "Qty", "Unit Price", "Subtotal"],
      "freeze_header": true,
      "rows": [
        ["BL-400", 500, 18.5, "=B2*C2"],
        ["BL-650", 200, 25.0, "=B3*C3"],
        ["Total", "=SUM(B2:B3)", "", "=SUM(D2:D3)"]
      ]
    }
  ]
}
```

**Output**
```json
{
  "filename": "q4-export-quotation.xlsx",
  "mime_type": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
  "size_bytes": 4612,
  "sha256": "9c1a...",
  "sheet_count": 1,
  "total_rows": 3,
  "content_base64": "UEsDBBQ..."
}
```

### 4. `office.build_pptx` (Executive & Client Briefing)

**Input**
```json
{
  "filename": "q4-review.pptx",
  "title": "Q4 Export Operations Review",
  "subtitle": "Prepared by FDBase AI Agent · Dec 2026",
  "slides": [
    {
      "title": "Key Highlights",
      "bullets": [
        "Order volume grew 28% YoY across EU & APAC.",
        "Average quotation turnaround reduced from 4h to 6m."
      ],
      "notes": "Emphasize automated quotation template filling and ERP accuracy."
    }
  ]
}
```

**Output**
```json
{
  "filename": "q4-review.pptx",
  "mime_type": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
  "size_bytes": 11240,
  "sha256": "4f8d...",
  "slide_count": 2,
  "content_base64": "UEsDBBQ..."
}
```

## Security & Network

- **100% Offline (`egressDomains: []`)**: Pure Go stdlib OOXML engine; requires zero external internet access and zero third-party binary runtimes.
- **Zip-Bomb & XXE Protection**: Enforces entry count, per-entry and total uncompressed size, compression ratio limits, Zip-Slip path rejection, strict XML 1.0 escaping, and `<!DOCTYPE`/`<!ENTITY` rejection.
- **License**: Apache-2.0.
