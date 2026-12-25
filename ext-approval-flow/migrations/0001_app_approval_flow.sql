-- FDBase L2 App Plugin isolated schema migration for ext-approval-flow.
-- Runs strictly inside schema `app_approval_flow` via SET search_path.
-- Strictly self-contained idempotent DDL within the plugin-owned schema.

CREATE SEQUENCE IF NOT EXISTS approval_request_seq START 1;
CREATE SEQUENCE IF NOT EXISTS approval_audit_seq START 1;

CREATE TABLE IF NOT EXISTS approval_templates (
    template_id TEXT PRIMARY KEY,
    code TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL,
    category TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    fields JSONB NOT NULL DEFAULT '[]'::jsonb,
    stages JSONB NOT NULL DEFAULT '[]'::jsonb,
    allow_self_approve BOOLEAN NOT NULL DEFAULT FALSE,
    default_currency TEXT NOT NULL DEFAULT 'CNY',
    is_builtin BOOLEAN NOT NULL DEFAULT FALSE,
    active BOOLEAN NOT NULL DEFAULT TRUE,
    version INT NOT NULL DEFAULT 1,
    created_by TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_approval_templates_active_cat
    ON approval_templates (active, category, updated_at DESC);

CREATE TABLE IF NOT EXISTS approval_requests (
    request_id TEXT PRIMARY KEY,
    request_no TEXT NOT NULL UNIQUE,
    template_id TEXT NOT NULL,
    template_code TEXT NOT NULL,
    template_name TEXT NOT NULL,
    category TEXT NOT NULL,
    title TEXT NOT NULL,
    applicant TEXT NOT NULL,
    department TEXT NOT NULL DEFAULT '',
    currency TEXT NOT NULL DEFAULT 'CNY',
    amount_cents BIGINT NOT NULL DEFAULT 0,
    margin_bps BIGINT,
    urgency TEXT NOT NULL DEFAULT 'normal',
    summary TEXT NOT NULL DEFAULT '',
    form_data JSONB NOT NULL DEFAULT '{}'::jsonb,
    attachments JSONB NOT NULL DEFAULT '[]'::jsonb,
    allow_self_approve BOOLEAN NOT NULL DEFAULT FALSE,
    idempotency_key TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL,
    current_stage_index INT NOT NULL DEFAULT 0,
    stages JSONB NOT NULL DEFAULT '[]'::jsonb,
    cc_users JSONB NOT NULL DEFAULT '[]'::jsonb,
    current_due_at TIMESTAMPTZ,
    revision INT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    completed_at TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_approval_requests_idempotency
    ON approval_requests (idempotency_key)
    WHERE idempotency_key <> '';

CREATE INDEX IF NOT EXISTS idx_approval_requests_status_updated
    ON approval_requests (status, updated_at DESC);

CREATE INDEX IF NOT EXISTS idx_approval_requests_applicant_created
    ON approval_requests (applicant, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_approval_requests_pending_due
    ON approval_requests (current_due_at ASC)
    WHERE status = 'pending';

CREATE TABLE IF NOT EXISTS approval_audit_ledger (
    seq BIGINT PRIMARY KEY,
    entry_id TEXT NOT NULL UNIQUE,
    request_id TEXT NOT NULL,
    request_no TEXT NOT NULL,
    actor TEXT NOT NULL,
    action TEXT NOT NULL,
    stage_index INT NOT NULL DEFAULT 0,
    from_status TEXT NOT NULL DEFAULT '',
    to_status TEXT NOT NULL DEFAULT '',
    target_user TEXT NOT NULL DEFAULT '',
    comment TEXT NOT NULL DEFAULT '',
    details JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL,
    prev_hash TEXT NOT NULL,
    entry_hash TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_approval_audit_ledger_request_seq
    ON approval_audit_ledger (request_id, seq ASC);
