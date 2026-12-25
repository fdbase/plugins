-- FDBase ext-tencent-meeting isolated PostgreSQL 17 schema (`app_tencent_meeting`)
-- Zero plaintext secrets stored in database; credentials live in FDBase L1 Vault (`x-secret: true`).

CREATE TABLE IF NOT EXISTS sync_bindings (
    id                  TEXT PRIMARY KEY,
    org_id              TEXT NOT NULL DEFAULT '',
    space_slug          TEXT NOT NULL UNIQUE,
    auth_mode           TEXT NOT NULL DEFAULT 'manual_only',
    sync_cursor         TEXT NOT NULL DEFAULT '',
    last_sync_at        TIMESTAMPTZ,
    quota_blocked_until TIMESTAMPTZ,
    status              TEXT NOT NULL DEFAULT 'active',
    config_meta         JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS meeting_imports (
    id              TEXT PRIMARY KEY,
    space_slug      TEXT NOT NULL,
    canonical_key   TEXT NOT NULL,
    record_file_id  TEXT NOT NULL DEFAULT '',
    sharing_id      TEXT NOT NULL DEFAULT '',
    meeting_id      TEXT NOT NULL DEFAULT '',
    quality_rank    INTEGER NOT NULL DEFAULT 0,
    content_sha256  TEXT NOT NULL DEFAULT '',
    kb_external_rev BIGINT NOT NULL DEFAULT 1,
    vfs_rel_path    TEXT NOT NULL DEFAULT '',
    vfs_sha256      TEXT NOT NULL DEFAULT '',
    fdb_meeting_id  TEXT NOT NULL DEFAULT '',
    payload_jsonb   JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (space_slug, canonical_key)
);

CREATE INDEX IF NOT EXISTS idx_meeting_imports_space_updated
    ON meeting_imports (space_slug, updated_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_meeting_imports_record_file_id
    ON meeting_imports (space_slug, record_file_id)
    WHERE record_file_id <> '';

CREATE INDEX IF NOT EXISTS idx_meeting_imports_sharing_id
    ON meeting_imports (space_slug, sharing_id)
    WHERE sharing_id <> '';

CREATE TABLE IF NOT EXISTS webhook_events (
    trace_id      TEXT PRIMARY KEY,
    event_type    TEXT NOT NULL DEFAULT '',
    received_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    processed_at  TIMESTAMPTZ,
    status        TEXT NOT NULL DEFAULT 'received',
    error_summary TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_webhook_events_received_at
    ON webhook_events (received_at DESC);

CREATE TABLE IF NOT EXISTS ingest_jobs (
    id                TEXT PRIMARY KEY,
    space_slug        TEXT NOT NULL DEFAULT '',
    channel           TEXT NOT NULL DEFAULT '',
    status            TEXT NOT NULL DEFAULT 'queued',
    progress_pct      INTEGER NOT NULL DEFAULT 0,
    retry_count       INTEGER NOT NULL DEFAULT 0,
    next_run_at       TIMESTAMPTZ,
    last_error        TEXT NOT NULL DEFAULT '',
    meeting_import_id TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_ingest_jobs_space_updated
    ON ingest_jobs (space_slug, updated_at DESC);
