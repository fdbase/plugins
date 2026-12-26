-- FDBase L2 App Plugin PG17 multi-tenant RLS migration for ext-ai-exam-bench.
-- Idempotent across fresh installs and upgraded schemas.

CREATE SCHEMA IF NOT EXISTS app_ai_exam_bench;

-- 1. exam_suites (split read/write RLS: shared read-only __builtin__ starter suites + tenant-owned custom suites)
ALTER TABLE exam_suites ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '__builtin__';
ALTER TABLE exam_suites ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '__builtin__';
UPDATE exam_suites
SET org_id = '__builtin__', space_id = '__builtin__'
WHERE is_builtin = TRUE AND (org_id = '' OR space_id = '');

ALTER TABLE exam_suites DROP CONSTRAINT IF EXISTS exam_suites_pkey;
ALTER TABLE exam_suites DROP CONSTRAINT IF EXISTS exam_suites_slug_key;
CREATE UNIQUE INDEX IF NOT EXISTS uq_exam_suites_tenant_id
    ON exam_suites (org_id, space_id, id);
CREATE UNIQUE INDEX IF NOT EXISTS uq_exam_suites_tenant_slug
    ON exam_suites (org_id, space_id, slug);
CREATE INDEX IF NOT EXISTS idx_exam_suites_tenant
    ON exam_suites (org_id, space_id);

ALTER TABLE exam_suites ENABLE ROW LEVEL SECURITY;
ALTER TABLE exam_suites FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS exam_suites_tenant_isolation ON exam_suites;
DROP POLICY IF EXISTS exam_suites_tenant_select ON exam_suites;
CREATE POLICY exam_suites_tenant_select ON exam_suites
    FOR SELECT
    USING (
        (org_id = '__builtin__' AND space_id = '__builtin__')
        OR (
            org_id <> '' AND space_id <> ''
            AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
            AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
        )
    );
DROP POLICY IF EXISTS exam_suites_tenant_insert ON exam_suites;
CREATE POLICY exam_suites_tenant_insert ON exam_suites
    FOR INSERT
    WITH CHECK (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );
DROP POLICY IF EXISTS exam_suites_tenant_update ON exam_suites;
CREATE POLICY exam_suites_tenant_update ON exam_suites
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
DROP POLICY IF EXISTS exam_suites_tenant_delete ON exam_suites;
CREATE POLICY exam_suites_tenant_delete ON exam_suites
    FOR DELETE
    USING (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

-- 2. exam_runs
ALTER TABLE exam_runs ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE exam_runs ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

DROP INDEX IF EXISTS uq_exam_runs_idempotency;
CREATE UNIQUE INDEX IF NOT EXISTS uq_exam_runs_tenant_idempotency
    ON exam_runs (org_id, space_id, idempotency_key)
    WHERE idempotency_key <> '';
CREATE INDEX IF NOT EXISTS idx_exam_runs_tenant
    ON exam_runs (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_exam_runs_tenant_suite_created
    ON exam_runs (org_id, space_id, suite_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_exam_runs_tenant_verdict_created
    ON exam_runs (org_id, space_id, verdict, created_at DESC);

ALTER TABLE exam_runs ENABLE ROW LEVEL SECURITY;
ALTER TABLE exam_runs FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS exam_runs_tenant_isolation ON exam_runs;
CREATE POLICY exam_runs_tenant_isolation ON exam_runs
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

-- 3. exam_certifications
ALTER TABLE exam_certifications ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE exam_certifications ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_exam_certs_tenant
    ON exam_certifications (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_exam_certs_tenant_run_created
    ON exam_certifications (org_id, space_id, run_id, created_at DESC);

ALTER TABLE exam_certifications ENABLE ROW LEVEL SECURITY;
ALTER TABLE exam_certifications FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS exam_certifications_tenant_isolation ON exam_certifications;
CREATE POLICY exam_certifications_tenant_isolation ON exam_certifications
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
