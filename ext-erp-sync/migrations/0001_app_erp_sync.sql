-- ext-erp-sync isolated PostgreSQL 17 schema tables (executed with search_path = app_erp_sync).
-- Strictly idempotent. Never creates schemas, never references public, never defines cross-schema FKs.
-- Plaintext credentials (passwords, app secrets, tokens, raw DSNs) are NEVER persisted in display columns.

CREATE TABLE IF NOT EXISTS erp_connections (
    connection_id      TEXT PRIMARY KEY,
    name               TEXT NOT NULL,
    adapter_kind       TEXT NOT NULL,
    endpoint_url       TEXT NOT NULL DEFAULT '',
    database_label     TEXT NOT NULL DEFAULT '',
    account_id         TEXT NOT NULL DEFAULT '',
    username           TEXT NOT NULL DEFAULT '',
    secret_ref         TEXT NOT NULL DEFAULT '',
    secret_mask        TEXT NOT NULL DEFAULT '',
    has_secret         BOOLEAN NOT NULL DEFAULT FALSE,
    default_entity     TEXT NOT NULL DEFAULT 'customers',
    source_view_or_form TEXT NOT NULL DEFAULT '',
    cursor_field       TEXT NOT NULL DEFAULT 'updated_at',
    field_mapping      JSONB NOT NULL DEFAULT '{}'::jsonb,
    rate_limit_rpm     INT NOT NULL DEFAULT 60,
    timeout_seconds    INT NOT NULL DEFAULT 30,
    enabled            BOOLEAN NOT NULL DEFAULT TRUE,
    last_test_status   TEXT NOT NULL DEFAULT 'untested',
    last_test_message  TEXT NOT NULL DEFAULT '',
    last_tested_at     TIMESTAMPTZ,
    created_by         TEXT NOT NULL DEFAULT '',
    created_at         TIMESTAMPTZ NOT NULL,
    updated_at         TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_erp_connections_kind_updated
    ON erp_connections (adapter_kind, updated_at DESC);

CREATE TABLE IF NOT EXISTS erp_cursors (
    connection_id  TEXT NOT NULL REFERENCES erp_connections (connection_id) ON DELETE CASCADE,
    entity_type    TEXT NOT NULL,
    last_cursor    TEXT NOT NULL DEFAULT '',
    last_synced_at TIMESTAMPTZ,
    last_run_id    TEXT NOT NULL DEFAULT '',
    records_total  BIGINT NOT NULL DEFAULT 0,
    updated_at     TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (connection_id, entity_type)
);

CREATE TABLE IF NOT EXISTS erp_sync_runs (
    run_id           TEXT PRIMARY KEY,
    connection_id    TEXT NOT NULL REFERENCES erp_connections (connection_id) ON DELETE CASCADE,
    connection_name  TEXT NOT NULL DEFAULT '',
    adapter_kind     TEXT NOT NULL DEFAULT '',
    entity_type      TEXT NOT NULL,
    dry_run          BOOLEAN NOT NULL DEFAULT TRUE,
    status           TEXT NOT NULL DEFAULT 'completed',
    cursor_before    TEXT NOT NULL DEFAULT '',
    cursor_after     TEXT NOT NULL DEFAULT '',
    created_count    INT NOT NULL DEFAULT 0,
    updated_count    INT NOT NULL DEFAULT 0,
    unchanged_count  INT NOT NULL DEFAULT 0,
    conflict_count   INT NOT NULL DEFAULT 0,
    error_count      INT NOT NULL DEFAULT 0,
    sample_diffs     JSONB NOT NULL DEFAULT '[]'::jsonb,
    row_errors       JSONB NOT NULL DEFAULT '[]'::jsonb,
    reconciliation   JSONB NOT NULL DEFAULT '{}'::jsonb,
    triggered_by     TEXT NOT NULL DEFAULT '',
    started_at       TIMESTAMPTZ NOT NULL,
    finished_at      TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_erp_sync_runs_conn_started
    ON erp_sync_runs (connection_id, started_at DESC);

CREATE INDEX IF NOT EXISTS idx_erp_sync_runs_started
    ON erp_sync_runs (started_at DESC);

CREATE TABLE IF NOT EXISTS erp_records (
    record_id            TEXT PRIMARY KEY,
    connection_id        TEXT NOT NULL REFERENCES erp_connections (connection_id) ON DELETE CASCADE,
    entity_type          TEXT NOT NULL,
    external_id          TEXT NOT NULL,
    code                 TEXT NOT NULL DEFAULT '',
    name                 TEXT NOT NULL DEFAULT '',
    status               TEXT NOT NULL DEFAULT 'active',
    currency             TEXT NOT NULL DEFAULT 'CNY',
    amount_cents         BIGINT NOT NULL DEFAULT 0,
    quantity             BIGINT NOT NULL DEFAULT 0,
    record_date          TEXT NOT NULL DEFAULT '',
    source_updated_at    TEXT NOT NULL DEFAULT '',
    content_sha256       TEXT NOT NULL,
    version              INT NOT NULL DEFAULT 1,
    local_modified       BOOLEAN NOT NULL DEFAULT FALSE,
    payload              JSONB NOT NULL DEFAULT '{}'::jsonb,
    conflict_state       TEXT NOT NULL DEFAULT 'none',
    conflict_reason      TEXT NOT NULL DEFAULT '',
    conflict_payload     JSONB,
    conflict_amount_cents BIGINT NOT NULL DEFAULT 0,
    conflict_sha256      TEXT NOT NULL DEFAULT '',
    conflict_detected_at TIMESTAMPTZ,
    resolved_at          TIMESTAMPTZ,
    resolved_by          TEXT NOT NULL DEFAULT '',
    resolution           TEXT NOT NULL DEFAULT '',
    last_run_id          TEXT NOT NULL DEFAULT '',
    created_at           TIMESTAMPTZ NOT NULL,
    updated_at           TIMESTAMPTZ NOT NULL,
    UNIQUE (connection_id, entity_type, external_id)
);

CREATE INDEX IF NOT EXISTS idx_erp_records_conn_entity_updated
    ON erp_records (connection_id, entity_type, updated_at DESC);

CREATE INDEX IF NOT EXISTS idx_erp_records_conflict
    ON erp_records (conflict_state, updated_at DESC);
