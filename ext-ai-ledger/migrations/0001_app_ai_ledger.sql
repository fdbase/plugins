-- FDBase AI Workload & Cost Ledger (ext-ai-ledger) Schema Migration 0001
-- Runs strictly inside isolated PostgreSQL 17 schema `app_ai_ledger`
-- (self-contained schema isolation, zero cross-schema foreign keys,
-- 100% BIGINT pure integer micro-units / cents / tokens / minutes).

CREATE TABLE IF NOT EXISTS ledger_settings (
    id                   TEXT PRIMARY KEY DEFAULT 'default',
    default_currency     TEXT NOT NULL DEFAULT 'CNY',
    hourly_rate_cents    BIGINT NOT NULL DEFAULT 15000
                         CHECK (hourly_rate_cents > 0),
    default_warn_bps     BIGINT NOT NULL DEFAULT 8000
                         CHECK (default_warn_bps >= 1 AND default_warn_bps <= 10000),
    spike_multiplier_bps BIGINT NOT NULL DEFAULT 25000
                         CHECK (spike_multiplier_bps >= 12000),
    spike_min_cents      BIGINT NOT NULL DEFAULT 500
                         CHECK (spike_min_cents >= 0),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS ledger_model_pricing (
    model                    TEXT PRIMARY KEY,
    currency                 TEXT NOT NULL DEFAULT 'CNY',
    input_cents_per_1m       BIGINT NOT NULL DEFAULT 0 CHECK (input_cents_per_1m >= 0),
    output_cents_per_1m      BIGINT NOT NULL DEFAULT 0 CHECK (output_cents_per_1m >= 0),
    cached_input_cents_per_1m BIGINT NOT NULL DEFAULT 0 CHECK (cached_input_cents_per_1m >= 0),
    updated_at               TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS ledger_usage_events (
    id               TEXT PRIMARY KEY,
    idempotency_key  TEXT NOT NULL DEFAULT '',
    period_month     TEXT NOT NULL,
    occurred_at      TIMESTAMPTZ NOT NULL,
    department       TEXT NOT NULL DEFAULT '',
    employee         TEXT NOT NULL DEFAULT '',
    project          TEXT NOT NULL DEFAULT '',
    plugin_slug      TEXT NOT NULL DEFAULT '',
    model            TEXT NOT NULL DEFAULT '',
    task_type        TEXT NOT NULL DEFAULT 'general',
    status           TEXT NOT NULL DEFAULT 'completed'
                     CHECK (status IN ('completed', 'failed')),
    input_tokens     BIGINT NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens    BIGINT NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    cached_tokens    BIGINT NOT NULL DEFAULT 0 CHECK (cached_tokens >= 0),
    cost_micro_units BIGINT NOT NULL DEFAULT 0 CHECK (cost_micro_units >= 0),
    cost_cents       BIGINT NOT NULL DEFAULT 0 CHECK (cost_cents >= 0),
    currency         TEXT NOT NULL DEFAULT 'CNY',
    pricing_source   TEXT NOT NULL DEFAULT 'catalog',
    saved_minutes    BIGINT NOT NULL DEFAULT 0 CHECK (saved_minutes >= 0),
    note             TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_ledger_usage_idempotency
    ON ledger_usage_events (idempotency_key)
    WHERE idempotency_key <> '';

CREATE INDEX IF NOT EXISTS idx_ledger_usage_period_occurred
    ON ledger_usage_events (period_month, occurred_at DESC);

CREATE INDEX IF NOT EXISTS idx_ledger_usage_dept_period
    ON ledger_usage_events (department, period_month);

CREATE INDEX IF NOT EXISTS idx_ledger_usage_employee_period
    ON ledger_usage_events (employee, period_month);

CREATE INDEX IF NOT EXISTS idx_ledger_usage_project_period
    ON ledger_usage_events (project, period_month);

CREATE INDEX IF NOT EXISTS idx_ledger_usage_model_period
    ON ledger_usage_events (model, period_month);

CREATE TABLE IF NOT EXISTS ledger_budgets (
    id             TEXT PRIMARY KEY,
    scope_type     TEXT NOT NULL
                   CHECK (scope_type IN ('global', 'department', 'project', 'employee')),
    scope_value    TEXT NOT NULL DEFAULT '*',
    period_month   TEXT NOT NULL DEFAULT '*',
    hard_cap_cents BIGINT NOT NULL CHECK (hard_cap_cents > 0),
    warn_bps       BIGINT NOT NULL DEFAULT 8000
                   CHECK (warn_bps >= 1 AND warn_bps <= 10000),
    currency       TEXT NOT NULL DEFAULT 'CNY',
    enabled        BOOLEAN NOT NULL DEFAULT TRUE,
    note           TEXT NOT NULL DEFAULT '',
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_ledger_budgets_scope_period
    ON ledger_budgets (scope_type, scope_value, period_month);
