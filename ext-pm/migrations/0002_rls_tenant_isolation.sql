-- FDBase Official PM Plugin (ext-pm) Schema Migration 0002
-- Enforces schema existence and PostgreSQL 17 Row-Level Security (FORCE RLS) across all 10 app_pm tables.

CREATE SCHEMA IF NOT EXISTS app_pm;

ALTER TABLE pm_boards ENABLE ROW LEVEL SECURITY;
ALTER TABLE pm_boards FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS pm_boards_tenant_isolation ON pm_boards;
CREATE POLICY pm_boards_tenant_isolation ON pm_boards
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

ALTER TABLE pm_cycles ENABLE ROW LEVEL SECURITY;
ALTER TABLE pm_cycles FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS pm_cycles_tenant_isolation ON pm_cycles;
CREATE POLICY pm_cycles_tenant_isolation ON pm_cycles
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

ALTER TABLE pm_milestones ENABLE ROW LEVEL SECURITY;
ALTER TABLE pm_milestones FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS pm_milestones_tenant_isolation ON pm_milestones;
CREATE POLICY pm_milestones_tenant_isolation ON pm_milestones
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

ALTER TABLE pm_work_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE pm_work_items FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS pm_work_items_tenant_isolation ON pm_work_items;
CREATE POLICY pm_work_items_tenant_isolation ON pm_work_items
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

ALTER TABLE pm_dependencies ENABLE ROW LEVEL SECURITY;
ALTER TABLE pm_dependencies FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS pm_dependencies_tenant_isolation ON pm_dependencies;
CREATE POLICY pm_dependencies_tenant_isolation ON pm_dependencies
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

ALTER TABLE pm_comments ENABLE ROW LEVEL SECURITY;
ALTER TABLE pm_comments FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS pm_comments_tenant_isolation ON pm_comments;
CREATE POLICY pm_comments_tenant_isolation ON pm_comments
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

ALTER TABLE pm_intake_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE pm_intake_items FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS pm_intake_items_tenant_isolation ON pm_intake_items;
CREATE POLICY pm_intake_items_tenant_isolation ON pm_intake_items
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

ALTER TABLE pm_external_links ENABLE ROW LEVEL SECURITY;
ALTER TABLE pm_external_links FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS pm_external_links_tenant_isolation ON pm_external_links;
CREATE POLICY pm_external_links_tenant_isolation ON pm_external_links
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

ALTER TABLE pm_risk_snapshots ENABLE ROW LEVEL SECURITY;
ALTER TABLE pm_risk_snapshots FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS pm_risk_snapshots_tenant_isolation ON pm_risk_snapshots;
CREATE POLICY pm_risk_snapshots_tenant_isolation ON pm_risk_snapshots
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

ALTER TABLE pm_activity_log ENABLE ROW LEVEL SECURITY;
ALTER TABLE pm_activity_log FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS pm_activity_log_tenant_isolation ON pm_activity_log;
CREATE POLICY pm_activity_log_tenant_isolation ON pm_activity_log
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
