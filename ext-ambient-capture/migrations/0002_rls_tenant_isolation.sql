-- FDBase Instant Capture & Auto-Fill Plugin (ext-ambient-capture) Migration 0002
-- Enforces PG17 multi-tenant Row-Level Security (RLS) on all app_ambient_capture tables.

CREATE SCHEMA IF NOT EXISTS app_ambient_capture;

ALTER TABLE capture_drafts ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE capture_drafts ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

DROP INDEX IF EXISTS uq_capture_drafts_idempotency;
CREATE UNIQUE INDEX IF NOT EXISTS uq_capture_drafts_idempotency
    ON capture_drafts (org_id, space_id, idempotency_key)
    WHERE idempotency_key <> '';

CREATE INDEX IF NOT EXISTS idx_capture_drafts_tenant
    ON capture_drafts (org_id, space_id);

CREATE INDEX IF NOT EXISTS idx_capture_drafts_tenant_created
    ON capture_drafts (org_id, space_id, created_at DESC);

ALTER TABLE capture_drafts ENABLE ROW LEVEL SECURITY;
ALTER TABLE capture_drafts FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS capture_drafts_tenant_isolation ON capture_drafts;
CREATE POLICY capture_drafts_tenant_isolation ON capture_drafts
    USING (
        org_id <> ''
        AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    )
    WITH CHECK (
        org_id <> ''
        AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );
