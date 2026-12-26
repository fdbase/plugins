-- FDBase L2 App Plugin PG17 multi-tenant RLS migration for ext-scenario-sandbox.
-- Idempotent across fresh installs and upgraded schemas.

CREATE SCHEMA IF NOT EXISTS app_scenario_sandbox;

-- 1. sandbox_settings
ALTER TABLE sandbox_settings ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sandbox_settings ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_sandbox_settings_tenant
    ON sandbox_settings (org_id, space_id);
CREATE UNIQUE INDEX IF NOT EXISTS uq_sandbox_settings_tenant
    ON sandbox_settings (org_id, space_id)
    WHERE org_id <> '' AND space_id <> '';

ALTER TABLE sandbox_settings ENABLE ROW LEVEL SECURITY;
ALTER TABLE sandbox_settings FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS sandbox_settings_tenant_isolation ON sandbox_settings;
CREATE POLICY sandbox_settings_tenant_isolation ON sandbox_settings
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

-- 2. sandbox_baselines
ALTER TABLE sandbox_baselines ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sandbox_baselines ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_sandbox_baselines_tenant
    ON sandbox_baselines (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_sandbox_baselines_tenant_updated
    ON sandbox_baselines (org_id, space_id, updated_at DESC, id DESC);

ALTER TABLE sandbox_baselines ENABLE ROW LEVEL SECURITY;
ALTER TABLE sandbox_baselines FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS sandbox_baselines_tenant_isolation ON sandbox_baselines;
CREATE POLICY sandbox_baselines_tenant_isolation ON sandbox_baselines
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

-- 3. sandbox_snapshots
ALTER TABLE sandbox_snapshots ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sandbox_snapshots ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_sandbox_snapshots_tenant
    ON sandbox_snapshots (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_sandbox_snapshots_tenant_created
    ON sandbox_snapshots (org_id, space_id, created_at DESC, id DESC);

ALTER TABLE sandbox_snapshots ENABLE ROW LEVEL SECURITY;
ALTER TABLE sandbox_snapshots FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS sandbox_snapshots_tenant_isolation ON sandbox_snapshots;
CREATE POLICY sandbox_snapshots_tenant_isolation ON sandbox_snapshots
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

-- 4. sandbox_comparisons
ALTER TABLE sandbox_comparisons ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sandbox_comparisons ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_sandbox_comparisons_tenant
    ON sandbox_comparisons (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_sandbox_comparisons_tenant_created
    ON sandbox_comparisons (org_id, space_id, created_at DESC, id DESC);

ALTER TABLE sandbox_comparisons ENABLE ROW LEVEL SECURITY;
ALTER TABLE sandbox_comparisons FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS sandbox_comparisons_tenant_isolation ON sandbox_comparisons;
CREATE POLICY sandbox_comparisons_tenant_isolation ON sandbox_comparisons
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
