-- FDBase Batch Document Matrix (ext-matrix-extractor) Schema Migration 0001
-- Runs strictly inside isolated PostgreSQL 17 schema `app_matrix_extractor`
-- (idempotent DDL, schema-scoped tables only, zero cross-schema foreign keys).

CREATE TABLE IF NOT EXISTS matrix_tasks (
    matrix_id       TEXT PRIMARY KEY,
    org_id          TEXT NOT NULL DEFAULT '',
    space_id        TEXT NOT NULL DEFAULT '',
    name            TEXT NOT NULL,
    description     TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'completed',
    columns_json    JSONB NOT NULL DEFAULT '[]'::jsonb,
    stats_json      JSONB NOT NULL DEFAULT '{}'::jsonb,
    last_audit_json JSONB,
    document_count  INTEGER NOT NULL DEFAULT 0,
    column_count    INTEGER NOT NULL DEFAULT 0,
    high_risk_rows  INTEGER NOT NULL DEFAULT 0,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_matrix_tasks_updated
    ON matrix_tasks (updated_at DESC, matrix_id DESC);

CREATE TABLE IF NOT EXISTS matrix_rows (
    matrix_id     TEXT NOT NULL REFERENCES matrix_tasks(matrix_id) ON DELETE CASCADE,
    org_id        TEXT NOT NULL DEFAULT '',
    space_id      TEXT NOT NULL DEFAULT '',
    doc_id        TEXT NOT NULL,
    row_order     INTEGER NOT NULL DEFAULT 0,
    filename      TEXT NOT NULL DEFAULT '',
    title         TEXT NOT NULL DEFAULT '',
    page_count    INTEGER NOT NULL DEFAULT 0,
    risk_level    TEXT NOT NULL DEFAULT 'none'
                  CHECK (risk_level IN ('none', 'low', 'medium', 'high')),
    metadata_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    PRIMARY KEY (matrix_id, doc_id)
);

CREATE INDEX IF NOT EXISTS idx_matrix_rows_order
    ON matrix_rows (matrix_id, row_order ASC);

CREATE TABLE IF NOT EXISTS matrix_cells (
    matrix_id         TEXT NOT NULL,
    org_id            TEXT NOT NULL DEFAULT '',
    space_id          TEXT NOT NULL DEFAULT '',
    doc_id            TEXT NOT NULL,
    column_key        TEXT NOT NULL,
    value             TEXT NOT NULL DEFAULT '',
    normalized_number DOUBLE PRECISION,
    currency          TEXT NOT NULL DEFAULT '',
    clause_present    BOOLEAN,
    found             BOOLEAN NOT NULL DEFAULT FALSE,
    confidence        DOUBLE PRECISION NOT NULL DEFAULT 0,
    page_number       INTEGER NOT NULL DEFAULT 0,
    char_start        INTEGER NOT NULL DEFAULT 0,
    char_end          INTEGER NOT NULL DEFAULT 0,
    source_snippet    TEXT NOT NULL DEFAULT '',
    manually_edited   BOOLEAN NOT NULL DEFAULT FALSE,
    edit_note         TEXT NOT NULL DEFAULT '',
    edited_by         TEXT NOT NULL DEFAULT '',
    edited_at         TIMESTAMPTZ,
    PRIMARY KEY (matrix_id, doc_id, column_key),
    FOREIGN KEY (matrix_id, doc_id) REFERENCES matrix_rows(matrix_id, doc_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_matrix_cells_matrix_col
    ON matrix_cells (matrix_id, column_key);

CREATE TABLE IF NOT EXISTS matrix_audit_findings (
    id                BIGSERIAL PRIMARY KEY,
    org_id            TEXT NOT NULL DEFAULT '',
    space_id          TEXT NOT NULL DEFAULT '',
    matrix_id         TEXT NOT NULL REFERENCES matrix_tasks(matrix_id) ON DELETE CASCADE,
    rule_id           TEXT NOT NULL,
    rule_name         TEXT NOT NULL DEFAULT '',
    doc_id            TEXT NOT NULL,
    filename          TEXT NOT NULL DEFAULT '',
    column_key        TEXT NOT NULL,
    severity          TEXT NOT NULL
                      CHECK (severity IN ('low', 'medium', 'high')),
    message           TEXT NOT NULL DEFAULT '',
    actual_value      TEXT NOT NULL DEFAULT '',
    normalized_number DOUBLE PRECISION,
    page_number       INTEGER NOT NULL DEFAULT 0,
    char_start        INTEGER NOT NULL DEFAULT 0,
    char_end          INTEGER NOT NULL DEFAULT 0,
    source_snippet    TEXT NOT NULL DEFAULT '',
    generated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_matrix_audit_findings_matrix_sev
    ON matrix_audit_findings (matrix_id, severity);

CREATE TABLE IF NOT EXISTS matrix_cell_edits (
    id             BIGSERIAL PRIMARY KEY,
    org_id         TEXT NOT NULL DEFAULT '',
    space_id       TEXT NOT NULL DEFAULT '',
    matrix_id      TEXT NOT NULL REFERENCES matrix_tasks(matrix_id) ON DELETE CASCADE,
    doc_id         TEXT NOT NULL,
    column_key     TEXT NOT NULL,
    previous_value TEXT NOT NULL DEFAULT '',
    new_value      TEXT NOT NULL DEFAULT '',
    edit_note      TEXT NOT NULL DEFAULT '',
    edited_by      TEXT NOT NULL DEFAULT '',
    edited_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_matrix_cell_edits_matrix_time
    ON matrix_cell_edits (matrix_id, edited_at DESC);
