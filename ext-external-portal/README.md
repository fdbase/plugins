# External Partner Portal (`ext-external-portal`)

FDBase L2 App Plugin providing a login-free, tamper-evident reconciliation portal for external customers and suppliers alongside an embedded Tone UI v1.3 internal workbench (`/apps/ext-external-portal`). Issue time-limited HMAC-SHA256 links for quotations, purchase orders, delivery notes, or monthly statements, automatically strip confidential internal pricing fields, physically isolate internal-only team notes from partner comments, and capture immutable e-signoff certificates with SHA-256 document snapshots.

## Key Capabilities

- **L2 Pure-External App Architecture**: Connects over `unix_socket` (with `reverse_ws` / `streamable_http` fallback), persists to an isolated PostgreSQL 17 `app_external_portal` schema via `FDBASE_PLUGIN_DATABASE_URL` (auto-falling back to in-memory / atomic JSON file persistence when no DSN is configured), and serves a zero-CDN embedded Tone UI v1.3 workbench at `/apps/ext-external-portal`.
- **Signed Login-Free Links with Instant Revocation**: Issue expiring HMAC-SHA256 portal tokens bound to a single business document and revoke them at any time.
- **Physical Stripping of Confidential Fields**: Recursively removes sensitive keys (default: `cost_price`, `unit_cost`, `margin`, `profit`, `internal_notes`, `bottom_price`, plus custom blacklist fields) across top-level metadata and nested line items before persisting or serving external views.
- **Line-Item Disputes & Receipt Notes**: External partners can inspect sanitized documents, flag line-item discrepancies with expected values, and submit payment or delivery receipt references; internal staff can track and mark disputes resolved from the workbench.
- **Immutable E-Signoff & Audit Proof**: One-click signoff records signer identity, UTC timestamp, source IP, canonical SHA-256 document snapshot, and an HMAC-verifiable proof digest—immediately locking the document against further external changes.
- **Dual-Track Internal Whispers vs. External Comments**: Internal-only notes (`portal_internal_whispers` table / `internal_whispers`) are physically isolated from partner-facing collaboration (`portal_external_comments`) and are never queried or returned by external APIs, SSR HTML pages, or exported partner proofs.

## Storage & Runtime (L2)

- **Isolated PG17 Schema**: `app_external_portal` (`migrations/0001_app_external_portal.sql`, automatically applied on startup with `search_path=app_external_portal`; zero `public` schema access).
  - Tables: `portal_links`, `portal_disputes`, `portal_external_comments`, `portal_internal_whispers` (physically separate internal-only table).
- **Environment Variables**:
  - `FDBASE_PLUGIN_DATABASE_URL` (or `FDBASE_APP_DSN`): PostgreSQL 17 connection string for `app_external_portal`. When unset, automatically falls back to in-memory (or `PORTAL_DATA_DIR` atomic JSON file) mode.
  - `FDBASE_WIRE_TRANSPORT` (default `unix_socket`), `FDBASE_WIRE_SOCKET`, `FDBASE_WIRE_URL` / `FDBASE_WIRE_ENDPOINT`, `FDBASE_PLUGIN_TOKEN`.
  - `PORTAL_SIGNING_SECRET`, `PORTAL_PUBLIC_BASE_URL`, `PORTAL_DEFAULT_TTL_HOURS`, `PORTAL_DATA_DIR`, `PORTAL_EXTRA_STRIP_FIELDS`, `PORTAL_LISTEN_ADDR`.
- **Embedded Workbench**: Registered at `nav.workspace` & `view.route` (`/apps/ext-external-portal`, Tone UI v1.3, `<= 35 KiB` gzip, sandboxed iframe `api_proxy` MessageChannel + standalone fallback).

## Tools

| Tool | Risk Level | Access | Description |
| --- | --- | --- | --- |
| `portal.create_link` | `L1` | Write | Sanitizes document fields and issues a signed, expiring reconciliation link. |
| `portal.revoke_link` | `L1` | Write | Immediately revokes an existing link while preserving audit/signoff history. |
| `portal.get_status` | `L0` | Read-only | Returns full internal status including access counts, disputes, external comments, internal whispers, and signoff record. |
| `portal.add_internal_whisper` | `L1` | Write | Appends an internal-only note invisible to external partners. |
| `portal.list_disputes` | `L0` | Read-only | Lists line-item disputes for a specific portal or across all portals. |
| `portal.export_proof` | `L0` | Read-only | Exports a verifiable e-signoff proof bundle (canonical SHA-256 snapshot + HMAC proof signature). |

## HTTP Routes (via `http.invoke` & `http.assets`)

### Embedded Workbench Assets (`/apps/ext-external-portal/*`)
- `GET /apps/ext-external-portal` (`index.html`, `styles.css`, `rpc.js`, `app.js`) — Tone UI v1.3 internal workbench SPA.

### Internal Workbench REST APIs (`/api/v1/ext/routes/ext-external-portal/*`)
Requires an authenticated internal FDBase principal (`channel_public` and unauthenticated callers are rejected).

| Method & Path | Description |
| --- | --- |
| `GET /portals` | List issued portals with status/role/keyword filters and aggregate KPI summary. |
| `POST /portals` | Strip confidential fields and issue a new signed reconciliation link. |
| `GET /portals/{id}` | Inspect full internal record including stripped field audit paths and internal whispers. |
| `POST /portals/{id}/revoke` | Immediately revoke external link access while preserving history. |
| `POST /portals/{id}/whispers` | Append an internal-only note (physically isolated from external partners). |
| `GET /disputes` | List cross-portal or single-portal disputes (`portal_id`, `status`). |
| `POST /portals/{id}/disputes/{dispute_id}/resolve` | Mark a line-item dispute resolved with a resolution note. |
| `GET /portals/{id}/proof` | Export and cryptographically verify the signoff proof bundle (`?allow_unsigned=true` optional). |

### External Guest Routes (Token-Authenticated, Zero Host Session)
Authenticate external calls via `?token=<token>`, `X-Portal-Token: <token>`, or `Authorization: Bearer <token>`.

| Method & Path | Description |
| --- | --- |
| `GET /healthz` | Health & readiness probe (reports `schema`, `storage_mode`, and `active_portals`). |
| `GET /portal` | Self-contained, XSS-safe HTML5 partner reconciliation page (`/p`, `/view` aliases). |
| `GET /api/portal` | Sanitized JSON view of the document, line items, disputes, external comments, and signoff state. |
| `POST /api/disputes` | Submit a line-item dispute (`line_id`, `author`, `reason`, optional `expected_value`). |
| `POST /api/comments` | Submit an external comment or receipt note (`author`, `kind`: `comment`\|`receipt`, `message`, optional `receipt_ref`). |
| `POST /api/signoff` | Perform one-click e-signoff (`signer_name`, optional `signer_title`, `signer_contact`, `statement`) and lock the document. |

## Security & Network

- **100% Offline (`egressDomains: []`)**: Zero outbound network connections and zero external CDN/font links in both guest SSR HTML and internal workbench SPA.
- **Secret Hygiene**: `signing_secret` is declared with `"x-secret": true`; tokens, signing secrets, and PostgreSQL DSNs are scrubbed from all logs and error responses.
- **License**: Apache-2.0.
