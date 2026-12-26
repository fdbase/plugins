-- FDBase ext-tencent-meeting Migration 0002
-- Ensures schema app_tencent_meeting, adds org_id & space_id tenant columns across all 4 tables,
-- and enables PostgreSQL 17 FORCE ROW LEVEL SECURITY keyed on fdbase.org_id / fdbase.space_id.

CREATE SCHEMA IF NOT EXISTS app_tencent_meeting;

ALTER TABLE sync_bindings ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sync_bindings ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
UPDATE sync_bindings SET space_id = space_slug WHERE space_id = '' AND space_slug <> '';
CREATE INDEX IF NOT EXISTS idx_sync_bindings_tenant ON sync_bindings (org_id, space_id);

ALTER TABLE meeting_imports ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE meeting_imports ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
UPDATE meeting_imports SET space_id = space_slug WHERE space_id = '' AND space_slug <> '';
CREATE INDEX IF NOT EXISTS idx_meeting_imports_tenant ON meeting_imports (org_id, space_id, updated_at DESC);

ALTER TABLE webhook_events ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE webhook_events ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_webhook_events_tenant ON webhook_events (org_id, space_id, received_at DESC);

ALTER TABLE ingest_jobs ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE ingest_jobs ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
UPDATE ingest_jobs SET space_id = space_slug WHERE space_id = '' AND space_slug <> '';
CREATE INDEX IF NOT EXISTS idx_ingest_jobs_tenant ON ingest_jobs (org_id, space_id, updated_at DESC);

ALTER TABLE sync_bindings ENABLE ROW LEVEL SECURITY;
ALTER TABLE sync_bindings FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS sync_bindings_tenant_isolation ON sync_bindings;
CREATE POLICY sync_bindings_tenant_isolation ON sync_bindings
    USING (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    )
    WITH CHECK (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE meeting_imports ENABLE ROW LEVEL SECURITY;
ALTER TABLE meeting_imports FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS meeting_imports_tenant_isolation ON meeting_imports;
CREATE POLICY meeting_imports_tenant_isolation ON meeting_imports
    USING (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    )
    WITH CHECK (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE webhook_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE webhook_events FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS webhook_events_tenant_isolation ON webhook_events;
CREATE POLICY webhook_events_tenant_isolation ON webhook_events
    USING (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    )
    WITH CHECK (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

ALTER TABLE ingest_jobs ENABLE ROW LEVEL SECURITY;
ALTER TABLE ingest_jobs FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS ingest_jobs_tenant_isolation ON ingest_jobs;
CREATE POLICY ingest_jobs_tenant_isolation ON ingest_jobs
    USING (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    )
    WITH CHECK (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );
