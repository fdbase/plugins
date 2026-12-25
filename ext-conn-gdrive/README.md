# Google Drive Connector (`ext-conn-gdrive`)

Enterprise KB & Cloud Drive connector (`cap.kb.connector/v1`) that incrementally syncs Google Drive and Shared Drives into FDBase while preserving folder hierarchies and Google Workspace permissions.

## What it does
- Authenticates via Google OAuth2 `refresh_token` exchange or Google Cloud Service Account RS256 JWT assertions (with optional domain-wide delegation) and caches tokens with automatic 401 refresh retry.
- Incrementally syncs file changes via `/drive/v3/changes/startPageToken` and `/drive/v3/changes`, emitting deletion tombstones for removed or trashed items and resolving parent folder chains into clean relative paths.
- Streams binary files via zero-Base64 `AttachmentRef` pointers (`/drive/v3/files/{id}?alt=media`), exports native Google Docs/Sheets/Slides via `/export`, and mirrors item-level permissions (`/drive/v3/files/{id}/permissions`) into FDBase ACL principals.

## Setup
1. Create OAuth2 credentials or a Service Account in Google Cloud Console with the `https://www.googleapis.com/auth/drive.readonly` scope.
2. Open **Settings → Store** in FDBase, enable **Google Drive**, and enter your OAuth2 or Service Account credentials.
3. Optionally set `drive_id` to scope sync to a Shared Drive and keep `sync_acl` enabled to enforce source permissions.

## Permissions & Network
- **Network access**: Strictly limited to `www.googleapis.com`, `oauth2.googleapis.com`, and `drive.google.com` with SSRF and redirect protections.
- **Data safety**: Read-only access; `client_secret`, `refresh_token`, `access_token`, and `service_account_private_key` are managed in the L1 Vault (`x-secret: true`) and scrubbed from all logs and error responses.
