-- FDBase Business Scenario Sandbox (ext-scenario-sandbox) Schema Migration 0001
-- Runs strictly inside isolated PostgreSQL 17 schema `app_scenario_sandbox`.
-- Schema-local idempotent tables only, zero cross-schema foreign keys,
-- and 100% BIGINT integer-cent / basis-point columns (zero floating-point money).

CREATE TABLE IF NOT EXISTS sandbox_settings (
    id                    TEXT PRIMARY KEY DEFAULT 'default',
    default_currency      TEXT NOT NULL DEFAULT 'CNY',
    healthy_margin_bps    BIGINT NOT NULL DEFAULT 1200
                          CHECK (healthy_margin_bps >= 0 AND healthy_margin_bps <= 10000),
    caution_margin_bps    BIGINT NOT NULL DEFAULT 500
                          CHECK (caution_margin_bps >= 0 AND caution_margin_bps <= 10000),
    min_cash_buffer_weeks INTEGER NOT NULL DEFAULT 4
                          CHECK (min_cash_buffer_weeks >= 1 AND min_cash_buffer_weeks <= 26),
    max_snapshots         INTEGER NOT NULL DEFAULT 300
                          CHECK (max_snapshots >= 20 AND max_snapshots <= 5000),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS sandbox_baselines (
    id                    TEXT PRIMARY KEY,
    org_id                TEXT NOT NULL DEFAULT '',
    space_id              TEXT NOT NULL DEFAULT '',
    name                  TEXT NOT NULL,
    company_name          TEXT NOT NULL DEFAULT '',
    currency              TEXT NOT NULL DEFAULT 'CNY',
    period_type           TEXT NOT NULL DEFAULT 'monthly'
                          CHECK (period_type IN ('monthly', 'quarterly')),
    volume_units          BIGINT NOT NULL DEFAULT 1000
                          CHECK (volume_units >= 0),
    revenue_cents         BIGINT NOT NULL DEFAULT 0,
    unit_cost_cents       BIGINT NOT NULL DEFAULT 0,
    freight_cost_cents    BIGINT NOT NULL DEFAULT 0,
    returns_rebates_cents BIGINT NOT NULL DEFAULT 0,
    fixed_overhead_cents  BIGINT NOT NULL DEFAULT 0,
    fx_exposure_cents     BIGINT NOT NULL DEFAULT 0,
    ar_days               INTEGER NOT NULL DEFAULT 30
                          CHECK (ar_days >= 0 AND ar_days <= 365),
    ap_days               INTEGER NOT NULL DEFAULT 30
                          CHECK (ap_days >= 0 AND ap_days <= 365),
    starting_cash_cents   BIGINT NOT NULL DEFAULT 0,
    credit_limit_cents    BIGINT NOT NULL DEFAULT 0,
    notes                 TEXT NOT NULL DEFAULT '',
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_sandbox_baselines_updated
    ON sandbox_baselines (updated_at DESC);

CREATE TABLE IF NOT EXISTS sandbox_snapshots (
    id                       TEXT PRIMARY KEY,
    org_id                   TEXT NOT NULL DEFAULT '',
    space_id                 TEXT NOT NULL DEFAULT '',
    baseline_id              TEXT NOT NULL,
    scenario_name            TEXT NOT NULL,
    currency                 TEXT NOT NULL DEFAULT 'CNY',
    projected_revenue_cents  BIGINT NOT NULL DEFAULT 0,
    projected_profit_cents   BIGINT NOT NULL DEFAULT 0,
    projected_margin_bps     BIGINT NOT NULL DEFAULT 0,
    break_even_revenue_cents BIGINT NOT NULL DEFAULT 0,
    min_cash_cents           BIGINT NOT NULL DEFAULT 0,
    cash_out_week            INTEGER NOT NULL DEFAULT 0,
    verdict_color            TEXT NOT NULL DEFAULT 'green'
                             CHECK (verdict_color IN ('green', 'yellow', 'red')),
    verdict_label            TEXT NOT NULL DEFAULT '',
    shock_payload            JSONB NOT NULL DEFAULT '{}'::jsonb,
    result_payload           JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_sandbox_snapshots_baseline_created
    ON sandbox_snapshots (baseline_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_sandbox_snapshots_created
    ON sandbox_snapshots (created_at DESC);

CREATE TABLE IF NOT EXISTS sandbox_comparisons (
    id                 TEXT PRIMARY KEY,
    org_id             TEXT NOT NULL DEFAULT '',
    space_id           TEXT NOT NULL DEFAULT '',
    baseline_id        TEXT NOT NULL,
    title              TEXT NOT NULL DEFAULT '',
    recommended_name   TEXT NOT NULL DEFAULT '',
    scenario_count     INTEGER NOT NULL DEFAULT 0,
    comparison_payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_sandbox_comparisons_created
    ON sandbox_comparisons (created_at DESC);
