package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgOpTimeout = 5 * time.Second

// PGStore persists AI usage events, budgets, model pricing, and settings strictly inside
// isolated PostgreSQL 17 schema `app_ai_ledger`.
type PGStore struct {
	pool   *pgxpool.Pool
	mu     sync.RWMutex
	cached LedgerSettings
	now    func() time.Time
	seq    atomic.Uint64
}

var _ LedgerStore = (*PGStore)(nil)

// NewPGStore connects using FDBASE_PLUGIN_DATABASE_URL (or FDBASE_APP_DSN), pins
// `search_path=app_ai_ledger`, applies embedded SQL migrations, and seeds default settings + pricing catalog.
func NewPGStore(ctx context.Context, databaseURL string, defaults LedgerSettings, now func() time.Time) (*PGStore, error) {
	dsn := strings.TrimSpace(databaseURL)
	if dsn == "" {
		return nil, errors.New("ext-ai-ledger: FDBASE_PLUGIN_DATABASE_URL is empty")
	}
	if now == nil {
		now = time.Now
	}
	norm := defaults.normalized()

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("ext-ai-ledger: parse database url: %w", err)
	}
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = AppLedgerSchemaName
	cfg.MaxConns = 16
	cfg.MinConns = 1

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("ext-ai-ledger: open pgxpool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ext-ai-ledger: ping pg17 app_ai_ledger: %w", err)
	}
	if err := RunPGMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}

	s := &PGStore{
		pool:   pool,
		cached: norm,
		now:    now,
	}
	if err := s.ensureAndLoadSettings(ctx, norm); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ext-ai-ledger: init settings: %w", err)
	}
	if err := s.seedDefaultPricing(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ext-ai-ledger: seed pricing catalog: %w", err)
	}
	return s, nil
}

func (s *PGStore) ensureAndLoadSettings(ctx context.Context, defaults LedgerSettings) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO ledger_settings (
			id, default_currency, hourly_rate_cents, default_warn_bps,
			spike_multiplier_bps, spike_min_cents, updated_at
		) VALUES ('default', $1, $2, $3, $4, $5, $6)
		ON CONFLICT (id) DO NOTHING`,
		defaults.DefaultCurrency,
		defaults.HourlyRateCents,
		defaults.DefaultWarnBps,
		defaults.SpikeMultiplierBps,
		defaults.SpikeMinCents,
		s.now().UTC(),
	)
	if err != nil {
		return err
	}
	loaded, err := s.loadSettings(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.cached = loaded
	s.mu.Unlock()
	return nil
}

func (s *PGStore) seedDefaultPricing(ctx context.Context) error {
	now := s.now().UTC()
	for _, r := range DefaultPricingCatalog() {
		_, err := s.pool.Exec(ctx, `
			INSERT INTO ledger_model_pricing (
				model, currency, input_cents_per_1m, output_cents_per_1m, cached_input_cents_per_1m, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (model) DO NOTHING`,
			r.Model, r.Currency, r.InputCentsPer1M, r.OutputCentsPer1M, r.CachedInputCentsPer1M, now,
		)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *PGStore) loadSettings(ctx context.Context) (LedgerSettings, error) {
	var st LedgerSettings
	err := s.pool.QueryRow(ctx, `
		SELECT default_currency, hourly_rate_cents, default_warn_bps,
		       spike_multiplier_bps, spike_min_cents, updated_at
		FROM ledger_settings
		WHERE id = 'default'`).Scan(
		&st.DefaultCurrency,
		&st.HourlyRateCents,
		&st.DefaultWarnBps,
		&st.SpikeMultiplierBps,
		&st.SpikeMinCents,
		&st.UpdatedAt,
	)
	if err != nil {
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

func (s *PGStore) Settings() LedgerSettings {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	if loaded, err := s.loadSettings(ctx); err == nil {
		s.mu.Lock()
		s.cached = loaded
		s.mu.Unlock()
		return loaded
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cached
}

func (s *PGStore) UpdateSettings(patch SettingsPatch) (LedgerSettings, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	cur := s.Settings()
	next, err := applySettingsPatch(cur, patch)
	if err != nil {
		return LedgerSettings{}, err
	}
	now := s.now().UTC()
	next.UpdatedAt = now
	_, err = s.pool.Exec(ctx, `
		INSERT INTO ledger_settings (
			id, default_currency, hourly_rate_cents, default_warn_bps,
			spike_multiplier_bps, spike_min_cents, updated_at
		) VALUES ('default', $1, $2, $3, $4, $5, $6)
		ON CONFLICT (id) DO UPDATE SET
			default_currency = EXCLUDED.default_currency,
			hourly_rate_cents = EXCLUDED.hourly_rate_cents,
			default_warn_bps = EXCLUDED.default_warn_bps,
			spike_multiplier_bps = EXCLUDED.spike_multiplier_bps,
			spike_min_cents = EXCLUDED.spike_min_cents,
			updated_at = EXCLUDED.updated_at`,
		next.DefaultCurrency,
		next.HourlyRateCents,
		next.DefaultWarnBps,
		next.SpikeMultiplierBps,
		next.SpikeMinCents,
		now,
	)
	if err != nil {
		return LedgerSettings{}, fmt.Errorf("persist ledger settings: %w", err)
	}
	s.mu.Lock()
	s.cached = next
	s.mu.Unlock()
	return next, nil
}

func (s *PGStore) PricingCatalog() map[string]PricingRule {
	out := make(map[string]PricingRule)
	for _, r := range DefaultPricingCatalog() {
		out[r.Model] = r
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, `
		SELECT model, currency, input_cents_per_1m, output_cents_per_1m, cached_input_cents_per_1m, updated_at
		FROM ledger_model_pricing`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var r PricingRule
		if err := rows.Scan(&r.Model, &r.Currency, &r.InputCentsPer1M, &r.OutputCentsPer1M, &r.CachedInputCentsPer1M, &r.UpdatedAt); err != nil {
			continue
		}
		out[r.Model] = r
	}
	return out
}

func (s *PGStore) UpsertPricingRule(rule PricingRule) (PricingRule, error) {
	valid, err := ValidatePricingRule(rule)
	if err != nil {
		return PricingRule{}, err
	}
	valid.UpdatedAt = s.now().UTC()
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	_, err = s.pool.Exec(ctx, `
		INSERT INTO ledger_model_pricing (
			model, currency, input_cents_per_1m, output_cents_per_1m, cached_input_cents_per_1m, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (model) DO UPDATE SET
			currency = EXCLUDED.currency,
			input_cents_per_1m = EXCLUDED.input_cents_per_1m,
			output_cents_per_1m = EXCLUDED.output_cents_per_1m,
			cached_input_cents_per_1m = EXCLUDED.cached_input_cents_per_1m,
			updated_at = EXCLUDED.updated_at`,
		valid.Model, valid.Currency, valid.InputCentsPer1M, valid.OutputCentsPer1M, valid.CachedInputCentsPer1M, valid.UpdatedAt,
	)
	if err != nil {
		return PricingRule{}, fmt.Errorf("persist pricing rule: %w", err)
	}
	return valid, nil
}

func (s *PGStore) RecordUsage(ev UsageEvent) (UsageEvent, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	ts := s.now().UTC()
	seq := s.seq.Add(1)
	if strings.TrimSpace(ev.ID) == "" {
		ev.ID = fmt.Sprintf("usg-%d-%06d", ts.UnixNano(), seq)
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = ts
	}

	if ev.IdempotencyKey != "" {
		tag, err := s.pool.Exec(ctx, `
			INSERT INTO ledger_usage_events (
				id, idempotency_key, period_month, occurred_at,
				department, employee, project, plugin_slug, model, task_type, status,
				input_tokens, output_tokens, cached_tokens,
				cost_micro_units, cost_cents, currency, pricing_source,
				saved_minutes, note, created_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)
			ON CONFLICT (idempotency_key) WHERE idempotency_key <> '' DO NOTHING`,
			ev.ID, ev.IdempotencyKey, ev.PeriodMonth, ev.OccurredAt,
			ev.Department, ev.Employee, ev.Project, ev.PluginSlug, ev.Model, ev.TaskType, ev.Status,
			ev.InputTokens, ev.OutputTokens, ev.CachedTokens,
			ev.CostMicroUnits, ev.CostCents, ev.Currency, ev.PricingSource,
			ev.SavedMinutes, ev.Note, ev.CreatedAt,
		)
		if err != nil {
			return UsageEvent{}, false, fmt.Errorf("insert usage event: %w", err)
		}
		if tag.RowsAffected() == 0 {
			existing, err := s.findByIdempotencyKey(ctx, ev.IdempotencyKey)
			if err != nil {
				return UsageEvent{}, false, err
			}
			return existing, true, nil
		}
		return ev, false, nil
	}

	_, err := s.pool.Exec(ctx, `
		INSERT INTO ledger_usage_events (
			id, idempotency_key, period_month, occurred_at,
			department, employee, project, plugin_slug, model, task_type, status,
			input_tokens, output_tokens, cached_tokens,
			cost_micro_units, cost_cents, currency, pricing_source,
			saved_minutes, note, created_at
		) VALUES ($1,'',$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)`,
		ev.ID, ev.PeriodMonth, ev.OccurredAt,
		ev.Department, ev.Employee, ev.Project, ev.PluginSlug, ev.Model, ev.TaskType, ev.Status,
		ev.InputTokens, ev.OutputTokens, ev.CachedTokens,
		ev.CostMicroUnits, ev.CostCents, ev.Currency, ev.PricingSource,
		ev.SavedMinutes, ev.Note, ev.CreatedAt,
	)
	if err != nil {
		return UsageEvent{}, false, fmt.Errorf("insert usage event: %w", err)
	}
	return ev, false, nil
}

func (s *PGStore) findByIdempotencyKey(ctx context.Context, key string) (UsageEvent, error) {
	var ev UsageEvent
	err := s.pool.QueryRow(ctx, `
		SELECT id, idempotency_key, period_month, occurred_at,
		       department, employee, project, plugin_slug, model, task_type, status,
		       input_tokens, output_tokens, cached_tokens,
		       cost_micro_units, cost_cents, currency, pricing_source,
		       saved_minutes, note, created_at
		FROM ledger_usage_events
		WHERE idempotency_key = $1`, key).Scan(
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

func (s *PGStore) ListUsage(filter UsageFilter) ([]UsageEvent, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 2000 {
		limit = 2000
	}

	var clauses []string
	var args []any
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

	query := `
		SELECT id, idempotency_key, period_month, occurred_at,
		       department, employee, project, plugin_slug, model, task_type, status,
		       input_tokens, output_tokens, cached_tokens,
		       cost_micro_units, cost_cents, currency, pricing_source,
		       saved_minutes, note, created_at
		FROM ledger_usage_events`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	args = append(args, limit)
	query += fmt.Sprintf(" ORDER BY occurred_at DESC, id DESC LIMIT $%d", len(args))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list usage events: %w", err)
	}
	defer rows.Close()
	return scanUsageRows(rows)
}

func (s *PGStore) ListUsageByPeriod(periodMonth string) ([]UsageEvent, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, `
		SELECT id, idempotency_key, period_month, occurred_at,
		       department, employee, project, plugin_slug, model, task_type, status,
		       input_tokens, output_tokens, cached_tokens,
		       cost_micro_units, cost_cents, currency, pricing_source,
		       saved_minutes, note, created_at
		FROM ledger_usage_events
		WHERE period_month = $1
		ORDER BY occurred_at ASC, id ASC`, periodMonth)
	if err != nil {
		return nil, fmt.Errorf("list usage by period: %w", err)
	}
	defer rows.Close()
	return scanUsageRows(rows)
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

func (s *PGStore) UpsertBudget(policy BudgetPolicy) (BudgetPolicy, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	policy.UpdatedAt = s.now().UTC()
	_, err := s.pool.Exec(ctx, `
		INSERT INTO ledger_budgets (
			id, scope_type, scope_value, period_month,
			hard_cap_cents, warn_bps, currency, enabled, note, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (scope_type, scope_value, period_month) DO UPDATE SET
			hard_cap_cents = EXCLUDED.hard_cap_cents,
			warn_bps = EXCLUDED.warn_bps,
			currency = EXCLUDED.currency,
			enabled = EXCLUDED.enabled,
			note = EXCLUDED.note,
			updated_at = EXCLUDED.updated_at`,
		policy.ID, policy.ScopeType, policy.ScopeValue, policy.PeriodMonth,
		policy.HardCapCents, policy.WarnBps, policy.Currency, policy.Enabled, policy.Note, policy.UpdatedAt,
	)
	if err != nil {
		return BudgetPolicy{}, fmt.Errorf("upsert budget policy: %w", err)
	}
	return policy, nil
}

func (s *PGStore) ListBudgets() ([]BudgetPolicy, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, `
		SELECT id, scope_type, scope_value, period_month,
		       hard_cap_cents, warn_bps, currency, enabled, note, updated_at
		FROM ledger_budgets
		ORDER BY scope_type ASC, scope_value ASC, period_month ASC`)
	if err != nil {
		return nil, fmt.Errorf("list budgets: %w", err)
	}
	defer rows.Close()
	out := make([]BudgetPolicy, 0, 16)
	for rows.Next() {
		var b BudgetPolicy
		if err := rows.Scan(
			&b.ID, &b.ScopeType, &b.ScopeValue, &b.PeriodMonth,
			&b.HardCapCents, &b.WarnBps, &b.Currency, &b.Enabled, &b.Note, &b.UpdatedAt,
		); err != nil {
			return nil, err
		}
		b.HardCapMicro = b.HardCapCents * MicroUnitsPerCent
		b.HardCapDisplay = FormatMoneyCents(b.HardCapCents, b.Currency)
		b.WarnPct = FormatBpsPercent(b.WarnBps, true)
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *PGStore) DeleteBudget(id string) (bool, error) {
	if strings.TrimSpace(id) == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	tag, err := s.pool.Exec(ctx, `DELETE FROM ledger_budgets WHERE id = $1`, id)
	if err != nil {
		return false, fmt.Errorf("delete budget: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

func (s *PGStore) Stats() (int, int) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	var evCount, bCount int
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM ledger_usage_events`).Scan(&evCount)
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM ledger_budgets`).Scan(&bCount)
	return evCount, bCount
}
