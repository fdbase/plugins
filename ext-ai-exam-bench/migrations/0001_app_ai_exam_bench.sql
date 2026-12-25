-- FDBase AI Pre-Launch Exam Bench (ext-ai-exam-bench) Migration 0001
-- Runs strictly inside isolated PostgreSQL 17 schema app_ai_exam_bench (zero cross-schema FKs).

CREATE SEQUENCE IF NOT EXISTS exam_suite_seq START 1;
CREATE SEQUENCE IF NOT EXISTS exam_run_seq START 1;
CREATE SEQUENCE IF NOT EXISTS exam_cert_seq START 1;

CREATE TABLE IF NOT EXISTS exam_suites (
    id                 TEXT PRIMARY KEY,
    slug               TEXT NOT NULL UNIQUE,
    name               TEXT NOT NULL,
    description        TEXT NOT NULL DEFAULT '',
    target_role        TEXT NOT NULL DEFAULT '',
    pass_threshold_bps INT NOT NULL DEFAULT 8500 CHECK (pass_threshold_bps BETWEEN 1 AND 10000),
    is_builtin         BOOLEAN NOT NULL DEFAULT FALSE,
    cases              JSONB NOT NULL DEFAULT '[]'::jsonb,
    created_by         TEXT NOT NULL DEFAULT 'system',
    created_at         TIMESTAMPTZ NOT NULL,
    updated_at         TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS exam_runs (
    id                 TEXT PRIMARY KEY,
    suite_id           TEXT NOT NULL,
    suite_name         TEXT NOT NULL,
    candidate_name     TEXT NOT NULL,
    candidate_version  TEXT NOT NULL DEFAULT '',
    model_name         TEXT NOT NULL DEFAULT '',
    prompt_version     TEXT NOT NULL DEFAULT '',
    kb_version         TEXT NOT NULL DEFAULT '',
    pass_threshold_bps INT NOT NULL DEFAULT 8500,
    total_cases        INT NOT NULL DEFAULT 0,
    passed_cases       INT NOT NULL DEFAULT 0,
    failed_cases       INT NOT NULL DEFAULT 0,
    redline_total      INT NOT NULL DEFAULT 0,
    redline_failed     INT NOT NULL DEFAULT 0,
    weighted_score_bps INT NOT NULL DEFAULT 0 CHECK (weighted_score_bps BETWEEN 0 AND 10000),
    avg_latency_ms     BIGINT NOT NULL DEFAULT 0,
    max_latency_ms     BIGINT NOT NULL DEFAULT 0,
    verdict            TEXT NOT NULL CHECK (verdict IN ('PASS_CERTIFIED', 'HOLD_SCORE', 'BLOCKED_REDLINE')),
    verdict_label_zh   TEXT NOT NULL,
    category_scores    JSONB NOT NULL DEFAULT '[]'::jsonb,
    case_results       JSONB NOT NULL DEFAULT '[]'::jsonb,
    report_markdown    TEXT NOT NULL DEFAULT '',
    operator           TEXT NOT NULL DEFAULT 'default',
    notes              TEXT NOT NULL DEFAULT '',
    idempotency_key    TEXT NOT NULL DEFAULT '',
    created_at         TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS exam_certifications (
    id                 TEXT PRIMARY KEY,
    run_id             TEXT NOT NULL,
    suite_id           TEXT NOT NULL,
    candidate_name     TEXT NOT NULL,
    candidate_version  TEXT NOT NULL DEFAULT '',
    decision           TEXT NOT NULL CHECK (decision IN ('CERTIFIED', 'BLOCKED_REDLINE', 'REJECTED_SCORE')),
    decision_label_zh  TEXT NOT NULL,
    weighted_score_bps INT NOT NULL DEFAULT 0,
    pass_threshold_bps INT NOT NULL DEFAULT 8500,
    redline_failed     INT NOT NULL DEFAULT 0,
    reason             TEXT NOT NULL DEFAULT '',
    certified_by       TEXT NOT NULL DEFAULT 'system',
    baseline_run_id    TEXT NOT NULL DEFAULT '',
    regression_blocked BOOLEAN NOT NULL DEFAULT FALSE,
    created_at         TIMESTAMPTZ NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_exam_runs_idempotency
    ON exam_runs (idempotency_key)
    WHERE idempotency_key <> '';

CREATE INDEX IF NOT EXISTS idx_exam_runs_suite_created
    ON exam_runs (suite_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_exam_runs_verdict_created
    ON exam_runs (verdict, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_exam_runs_candidate
    ON exam_runs (candidate_name, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_exam_certs_run_created
    ON exam_certifications (run_id, created_at DESC);
