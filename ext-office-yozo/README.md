# Yozo DCS Office Preview (`ext-office-yozo`)

Thin, Apache-2.0 licensed preview adapter connecting FDBase spaces to a customer-hosted **Yozo DCS (Document Conversion Service)** server for high-fidelity read-only preview of Office, OFD, UOF, and PDF files.

> **No Commercial Binaries Bundled**: This plugin only calls your existing Yozo DCS REST API and ships zero proprietary conversion binaries.

## What it does
- Registers the `space.previewTab` iframe slot (`modes: ["view"]`) across Web, Desktop, and Mobile for `.docx`, `.doc`, `.xlsx`, `.xls`, `.pptx`, `.ppt`, `.ofd`, `.uof`, and `.pdf`.
- Streams source files directly from FDBase `vfs-stream` to Yozo DCS via `multipart/form-data` (`io.Pipe`, zero full-file RAM buffering).
- Supports High-Definition HTML (`html_hd`), PDF (`pdf`), and Standard HTML (`html_standard`) conversion modes with optional dynamic watermarks (`watermark_text` / `watermark_enabled`).
- Caches converted preview URLs by file SHA-256 + render options to avoid redundant conversions.
- Enforces SSRF/domain validation and scrubs credentials from all errors and logs.
- Exposes `office.yozo_preview` and `office.yozo_status` tools over `ext/wire` v2.

## Setup
1. Deploy Yozo DCS in your environment and obtain the REST base URL (`dcs_endpoint`) and `api_key`.
2. Open **Settings → Store** in FDBase, enable **Yozo DCS Office Preview**, and configure `dcs_endpoint`, `api_key`, `convert_type`, and optional watermark settings.

## Permissions & Security
- Read-only access (`vfs:read`); never modifies source documents.
- `api_key` is protected by the FDBase L1 Vault (`x-secret: true`) and never echoed in responses or logs.
- Both `dcs_endpoint` and DCS-returned preview URLs are checked against SSRF/metadata/scheme rules.
