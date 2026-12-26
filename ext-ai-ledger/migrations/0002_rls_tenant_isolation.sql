-- FDBase L2 App Plugin PG17 multi-tenant RLS migration for ext-ai-ledger.
-- Idempotent across fresh installs and upgraded schemas.

CREATE SCHEMA IF NOT EXISTS app_ai_ledger;

-- 1. ledger_settings
ALTER TABLE ledger_settings ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE ledger_settings ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE ledger_settings DROP CONSTRAINT IF EXISTS ledger_settings_pkey;

CREATE INDEX IF NOT EXISTS idx_ledger_settings_tenant
    ON ledger_settings (org_id, space_id);
CREATE UNIQUE INDEX IF NOT EXISTS uq_ledger_settings_tenant
    ON ledger_settings (org_id, space_id);

ALTER TABLE ledger_settings ENABLE ROW LEVEL SECURITY;
ALTER TABLE ledger_settings FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS ledger_settings_tenant_isolation ON ledger_settings;
CREATE POLICY ledger_settings_tenant_isolation ON ledger_settings
    USING (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    )
    WITH CHECK (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

-- 2. ledger_model_pricing (split read/write RLS: shared read-only __builtin__ catalog + tenant-scoped overrides)
ALTER TABLE ledger_model_pricing ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '__builtin__';
ALTER TABLE ledger_model_pricing ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '__builtin__';
UPDATE ledger_model_pricing SET org_id = '__builtin__', space_id = '__builtin__' WHERE org_id = '' OR space_id = '';

ALTER TABLE ledger_model_pricing DROP CONSTRAINT IF EXISTS ledger_model_pricing_pkey;
CREATE UNIQUE INDEX IF NOT EXISTS uq_ledger_model_pricing_tenant_model
    ON ledger_model_pricing (org_id, space_id, model);
CREATE INDEX IF NOT EXISTS idx_ledger_model_pricing_tenant
    ON ledger_model_pricing (org_id, space_id);

ALTER TABLE ledger_model_pricing ENABLE ROW LEVEL SECURITY;
ALTER TABLE ledger_model_pricing FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS ledger_model_pricing_tenant_isolation ON ledger_model_pricing;
DROP POLICY IF EXISTS ledger_model_pricing_tenant_select ON ledger_model_pricing;
CREATE POLICY ledger_model_pricing_tenant_select ON ledger_model_pricing
    FOR SELECT
    USING (
        (org_id = '__builtin__' AND space_id = '__builtin__')
        OR (
            org_id <> '' AND space_id <> ''
            AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
            AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
        )
    );
DROP POLICY IF EXISTS ledger_model_pricing_tenant_insert ON ledger_model_pricing;
CREATE POLICY ledger_model_pricing_tenant_insert ON ledger_model_pricing
    FOR INSERT
    WITH CHECK (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );
DROP POLICY IF EXISTS ledger_model_pricing_tenant_update ON ledger_model_pricing;
CREATE POLICY ledger_model_pricing_tenant_update ON ledger_model_pricing
    FOR UPDATE
    USING (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    )
    WITH CHECK (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );
DROP POLICY IF EXISTS ledger_model_pricing_tenant_delete ON ledger_model_pricing;
CREATE POLICY ledger_model_pricing_tenant_delete ON ledger_model_pricing
    FOR DELETE
    USING (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

-- 3. ledger_usage_events
ALTER TABLE ledger_usage_events ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE ledger_usage_events ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

DROP INDEX IF EXISTS uq_ledger_usage_idempotency;
CREATE UNIQUE INDEX IF NOT EXISTS uq_ledger_usage_tenant_idempotency
    ON ledger_usage_events (org_id, space_id, idempotency_key)
    WHERE idempotency_key <> '';
CREATE INDEX IF NOT EXISTS idx_ledger_usage_tenant
    ON ledger_usage_events (org_id, space_id);
CREATE INDEX IF NOT EXISTS idx_ledger_usage_tenant_period_occurred
    ON ledger_usage_events (org_id, space_id, period_month, occurred_at DESC);

ALTER TABLE ledger_usage_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE ledger_usage_events FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS ledger_usage_events_tenant_isolation ON ledger_usage_events;
CREATE POLICY ledger_usage_events_tenant_isolation ON ledger_usage_events
    USING (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    )
    WITH CHECK (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );

-- 4. ledger_budgets
ALTER TABLE ledger_budgets ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE ledger_budgets ADD COLUMN IF NOT EXISTS space_id TEXT NOT NULL DEFAULT '';

ALTER TABLE ledger_budgets DROP CONSTRAINT IF EXISTS ledger_budgets_pkey;
DROP INDEX IF EXISTS uq_ledger_budgets_scope_period;
CREATE UNIQUE INDEX IF NOT EXISTS uq_ledger_budgets_tenant_id
    ON ledger_budgets (org_id, space_id, id);
CREATE UNIQUE INDEX IF NOT EXISTS uq_ledger_budgets_tenant_scope_period
    ON ledger_budgets (org_id, space_id, scope_type, scope_value, period_month);
CREATE INDEX IF NOT EXISTS idx_ledger_budgets_tenant
    ON ledger_budgets (org_id, space_id);

ALTER TABLE ledger_budgets ENABLE ROW LEVEL SECURITY;
ALTER TABLE ledger_budgets FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS ledger_budgets_tenant_isolation ON ledger_budgets;
CREATE POLICY ledger_budgets_tenant_isolation ON ledger_budgets
    USING (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    )
    WITH CHECK (
        org_id <> '' AND space_id <> ''
        AND org_id = NULLIF(current_setting('fdbase.org_id', true), '')
        AND space_id = NULLIF(current_setting('fdbase.space_id', true), '')
    );
