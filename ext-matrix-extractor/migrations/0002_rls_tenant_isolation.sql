-- FDBase Batch Document Matrix (ext-matrix-extractor) Schema Migration 0002
-- Enforces schema existence, tenant columns, composite tenant indexes, and PG17 FORCE RLS
-- across all 5 app_matrix_extractor tables. Idempotent across fresh installs and upgrades.

CREATE SCHEMA IF NOT EXISTS app_matrix_extractor;

-- 1. matrix_tasks
ALTER TABLE matrix_tasks ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE matrix_tasks ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_matrix_tasks_tenant
    ON matrix_tasks (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_matrix_tasks_tenant_updated
    ON matrix_tasks (org_id, space_id, updated_at DESC, matrix_id DESC);

ALTER TABLE matrix_tasks ENABLE ROW LEVEL SECURITY;
ALTER TABLE matrix_tasks FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS matrix_tasks_tenant_isolation ON matrix_tasks;
CREATE POLICY matrix_tasks_tenant_isolation ON matrix_tasks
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

-- 2. matrix_rows
ALTER TABLE matrix_rows ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE matrix_rows ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_matrix_rows_tenant
    ON matrix_rows (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_matrix_rows_tenant_matrix_order
    ON matrix_rows (org_id, space_id, matrix_id, row_order ASC);

ALTER TABLE matrix_rows ENABLE ROW LEVEL SECURITY;
ALTER TABLE matrix_rows FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS matrix_rows_tenant_isolation ON matrix_rows;
CREATE POLICY matrix_rows_tenant_isolation ON matrix_rows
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

-- 3. matrix_cells
ALTER TABLE matrix_cells ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE matrix_cells ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_matrix_cells_tenant
    ON matrix_cells (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_matrix_cells_tenant_matrix_col
    ON matrix_cells (org_id, space_id, matrix_id, column_key);

ALTER TABLE matrix_cells ENABLE ROW LEVEL SECURITY;
ALTER TABLE matrix_cells FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS matrix_cells_tenant_isolation ON matrix_cells;
CREATE POLICY matrix_cells_tenant_isolation ON matrix_cells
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

-- 4. matrix_audit_findings
ALTER TABLE matrix_audit_findings ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE matrix_audit_findings ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_matrix_audit_findings_tenant
    ON matrix_audit_findings (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_matrix_audit_findings_tenant_matrix_sev
    ON matrix_audit_findings (org_id, space_id, matrix_id, severity);

ALTER TABLE matrix_audit_findings ENABLE ROW LEVEL SECURITY;
ALTER TABLE matrix_audit_findings FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS matrix_audit_findings_tenant_isolation ON matrix_audit_findings;
CREATE POLICY matrix_audit_findings_tenant_isolation ON matrix_audit_findings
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

-- 5. matrix_cell_edits
ALTER TABLE matrix_cell_edits ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE matrix_cell_edits ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_matrix_cell_edits_tenant
    ON matrix_cell_edits (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_matrix_cell_edits_tenant_matrix_time
    ON matrix_cell_edits (org_id, space_id, matrix_id, edited_at DESC);

ALTER TABLE matrix_cell_edits ENABLE ROW LEVEL SECURITY;
ALTER TABLE matrix_cell_edits FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS matrix_cell_edits_tenant_isolation ON matrix_cell_edits;
CREATE POLICY matrix_cell_edits_tenant_isolation ON matrix_cell_edits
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
