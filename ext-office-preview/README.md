# Office Preview (`ext-office-preview`)

Lightweight, default read-only Office document preview sidecar for FDBase. It converts Word, Excel, PowerPoint, OpenDocument, and RTF files into high-fidelity PDFs on demand and streams them directly back to FDBase's preview data plane—compatible with Web, Desktop, and Mobile clients without requiring external cloud services.

## Supported Formats

| Category | Extensions | Notes |
| --- | --- | --- |
| Word / Rich Text | `.docx`, `.doc`, `.odt`, `.rtf` | Standard multi-page PDF rendering |
| Spreadsheets | `.xlsx`, `.xls`, `.xlsm`, `.ods` | Uses Gotenberg v9 `singlePage=true` by default to prevent awkward column page breaks |
| Presentations | `.pptx`, `.ppt`, `.odp` | Slide-per-page PDF rendering |

Maximum source document size is enforced at **50 MiB** (`52,428,800` bytes).

## Key Capabilities

- **Adaptive Dual Backends**:
  - **Gotenberg v9 (`gotenberg`)**: Recommended for Docker deployments. Calls `/forms/libreoffice/convert` with streaming multipart upload and v9 `singlePage=true` for spreadsheets.
  - **Zero-Docker Bare Metal (`local_soffice` / `unoserver`)**: Auto-detects local `soffice`/`libreoffice` or `unoconvert`. Every `soffice` invocation runs in an isolated temporary `-env:UserInstallation` profile with macros disabled (`DisableMacrosExecution=true`, `MacroSecurityLevel=3`) and external link fetching blocked (`BlockUntrustedRefererLinks=true`), plus process-group timeout termination.
- **SHA-256 Content-Addressed Disk Cache**: Avoids redundant conversions with atomic writes, bounded LRU eviction, and in-flight request deduplication (`singleflight`).
- **2C4G-Friendly Concurrency Control**: Defaults to `max_concurrency=1` so LibreOffice never exhausts small servers.
- **Zero-Internet / Offline Ready**: Declares `egressDomains: []` and operates cleanly inside air-gapped or `internal: true` networks.

## Deployment Option A: Docker Compose + Gotenberg v9 (Recommended)

1. Prepare CJK fonts (Noto Sans CJK / Noto Serif CJK) so Chinese, Japanese, and Korean documents render accurately without tofu boxes:

   ```bash
   mkdir -p fonts
   # Example on Debian/Ubuntu host: copy installed Noto CJK fonts into ./fonts
   cp /usr/share/fonts/opentype/noto/NotoSansCJK-*.ttc ./fonts/ 2>/dev/null || true
   ```

2. Export your FDBase plugin token and start the stack with [compose.office-preview.yml](./compose.office-preview.yml):

   ```bash
   export FDBASE_WIRE_ENDPOINT="ws://fdbase:8080/api/v1/ext/wire/ws"
   export FDBASE_PLUGIN_TOKEN="<your-plugin-token>"
   docker compose -f compose.office-preview.yml up -d
   ```

3. Verify CJK fonts inside the Gotenberg container:

   ```bash
   docker compose -f compose.office-preview.yml exec gotenberg fc-list :lang=zh
   ```

The compose stack places `gotenberg` on an `internal: true` bridge network (no outbound internet), disables Chromium routes, caps LibreOffice memory via `--libreoffice-max-memory=1024`, and recycles LibreOffice workers via `--libreoffice-restart-after=100`.

## Deployment Option B: Zero-Docker Bare Metal (`local_soffice` / `unoserver`)

1. Install LibreOffice headless and Noto CJK fonts:

   ```bash
   # Debian / Ubuntu
   sudo apt-get update
   sudo apt-get install -y --no-install-recommends libreoffice-core libreoffice-writer libreoffice-calc libreoffice-impress fonts-noto-cjk

   # Optional: faster warm conversions via unoserver
   pip install unoserver
   ```

2. Run `ext-office-preview` pointing to your FDBase server:

   ```bash
   export FDBASE_PLUGIN_TOKEN="<your-plugin-token>"
   ./ext-office-preview \
     -transport reverse_ws \
     -endpoint ws://127.0.0.1:8080/api/v1/ext/wire/ws \
     -backend local_soffice \
     -cache-dir /var/cache/fdbase-office-preview \
     -max-concurrency 1
   ```

If `unoserver` is running locally on `127.0.0.1:2003`, set `-backend unoserver` (or leave `-backend auto` to auto-detect).

## Configuration & Environment Variables

| Environment Variable | CLI Flag | Default | Description |
| --- | --- | --- | --- |
| `FDBASE_WIRE_TRANSPORT` | `-transport` | `reverse_ws` | Wire v2 transport: `reverse_ws`, `streamable_http`, or `unix_socket` |
| `FDBASE_WIRE_ENDPOINT` | `-endpoint` | `ws://127.0.0.1:8080/api/v1/ext/wire/ws` | FDBase ext/wire v2 endpoint |
| `FDBASE_WIRE_SOCKET` | `-socket` | *(empty)* | Unix Domain Socket path when using `unix_socket` |
| `FDBASE_PLUGIN_TOKEN` | `-token` | *(required)* | `X-FDBase-Plugin-Token` bearer secret |
| `OFFICE_PREVIEW_BACKEND` | `-backend` | `auto` | `auto`, `gotenberg`, `local_soffice`, or `unoserver` |
| `OFFICE_PREVIEW_GOTENBERG_URL` | `-gotenberg-url` | `http://gotenberg:3000` | Gotenberg v9 endpoint |
| `OFFICE_PREVIEW_GOTENBERG_USER` | `-gotenberg-user` | *(empty)* | Optional Basic Auth username |
| `OFFICE_PREVIEW_GOTENBERG_PASSWORD` | `-gotenberg-password` | *(empty)* | Optional Basic Auth password (`x-secret`) |
| `OFFICE_PREVIEW_GOTENBERG_TOKEN` | `-gotenberg-token` | *(empty)* | Optional Bearer token (`x-secret`) |
| `OFFICE_PREVIEW_SOFFICE_BIN` | `-soffice-bin` | *(auto)* | Explicit `soffice` / `libreoffice` binary path |
| `OFFICE_PREVIEW_UNOSERVER_BIN` | `-unoserver-bin` | *(auto)* | Explicit `unoconvert` binary path |
| `OFFICE_PREVIEW_CACHE_DIR` | `-cache-dir` | `/var/cache/fdbase-office-preview` | SHA-256 PDF cache directory |
| `OFFICE_PREVIEW_CACHE_MAX_BYTES` | `-cache-max-bytes` | `1073741824` (1 GiB) | Maximum cache disk budget |
| `OFFICE_PREVIEW_MAX_CONCURRENCY` | `-max-concurrency` | `1` | Maximum concurrent conversions |
| `OFFICE_PREVIEW_CONVERT_TIMEOUT` | `-convert-timeout` | `60s` | Per-document conversion timeout |
| `OFFICE_PREVIEW_ALLOWED_VFS_BASE` | `-allowed-vfs-base` | *(empty)* | Optional origin prefix allowlist for VFS stream & upload URLs |
| `OFFICE_PREVIEW_HEALTH_ADDR` | `-health-addr` | *(empty)* | Optional HTTP address serving `/healthz` (e.g. `:18090`) |

## Exposed Read-Only Tools

- `office.preview_status`: Reports active backend, detected engine health, supported extensions, concurrency limit, and cache metrics.
- `office.render_preview`: Streams an authorized source document from FDBase (`<= 50 MiB`), converts or serves from SHA-256 cache, and streams the resulting PDF to `preview_upload_url`.

## Security & Permissions

- **Read-only (`viewer` / `space:read`)**: Never modifies source documents in VFS.
- **Zero public egress**: Operates completely offline (`egressDomains: []`).
- **Hardened LibreOffice**: Disables macros and blocks untrusted external links; child processes receive a sanitized environment with no plugin secrets.
- **SSRF & Secret Hygiene**: Rejects cloud metadata endpoints, embedded URL credentials, path traversal, and non-HTTP(S) schemes; scrubs secrets from all logs and error responses.
