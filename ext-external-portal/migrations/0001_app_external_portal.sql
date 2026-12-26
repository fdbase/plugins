-- FDBase External Partner Portal (ext-external-portal) Schema Migration 0001
-- Runs strictly inside isolated PostgreSQL 17 schema `app_external_portal`
-- (idempotent DDL only; schema provisioning is owned exclusively by the host supervisor).

CREATE TABLE IF NOT EXISTS portal_links (
    portal_id          TEXT PRIMARY KEY,
    org_id             TEXT NOT NULL DEFAULT '',
    space_id           TEXT NOT NULL DEFAULT '',
    token_id           TEXT NOT NULL UNIQUE,
    doc_id             TEXT NOT NULL DEFAULT '',
    doc_no             TEXT NOT NULL,
    doc_type           TEXT NOT NULL,
    title              TEXT NOT NULL,
    partner_name       TEXT NOT NULL,
    partner_role       TEXT NOT NULL CHECK (partner_role IN ('customer', 'supplier')),
    issuer_name        TEXT NOT NULL DEFAULT '',
    currency           TEXT NOT NULL DEFAULT '',
    total_amount       TEXT NOT NULL DEFAULT '',
    sanitized_document JSONB NOT NULL DEFAULT '{}'::jsonb,
    sanitized_lines    JSONB NOT NULL DEFAULT '[]'::jsonb,
    stripped_fields    TEXT[] NOT NULL DEFAULT '{}'::text[],
    strip_blacklist    TEXT[] NOT NULL DEFAULT '{}'::text[],
    content_hash       TEXT NOT NULL,
    status             TEXT NOT NULL CHECK (status IN ('active', 'disputed', 'signed', 'revoked', 'expired')),
    created_by         TEXT NOT NULL DEFAULT '',
    created_at         TIMESTAMPTZ NOT NULL,
    expires_at         TIMESTAMPTZ NOT NULL,
    revoked_at         TIMESTAMPTZ,
    revoked_by         TEXT NOT NULL DEFAULT '',
    revoke_reason      TEXT NOT NULL DEFAULT '',
    access_count       INT NOT NULL DEFAULT 0,
    last_accessed_at   TIMESTAMPTZ,
    last_accessed_ip   TEXT NOT NULL DEFAULT '',
    signoff            JSONB
);

CREATE INDEX IF NOT EXISTS idx_portal_links_status_created
    ON portal_links (status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_portal_links_partner_name
    ON portal_links (partner_name);
CREATE INDEX IF NOT EXISTS idx_portal_links_doc_no
    ON portal_links (doc_no);

CREATE TABLE IF NOT EXISTS portal_disputes (
    id              TEXT PRIMARY KEY,
    org_id          TEXT NOT NULL DEFAULT '',
    space_id        TEXT NOT NULL DEFAULT '',
    portal_id       TEXT NOT NULL REFERENCES portal_links(portal_id) ON DELETE CASCADE,
    line_id         TEXT NOT NULL,
    author          TEXT NOT NULL,
    reason          TEXT NOT NULL,
    expected_value  TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL CHECK (status IN ('open', 'resolved')),
    source_ip       TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL,
    resolved_at     TIMESTAMPTZ,
    resolved_by     TEXT NOT NULL DEFAULT '',
    resolution_note TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_portal_disputes_portal_created
    ON portal_disputes (portal_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_portal_disputes_status_created
    ON portal_disputes (status, created_at DESC);

CREATE TABLE IF NOT EXISTS portal_external_comments (
    id          TEXT PRIMARY KEY,
    org_id      TEXT NOT NULL DEFAULT '',
    space_id    TEXT NOT NULL DEFAULT '',
    portal_id   TEXT NOT NULL REFERENCES portal_links(portal_id) ON DELETE CASCADE,
    side        TEXT NOT NULL,
    author      TEXT NOT NULL,
    kind        TEXT NOT NULL,
    message     TEXT NOT NULL,
    receipt_ref TEXT NOT NULL DEFAULT '',
    source_ip   TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_portal_external_comments_portal_created
    ON portal_external_comments (portal_id, created_at ASC);

-- Physically isolated table for strictly internal-only remarks.
-- External guest endpoints and proof exporters NEVER query this table.
CREATE TABLE IF NOT EXISTS portal_internal_whispers (
    id         TEXT PRIMARY KEY,
    org_id     TEXT NOT NULL DEFAULT '',
    space_id   TEXT NOT NULL DEFAULT '',
    portal_id  TEXT NOT NULL REFERENCES portal_links(portal_id) ON DELETE CASCADE,
    author     TEXT NOT NULL,
    message    TEXT NOT NULL,
    visibility TEXT NOT NULL DEFAULT 'internal_only' CHECK (visibility = 'internal_only'),
    created_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_portal_internal_whispers_portal_created
    ON portal_internal_whispers (portal_id, created_at ASC);
