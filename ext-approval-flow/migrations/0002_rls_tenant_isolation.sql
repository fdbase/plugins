-- FDBase L2 App Plugin PG17 multi-tenant RLS & indexed audit chain migration for ext-approval-flow.
-- Idempotent across fresh installs and upgraded schemas.

CREATE SCHEMA IF NOT EXISTS app_approval_flow;

-- 1. approval_templates: tenant columns + split read/write RLS (read-only __builtin__ catalog, strict tenant writes)
ALTER TABLE approval_templates ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '__builtin__';
ALTER TABLE approval_templates ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '__builtin__';
UPDATE approval_templates SET org_id = '__builtin__', space_id = '__builtin__' WHERE is_builtin = TRUE AND (org_id = '' OR space_id = '');

ALTER TABLE approval_templates DROP CONSTRAINT IF EXISTS approval_templates_code_key;
CREATE UNIQUE INDEX IF NOT EXISTS uq_approval_templates_tenant_code
    ON approval_templates (org_id, space_id, LOWER(code));
CREATE INDEX IF NOT EXISTS idx_approval_templates_tenant
    ON approval_templates (org_id, space_id);

ALTER TABLE approval_templates ENABLE ROW LEVEL SECURITY;
ALTER TABLE approval_templates FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS approval_templates_tenant_isolation ON approval_templates;
DROP POLICY IF EXISTS approval_templates_tenant_select ON approval_templates;
CREATE POLICY approval_templates_tenant_select ON approval_templates
    FOR SELECT
    USING (
        (is_builtin = TRUE AND org_id = '__builtin__' AND space_id = '__builtin__')
        OR (
            org_id <> '' AND space_id <> ''
            AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
            AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
        )
    );
DROP POLICY IF EXISTS approval_templates_tenant_insert ON approval_templates;
CREATE POLICY approval_templates_tenant_insert ON approval_templates
    FOR INSERT
    WITH CHECK (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );
DROP POLICY IF EXISTS approval_templates_tenant_update ON approval_templates;
CREATE POLICY approval_templates_tenant_update ON approval_templates
    FOR UPDATE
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
DROP POLICY IF EXISTS approval_templates_tenant_delete ON approval_templates;
CREATE POLICY approval_templates_tenant_delete ON approval_templates
    FOR DELETE
    USING (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

-- 2. approval_requests: tenant columns + L1 HITL correlation + strict RLS
ALTER TABLE approval_requests ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE approval_requests ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE approval_requests ADD COLUMN IF NOT EXISTS l1_approval_id TEXT NOT NULL DEFAULT '';

DROP INDEX IF EXISTS uq_approval_requests_idempotency;
CREATE UNIQUE INDEX IF NOT EXISTS uq_approval_requests_tenant_idempotency
    ON approval_requests (org_id, space_id, idempotency_key)
    WHERE idempotency_key <> '';
CREATE INDEX IF NOT EXISTS idx_approval_requests_tenant
    ON approval_requests (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_approval_requests_tenant_updated
    ON approval_requests (org_id, space_id, updated_at DESC, request_id DESC);
CREATE INDEX IF NOT EXISTS idx_approval_requests_tenant_l1_approval
    ON approval_requests (org_id, space_id, l1_approval_id)
    WHERE l1_approval_id <> '';

ALTER TABLE approval_requests ENABLE ROW LEVEL SECURITY;
ALTER TABLE approval_requests FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS approval_requests_tenant_isolation ON approval_requests;
CREATE POLICY approval_requests_tenant_isolation ON approval_requests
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

-- 3. approval_audit_ledger: tenant columns + O(1) head & per-request indexes + strict RLS
ALTER TABLE approval_audit_ledger ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE approval_audit_ledger ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_approval_audit_ledger_tenant
    ON approval_audit_ledger (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_approval_audit_ledger_tenant_request_seq
    ON approval_audit_ledger (org_id, space_id, request_id, seq ASC);
CREATE INDEX IF NOT EXISTS idx_approval_audit_ledger_tenant_seq_desc
    ON approval_audit_ledger (org_id, space_id, seq DESC);

ALTER TABLE approval_audit_ledger ENABLE ROW LEVEL SECURITY;
ALTER TABLE approval_audit_ledger FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS approval_audit_ledger_tenant_isolation ON approval_audit_ledger;
CREATE POLICY approval_audit_ledger_tenant_isolation ON approval_audit_ledger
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
