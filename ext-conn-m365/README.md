# Microsoft 365 (OneDrive & SharePoint) Connector (`ext-conn-m365`)

Enterprise Knowledge Base connector (`cap.kb.connector/v1`) that incrementally syncs OneDrive and SharePoint document libraries into FDBase while preserving Microsoft Entra ID permissions.

## What it does
- Authenticates via Microsoft Entra ID OAuth2 Client Credentials with in-memory token caching and automatic refresh.
- Incrementally syncs documents via Microsoft Graph `/v1.0/drives/{drive-id}/root/delta` with full `@odata.nextLink` pagination and persistent `@odata.deltaLink` cursors, including deletion tombstones.
- Streams binary attachments via zero-Base64 `AttachmentRef` pointers (`/v1.0/drives/{drive-id}/items/{id}/content`) with strict egress domain enforcement.
- Mirrors item-level permissions from `/items/{id}/permissions` (users, Entra groups, emails, and org-wide links) into FDBase ACL principals.

## Setup
1. Register an application in **Microsoft Entra ID** with application permissions `Files.Read.All` and `Sites.Read.All` (admin consent granted), and generate a `client_secret`.
2. Open **Settings → Store** in FDBase, enable **Microsoft 365 (OneDrive & SharePoint)**, and enter `tenant_id`, `client_id`, `client_secret`, and either `drive_id` or `site_id`.
3. Optionally restrict synchronization to a subfolder with `root_path` and keep `sync_acl` enabled to enforce source permissions.

## Permissions & Network
- **Network access**: Strictly limited to `graph.microsoft.com` and `login.microsoftonline.com`.
- **Data safety**: Read-only access; `client_secret` and OAuth2 bearer tokens are stored in the L1 Vault (`x-secret: true`) and scrubbed from all logs and error responses.
