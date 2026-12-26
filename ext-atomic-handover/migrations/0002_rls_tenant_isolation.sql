-- ext-atomic-handover PostgreSQL 17 Schema Migration 0002
-- Enforces schema existence, idempotent tenant columns, composite tenant indexes,
-- and PostgreSQL 17 Row-Level Security (FORCE RLS) across all 5 app_atomic_handover tables.

CREATE SCHEMA IF NOT EXISTS app_atomic_handover;

ALTER TABLE handover_plans ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE handover_plans ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

ALTER TABLE handover_live_assets ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE handover_live_assets ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

ALTER TABLE handover_snapshots ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE handover_snapshots ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

ALTER TABLE handover_audit_logs ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE handover_audit_logs ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

ALTER TABLE handover_playbooks ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE handover_playbooks ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_handover_plans_tenant_created
    ON handover_plans (org_id, space_id, created_at DESC, plan_id ASC);

CREATE INDEX IF NOT EXISTS idx_handover_live_assets_tenant_owner
    ON handover_live_assets (org_id, space_id, current_owner_id, asset_type);

CREATE INDEX IF NOT EXISTS idx_handover_snapshots_tenant_plan
    ON handover_snapshots (org_id, space_id, plan_id);

CREATE INDEX IF NOT EXISTS idx_handover_audit_logs_tenant_plan_seq
    ON handover_audit_logs (org_id, space_id, plan_id, seq ASC);

CREATE INDEX IF NOT EXISTS idx_handover_playbooks_tenant_plan
    ON handover_playbooks (org_id, space_id, plan_id);

ALTER TABLE handover_plans ENABLE ROW LEVEL SECURITY;
ALTER TABLE handover_plans FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS handover_plans_tenant_isolation ON handover_plans;
CREATE POLICY handover_plans_tenant_isolation ON handover_plans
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

ALTER TABLE handover_live_assets ENABLE ROW LEVEL SECURITY;
ALTER TABLE handover_live_assets FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS handover_live_assets_tenant_isolation ON handover_live_assets;
CREATE POLICY handover_live_assets_tenant_isolation ON handover_live_assets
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

ALTER TABLE handover_snapshots ENABLE ROW LEVEL SECURITY;
ALTER TABLE handover_snapshots FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS handover_snapshots_tenant_isolation ON handover_snapshots;
CREATE POLICY handover_snapshots_tenant_isolation ON handover_snapshots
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

ALTER TABLE handover_audit_logs ENABLE ROW LEVEL SECURITY;
ALTER TABLE handover_audit_logs FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS handover_audit_logs_tenant_isolation ON handover_audit_logs;
CREATE POLICY handover_audit_logs_tenant_isolation ON handover_audit_logs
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

ALTER TABLE handover_playbooks ENABLE ROW LEVEL SECURITY;
ALTER TABLE handover_playbooks FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS handover_playbooks_tenant_isolation ON handover_playbooks;
CREATE POLICY handover_playbooks_tenant_isolation ON handover_playbooks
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
