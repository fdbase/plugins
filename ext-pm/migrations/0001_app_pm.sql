-- FDBase Official PM Plugin (ext-pm) Schema Migration 0001
-- Runs strictly inside isolated PostgreSQL 17 schema `app_pm` (zero cross-schema FKs, zero `public` access).

CREATE TABLE IF NOT EXISTS pm_boards (
    id                      TEXT PRIMARY KEY,
    org_id                  TEXT NOT NULL,
    space_id                TEXT NOT NULL,
    slug                    TEXT NOT NULL,
    key_prefix              TEXT NOT NULL,
    name                    TEXT NOT NULL,
    description             TEXT NOT NULL DEFAULT '',
    status                  TEXT NOT NULL DEFAULT 'active'
                            CHECK (status IN ('planned', 'active', 'on_hold', 'completed', 'cancelled')),
    visibility              TEXT NOT NULL DEFAULT 'space'
                            CHECK (visibility IN ('space', 'private')),
    owner_id                TEXT NOT NULL,
    department              TEXT NOT NULL DEFAULT '',
    start_date              TEXT NOT NULL DEFAULT '',
    target_date             TEXT NOT NULL DEFAULT '',
    progress_pct            DOUBLE PRECISION NOT NULL DEFAULT 0,
    context_project_uri     TEXT NOT NULL DEFAULT '',
    workflow_states         JSONB NOT NULL DEFAULT '[]'::jsonb,
    default_approval_policy JSONB NOT NULL DEFAULT '{}'::jsonb,
    member_roles            JSONB NOT NULL DEFAULT '{}'::jsonb,
    external_binding_id     TEXT NOT NULL DEFAULT '',
    budget_cents            BIGINT,
    actual_cost_cents       BIGINT,
    last_item_number        BIGINT NOT NULL DEFAULT 0,
    version                 INTEGER NOT NULL DEFAULT 1,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at              TIMESTAMPTZ,
    UNIQUE (org_id, space_id, key_prefix)
);

CREATE INDEX IF NOT EXISTS idx_pm_boards_org_space ON pm_boards (org_id, space_id) WHERE deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS pm_cycles (
    id               TEXT PRIMARY KEY,
    org_id           TEXT NOT NULL,
    space_id         TEXT NOT NULL,
    board_id         TEXT NOT NULL REFERENCES pm_boards(id) ON DELETE CASCADE,
    name             TEXT NOT NULL,
    goal             TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL DEFAULT 'planned'
                     CHECK (status IN ('planned', 'active', 'completed', 'cancelled')),
    owner_id         TEXT NOT NULL DEFAULT '',
    start_date       TEXT NOT NULL,
    end_date         TEXT NOT NULL,
    capacity_points  DOUBLE PRECISION NOT NULL DEFAULT 0,
    progress_pct     DOUBLE PRECISION NOT NULL DEFAULT 0,
    metrics_snapshot JSONB NOT NULL DEFAULT '{}'::jsonb,
    version          INTEGER NOT NULL DEFAULT 1,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at       TIMESTAMPTZ,
    CHECK (end_date >= start_date)
);

CREATE INDEX IF NOT EXISTS idx_pm_cycles_board ON pm_cycles (board_id, status) WHERE deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS pm_milestones (
    id           TEXT PRIMARY KEY,
    org_id       TEXT NOT NULL,
    space_id     TEXT NOT NULL,
    board_id     TEXT NOT NULL REFERENCES pm_boards(id) ON DELETE CASCADE,
    title        TEXT NOT NULL,
    description  TEXT NOT NULL DEFAULT '',
    status       TEXT NOT NULL DEFAULT 'planned'
                 CHECK (status IN ('planned', 'on_track', 'at_risk', 'delayed', 'achieved', 'cancelled')),
    target_date  TEXT NOT NULL,
    completed_at TIMESTAMPTZ,
    owner_id     TEXT NOT NULL DEFAULT '',
    progress_pct DOUBLE PRECISION NOT NULL DEFAULT 0,
    linked_uris  TEXT[] NOT NULL DEFAULT '{}'::text[],
    version      INTEGER NOT NULL DEFAULT 1,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at   TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_pm_milestones_board ON pm_milestones (board_id, target_date) WHERE deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS pm_work_items (
    id                  TEXT PRIMARY KEY,
    org_id              TEXT NOT NULL,
    space_id            TEXT NOT NULL,
    board_id            TEXT NOT NULL REFERENCES pm_boards(id) ON DELETE CASCADE,
    item_number         BIGINT NOT NULL,
    item_key            TEXT NOT NULL,
    parent_id           TEXT REFERENCES pm_work_items(id) ON DELETE SET NULL,
    cycle_id            TEXT REFERENCES pm_cycles(id) ON DELETE SET NULL,
    milestone_id        TEXT REFERENCES pm_milestones(id) ON DELETE SET NULL,
    kind                TEXT NOT NULL DEFAULT 'task'
                        CHECK (kind IN ('epic', 'story', 'task', 'bug', 'subtask', 'risk')),
    title               TEXT NOT NULL,
    description_md      TEXT NOT NULL DEFAULT '',
    status_raw          TEXT NOT NULL DEFAULT 'todo',
    status_category     TEXT NOT NULL DEFAULT 'todo'
                        CHECK (status_category IN ('backlog', 'todo', 'in_progress', 'in_review', 'blocked', 'done', 'cancelled')),
    priority            TEXT NOT NULL DEFAULT 'P2'
                        CHECK (priority IN ('P0', 'P1', 'P2', 'P3')),
    assignee_id         TEXT NOT NULL DEFAULT '',
    reporter_id         TEXT NOT NULL DEFAULT '',
    story_points        DOUBLE PRECISION NOT NULL DEFAULT 0,
    logged_hours        DOUBLE PRECISION NOT NULL DEFAULT 0,
    hourly_cost_cents   BIGINT,
    cost_cents          BIGINT,
    internal_risk_note  TEXT NOT NULL DEFAULT '',
    start_date          TEXT NOT NULL DEFAULT '',
    due_date            TEXT NOT NULL DEFAULT '',
    completed_at        TIMESTAMPTZ,
    rank_lex            TEXT NOT NULL DEFAULT 'm',
    labels              TEXT[] NOT NULL DEFAULT '{}'::text[],
    linked_uris         TEXT[] NOT NULL DEFAULT '{}'::text[],
    custom_fields       JSONB NOT NULL DEFAULT '{}'::jsonb,
    visibility          TEXT NOT NULL DEFAULT 'internal'
                        CHECK (visibility IN ('internal', 'external')),
    external_party_ref  TEXT NOT NULL DEFAULT '',
    source_system       TEXT NOT NULL DEFAULT 'fdbase_pm',
    source_pk           TEXT NOT NULL DEFAULT '',
    source_etag         TEXT NOT NULL DEFAULT '',
    sync_mode           TEXT NOT NULL DEFAULT 'native'
                        CHECK (sync_mode IN ('native', 'mirror_ro', 'federated_rw')),
    synced_at           TIMESTAMPTZ,
    context_project_uri TEXT NOT NULL DEFAULT '',
    version             INTEGER NOT NULL DEFAULT 1,
    idempotency_key     TEXT NOT NULL DEFAULT '',
    created_by          TEXT NOT NULL DEFAULT '',
    updated_by          TEXT NOT NULL DEFAULT '',
    updated_by_type     TEXT NOT NULL DEFAULT 'user',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at          TIMESTAMPTZ,
    UNIQUE (board_id, item_number)
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_pm_items_idempotency
    ON pm_work_items (org_id, space_id, idempotency_key)
    WHERE idempotency_key <> '' AND deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_pm_items_board_status_rank
    ON pm_work_items (board_id, status_category, rank_lex)
    WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_pm_items_assignee_active
    ON pm_work_items (org_id, space_id, assignee_id, status_category)
    WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_pm_items_source_lineage
    ON pm_work_items (org_id, space_id, source_system, source_pk)
    WHERE source_pk <> '' AND deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS pm_dependencies (
    id           TEXT PRIMARY KEY,
    org_id       TEXT NOT NULL,
    space_id     TEXT NOT NULL,
    board_id     TEXT NOT NULL REFERENCES pm_boards(id) ON DELETE CASCADE,
    from_item_id TEXT NOT NULL REFERENCES pm_work_items(id) ON DELETE CASCADE,
    to_item_id   TEXT NOT NULL REFERENCES pm_work_items(id) ON DELETE CASCADE,
    relation     TEXT NOT NULL DEFAULT 'blocks'
                 CHECK (relation IN ('blocks', 'relates_to', 'duplicates')),
    lag_days     INTEGER NOT NULL DEFAULT 0,
    created_by   TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (from_item_id <> to_item_id),
    UNIQUE (from_item_id, to_item_id, relation)
);

CREATE INDEX IF NOT EXISTS idx_pm_deps_board ON pm_dependencies (board_id);

CREATE TABLE IF NOT EXISTS pm_comments (
    id                   TEXT PRIMARY KEY,
    org_id               TEXT NOT NULL,
    space_id             TEXT NOT NULL,
    board_id             TEXT NOT NULL REFERENCES pm_boards(id) ON DELETE CASCADE,
    item_id              TEXT NOT NULL REFERENCES pm_work_items(id) ON DELETE CASCADE,
    author_id            TEXT NOT NULL DEFAULT '',
    external_author_name TEXT NOT NULL DEFAULT '',
    body_md              TEXT NOT NULL,
    source_system        TEXT NOT NULL DEFAULT 'fdbase_pm',
    source_comment_id    TEXT NOT NULL DEFAULT '',
    source_etag          TEXT NOT NULL DEFAULT '',
    version              INTEGER NOT NULL DEFAULT 1,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at           TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_pm_comments_item ON pm_comments (item_id, created_at) WHERE deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS pm_intake_items (
    id               TEXT PRIMARY KEY,
    org_id           TEXT NOT NULL,
    space_id         TEXT NOT NULL,
    board_id         TEXT NOT NULL REFERENCES pm_boards(id) ON DELETE CASCADE,
    source_type      TEXT NOT NULL
                     CHECK (source_type IN ('meeting', 'conversation', 'workflow', 'quick_capture', 'agent')),
    source_uri       TEXT NOT NULL DEFAULT '',
    proposed_title   TEXT NOT NULL,
    proposed_payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    confidence       DOUBLE PRECISION NOT NULL DEFAULT 0.8,
    dedupe_hash      TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL DEFAULT 'pending'
                     CHECK (status IN ('pending', 'accepted', 'merged', 'dismissed')),
    target_item_id   TEXT REFERENCES pm_work_items(id) ON DELETE SET NULL,
    reviewed_by      TEXT NOT NULL DEFAULT '',
    reviewed_at      TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_pm_intake_board_status ON pm_intake_items (board_id, status);
CREATE INDEX IF NOT EXISTS idx_pm_intake_dedupe ON pm_intake_items (org_id, space_id, board_id, dedupe_hash) WHERE dedupe_hash <> '';

CREATE TABLE IF NOT EXISTS pm_external_links (
    id            TEXT PRIMARY KEY,
    org_id        TEXT NOT NULL,
    space_id      TEXT NOT NULL,
    board_id      TEXT NOT NULL REFERENCES pm_boards(id) ON DELETE CASCADE,
    item_id       TEXT REFERENCES pm_work_items(id) ON DELETE SET NULL,
    source_system TEXT NOT NULL,
    source_pk     TEXT NOT NULL,
    external_key  TEXT NOT NULL,
    external_url  TEXT NOT NULL DEFAULT '',
    link_kind     TEXT NOT NULL DEFAULT 'sync'
                  CHECK (link_kind IN ('sync', 'migrated_redirect', 'reference')),
    source_etag   TEXT NOT NULL DEFAULT '',
    metadata      JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (org_id, space_id, source_system, external_key)
);

CREATE INDEX IF NOT EXISTS idx_pm_ext_links_item ON pm_external_links (item_id);

CREATE TABLE IF NOT EXISTS pm_risk_snapshots (
    id                   TEXT PRIMARY KEY,
    org_id               TEXT NOT NULL,
    space_id             TEXT NOT NULL,
    board_id             TEXT NOT NULL REFERENCES pm_boards(id) ON DELETE CASCADE,
    summary              TEXT NOT NULL DEFAULT '',
    at_risk_milestones   JSONB NOT NULL DEFAULT '[]'::jsonb,
    blocked_items        JSONB NOT NULL DEFAULT '[]'::jsonb,
    overdue_items        JSONB NOT NULL DEFAULT '[]'::jsonb,
    critical_path_ids    TEXT[] NOT NULL DEFAULT '{}'::text[],
    proposed_reschedules JSONB NOT NULL DEFAULT '[]'::jsonb,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_pm_risk_board ON pm_risk_snapshots (board_id, created_at DESC);

CREATE TABLE IF NOT EXISTS pm_activity_log (
    id           BIGSERIAL PRIMARY KEY,
    org_id       TEXT NOT NULL,
    space_id     TEXT NOT NULL,
    board_id     TEXT NOT NULL DEFAULT '',
    item_id      TEXT NOT NULL DEFAULT '',
    item_version INTEGER NOT NULL DEFAULT 0,
    action       TEXT NOT NULL,
    actor_type   TEXT NOT NULL DEFAULT 'user',
    actor_id     TEXT NOT NULL DEFAULT '',
    approval_id  TEXT NOT NULL DEFAULT '',
    before_diff  JSONB NOT NULL DEFAULT '{}'::jsonb,
    after_diff   JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_pm_activity_item ON pm_activity_log (item_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_pm_activity_approval ON pm_activity_log (approval_id) WHERE approval_id <> '';
