-- FDBase Instant Capture & Auto-Fill Plugin (ext-ambient-capture) Migration 0001
-- Runs strictly inside isolated PostgreSQL 17 schema app_ambient_capture (zero cross-schema FKs).

CREATE SCHEMA IF NOT EXISTS app_ambient_capture;

CREATE SEQUENCE IF NOT EXISTS capture_draft_seq START 1;

CREATE TABLE IF NOT EXISTS capture_drafts (
    id                 TEXT PRIMARY KEY,
    org_id             TEXT NOT NULL DEFAULT '',
    space_id           TEXT NOT NULL DEFAULT '',
    quote_no           TEXT NOT NULL,
    idempotency_key    TEXT NOT NULL DEFAULT '',
    status             TEXT NOT NULL CHECK (status IN ('pending', 'confirmed', 'rejected')),
    source_type        TEXT NOT NULL CHECK (source_type IN ('email', 'voice_transcript', 'ocr_text', 'chat_forward')),
    source_ref         TEXT NOT NULL DEFAULT '',
    owner              TEXT NOT NULL DEFAULT 'default',
    raw_text           TEXT NOT NULL,
    customer_name      TEXT NOT NULL DEFAULT '',
    contact_name       TEXT NOT NULL DEFAULT '',
    contact_phone      TEXT NOT NULL DEFAULT '',
    contact_email      TEXT NOT NULL DEFAULT '',
    currency           TEXT NOT NULL DEFAULT 'CNY',
    delivery_date      TEXT NOT NULL DEFAULT '',
    items              JSONB NOT NULL DEFAULT '[]'::jsonb,
    stated_total_cents BIGINT NOT NULL DEFAULT 0,
    total_cents        BIGINT NOT NULL DEFAULT 0,
    total_display      TEXT NOT NULL DEFAULT '',
    total_cost_cents   BIGINT NOT NULL DEFAULT 0,
    gross_profit_cents BIGINT NOT NULL DEFAULT 0,
    margin_pct         TEXT NOT NULL DEFAULT '',
    notes              TEXT NOT NULL DEFAULT '',
    field_evidence     JSONB NOT NULL DEFAULT '{}'::jsonb,
    overall_confidence DOUBLE PRECISION NOT NULL DEFAULT 0,
    alerts             JSONB NOT NULL DEFAULT '[]'::jsonb,
    blocking_alerts    INT NOT NULL DEFAULT 0,
    needs_review       BOOLEAN NOT NULL DEFAULT TRUE,
    created_at         TIMESTAMPTZ NOT NULL,
    updated_at         TIMESTAMPTZ NOT NULL,
    confirmed_at       TIMESTAMPTZ,
    confirmed_by       TEXT NOT NULL DEFAULT '',
    rejected_at        TIMESTAMPTZ,
    rejected_by        TEXT NOT NULL DEFAULT '',
    reject_reason      TEXT NOT NULL DEFAULT '',
    artifacts          JSONB
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_capture_drafts_idempotency
    ON capture_drafts (org_id, space_id, idempotency_key)
    WHERE idempotency_key <> '';

CREATE INDEX IF NOT EXISTS idx_capture_drafts_tenant_created
    ON capture_drafts (org_id, space_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_capture_drafts_status_created
    ON capture_drafts (org_id, space_id, status, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_capture_drafts_owner_status
    ON capture_drafts (org_id, space_id, owner, status);

CREATE INDEX IF NOT EXISTS idx_capture_drafts_confirmed_at
    ON capture_drafts (org_id, space_id, confirmed_at DESC)
    WHERE status = 'confirmed';
