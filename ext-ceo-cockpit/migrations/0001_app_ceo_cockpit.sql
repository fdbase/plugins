-- FDBase Executive Profit Cockpit (ext-ceo-cockpit) Schema Migration 0001
-- Runs strictly inside isolated PostgreSQL 17 schema `app_ceo_cockpit`
-- (zero cross-schema foreign keys, BIGINT integer-cent columns only).

CREATE SCHEMA IF NOT EXISTS app_ceo_cockpit;

CREATE TABLE IF NOT EXISTS cockpit_settings (
    id                          TEXT PRIMARY KEY,
    org_id                      TEXT NOT NULL DEFAULT '',
    space_id                    TEXT NOT NULL DEFAULT '',
    default_currency            TEXT NOT NULL DEFAULT 'CNY',
    low_margin_threshold_bps    BIGINT NOT NULL DEFAULT 1500
                                CHECK (low_margin_threshold_bps >= 0 AND low_margin_threshold_bps <= 10000),
    stagnant_days_threshold     INTEGER NOT NULL DEFAULT 90
                                CHECK (stagnant_days_threshold >= 7 AND stagnant_days_threshold <= 1095),
    high_risk_overdue_days      INTEGER NOT NULL DEFAULT 60
                                CHECK (high_risk_overdue_days >= 1 AND high_risk_overdue_days <= 365),
    consecutive_loss_min_orders INTEGER NOT NULL DEFAULT 2
                                CHECK (consecutive_loss_min_orders >= 2 AND consecutive_loss_min_orders <= 20),
    max_history_records         INTEGER NOT NULL DEFAULT 200
                                CHECK (max_history_records >= 10 AND max_history_records <= 5000),
    updated_at                  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS cockpit_analysis_runs (
    id            TEXT PRIMARY KEY,
    org_id        TEXT NOT NULL DEFAULT '',
    space_id      TEXT NOT NULL DEFAULT '',
    tool_name     TEXT NOT NULL,
    as_of_date    TEXT NOT NULL DEFAULT '',
    health_signal TEXT NOT NULL DEFAULT 'green'
                  CHECK (health_signal IN ('green', 'yellow', 'red')),
    summary       TEXT NOT NULL,
    payload       JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_cockpit_analysis_runs_created
    ON cockpit_analysis_runs (created_at DESC);

CREATE INDEX IF NOT EXISTS idx_cockpit_analysis_runs_tool_created
    ON cockpit_analysis_runs (tool_name, created_at DESC);

CREATE TABLE IF NOT EXISTS cockpit_brief_snapshots (
    id            TEXT PRIMARY KEY,
    org_id        TEXT NOT NULL DEFAULT '',
    space_id      TEXT NOT NULL DEFAULT '',
    as_of_date    TEXT NOT NULL,
    company_name  TEXT NOT NULL DEFAULT '',
    currency      TEXT NOT NULL DEFAULT 'CNY',
    health_signal TEXT NOT NULL
                  CHECK (health_signal IN ('green', 'yellow', 'red')),
    headline      TEXT NOT NULL,
    brief_payload JSONB NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_cockpit_brief_snapshots_created
    ON cockpit_brief_snapshots (created_at DESC);
