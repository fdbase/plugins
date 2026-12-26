-- FDBase External Partner Portal (ext-external-portal) Schema Migration 0002
-- Enforces schema existence, tenant columns, composite tenant indexes, and PG17 FORCE RLS
-- across all 4 app_external_portal tables. Idempotent across fresh installs and upgrades.

CREATE SCHEMA IF NOT EXISTS app_external_portal;

-- 1. portal_links
ALTER TABLE portal_links ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE portal_links ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_portal_links_tenant
    ON portal_links (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_portal_links_tenant_created
    ON portal_links (org_id, space_id, created_at DESC);

ALTER TABLE portal_links ENABLE ROW LEVEL SECURITY;
ALTER TABLE portal_links FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS portal_links_tenant_isolation ON portal_links;
CREATE POLICY portal_links_tenant_isolation ON portal_links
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

-- 2. portal_disputes
ALTER TABLE portal_disputes ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE portal_disputes ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_portal_disputes_tenant
    ON portal_disputes (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_portal_disputes_tenant_portal
    ON portal_disputes (org_id, space_id, portal_id, created_at DESC);

ALTER TABLE portal_disputes ENABLE ROW LEVEL SECURITY;
ALTER TABLE portal_disputes FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS portal_disputes_tenant_isolation ON portal_disputes;
CREATE POLICY portal_disputes_tenant_isolation ON portal_disputes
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

-- 3. portal_external_comments
ALTER TABLE portal_external_comments ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE portal_external_comments ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_portal_external_comments_tenant
    ON portal_external_comments (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_portal_external_comments_tenant_portal
    ON portal_external_comments (org_id, space_id, portal_id, created_at ASC);

ALTER TABLE portal_external_comments ENABLE ROW LEVEL SECURITY;
ALTER TABLE portal_external_comments FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS portal_external_comments_tenant_isolation ON portal_external_comments;
CREATE POLICY portal_external_comments_tenant_isolation ON portal_external_comments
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

-- 4. portal_internal_whispers
ALTER TABLE portal_internal_whispers ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE portal_internal_whispers ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_portal_internal_whispers_tenant
    ON portal_internal_whispers (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_portal_internal_whispers_tenant_portal
    ON portal_internal_whispers (org_id, space_id, portal_id, created_at ASC);

ALTER TABLE portal_internal_whispers ENABLE ROW LEVEL SECURITY;
ALTER TABLE portal_internal_whispers FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS portal_internal_whispers_tenant_isolation ON portal_internal_whispers;
CREATE POLICY portal_internal_whispers_tenant_isolation ON portal_internal_whispers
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
