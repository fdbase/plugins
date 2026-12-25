# WPS WebOffice Adapter (`ext-office-wps`)

Thin, Apache-2.0 licensed callback adapter connecting FDBase spaces to a customer-hosted **WPS WebOffice** document platform for online preview and collaborative editing of Office, PDF, and OFD files.

> **No Commercial Binaries Bundled**: This plugin contains only the open-source callback and session adapter. You must deploy and license WPS WebOffice separately.

## What it does
- Registers the `space.previewTab` iframe slot supporting `.docx`, `.doc`, `.xlsx`, `.xls`, `.pptx`, `.ppt`, `.pdf`, and `.ofd` on Web and Desktop (with a localized mobile fallback card).
- Implements the WPS WebOffice v3 callback protocol (`/v3/3rd/files/{file_id}`, `/download`, `/permission`, `/upload`, `/v3/3rd/users`).
- Enforces both signed `X-Weboffice-Token` verification and `WPS-4` HMAC-SHA256 signature validation on every callback request.
- Supports read-only preview by default (`allow_edit: false`); when enabled, forwards edits back to FDBase `vfs-stream` with `X-Expected-SHA256` optimistic locking.
- Exposes `office.wps_session` and `office.wps_status` tools over `ext/wire` v2.

## Setup
1. Register an application in your WPS WebOffice console and obtain `app_id` and `app_secret`.
2. Point your WPS WebOffice callback base URL to this sidecar's HTTP callback address (`callback_base_url`).
3. In FDBase **Settings → Store**, enable **WPS WebOffice**, enter `wps_endpoint`, `app_id`, `app_secret`, and `callback_base_url`, and optionally enable `allow_edit` and `watermark_enabled`.

## Permissions & Security
- `app_secret` is stored exclusively in the FDBase L1 Vault (`x-secret: true`) and scrubbed from all logs and error messages.
- Download URLs use short-lived HMAC-signed stream tickets and never expose FDBase internal plugin tokens to the browser.
- Writeback via `/v3/3rd/files/{file_id}/upload` is strictly rejected unless both `allow_edit` is enabled and the token grants write permission.
