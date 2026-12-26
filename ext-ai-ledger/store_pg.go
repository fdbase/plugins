package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgOpTimeout = 5 * time.Second

// PGStore persists AI usage events, budgets, model pricing, and settings strictly inside
// isolated PostgreSQL 17 schema `app_ai_ledger` with Row-Level Security (RLS) + explicit
// (org_id, space_id) query predicates.
type PGStore struct {
	pool     *pgxpool.Pool
	defaults LedgerSettings
	now      func() time.Time
	seq      atomic.Uint64
}

var _ LedgerStore = (*PGStore)(nil)

// NewPGStore connects using appstorekit.OpenPool (MaxConns=3, MinConns=0, search_path=app_ai_ledger),
// applies embedded SQL migrations, and seeds shared read-only built-in pricing catalog under BuiltinTenantScope.
func NewPGStore(ctx context.Context, databaseURL string, defaults LedgerSettings, now func() time.Time) (*PGStore, error) {
	dsn := strings.TrimSpace(databaseURL)
	if dsn == "" {
		return nil, appstorekit.ErrDatabaseURLRequired
	}
	if now == nil {
		now = time.Now
	}
	norm := defaults.normalized()

	pool, err := appstorekit.OpenPool(ctx, dsn, AppLedgerSchemaName)
	if err != nil {
		return nil, fmt.Errorf("ext-ai-ledger: open pg17 pool: %w", err)
	}
	if err := RunPGMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}

	s := &PGStore{
		pool:     pool,
		defaults: norm,
		now:      now,
	}
	if err := s.seedDefaultPricing(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ext-ai-ledger: seed pricing catalog: %w", err)
	}
	return s, nil
}

func (s *PGStore) withTenantTx(ctx context.Context, fn func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error) error {
	tenant, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return err
	}
	opCtx, cancel := context.WithTimeout(ctx, pgOpTimeout)
	defer cancel()
	return appstorekit.WithTenantTx(opCtx, s.pool, tenant, func(txCtx context.Context, tx pgx.Tx) error {
		return fn(txCtx, tx, tenant)
	})
}

func (s *PGStore) seedDefaultPricing(ctx context.Context) error {
	now := s.now().UTC()
	tenant := appstorekit.BuiltinTenantScope
	return appstorekit.WithTenantTx(ctx, s.pool, tenant, func(txCtx context.Context, tx pgx.Tx) error {
		for _, r := range DefaultPricingCatalog() {
			_, err := tx.Exec(txCtx, `
				INSERT INTO ledger_model_pricing (
					org_id, space_id, model, currency, input_cents_per_1m, output_cents_per_1m, cached_input_cents_per_1m, updated_at
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
				ON CONFLICT (org_id, space_id, model) DO NOTHING`,
				tenant.OrgID, tenant.SpaceID, r.Model, r.Currency,
				r.InputCentsPer1M, r.OutputCentsPer1M, r.CachedInputCentsPer1M, now,
			)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *PGStore) loadSettingsTx(ctx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) (LedgerSettings, error) {
	var st LedgerSettings
	err := tx.QueryRow(ctx, `
		SELECT default_currency, hourly_rate_cents, default_warn_bps,
		       spike_multiplier_bps, spike_min_cents, updated_at
		FROM ledger_settings
		WHERE org_id = $1 AND space_id = $2`,
		tenant.OrgID, tenant.SpaceID,
	).Scan(
		&st.DefaultCurrency,
		&st.HourlyRateCents,
		&st.DefaultWarnBps,
		&st.SpikeMultiplierBps,
		&st.SpikeMinCents,
		&st.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return s.defaults, nil
		}
		return LedgerSettings{}, err
	}
	return st.normalized(), nil
}

func (s *PGStore) StorageMode() string { return "pg17" }

func (s *PGStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func (s *PGStore) Settings(ctx context.Context) LedgerSettings {
	out := s.defaults
	_ = s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		loaded, err := s.loadSettingsTx(txCtx, tx, tenant)
		if err != nil {
			return err
		}
		out = loaded
		return nil
	})
	return out
}

func (s *PGStore) UpdateSettings(ctx context.Context, patch SettingsPatch) (LedgerSettings, error) {
	var updated LedgerSettings
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		cur, err := s.loadSettingsTx(txCtx, tx, tenant)
		if err != nil {
			return err
		}
		next, err := applySettingsPatch(cur, patch)
		if err != nil {
			return err
		}
		now := s.now().UTC()
		next.UpdatedAt = now
		rowID := tenant.OrgID + ":" + tenant.SpaceID
		_, err = tx.Exec(txCtx, `
			INSERT INTO ledger_settings (
				id, org_id, space_id, default_currency, hourly_rate_cents, default_warn_bps,
				spike_multiplier_bps, spike_min_cents, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (org_id, space_id) DO UPDATE SET
				default_currency = EXCLUDED.default_currency,
				hourly_rate_cents = EXCLUDED.hourly_rate_cents,
				default_warn_bps = EXCLUDED.default_warn_bps,
				spike_multiplier_bps = EXCLUDED.spike_multiplier_bps,
				spike_min_cents = EXCLUDED.spike_min_cents,
				updated_at = EXCLUDED.updated_at`,
			rowID,
			tenant.OrgID,
			tenant.SpaceID,
			next.DefaultCurrency,
			next.HourlyRateCents,
			next.DefaultWarnBps,
			next.SpikeMultiplierBps,
			next.SpikeMinCents,
			now,
		)
		if err != nil {
			return fmt.Errorf("persist ledger settings: %w", err)
		}
		updated = next
		return nil
	})
	if err != nil {
		return LedgerSettings{}, err
	}
	return updated, nil
}

func (s *PGStore) PricingCatalog(ctx context.Context) map[string]PricingRule {
	out := make(map[string]PricingRule)
	for _, r := range DefaultPricingCatalog() {
		out[r.Model] = r
	}
	_ = s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		// Load built-in rows first, then tenant-specific overrides so tenant rules win.
		rows, err := tx.Query(txCtx, `
			SELECT org_id, space_id, model, currency, input_cents_per_1m, output_cents_per_1m, cached_input_cents_per_1m, updated_at
			FROM ledger_model_pricing
			WHERE (org_id = $1 AND space_id = $2)
			   OR (org_id = $3 AND space_id = $4)
			ORDER BY CASE WHEN org_id = $1 AND space_id = $2 THEN 0 ELSE 1 END ASC`,
			appstorekit.BuiltinTenantScope.OrgID, appstorekit.BuiltinTenantScope.SpaceID,
			tenant.OrgID, tenant.SpaceID,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var orgID, spaceID string
			var r PricingRule
			if err := rows.Scan(&orgID, &spaceID, &r.Model, &r.Currency, &r.InputCentsPer1M, &r.OutputCentsPer1M, &r.CachedInputCentsPer1M, &r.UpdatedAt); err != nil {
				continue
			}
			out[r.Model] = r
		}
		return rows.Err()
	})
	return out
}

func (s *PGStore) UpsertPricingRule(ctx context.Context, rule PricingRule) (PricingRule, error) {
	valid, err := ValidatePricingRule(rule)
	if err != nil {
		return PricingRule{}, err
	}
	valid.UpdatedAt = s.now().UTC()
	err = s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		_, err := tx.Exec(txCtx, `
			INSERT INTO ledger_model_pricing (
				org_id, space_id, model, currency, input_cents_per_1m, output_cents_per_1m, cached_input_cents_per_1m, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (org_id, space_id, model) DO UPDATE SET
				currency = EXCLUDED.currency,
				input_cents_per_1m = EXCLUDED.input_cents_per_1m,
				output_cents_per_1m = EXCLUDED.output_cents_per_1m,
				cached_input_cents_per_1m = EXCLUDED.cached_input_cents_per_1m,
				updated_at = EXCLUDED.updated_at`,
			tenant.OrgID, tenant.SpaceID,
			valid.Model, valid.Currency, valid.InputCentsPer1M, valid.OutputCentsPer1M, valid.CachedInputCentsPer1M, valid.UpdatedAt,
		)
		if err != nil {
			return fmt.Errorf("persist pricing rule: %w", err)
		}
		return nil
	})
	if err != nil {
		return PricingRule{}, err
	}
	return valid, nil
}

func (s *PGStore) RecordUsage(ctx context.Context, ev UsageEvent) (UsageEvent, bool, error) {
	ts := s.now().UTC()
	seq := s.seq.Add(1)
	if strings.TrimSpace(ev.ID) == "" {
		ev.ID = fmt.Sprintf("usg-%d-%06d", ts.UnixNano(), seq)
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = ts
	}

	var stored UsageEvent
	var dedup bool
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		if ev.IdempotencyKey != "" {
			tag, err := tx.Exec(txCtx, `
				INSERT INTO ledger_usage_events (
					id, org_id, space_id, idempotency_key, period_month, occurred_at,
					department, employee, project, plugin_slug, model, task_type, status,
					input_tokens, output_tokens, cached_tokens,
					cost_micro_units, cost_cents, currency, pricing_source,
					saved_minutes, note, created_at
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23)
				ON CONFLICT (org_id, space_id, idempotency_key) WHERE idempotency_key <> '' DO NOTHING`,
				ev.ID, tenant.OrgID, tenant.SpaceID, ev.IdempotencyKey, ev.PeriodMonth, ev.OccurredAt,
				ev.Department, ev.Employee, ev.Project, ev.PluginSlug, ev.Model, ev.TaskType, ev.Status,
				ev.InputTokens, ev.OutputTokens, ev.CachedTokens,
				ev.CostMicroUnits, ev.CostCents, ev.Currency, ev.PricingSource,
				ev.SavedMinutes, ev.Note, ev.CreatedAt,
			)
			if err != nil {
				return fmt.Errorf("insert usage event: %w", err)
			}
			if tag.RowsAffected() == 0 {
				existing, err := s.findByIdempotencyKeyTx(txCtx, tx, tenant, ev.IdempotencyKey)
				if err != nil {
					return err
				}
				stored = existing
				dedup = true
				return nil
			}
			stored = ev
			return nil
		}

		_, err := tx.Exec(txCtx, `
			INSERT INTO ledger_usage_events (
				id, org_id, space_id, idempotency_key, period_month, occurred_at,
				department, employee, project, plugin_slug, model, task_type, status,
				input_tokens, output_tokens, cached_tokens,
				cost_micro_units, cost_cents, currency, pricing_source,
				saved_minutes, note, created_at
			) VALUES ($1,$2,$3,'',$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)`,
			ev.ID, tenant.OrgID, tenant.SpaceID, ev.PeriodMonth, ev.OccurredAt,
			ev.Department, ev.Employee, ev.Project, ev.PluginSlug, ev.Model, ev.TaskType, ev.Status,
			ev.InputTokens, ev.OutputTokens, ev.CachedTokens,
			ev.CostMicroUnits, ev.CostCents, ev.Currency, ev.PricingSource,
			ev.SavedMinutes, ev.Note, ev.CreatedAt,
		)
		if err != nil {
			return fmt.Errorf("insert usage event: %w", err)
		}
		stored = ev
		return nil
	})
	if err != nil {
		return UsageEvent{}, false, err
	}
	return stored, dedup, nil
}

func (s *PGStore) findByIdempotencyKeyTx(ctx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope, key string) (UsageEvent, error) {
	var ev UsageEvent
	err := tx.QueryRow(ctx, `
		SELECT id, idempotency_key, period_month, occurred_at,
		       department, employee, project, plugin_slug, model, task_type, status,
		       input_tokens, output_tokens, cached_tokens,
		       cost_micro_units, cost_cents, currency, pricing_source,
		       saved_minutes, note, created_at
		FROM ledger_usage_events
		WHERE org_id = $1 AND space_id = $2 AND idempotency_key = $3`,
		tenant.OrgID, tenant.SpaceID, key,
	).Scan(
		&ev.ID, &ev.IdempotencyKey, &ev.PeriodMonth, &ev.OccurredAt,
		&ev.Department, &ev.Employee, &ev.Project, &ev.PluginSlug, &ev.Model, &ev.TaskType, &ev.Status,
		&ev.InputTokens, &ev.OutputTokens, &ev.CachedTokens,
		&ev.CostMicroUnits, &ev.CostCents, &ev.Currency, &ev.PricingSource,
		&ev.SavedMinutes, &ev.Note, &ev.CreatedAt,
	)
	if err != nil {
		return UsageEvent{}, err
	}
	ev.CostDisplay = FormatMoneyMicro(ev.CostMicroUnits, ev.Currency)
	return ev, nil
}

func (s *PGStore) ListUsage(ctx context.Context, filter UsageFilter) ([]UsageEvent, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 2000 {
		limit = 2000
	}

	var out []UsageEvent
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		clauses := []string{"org_id = $1", "space_id = $2"}
		args := []any{tenant.OrgID, tenant.SpaceID}
		addCond := func(col, val string) {
			if strings.TrimSpace(val) == "" {
				return
			}
			args = append(args, val)
			clauses = append(clauses, fmt.Sprintf("%s = $%d", col, len(args)))
		}
		addCond("period_month", filter.PeriodMonth)
		addCond("department", filter.Department)
		addCond("employee", filter.Employee)
		addCond("project", filter.Project)
		addCond("model", filter.Model)
		addCond("plugin_slug", filter.PluginSlug)
		addCond("status", filter.Status)

		args = append(args, limit)
		query := fmt.Sprintf(`
			SELECT id, idempotency_key, period_month, occurred_at,
			       department, employee, project, plugin_slug, model, task_type, status,
			       input_tokens, output_tokens, cached_tokens,
			       cost_micro_units, cost_cents, currency, pricing_source,
			       saved_minutes, note, created_at
			FROM ledger_usage_events
			WHERE %s
			ORDER BY occurred_at DESC, id DESC LIMIT $%d`,
			strings.Join(clauses, " AND "), len(args),
		)

		rows, err := tx.Query(txCtx, query, args...)
		if err != nil {
			return fmt.Errorf("list usage events: %w", err)
		}
		defer rows.Close()
		out, err = scanUsageRows(rows)
		return err
	})
	return out, err
}

func (s *PGStore) ListUsageByPeriod(ctx context.Context, periodMonth string) ([]UsageEvent, error) {
	var out []UsageEvent
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, idempotency_key, period_month, occurred_at,
			       department, employee, project, plugin_slug, model, task_type, status,
			       input_tokens, output_tokens, cached_tokens,
			       cost_micro_units, cost_cents, currency, pricing_source,
			       saved_minutes, note, created_at
			FROM ledger_usage_events
			WHERE org_id = $1 AND space_id = $2 AND period_month = $3
			ORDER BY occurred_at ASC, id ASC`,
			tenant.OrgID, tenant.SpaceID, periodMonth,
		)
		if err != nil {
			return fmt.Errorf("list usage by period: %w", err)
		}
		defer rows.Close()
		out, err = scanUsageRows(rows)
		return err
	})
	return out, err
}

func scanUsageRows(rows pgx.Rows) ([]UsageEvent, error) {
	out := make([]UsageEvent, 0, 64)
	for rows.Next() {
		var ev UsageEvent
		if err := rows.Scan(
			&ev.ID, &ev.IdempotencyKey, &ev.PeriodMonth, &ev.OccurredAt,
			&ev.Department, &ev.Employee, &ev.Project, &ev.PluginSlug, &ev.Model, &ev.TaskType, &ev.Status,
			&ev.InputTokens, &ev.OutputTokens, &ev.CachedTokens,
			&ev.CostMicroUnits, &ev.CostCents, &ev.Currency, &ev.PricingSource,
			&ev.SavedMinutes, &ev.Note, &ev.CreatedAt,
		); err != nil {
			return nil, err
		}
		ev.CostDisplay = FormatMoneyMicro(ev.CostMicroUnits, ev.Currency)
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *PGStore) UpsertBudget(ctx context.Context, policy BudgetPolicy) (BudgetPolicy, error) {
	policy.UpdatedAt = s.now().UTC()
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		_, err := tx.Exec(txCtx, `
			INSERT INTO ledger_budgets (
				id, org_id, space_id, scope_type, scope_value, period_month,
				hard_cap_cents, warn_bps, currency, enabled, note, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
			ON CONFLICT (org_id, space_id, scope_type, scope_value, period_month) DO UPDATE SET
				hard_cap_cents = EXCLUDED.hard_cap_cents,
				warn_bps = EXCLUDED.warn_bps,
				currency = EXCLUDED.currency,
				enabled = EXCLUDED.enabled,
				note = EXCLUDED.note,
				updated_at = EXCLUDED.updated_at`,
			policy.ID, tenant.OrgID, tenant.SpaceID,
			policy.ScopeType, policy.ScopeValue, policy.PeriodMonth,
			policy.HardCapCents, policy.WarnBps, policy.Currency, policy.Enabled, policy.Note, policy.UpdatedAt,
		)
		if err != nil {
			return fmt.Errorf("upsert budget policy: %w", err)
		}
		return nil
	})
	if err != nil {
		return BudgetPolicy{}, err
	}
	return policy, nil
}

func (s *PGStore) ListBudgets(ctx context.Context) ([]BudgetPolicy, error) {
	var out []BudgetPolicy
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, scope_type, scope_value, period_month,
			       hard_cap_cents, warn_bps, currency, enabled, note, updated_at
			FROM ledger_budgets
			WHERE org_id = $1 AND space_id = $2
			ORDER BY scope_type ASC, scope_value ASC, period_month ASC`,
			tenant.OrgID, tenant.SpaceID,
		)
		if err != nil {
			return fmt.Errorf("list budgets: %w", err)
		}
		defer rows.Close()
		out = make([]BudgetPolicy, 0, 16)
		for rows.Next() {
			var b BudgetPolicy
			if err := rows.Scan(
				&b.ID, &b.ScopeType, &b.ScopeValue, &b.PeriodMonth,
				&b.HardCapCents, &b.WarnBps, &b.Currency, &b.Enabled, &b.Note, &b.UpdatedAt,
			); err != nil {
				return err
			}
			b.HardCapMicro = b.HardCapCents * MicroUnitsPerCent
			b.HardCapDisplay = FormatMoneyCents(b.HardCapCents, b.Currency)
			b.WarnPct = FormatBpsPercent(b.WarnBps, true)
			out = append(out, b)
		}
		return rows.Err()
	})
	return out, err
}

func (s *PGStore) DeleteBudget(ctx context.Context, id string) (bool, error) {
	if strings.TrimSpace(id) == "" {
		return false, nil
	}
	var deleted bool
	err := s.withTenantTx(ctx, func(txCtx context.Context, tx pgx.Tx, tenant appstorekit.TenantScope) error {
		tag, err := tx.Exec(txCtx, `
			DELETE FROM ledger_budgets
			WHERE org_id = $1 AND space_id = $2 AND id = $3`,
			tenant.OrgID, tenant.SpaceID, id,
		)
		if err != nil {
			return fmt.Errorf("delete budget: %w", err)
		}
		deleted = tag.RowsAffected() > 0
		return nil
	})
	return deleted, err
}

func (s *PGStore) Stats() (int, int) {
	// Under FORCE ROW LEVEL SECURITY, unscoped healthz queries intentionally return 0
	// rather than leaking cross-tenant aggregate row counts.
	return 0, 0
}
