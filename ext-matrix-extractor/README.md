# Batch Document Matrix (`ext-matrix-extractor`)

Fully offline batch extraction, side-by-side comparison, red-line risk scanning, and export plugin for FDBase. Turn batches of contracts, vendor quotations, customs declarations, or invoices into a clean structured matrix where every single cell links back to its exact source page, character range, and verbatim text snippet.

## Capabilities

- **Bounded Concurrent Matrix Extraction**: Process multiple paginated documents in parallel with a configurable worker pool and deterministic row ordering.
- **Built-In Business Field Extractors**:
  - `amount` / `money`: Parses amounts with currency symbols (`¥`, `$`, `€`, `£`, `CNY`, `USD`, `EUR`, `GBP`, `HKD`, `JPY`), thousands separators, and Chinese/English magnitude units (`万`, `亿`, `千`, `K`, `M`).
  - `percent` / `tax_rate`: Extracts VAT/tax rates, discounts, and percentages.
  - `date`: Extracts ISO, slash, Chinese (`YYYY年M月D日`), and English month dates.
  - `payment_term` / `days`: Extracts payment cycles (`月结60天`, `Net 45`, `T+30`, `30个工作日`, `3个月`) normalized to numeric days.
  - `clause` / `penalty` / `boolean`: Detects presence or explicit absence/uncapped wording (`违约金`, `赔偿上限`, `无违约上限`, `unlimited liability`) along with rate/amount values.
  - `party_a` / `buyer` and `party_b` / `seller`: Identifies buyer/client and seller/vendor legal entities.
  - `regex` and `keyword` / `text`: Custom regular expressions and keyword-anchored field capture.
- **Exact Page & Snippet Provenance**: Every extracted cell carries `value`, `normalized_number`, `confidence`, `page_number`, `char_start`, `char_end`, and `source_snippet`.
- **Cross-Document Comparison & Red-Line Audit**: Automatically finds min/max values, mean/standard deviation, statistical outliers, cross-document term inconsistencies, and evaluates custom or default red-line rules (such as payment cycle > 60 days, missing liability cap, or price exceeding baseline).
- **Multi-Format Export**:
  - **CSV**: RFC 4180 compliant with UTF-8 BOM (`0xEF 0xBB 0xBF`) so Excel opens CJK text cleanly.
  - **JSON**: Structured matrix data with full cell provenance and optional audit report.
  - **Markdown**: Review-ready comparison table with risk levels, comparison highlights, and verbatim source excerpts.

## Tools

| Tool | Risk Level | Access | Description |
| --- | --- | --- | --- |
| `matrix.create_and_extract` | `L1` | Write | Creates a matrix task and concurrently extracts defined columns from paginated documents. |
| `matrix.get_matrix` | `L0` | Read-only | Fetches a stored matrix with all rows, cells, provenance metadata, and latest audit summary. |
| `matrix.compare_and_audit` | `L0` | Read-only | Runs cross-document comparison and red-line risk scanning, tagging each row's risk level. |
| `matrix.update_cell` | `L1` | Write | Updates or annotates a specific cell value while tracking manual review metadata. |
| `matrix.export` | `L0` | Read-only | Exports a matrix to `csv` (UTF-8 BOM), `json`, or `markdown`. |

## HTTP Endpoints (via `http.invoke`)

- `GET /healthz` — Plugin health and stored task count.
- `GET /matrices` — List all stored matrix summaries.
- `GET /matrices/{matrix_id}` — Fetch full matrix task payload.
- `GET /matrices/{matrix_id}/audit` — Fetch latest audit report (runs default comparison if not yet audited).
- `POST /matrices/{matrix_id}/audit` — Run comparison and red-line scan with custom rules in the JSON body.
- `GET /matrices/{matrix_id}/export?format=csv|json|markdown&include_provenance=true|false` — Export matrix in the requested format.

## Tool Example (`matrix.create_and_extract`)

```json
{
  "name": "Q4 Supplier Quotation Comparison",
  "columns": [
    {"key": "party_b", "title": "Supplier", "type": "party_b"},
    {"key": "total_amount", "title": "Total Amount", "type": "amount", "keywords": ["含税总价", "Total Amount"]},
    {"key": "tax_rate", "title": "Tax Rate", "type": "tax_rate", "keywords": ["税率", "VAT"]},
    {"key": "payment_days", "title": "Payment Terms", "type": "payment_term"},
    {"key": "penalty_cap", "title": "Liability Cap", "type": "penalty"}
  ],
  "documents": [
    {
      "doc_id": "quote-a",
      "filename": "Supplier-A-Quote.pdf",
      "pages": [
        {
          "page_number": 1,
          "text": "乙方：星海精密制造有限公司\n含税总价：¥120,000.00\n增值税税率：13%\n付款周期：月结45天\n违约责任：违约金上限为合同总额的10%。"
        }
      ]
    }
  ]
}
```

## Security & Network

- **100% Offline (`egressDomains: []`)**: Built purely with the Go standard library and FDBase SDK; never contacts external domains.
- **Concurrency Safe**: Bounded worker pool for extraction and `sync.RWMutex`-protected task state returning isolated snapshots.
- **License**: Apache-2.0.
