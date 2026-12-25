# Enterprise Mail Archive & Memory (`ext-mail-archive`)

`ext-mail-archive` is FDBase's official read-only enterprise email archive and memory sidecar (ADR-0014). It ingests business email across IMAP4rev1/v2, Microsoft 365 Graph, Gmail API, SMTP Journaling, and offline `.eml`/`.mbox` archives into an isolated PostgreSQL 17 schema (`app_ext_mail_archive`) and content-addressed S3/RustFS object storage (`L2-CAS-01`).

## Key Capabilities

- **Multi-Source Streaming Ingestion**: Supports Tencent Exmail, Alimail, NetEase Enterprise Mail (`ID` command), 263, Coremail, M365 Graph Delta, Gmail History, passive SMTP Journaling, and offline `.eml`/`.mbox` bulk imports (`CGO_ENABLED=0`, 100% permissive licenses).
- **Dual-Track Anti-Avalanche Backfill**: Prioritizes real-time (`P100`) and the latest 30 days (`P80`) so new mailboxes become searchable in seconds, while chaining 500-UID historical backfill slices (`P20`) via PG17 `FOR UPDATE SKIP LOCKED` with zero Redis/Kafka.
- **Single-Pass Streaming MIME → S3 CAS**: Bounds worker memory to `<= 4 MiB` per concurrent stream, deduplicates attachments and messages globally via SHA-256, handles `GB18030`/`GBK`/`Big5`/`Shift-JIS` and broken RFC 2047 headers, prevents spoofed `Message-ID` ACL collisions, enriches BCC on late `Sent`/`Journal` arrivals, and upgrades `sent_only` copies to `full_dkim` evidence.
- **Fail-Closed Zero-Trust Governance**: Enforces single-store multi-ACL isolation (`mail_acl_principals`), physical BCC isolation (`mail_message_bcc_secrets`), public `#channel` zero-leakage (`DECISIONS #20`), audit-before-read delegated grants, and 24-hour CAS GC cooldown.
- **Read/Write CQRS Separation**: `ext-mail-archive` holds zero SMTP send privileges; all governed outbound replies flow exclusively through `channel-email` after L1 HITL approval.

## License

Apache-2.0. Legacy `.pst`/`.ost` files must be converted out-of-process to standard `.eml` or `.mbox` before import; no GPL/AGPL libraries are linked into the binary.
