# External Partner Portal (`ext-external-portal`)

Login-free, tamper-evident reconciliation portal for external customers and suppliers. Issue time-limited HMAC-SHA256 links for quotations, purchase orders, delivery notes, or monthly statements, automatically strip confidential internal pricing fields, isolate internal-only team notes from partner comments, and capture immutable e-signoff certificates with SHA-256 document snapshots.

## Key Capabilities

- **Signed Login-Free Links with Instant Revocation**: Issue expiring HMAC-SHA256 portal tokens bound to a single business document and revoke them at any time.
- **Physical Stripping of Confidential Fields**: Recursively removes sensitive keys (default: `cost_price`, `unit_cost`, `margin`, `profit`, `internal_notes`, `bottom_price`, plus custom blacklist fields) across top-level metadata and nested line items before storing or serving external views.
- **Line-Item Disputes & Receipt Notes**: External partners can inspect sanitized documents, flag line-item discrepancies with expected values, and submit payment or delivery receipt references.
- **Immutable E-Signoff & Audit Proof**: One-click signoff records signer identity, UTC timestamp, source IP, canonical SHA-256 document snapshot, and an HMAC-verifiable proof digest—immediately locking the document against further external changes.
- **Dual-Track Internal Whispers vs. External Comments**: Internal-only notes (`internal_whispers`) are physically isolated from partner-facing collaboration (`external_comments`) and are never returned by external APIs, HTML pages, or exported partner proofs.
- **Zero External Assets & Concurrency Safe**: Self-contained XSS-escaped HTML5 portal page with zero CDN dependencies, `sync.RWMutex` concurrency safety, and optional atomic JSON file persistence (`os.CreateTemp` + rename).

## Tools

| Tool | Risk Level | Access | Description |
| --- | --- | --- | --- |
| `portal.create_link` | `L1` | Write | Sanitizes document fields and issues a signed, expiring reconciliation link. |
| `portal.revoke_link` | `L1` | Write | Immediately revokes an existing link while preserving audit/signoff history. |
| `portal.get_status` | `L0` | Read-only | Returns full internal status including access counts, disputes, external comments, internal whispers, and signoff record. |
| `portal.add_internal_whisper` | `L1` | Write | Appends an internal-only note invisible to external partners. |
| `portal.list_disputes` | `L0` | Read-only | Lists line-item disputes for a specific portal or across all portals. |
| `portal.export_proof` | `L0` | Read-only | Exports a verifiable e-signoff proof bundle (canonical SHA-256 snapshot + HMAC proof signature). |

## External Guest HTTP Routes (via `http.invoke`)

Authenticate external calls via `?token=<token>`, `X-Portal-Token: <token>`, or `Authorization: Bearer <token>`.

| Method & Path | Description |
| --- | --- |
| `GET /healthz` | Health & readiness probe. |
| `GET /portal` | Self-contained, XSS-safe HTML5 partner reconciliation page. |
| `GET /api/portal` | Sanitized JSON view of the document, line items, disputes, external comments, and signoff state. |
| `POST /api/disputes` | Submit a line-item dispute (`line_id`, `author`, `reason`, optional `expected_value`). |
| `POST /api/comments` | Submit an external comment or receipt note (`author`, `kind`: `comment`\|`receipt`, `message`, optional `receipt_ref`). |
| `POST /api/signoff` | Perform one-click e-signoff (`signer_name`, optional `signer_title`, `signer_contact`, `statement`) and lock the document. |

## Tool Example

### `portal.create_link`

**Input**
```json
{
  "doc_no": "ST-2026-12-001",
  "doc_type": "monthly_statement",
  "title": "December 2026 Monthly Statement",
  "partner_name": "Acme Trading GmbH",
  "partner_role": "customer",
  "issuer_name": "StarCore Manufacturing Co.",
  "currency": "USD",
  "total_amount": "14250.00",
  "ttl_hours": 168,
  "document": {
    "billing_period": "2026-12",
    "cost_price": 8200.00,
    "internal_notes": "Do not discount below 13800"
  },
  "line_items": [
    {
      "line_id": "L1",
      "sku": "BL-400",
      "name": "Industrial Motor BL-400",
      "qty": 500,
      "unit_price": 18.50,
      "amount": 9250.00,
      "unit_cost": 11.20,
      "margin": "39.5%"
    }
  ]
}
```

**Output**
```json
{
  "portal_id": "ptl_9f2a...",
  "doc_no": "ST-2026-12-001",
  "status": "active",
  "portal_url": "http://127.0.0.1:8080/api/v1/ext/ext-external-portal/portal?token=...",
  "content_hash": "8c3e...",
  "stripped_fields": ["cost_price", "internal_notes", "line_items[0].margin", "line_items[0].unit_cost"]
}
```

## Security & Network

- **100% Offline (`egressDomains: []`)**: Pure Go standard library + `extsdk`; zero outbound network connections required.
- **Secret Hygiene**: `signing_secret` is declared with `"x-secret": true` and scrubbed from all error responses and logs.
- **License**: Apache-2.0.
