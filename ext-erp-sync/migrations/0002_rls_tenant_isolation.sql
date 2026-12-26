-- FDBase L2 App Plugin PG17 multi-tenant RLS & encrypted credential persistence migration for ext-erp-sync.
-- Idempotent across fresh installs and upgraded schemas.

CREATE SCHEMA IF NOT EXISTS app_erp_sync;

-- 1. erp_connections: encrypted AES-256-GCM credentials + tenant columns + strict RLS
ALTER TABLE erp_connections ADD COLUMN IF NOT EXISTS encrypted_credentials TEXT NOT NULL DEFAULT '';
ALTER TABLE erp_connections ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE erp_connections ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_erp_connections_tenant
    ON erp_connections (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_erp_connections_tenant_updated
    ON erp_connections (org_id, space_id, updated_at DESC, connection_id ASC);

ALTER TABLE erp_connections ENABLE ROW LEVEL SECURITY;
ALTER TABLE erp_connections FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS erp_connections_tenant_isolation ON erp_connections;
CREATE POLICY erp_connections_tenant_isolation ON erp_connections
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

-- 2. erp_cursors: tenant columns + strict RLS
ALTER TABLE erp_cursors ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE erp_cursors ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_erp_cursors_tenant
    ON erp_cursors (org_id, space_id);

ALTER TABLE erp_cursors ENABLE ROW LEVEL SECURITY;
ALTER TABLE erp_cursors FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS erp_cursors_tenant_isolation ON erp_cursors;
CREATE POLICY erp_cursors_tenant_isolation ON erp_cursors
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

-- 3. erp_sync_runs: tenant columns + strict RLS
ALTER TABLE erp_sync_runs ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE erp_sync_runs ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_erp_sync_runs_tenant
    ON erp_sync_runs (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_erp_sync_runs_tenant_started
    ON erp_sync_runs (org_id, space_id, started_at DESC);

ALTER TABLE erp_sync_runs ENABLE ROW LEVEL SECURITY;
ALTER TABLE erp_sync_runs FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS erp_sync_runs_tenant_isolation ON erp_sync_runs;
CREATE POLICY erp_sync_runs_tenant_isolation ON erp_sync_runs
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

-- 4. erp_records: tenant columns + strict RLS
ALTER TABLE erp_records ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE erp_records ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_erp_records_tenant
    ON erp_records (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_erp_records_tenant_updated
    ON erp_records (org_id, space_id, updated_at DESC);

ALTER TABLE erp_records ENABLE ROW LEVEL SECURITY;
ALTER TABLE erp_records FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS erp_records_tenant_isolation ON erp_records;
CREATE POLICY erp_records_tenant_isolation ON erp_records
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
