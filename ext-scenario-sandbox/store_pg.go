package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgOpTimeout = 5 * time.Second

// PGStore persists sandbox baselines, immutable snapshots, comparisons, and settings
// exclusively inside isolated PostgreSQL 17 schema `app_scenario_sandbox`.
type PGStore struct {
	pool    *pgxpool.Pool
	mu      sync.RWMutex
	cached  SandboxThresholds
	now     func() time.Time
	baseSeq atomic.Uint64
	snapSeq atomic.Uint64
	compSeq atomic.Uint64
}

var _ SandboxStorage = (*PGStore)(nil)

// NewPGStore connects using FDBASE_PLUGIN_DATABASE_URL (or FDBASE_APP_DSN), pins
// `search_path=app_scenario_sandbox`, applies embedded SQL migrations, and seeds default settings.
func NewPGStore(ctx context.Context, databaseURL string, defaults SandboxThresholds, now func() time.Time) (*PGStore, error) {
	dsn := strings.TrimSpace(databaseURL)
	if dsn == "" {
		return nil, errors.New("ext-scenario-sandbox: FDBASE_PLUGIN_DATABASE_URL is empty")
	}
	if now == nil {
		now = time.Now
	}
	norm := defaults.normalized()

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("ext-scenario-sandbox: parse database url: %w", err)
	}
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = AppSandboxSchemaName
	cfg.MaxConns = 16
	cfg.MinConns = 1

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("ext-scenario-sandbox: open pgxpool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ext-scenario-sandbox: ping pg17 app_scenario_sandbox: %w", err)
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
		return nil, fmt.Errorf("ext-scenario-sandbox: init settings: %w", err)
	}
	return s, nil
}

func (s *PGStore) ensureAndLoadSettings(ctx context.Context, defaults SandboxThresholds) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO sandbox_settings (
			id, default_currency, healthy_margin_bps, caution_margin_bps,
			min_cash_buffer_weeks, max_snapshots, updated_at
		) VALUES ('default', $1, $2, $3, $4, $5, $6)
		ON CONFLICT (id) DO NOTHING`,
		defaults.DefaultCurrency,
		defaults.HealthyMarginBps,
		defaults.CautionMarginBps,
		defaults.MinCashBufferWeeks,
		defaults.MaxSnapshots,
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

func (s *PGStore) loadSettings(ctx context.Context) (SandboxThresholds, error) {
	var t SandboxThresholds
	err := s.pool.QueryRow(ctx, `
		SELECT default_currency, healthy_margin_bps, caution_margin_bps,
		       min_cash_buffer_weeks, max_snapshots
		FROM sandbox_settings
		WHERE id = 'default'`).Scan(
		&t.DefaultCurrency,
		&t.HealthyMarginBps,
		&t.CautionMarginBps,
		&t.MinCashBufferWeeks,
		&t.MaxSnapshots,
	)
	if err != nil {
		return SandboxThresholds{}, err
	}
	return t.normalized(), nil
}

func (s *PGStore) StorageMode() string { return StorageModePG17 }

func (s *PGStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func (s *PGStore) Thresholds() SandboxThresholds {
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

func (s *PGStore) UpdateThresholds(patch ThresholdPatch) (SandboxThresholds, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	next, err := applyThresholdPatch(s.Thresholds(), patch)
	if err != nil {
		return SandboxThresholds{}, err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO sandbox_settings (
			id, default_currency, healthy_margin_bps, caution_margin_bps,
			min_cash_buffer_weeks, max_snapshots, updated_at
		) VALUES ('default', $1, $2, $3, $4, $5, $6)
		ON CONFLICT (id) DO UPDATE SET
			default_currency = EXCLUDED.default_currency,
			healthy_margin_bps = EXCLUDED.healthy_margin_bps,
			caution_margin_bps = EXCLUDED.caution_margin_bps,
			min_cash_buffer_weeks = EXCLUDED.min_cash_buffer_weeks,
			max_snapshots = EXCLUDED.max_snapshots,
			updated_at = EXCLUDED.updated_at`,
		next.DefaultCurrency,
		next.HealthyMarginBps,
		next.CautionMarginBps,
		next.MinCashBufferWeeks,
		next.MaxSnapshots,
		s.now().UTC(),
	)
	if err != nil {
		return SandboxThresholds{}, fmt.Errorf("persist sandbox settings: %w", err)
	}
	s.mu.Lock()
	s.cached = next
	s.mu.Unlock()
	return next, nil
}

func (s *PGStore) SaveBaseline(base BaselineModel) (BaselineModel, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	now := s.now().UTC()
	if strings.TrimSpace(base.ID) == "" {
		seq := s.baseSeq.Add(1)
		base.ID = fmt.Sprintf("base-%d-%04d", now.UnixNano(), seq)
	}
	if base.CreatedAt.IsZero() {
		base.CreatedAt = now
	}
	base.UpdatedAt = now

	_, err := s.pool.Exec(ctx, `
		INSERT INTO sandbox_baselines (
			id, org_id, space_id, name, company_name, currency, period_type,
			volume_units, revenue_cents, unit_cost_cents, freight_cost_cents,
			returns_rebates_cents, fixed_overhead_cents, fx_exposure_cents,
			ar_days, ap_days, starting_cash_cents, credit_limit_cents,
			notes, created_at, updated_at
		) VALUES (
			$1, '', '', $2, $3, $4, $5,
			$6, $7, $8, $9,
			$10, $11, $12,
			$13, $14, $15, $16,
			$17, $18, $19
		)
		ON CONFLICT (id) DO UPDATE SET
			name = EXCLUDED.name,
			company_name = EXCLUDED.company_name,
			currency = EXCLUDED.currency,
			period_type = EXCLUDED.period_type,
			volume_units = EXCLUDED.volume_units,
			revenue_cents = EXCLUDED.revenue_cents,
			unit_cost_cents = EXCLUDED.unit_cost_cents,
			freight_cost_cents = EXCLUDED.freight_cost_cents,
			returns_rebates_cents = EXCLUDED.returns_rebates_cents,
			fixed_overhead_cents = EXCLUDED.fixed_overhead_cents,
			fx_exposure_cents = EXCLUDED.fx_exposure_cents,
			ar_days = EXCLUDED.ar_days,
			ap_days = EXCLUDED.ap_days,
			starting_cash_cents = EXCLUDED.starting_cash_cents,
			credit_limit_cents = EXCLUDED.credit_limit_cents,
			notes = EXCLUDED.notes,
			updated_at = EXCLUDED.updated_at`,
		base.ID, base.Name, base.CompanyName, base.Currency, base.PeriodType,
		base.VolumeUnits, base.RevenueCents, base.UnitCostCents, base.FreightCostCents,
		base.ReturnsRebatesCents, base.FixedOverheadCents, base.FXExposureCents,
		base.ARDays, base.APDays, base.StartingCashCents, base.CreditLimitCents,
		base.Notes, base.CreatedAt, base.UpdatedAt,
	)
	if err != nil {
		return BaselineModel{}, fmt.Errorf("persist baseline: %w", err)
	}
	return base, nil
}

func (s *PGStore) GetBaseline(id string) (BaselineModel, bool) {
	if strings.TrimSpace(id) == "" {
		return BaselineModel{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	var b BaselineModel
	err := s.pool.QueryRow(ctx, `
		SELECT id, name, company_name, currency, period_type,
		       volume_units, revenue_cents, unit_cost_cents, freight_cost_cents,
		       returns_rebates_cents, fixed_overhead_cents, fx_exposure_cents,
		       ar_days, ap_days, starting_cash_cents, credit_limit_cents,
		       notes, created_at, updated_at
		FROM sandbox_baselines
		WHERE id = $1`, strings.TrimSpace(id)).Scan(
		&b.ID, &b.Name, &b.CompanyName, &b.Currency, &b.PeriodType,
		&b.VolumeUnits, &b.RevenueCents, &b.UnitCostCents, &b.FreightCostCents,
		&b.ReturnsRebatesCents, &b.FixedOverheadCents, &b.FXExposureCents,
		&b.ARDays, &b.APDays, &b.StartingCashCents, &b.CreditLimitCents,
		&b.Notes, &b.CreatedAt, &b.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) || err != nil {
		return BaselineModel{}, false
	}
	return b, true
}

func (s *PGStore) ListBaselines(limit int) []BaselineModel {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, `
		SELECT id, name, company_name, currency, period_type,
		       volume_units, revenue_cents, unit_cost_cents, freight_cost_cents,
		       returns_rebates_cents, fixed_overhead_cents, fx_exposure_cents,
		       ar_days, ap_days, starting_cash_cents, credit_limit_cents,
		       notes, created_at, updated_at
		FROM sandbox_baselines
		ORDER BY updated_at DESC, id DESC
		LIMIT $1`, limit)
	if err != nil {
		return []BaselineModel{}
	}
	defer rows.Close()
	out := make([]BaselineModel, 0, minInt(limit, 32))
	for rows.Next() {
		var b BaselineModel
		if err := rows.Scan(
			&b.ID, &b.Name, &b.CompanyName, &b.Currency, &b.PeriodType,
			&b.VolumeUnits, &b.RevenueCents, &b.UnitCostCents, &b.FreightCostCents,
			&b.ReturnsRebatesCents, &b.FixedOverheadCents, &b.FXExposureCents,
			&b.ARDays, &b.APDays, &b.StartingCashCents, &b.CreditLimitCents,
			&b.Notes, &b.CreatedAt, &b.UpdatedAt,
		); err != nil {
			continue
		}
		out = append(out, b)
	}
	return out
}

func (s *PGStore) DeleteBaseline(id string) bool {
	if strings.TrimSpace(id) == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	tag, err := s.pool.Exec(ctx, `DELETE FROM sandbox_baselines WHERE id = $1`, strings.TrimSpace(id))
	if err != nil {
		return false
	}
	return tag.RowsAffected() > 0
}

func (s *PGStore) SaveSnapshot(snap ScenarioSnapshot) (ScenarioSnapshot, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	now := s.now().UTC()
	if strings.TrimSpace(snap.ID) == "" {
		seq := s.snapSeq.Add(1)
		snap.ID = fmt.Sprintf("snap-%d-%04d", now.UnixNano(), seq)
	}
	if snap.CreatedAt.IsZero() {
		snap.CreatedAt = now
	}
	shockRaw, err := json.Marshal(snap.Shock)
	if err != nil {
		return ScenarioSnapshot{}, fmt.Errorf("marshal snapshot shock: %w", err)
	}
	resRaw, err := json.Marshal(snap.Result)
	if err != nil {
		return ScenarioSnapshot{}, fmt.Errorf("marshal snapshot result: %w", err)
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO sandbox_snapshots (
			id, org_id, space_id, baseline_id, scenario_name, currency,
			projected_revenue_cents, projected_profit_cents, projected_margin_bps,
			break_even_revenue_cents, min_cash_cents, cash_out_week,
			verdict_color, verdict_label, shock_payload, result_payload, created_at
		) VALUES (
			$1, '', '', $2, $3, $4,
			$5, $6, $7,
			$8, $9, $10,
			$11, $12, $13, $14, $15
		)`,
		snap.ID, snap.BaselineID, snap.ScenarioName, normalizeCurrency(snap.Currency),
		snap.ProjectedRevenueCents, snap.ProjectedProfitCents, snap.ProjectedMarginBps,
		snap.BreakEvenRevenueCents, snap.MinCashCents, snap.CashOutWeek,
		snap.VerdictColor, snap.VerdictLabel, shockRaw, resRaw, snap.CreatedAt,
	)
	if err != nil {
		return ScenarioSnapshot{}, fmt.Errorf("persist snapshot: %w", err)
	}
	return snap, nil
}

func (s *PGStore) GetSnapshot(id string) (ScenarioSnapshot, bool) {
	if strings.TrimSpace(id) == "" {
		return ScenarioSnapshot{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	var sn ScenarioSnapshot
	var shockRaw, resRaw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT id, baseline_id, scenario_name, currency,
		       projected_revenue_cents, projected_profit_cents, projected_margin_bps,
		       break_even_revenue_cents, min_cash_cents, cash_out_week,
		       verdict_color, verdict_label, shock_payload, result_payload, created_at
		FROM sandbox_snapshots
		WHERE id = $1`, strings.TrimSpace(id)).Scan(
		&sn.ID, &sn.BaselineID, &sn.ScenarioName, &sn.Currency,
		&sn.ProjectedRevenueCents, &sn.ProjectedProfitCents, &sn.ProjectedMarginBps,
		&sn.BreakEvenRevenueCents, &sn.MinCashCents, &sn.CashOutWeek,
		&sn.VerdictColor, &sn.VerdictLabel, &shockRaw, &resRaw, &sn.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) || err != nil {
		return ScenarioSnapshot{}, false
	}
	_ = json.Unmarshal(shockRaw, &sn.Shock)
	_ = json.Unmarshal(resRaw, &sn.Result)
	return sn, true
}

func (s *PGStore) ListSnapshots(baselineID string, limit int) []SnapshotSummary {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	var (
		rows pgx.Rows
		err  error
	)
	filterBase := strings.TrimSpace(baselineID)
	if filterBase != "" {
		rows, err = s.pool.Query(ctx, `
			SELECT id, baseline_id, scenario_name, currency,
			       projected_revenue_cents, projected_profit_cents, projected_margin_bps,
			       min_cash_cents, cash_out_week, verdict_color, verdict_label, created_at
			FROM sandbox_snapshots
			WHERE baseline_id = $1
			ORDER BY created_at DESC, id DESC
			LIMIT $2`, filterBase, limit)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT id, baseline_id, scenario_name, currency,
			       projected_revenue_cents, projected_profit_cents, projected_margin_bps,
			       min_cash_cents, cash_out_week, verdict_color, verdict_label, created_at
			FROM sandbox_snapshots
			ORDER BY created_at DESC, id DESC
			LIMIT $1`, limit)
	}
	if err != nil {
		return []SnapshotSummary{}
	}
	defer rows.Close()
	out := make([]SnapshotSummary, 0, minInt(limit, 32))
	for rows.Next() {
		var sm SnapshotSummary
		if err := rows.Scan(
			&sm.ID, &sm.BaselineID, &sm.ScenarioName, &sm.Currency,
			&sm.ProjectedRevenueCents, &sm.ProjectedProfitCents, &sm.ProjectedMarginBps,
			&sm.MinCashCents, &sm.CashOutWeek, &sm.VerdictColor, &sm.VerdictLabel, &sm.CreatedAt,
		); err != nil {
			continue
		}
		cur := normalizeCurrency(sm.Currency)
		sm.ProjectedRevenueDisp = FormatMoneyCents(sm.ProjectedRevenueCents, cur)
		sm.ProjectedProfitDisp = FormatMoneyCents(sm.ProjectedProfitCents, cur)
		sm.ProjectedMarginPct = FormatBpsPercent(sm.ProjectedMarginBps, sm.ProjectedRevenueCents > 0)
		sm.MinCashDisp = FormatMoneyCents(sm.MinCashCents, cur)
		out = append(out, sm)
	}
	return out
}

func (s *PGStore) SaveComparison(comp ComparisonResult) (ComparisonResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	now := s.now().UTC()
	if strings.TrimSpace(comp.ID) == "" {
		seq := s.compSeq.Add(1)
		comp.ID = fmt.Sprintf("cmp-%d-%04d", now.UnixNano(), seq)
	}
	if comp.CreatedAt.IsZero() {
		comp.CreatedAt = now
	}
	raw, err := json.Marshal(comp)
	if err != nil {
		return ComparisonResult{}, fmt.Errorf("marshal comparison: %w", err)
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO sandbox_comparisons (
			id, org_id, space_id, baseline_id, title, recommended_name,
			scenario_count, comparison_payload, created_at
		) VALUES ($1, '', '', $2, $3, $4, $5, $6, $7)`,
		comp.ID, comp.BaselineID, comp.Title, comp.RecommendedName,
		len(comp.Items), raw, comp.CreatedAt,
	)
	if err != nil {
		slog.Warn("ext-scenario-sandbox: persist comparison failed", "error", err)
		return ComparisonResult{}, fmt.Errorf("persist comparison: %w", err)
	}
	return comp, nil
}

func (s *PGStore) GetComparison(id string) (ComparisonResult, bool) {
	if strings.TrimSpace(id) == "" {
		return ComparisonResult{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT comparison_payload
		FROM sandbox_comparisons
		WHERE id = $1`, strings.TrimSpace(id)).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) || err != nil {
		return ComparisonResult{}, false
	}
	var out ComparisonResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return ComparisonResult{}, false
	}
	return out, true
}

func (s *PGStore) ListComparisons(limit int) []ComparisonSummary {
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, `
		SELECT id, baseline_id, title, recommended_name, scenario_count, created_at
		FROM sandbox_comparisons
		ORDER BY created_at DESC, id DESC
		LIMIT $1`, limit)
	if err != nil {
		return []ComparisonSummary{}
	}
	defer rows.Close()
	out := make([]ComparisonSummary, 0, minInt(limit, 32))
	for rows.Next() {
		var sm ComparisonSummary
		if err := rows.Scan(&sm.ID, &sm.BaselineID, &sm.Title, &sm.RecommendedName, &sm.ScenarioCount, &sm.CreatedAt); err != nil {
			continue
		}
		out = append(out, sm)
	}
	return out
}

func (s *PGStore) Stats() StorageStats {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	var st StorageStats
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM sandbox_baselines`).Scan(&st.BaselineCount)
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM sandbox_snapshots`).Scan(&st.SnapshotCount)
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM sandbox_comparisons`).Scan(&st.ComparisonCount)
	return st
}
