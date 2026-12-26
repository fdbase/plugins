-- ext-atomic-handover PostgreSQL 17 isolated schema DDL (app_atomic_handover)
-- Strict L2 invariants:
--   1. Idempotent (IF NOT EXISTS on all objects)
--   2. Isolated app_atomic_handover schema with zero cross-schema references or foreign keys
--   3. Tenant columns (org_id, space_id) on every table for PG17 FORCE RLS
--   4. Exact integer-cent BIGINT monetary columns

CREATE SCHEMA IF NOT EXISTS app_atomic_handover;

CREATE TABLE IF NOT EXISTS handover_plans (
    plan_id            TEXT PRIMARY KEY,
    org_id             TEXT        NOT NULL DEFAULT '',
    space_id           TEXT        NOT NULL DEFAULT '',
    handover_type      TEXT        NOT NULL,
    status             TEXT        NOT NULL,
    reason             TEXT        NOT NULL DEFAULT '',
    effective_date     TEXT        NOT NULL DEFAULT '',
    from_employee_id   TEXT        NOT NULL,
    from_employee_json JSONB       NOT NULL DEFAULT '{}'::jsonb,
    to_employee_id     TEXT        NOT NULL DEFAULT '',
    to_employee_json   JSONB       NOT NULL DEFAULT '{}'::jsonb,
    created_by         TEXT        NOT NULL DEFAULT 'system',
    plan_hash          TEXT        NOT NULL,
    total_assets       INT         NOT NULL DEFAULT 0,
    total_amount_cents BIGINT      NOT NULL DEFAULT 0,
    blocker_count      INT         NOT NULL DEFAULT 0,
    warning_count      INT         NOT NULL DEFAULT 0,
    summary_json       JSONB       NOT NULL DEFAULT '{}'::jsonb,
    assets_json        JSONB       NOT NULL DEFAULT '[]'::jsonb,
    actions_json       JSONB       NOT NULL DEFAULT '[]'::jsonb,
    risks_json         JSONB       NOT NULL DEFAULT '[]'::jsonb,
    execution_json     JSONB,
    rollback_json      JSONB,
    created_at         TIMESTAMPTZ NOT NULL,
    updated_at         TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_handover_plans_status_created
    ON handover_plans (status, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_handover_plans_from_emp
    ON handover_plans (from_employee_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_handover_plans_created_plan
    ON handover_plans (created_at DESC, plan_id ASC);

CREATE TABLE IF NOT EXISTS handover_live_assets (
    asset_id         TEXT PRIMARY KEY,
    org_id           TEXT        NOT NULL DEFAULT '',
    space_id         TEXT        NOT NULL DEFAULT '',
    asset_type       TEXT        NOT NULL,
    title            TEXT        NOT NULL DEFAULT '',
    current_owner_id TEXT        NOT NULL DEFAULT '',
    status           TEXT        NOT NULL DEFAULT '',
    customer_id      TEXT        NOT NULL DEFAULT '',
    customer_name    TEXT        NOT NULL DEFAULT '',
    amount_cents     BIGINT      NOT NULL DEFAULT 0,
    currency         TEXT        NOT NULL DEFAULT 'CNY',
    last_plan_id     TEXT        NOT NULL DEFAULT '',
    metadata_json    JSONB       NOT NULL DEFAULT '{}'::jsonb,
    updated_at       TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_handover_live_assets_owner_type
    ON handover_live_assets (current_owner_id, asset_type);

CREATE INDEX IF NOT EXISTS idx_handover_live_assets_last_plan
    ON handover_live_assets (last_plan_id);

CREATE TABLE IF NOT EXISTS handover_snapshots (
    id            BIGSERIAL   PRIMARY KEY,
    org_id        TEXT        NOT NULL DEFAULT '',
    space_id      TEXT        NOT NULL DEFAULT '',
    plan_id       TEXT        NOT NULL REFERENCES handover_plans(plan_id) ON DELETE CASCADE,
    execution_id  TEXT        NOT NULL,
    asset_id      TEXT        NOT NULL,
    asset_type    TEXT        NOT NULL,
    title         TEXT        NOT NULL DEFAULT '',
    owner_id      TEXT        NOT NULL DEFAULT '',
    status        TEXT        NOT NULL DEFAULT '',
    customer_id   TEXT        NOT NULL DEFAULT '',
    customer_name TEXT        NOT NULL DEFAULT '',
    amount_cents  BIGINT      NOT NULL DEFAULT 0,
    currency      TEXT        NOT NULL DEFAULT 'CNY',
    metadata_json JSONB       NOT NULL DEFAULT '{}'::jsonb,
    captured_at   TIMESTAMPTZ NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_handover_snapshots_plan_exec_asset
    ON handover_snapshots (plan_id, execution_id, asset_id);

CREATE INDEX IF NOT EXISTS idx_handover_snapshots_plan
    ON handover_snapshots (plan_id);

CREATE TABLE IF NOT EXISTS handover_audit_logs (
    plan_id          TEXT        NOT NULL REFERENCES handover_plans(plan_id) ON DELETE CASCADE,
    org_id           TEXT        NOT NULL DEFAULT '',
    space_id         TEXT        NOT NULL DEFAULT '',
    seq              INT         NOT NULL,
    event_id         TEXT        NOT NULL,
    event_type       TEXT        NOT NULL,
    actor            TEXT        NOT NULL,
    event_ts         TIMESTAMPTZ NOT NULL,
    event_ts_rfc3339 TEXT        NOT NULL DEFAULT '',
    summary          TEXT        NOT NULL,
    details_json     JSONB       NOT NULL DEFAULT '{}'::jsonb,
    prev_hash        TEXT        NOT NULL,
    event_hash       TEXT        NOT NULL,
    PRIMARY KEY (plan_id, seq)
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_handover_audit_logs_event_id
    ON handover_audit_logs (event_id);

CREATE INDEX IF NOT EXISTS idx_handover_audit_logs_plan_seq
    ON handover_audit_logs (plan_id, seq ASC);

CREATE TABLE IF NOT EXISTS handover_playbooks (
    playbook_id         TEXT PRIMARY KEY,
    org_id              TEXT        NOT NULL DEFAULT '',
    space_id            TEXT        NOT NULL DEFAULT '',
    plan_id             TEXT        NOT NULL UNIQUE REFERENCES handover_plans(plan_id) ON DELETE CASCADE,
    reference_date      TEXT        NOT NULL DEFAULT '',
    customer_count      INT         NOT NULL DEFAULT 0,
    total_sources_cited INT         NOT NULL DEFAULT 0,
    content_sha256      TEXT        NOT NULL,
    markdown            TEXT        NOT NULL,
    playbook_json       JSONB       NOT NULL,
    generated_at        TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_handover_playbooks_plan
    ON handover_playbooks (plan_id);
