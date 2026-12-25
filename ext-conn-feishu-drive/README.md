# Feishu Drive Connector (`ext-conn-feishu-drive`)

Enterprise Cloud Drive connector (`cap.kb.connector/v1`) that incrementally syncs Feishu / Lark Drive (cloud space) folders and files into FDBase while mirroring document permissions. Complements `ext-conn-feishu-docs` (wiki and docs).

## What it does
- Authenticates with Feishu `tenant_access_token` (or an optional OAuth2 `user_access_token`) with in-memory caching and automatic refresh when the token expires.
- Walks the folder tree breadth-first through `/open-apis/drive/v1/files` using an opaque resumable cursor (folder queue, page token, and modified-time watermark), so each sync only emits files modified since the previous full pass and preserves directory paths.
- Streams binary files as zero-Base64 `AttachmentRef` pointers (`/open-apis/drive/v1/files/{token}/download`), inlines `docx` text, and mirrors members from `/open-apis/drive/v1/permissions/{token}/members` into FDBase ACL principals.

## Setup
1. Create a self-built application in the Feishu/Lark Open Platform with Drive read permissions (`drive:drive:readonly`) and add it as a collaborator on the target folders.
2. Open **Settings → Store** in FDBase, enable **Feishu Drive**, and enter `app_id` and `app_secret`.
3. Optionally set `root_folder_id` to limit the synced folder and keep `sync_acl` enabled to enforce source permissions.

## Permissions & Network
- **Network access**: Strictly limited to `open.feishu.cn` and `open.larksuite.com` with SSRF and redirect protections.
- **Data safety**: Read-only access; `app_secret` and `user_access_token` are managed in the L1 Vault (`x-secret: true`) and scrubbed from all logs and error responses.
