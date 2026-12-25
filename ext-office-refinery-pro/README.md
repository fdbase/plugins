# Office Refinery Pro (Tier-3 High-Precision Parsing Sidecars)

Tier-3 container-isolated high-precision document parsing adapter (`fdbase.ext/v2`, Apache-2.0, `egressDomains: []`) aligned with `DECISIONS #24`, `ADR-0005`, `ADR-0007`, and `ADR-0013`.

Orchestrates two optional 100% MIT-licensed parsing engines over an air-gapped internal Docker network (`internal: true`):
- **Kreuzberg / Xberg (`--profile xberg`, MIT)**: High-throughput Rust + PDFium engine for scanned PDFs, OCR, and general Office/image ingestion.
- **IBM Docling (`--profile docling`, MIT)**: TableFormer layout and complex merged-table refinement engine for financial statements and multi-header PDFs.

All parsed outputs are normalized into **`fdb.docir/v2`** JSON envelopes and Block-Anchored GFM **`.fdbdoc.md`**, protected by an **ADR-0007 deterministic Go Zero-Tampering Numeric Integrity Guard** that verifies monetary amounts, percentages, dates, and clause numbers for FDBase 3-second human confirmation cards.

## AI Agent Tools

| Tool | Risk Level | Access | Description |
| --- | --- | --- | --- |
| `refinery_pro.parse_document` | `L0` | Read-only | Routes PDFs, scanned images, or complex-table Office files to local/intranet Xberg or Docling containers, emitting `fdb.docir/v2`, `.fdbdoc.md`, and `numeric_integrity`. |
| `refinery_pro.verify_numbers` | `L0` | Read-only | Deterministically extracts and compares monetary amounts, percentages, dates, and clause numbers between raw source text and refined Markdown, returning `{passed, missing_numbers[], added_numbers[]}`. |
| `refinery_pro.health` | `L0` | Read-only | Probes readiness and latency of configured Xberg and Docling Tier-3 sidecar containers. |

## Wire HTTP Routes

Served under `/api/v1/ext/routes/ext-office-refinery-pro/`:
- `GET /healthz` — dual-engine Tier-3 sidecar readiness report.
- `POST /parse` — parse a document via Xberg / Docling into `fdb.docir/v2` + `.fdbdoc.md`.
- `POST /verify-numbers` — run the ADR-0007 deterministic numeric zero-tampering check.

## Tier-3 Deployment (`compose.refinery-pro.yml`)

```bash
# Run Xberg only (fast scanned PDF / OCR)
FDBASE_PLUGIN_TOKEN=... docker compose -f compose.refinery-pro.yml --profile xberg up -d

# Run Docling only (complex TableFormer tables)
FDBASE_PLUGIN_TOKEN=... docker compose -f compose.refinery-pro.yml --profile docling up -d

# Run both engines with automatic routing & fallback
FDBASE_PLUGIN_TOKEN=... docker compose -f compose.refinery-pro.yml --profile all up -d
```

## Security & Licensing

- **Zero Outbound Egress (`egressDomains: []`)**: Both parsing containers sit exclusively on `refinery_pro_internal` (`internal: true`); the Go adapter enforces strict loopback/RFC1918/allowlist-only dialing, blocks cloud metadata (`169.254.169.254`, `fd00:ec2::254`, `metadata.google.internal`), rejects public internet IPs/domains and HTTP redirects, and enforces strict file/response byte limits.
- **Container Hardening**: Every service runs as non-root `USER 10002:10002`, `read_only: true`, `cap_drop: ALL`, `no-new-privileges:true`, bounded `tmpfs`, and explicit `mem_limit`.
- **100% Permissive Licenses**: Adapter code is **Apache-2.0** (pure Go stdlib + `extsdk`); Kreuzberg/Xberg and IBM Docling are **MIT**. Zero AGPL/GPL/PyMuPDF/commercial dependencies.
