-- FDBase Executive Profit Cockpit (ext-ceo-cockpit) Schema Migration 0002
-- Enforces schema existence, idempotent tenant columns, composite tenant indexes,
-- and PostgreSQL 17 Row-Level Security (FORCE RLS) across all 3 app_ceo_cockpit tables.

CREATE SCHEMA IF NOT EXISTS app_ceo_cockpit;

ALTER TABLE cockpit_settings ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE cockpit_settings ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

ALTER TABLE cockpit_analysis_runs ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE cockpit_analysis_runs ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

ALTER TABLE cockpit_brief_snapshots ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE cockpit_brief_snapshots ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE UNIQUE INDEX IF NOT EXISTS uq_cockpit_settings_tenant
    ON cockpit_settings (org_id, space_id)
    WHERE org_id <> '' AND space_id <> '';

CREATE INDEX IF NOT EXISTS idx_cockpit_analysis_runs_tenant_created
    ON cockpit_analysis_runs (org_id, space_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_cockpit_brief_snapshots_tenant_created
    ON cockpit_brief_snapshots (org_id, space_id, created_at DESC);

ALTER TABLE cockpit_settings ENABLE ROW LEVEL SECURITY;
ALTER TABLE cockpit_settings FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS cockpit_settings_tenant_isolation ON cockpit_settings;
CREATE POLICY cockpit_settings_tenant_isolation ON cockpit_settings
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

ALTER TABLE cockpit_analysis_runs ENABLE ROW LEVEL SECURITY;
ALTER TABLE cockpit_analysis_runs FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS cockpit_analysis_runs_tenant_isolation ON cockpit_analysis_runs;
CREATE POLICY cockpit_analysis_runs_tenant_isolation ON cockpit_analysis_runs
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

ALTER TABLE cockpit_brief_snapshots ENABLE ROW LEVEL SECURITY;
ALTER TABLE cockpit_brief_snapshots FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS cockpit_brief_snapshots_tenant_isolation ON cockpit_brief_snapshots;
CREATE POLICY cockpit_brief_snapshots_tenant_isolation ON cockpit_brief_snapshots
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
