# Office WOPI Collaborative Editor (`ext-office-wopi`)

High-fidelity Office document preview and real-time collaborative editing for FDBase Spaces via the standard **WOPI (Web Application Open Platform Interface)** protocol.

Supports **Collabora Online (CODE / Enterprise, MPL-2.0, default)** and **ONLYOFFICE Docs (`>= 10.0.0`, AGPLv3 isolated container)** out-of-process over FDBase `ext/wire` v2.

## Supported Formats

- **Word**: `.docx`, `.doc`, `.odt`
- **Excel**: `.xlsx`, `.xls`, `.xlsm`, `.ods`
- **PowerPoint**: `.pptx`, `.ppt`, `.odp`

## Architecture: Strict Three-URL Separation (Anti-NAT Hairpin)

Containerized and intranet deployments commonly fail when a single URL is reused across browsers and internal services (NAT hairpin / split-DNS failures). `ext-office-wopi` enforces **three distinct URLs**:

| Field | Traffic Direction | Example | Purpose |
| :--- | :--- | :--- | :--- |
| `engine_public_url` | Browser → Office Engine | `https://office.example.com` | Rewritten into `action_url` for iframe HTML `<form method="POST">` launch. |
| `engine_internal_url` | `ext-office-wopi` → Office Engine | `http://collabora:9980` | Private-network fetch of `/hosting/discovery` XML and version/health probes. |
| `wopi_callback_base_url` | Office Engine → `ext-office-wopi` | `http://ext-office-wopi:8092` | Embedded inside `WOPISrc` so Collabora/ONLYOFFICE calls `CheckFileInfo`/`GetFile`/`PutFile`/Locks over the internal network without leaving the cluster. |

### Dedicated HTTPS Subdomain & HostOnly Cookie Isolation

- Always serve `engine_public_url` on a **dedicated HTTPS subdomain** (e.g. `https://office.example.com`), separate from the FDBase main origin (`https://app.example.com`).
- Keep FDBase session cookies **HostOnly** (do not set `Domain=.example.com`) so the Office iframe never receives FDBase session cookies.
- Add `engine_public_url` to `FDBASE_ALLOWED_UI_ENTRY_ORIGINS` on the FDBase server so CSP `frame-src` and `form-action` permit standard WOPI POST form launches.
- `access_token` is signed with HMAC-SHA256, bound to `{file_id, user_id, can_write, vfs_ticket, exp}`, and delivered exclusively via HTML `<form method="POST">` body — **never** appended to `action_url` query strings or written to logs.

## Engine Setup

### Option 1: Collabora Online (Recommended Default, MPL-2.0)

1. Use the bundled [`compose.office-wopi.yml`](./compose.office-wopi.yml) to launch `collabora/code` and `ext-office-wopi` on a shared internal Docker network.
2. Configure `aliasgroup1` on Collabora to match `wopi_callback_base_url` (e.g. `http://ext-office-wopi:8092:8092` or `https://office.example.com:443`).
3. **CJK Fonts Hot-Loading (`remote_font_config`)**: Mount [`fonts-manifest.json`](./fonts-manifest.json) and your licensed/open-source CJK fonts (such as Noto Sans CJK / Noto Serif CJK / WenQuanYi) over an internal static HTTP endpoint and point Collabora `extra_params` to `--o:remote_font_config.url=...` so Chinese/Japanese/Korean documents render without tofu boxes or image rebuilds.

### Option 2: ONLYOFFICE Docs (`>= 10.0.0` Security Redline & AGPLv3 Isolation)

- **Hard Security Floor (`>= 10.0.0`)**: When `engine_kind=onlyoffice`, `ext-office-wopi` runs a mandatory version guard and **explicitly refuses any version `< 10.0.0`** (blocking `9.4.x` builds affected by the Rapid7 privilege-escalation chain). Even if `onlyoffice_min_version` is configured lower, the `10.0.0` security floor cannot be bypassed.
- **AGPLv3 Container Isolation**: Run `onlyoffice/documentserver:10.0` strictly as a separate container communicating solely over HTTP WOPI (`WOPI_ENABLED=true`). `ext-office-wopi` itself remains pure Apache-2.0.
- Uncomment the `onlyoffice` section in [`compose.office-wopi.yml`](./compose.office-wopi.yml) and set `engine_kind: "onlyoffice"`.

## Security & Editing Model

- **Read-Only by Default**: `allow_edit` defaults to `false`. Enabling editing requires both `allow_edit=true` and an authenticated user whose effective `UserRBAC ∩ SpaceACL` grants write access.
- **Standard WOPI Locking & Optimistic Write-Back**: Full concurrency-safe `LOCK`, `GET_LOCK`, `REFRESH_LOCK`, `UNLOCK`, and `UNLOCK_AND_RELOCK` (30-minute lock TTL, `409 Conflict` + `X-WOPI-Lock` header on mismatch). `PutFile` streams directly to FDBase `vfs-stream/{ticket}` with `X-Expected-SHA256` optimistic locking and returns `X-WOPI-ItemVersion`.
- **Mobile Graceful Degradation**: Declares `platforms: ["web", "desktop"]` with a localized `mobile_fallback` card so FDBase Mobile degrades cleanly without embedding heavy iframes.

## Permissions & Network

- **Network access**: Zero public internet egress (`egressDomains: []`); communicates strictly with the configured private-network WOPI engine and FDBase host.
- **Secrets**: `wopi_token_secret` is annotated `x-secret: true` and managed exclusively by the FDBase L1 Vault.
