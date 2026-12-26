package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgOpTimeout = 5 * time.Second

// PGStore persists sandbox baselines, immutable snapshots, comparisons, and tenant settings
// exclusively inside isolated PostgreSQL 17 schema `app_scenario_sandbox` with PG17 RLS.
type PGStore struct {
	pool     *pgxpool.Pool
	defaults SandboxThresholds
	now      func() time.Time
	baseSeq  atomic.Uint64
	snapSeq  atomic.Uint64
	compSeq  atomic.Uint64
}

var _ SandboxStorage = (*PGStore)(nil)

// NewPGStore connects via appstorekit.OpenPool (bounded MaxConns=3, MinConns=0),
// pins `search_path=app_scenario_sandbox`, and applies versioned migrations.
func NewPGStore(ctx context.Context, databaseURL string, defaults SandboxThresholds, now func() time.Time) (*PGStore, error) {
	if now == nil {
		now = time.Now
	}
	pool, err := appstorekit.OpenPool(ctx, databaseURL, AppSandboxSchemaName)
	if err != nil {
		return nil, err
	}
	if err := RunPGMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &PGStore{
		pool:     pool,
		defaults: defaults.normalized(),
		now:      now,
	}, nil
}

func (s *PGStore) StorageMode() string { return StorageModePG17 }

func (s *PGStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func pgContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, pgOpTimeout)
}

func tenantSettingsID(scope appstorekit.TenantScope) string {
	norm := scope.Normalized()
	return norm.OrgID + ":" + norm.SpaceID
}

func (s *PGStore) Thresholds(ctx context.Context) SandboxThresholds {
	scope, ok := appstorekit.TenantFromContext(ctx)
	if !ok || scope.IsEmpty() {
		return s.defaults
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var loaded SandboxThresholds
	err := appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(txCtx, `
			SELECT default_currency, healthy_margin_bps, caution_margin_bps,
			       min_cash_buffer_weeks, max_snapshots
			FROM sandbox_settings
			WHERE org_id = $1 AND space_id = $2
			LIMIT 1`, scope.OrgID, scope.SpaceID,
		).Scan(
			&loaded.DefaultCurrency,
			&loaded.HealthyMarginBps,
			&loaded.CautionMarginBps,
			&loaded.MinCashBufferWeeks,
			&loaded.MaxSnapshots,
		)
	})
	if err != nil {
		return s.defaults
	}
	return loaded.normalized()
}

func (s *PGStore) UpdateThresholds(ctx context.Context, patch ThresholdPatch) (SandboxThresholds, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return SandboxThresholds{}, err
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	next, err := applyThresholdPatch(s.Thresholds(ctx), patch)
	if err != nil {
		return SandboxThresholds{}, err
	}
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(txCtx, `
			INSERT INTO sandbox_settings (
				id, org_id, space_id, default_currency, healthy_margin_bps, caution_margin_bps,
				min_cash_buffer_weeks, max_snapshots, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (id) DO UPDATE SET
				default_currency = EXCLUDED.default_currency,
				healthy_margin_bps = EXCLUDED.healthy_margin_bps,
				caution_margin_bps = EXCLUDED.caution_margin_bps,
				min_cash_buffer_weeks = EXCLUDED.min_cash_buffer_weeks,
				max_snapshots = EXCLUDED.max_snapshots,
				updated_at = EXCLUDED.updated_at
			WHERE sandbox_settings.org_id = EXCLUDED.org_id
			  AND sandbox_settings.space_id = EXCLUDED.space_id`,
			tenantSettingsID(scope), scope.OrgID, scope.SpaceID,
			next.DefaultCurrency,
			next.HealthyMarginBps,
			next.CautionMarginBps,
			next.MinCashBufferWeeks,
			next.MaxSnapshots,
			s.now().UTC(),
		)
		return err
	})
	if err != nil {
		return SandboxThresholds{}, fmt.Errorf("persist sandbox settings: %w", err)
	}
	return next, nil
}

func (s *PGStore) SaveBaseline(ctx context.Context, base BaselineModel) (BaselineModel, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return BaselineModel{}, err
	}
	opCtx, cancel := pgContext(ctx)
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

	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(txCtx, `
			INSERT INTO sandbox_baselines (
				id, org_id, space_id, name, company_name, currency, period_type,
				volume_units, revenue_cents, unit_cost_cents, freight_cost_cents,
				returns_rebates_cents, fixed_overhead_cents, fx_exposure_cents,
				ar_days, ap_days, starting_cash_cents, credit_limit_cents,
				notes, created_at, updated_at
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7,
				$8, $9, $10, $11,
				$12, $13, $14,
				$15, $16, $17, $18,
				$19, $20, $21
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
				updated_at = EXCLUDED.updated_at
			WHERE sandbox_baselines.org_id = EXCLUDED.org_id
			  AND sandbox_baselines.space_id = EXCLUDED.space_id`,
			base.ID, scope.OrgID, scope.SpaceID,
			base.Name, base.CompanyName, base.Currency, base.PeriodType,
			base.VolumeUnits, base.RevenueCents, base.UnitCostCents, base.FreightCostCents,
			base.ReturnsRebatesCents, base.FixedOverheadCents, base.FXExposureCents,
			base.ARDays, base.APDays, base.StartingCashCents, base.CreditLimitCents,
			base.Notes, base.CreatedAt, base.UpdatedAt,
		)
		return err
	})
	if err != nil {
		return BaselineModel{}, fmt.Errorf("persist baseline: %w", err)
	}
	return base, nil
}

func (s *PGStore) GetBaseline(ctx context.Context, id string) (BaselineModel, bool) {
	if strings.TrimSpace(id) == "" {
		return BaselineModel{}, false
	}
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return BaselineModel{}, false
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var b BaselineModel
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(txCtx, `
			SELECT id, name, company_name, currency, period_type,
			       volume_units, revenue_cents, unit_cost_cents, freight_cost_cents,
			       returns_rebates_cents, fixed_overhead_cents, fx_exposure_cents,
			       ar_days, ap_days, starting_cash_cents, credit_limit_cents,
			       notes, created_at, updated_at
			FROM sandbox_baselines
			WHERE org_id = $1 AND space_id = $2 AND id = $3`,
			scope.OrgID, scope.SpaceID, strings.TrimSpace(id),
		).Scan(
			&b.ID, &b.Name, &b.CompanyName, &b.Currency, &b.PeriodType,
			&b.VolumeUnits, &b.RevenueCents, &b.UnitCostCents, &b.FreightCostCents,
			&b.ReturnsRebatesCents, &b.FixedOverheadCents, &b.FXExposureCents,
			&b.ARDays, &b.APDays, &b.StartingCashCents, &b.CreditLimitCents,
			&b.Notes, &b.CreatedAt, &b.UpdatedAt,
		)
	})
	if errors.Is(err, pgx.ErrNoRows) || err != nil {
		return BaselineModel{}, false
	}
	return b, true
}

func (s *PGStore) ListBaselines(ctx context.Context, limit int) []BaselineModel {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return []BaselineModel{}
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	out := make([]BaselineModel, 0, minInt(limit, 32))
	_ = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, name, company_name, currency, period_type,
			       volume_units, revenue_cents, unit_cost_cents, freight_cost_cents,
			       returns_rebates_cents, fixed_overhead_cents, fx_exposure_cents,
			       ar_days, ap_days, starting_cash_cents, credit_limit_cents,
			       notes, created_at, updated_at
			FROM sandbox_baselines
			WHERE org_id = $1 AND space_id = $2
			ORDER BY updated_at DESC, id DESC
			LIMIT $3`, scope.OrgID, scope.SpaceID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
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
		return rows.Err()
	})
	return out
}

func (s *PGStore) DeleteBaseline(ctx context.Context, id string) bool {
	if strings.TrimSpace(id) == "" {
		return false
	}
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return false
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	deleted := false
	_ = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(txCtx,
			`DELETE FROM sandbox_baselines WHERE org_id = $1 AND space_id = $2 AND id = $3`,
			scope.OrgID, scope.SpaceID, strings.TrimSpace(id),
		)
		if err != nil {
			return err
		}
		deleted = tag.RowsAffected() > 0
		return nil
	})
	return deleted
}

func (s *PGStore) SaveSnapshot(ctx context.Context, snap ScenarioSnapshot) (ScenarioSnapshot, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return ScenarioSnapshot{}, err
	}
	opCtx, cancel := pgContext(ctx)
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

	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(txCtx, `
			INSERT INTO sandbox_snapshots (
				id, org_id, space_id, baseline_id, scenario_name, currency,
				projected_revenue_cents, projected_profit_cents, projected_margin_bps,
				break_even_revenue_cents, min_cash_cents, cash_out_week,
				verdict_color, verdict_label, shock_payload, result_payload, created_at
			) VALUES (
				$1, $2, $3, $4, $5, $6,
				$7, $8, $9,
				$10, $11, $12,
				$13, $14, $15, $16, $17
			)`,
			snap.ID, scope.OrgID, scope.SpaceID,
			snap.BaselineID, snap.ScenarioName, normalizeCurrency(snap.Currency),
			snap.ProjectedRevenueCents, snap.ProjectedProfitCents, snap.ProjectedMarginBps,
			snap.BreakEvenRevenueCents, snap.MinCashCents, snap.CashOutWeek,
			snap.VerdictColor, snap.VerdictLabel, shockRaw, resRaw, snap.CreatedAt,
		)
		return err
	})
	if err != nil {
		return ScenarioSnapshot{}, fmt.Errorf("persist snapshot: %w", err)
	}
	return snap, nil
}

func (s *PGStore) GetSnapshot(ctx context.Context, id string) (ScenarioSnapshot, bool) {
	if strings.TrimSpace(id) == "" {
		return ScenarioSnapshot{}, false
	}
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return ScenarioSnapshot{}, false
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var sn ScenarioSnapshot
	var shockRaw, resRaw []byte
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(txCtx, `
			SELECT id, baseline_id, scenario_name, currency,
			       projected_revenue_cents, projected_profit_cents, projected_margin_bps,
			       break_even_revenue_cents, min_cash_cents, cash_out_week,
			       verdict_color, verdict_label, shock_payload, result_payload, created_at
			FROM sandbox_snapshots
			WHERE org_id = $1 AND space_id = $2 AND id = $3`,
			scope.OrgID, scope.SpaceID, strings.TrimSpace(id),
		).Scan(
			&sn.ID, &sn.BaselineID, &sn.ScenarioName, &sn.Currency,
			&sn.ProjectedRevenueCents, &sn.ProjectedProfitCents, &sn.ProjectedMarginBps,
			&sn.BreakEvenRevenueCents, &sn.MinCashCents, &sn.CashOutWeek,
			&sn.VerdictColor, &sn.VerdictLabel, &shockRaw, &resRaw, &sn.CreatedAt,
		)
	})
	if errors.Is(err, pgx.ErrNoRows) || err != nil {
		return ScenarioSnapshot{}, false
	}
	_ = json.Unmarshal(shockRaw, &sn.Shock)
	_ = json.Unmarshal(resRaw, &sn.Result)
	return sn, true
}

func (s *PGStore) ListSnapshots(ctx context.Context, baselineID string, limit int) []SnapshotSummary {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return []SnapshotSummary{}
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	out := make([]SnapshotSummary, 0, minInt(limit, 32))
	filterBase := strings.TrimSpace(baselineID)
	_ = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		var (
			rows pgx.Rows
			err  error
		)
		if filterBase != "" {
			rows, err = tx.Query(txCtx, `
				SELECT id, baseline_id, scenario_name, currency,
				       projected_revenue_cents, projected_profit_cents, projected_margin_bps,
				       min_cash_cents, cash_out_week, verdict_color, verdict_label, created_at
				FROM sandbox_snapshots
				WHERE org_id = $1 AND space_id = $2 AND baseline_id = $3
				ORDER BY created_at DESC, id DESC
				LIMIT $4`, scope.OrgID, scope.SpaceID, filterBase, limit)
		} else {
			rows, err = tx.Query(txCtx, `
				SELECT id, baseline_id, scenario_name, currency,
				       projected_revenue_cents, projected_profit_cents, projected_margin_bps,
				       min_cash_cents, cash_out_week, verdict_color, verdict_label, created_at
				FROM sandbox_snapshots
				WHERE org_id = $1 AND space_id = $2
				ORDER BY created_at DESC, id DESC
				LIMIT $3`, scope.OrgID, scope.SpaceID, limit)
		}
		if err != nil {
			return err
		}
		defer rows.Close()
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
		return rows.Err()
	})
	return out
}

func (s *PGStore) SaveComparison(ctx context.Context, comp ComparisonResult) (ComparisonResult, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return ComparisonResult{}, err
	}
	opCtx, cancel := pgContext(ctx)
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

	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(txCtx, `
			INSERT INTO sandbox_comparisons (
				id, org_id, space_id, baseline_id, title, recommended_name,
				scenario_count, comparison_payload, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			comp.ID, scope.OrgID, scope.SpaceID,
			comp.BaselineID, comp.Title, comp.RecommendedName,
			len(comp.Items), raw, comp.CreatedAt,
		)
		return err
	})
	if err != nil {
		slog.Warn("ext-scenario-sandbox: persist comparison failed", "error", err)
		return ComparisonResult{}, fmt.Errorf("persist comparison: %w", err)
	}
	return comp, nil
}

func (s *PGStore) GetComparison(ctx context.Context, id string) (ComparisonResult, bool) {
	if strings.TrimSpace(id) == "" {
		return ComparisonResult{}, false
	}
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return ComparisonResult{}, false
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	var raw []byte
	err = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(txCtx, `
			SELECT comparison_payload
			FROM sandbox_comparisons
			WHERE org_id = $1 AND space_id = $2 AND id = $3`,
			scope.OrgID, scope.SpaceID, strings.TrimSpace(id),
		).Scan(&raw)
	})
	if errors.Is(err, pgx.ErrNoRows) || err != nil {
		return ComparisonResult{}, false
	}
	var out ComparisonResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return ComparisonResult{}, false
	}
	return out, true
}

func (s *PGStore) ListComparisons(ctx context.Context, limit int) []ComparisonSummary {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return []ComparisonSummary{}
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	opCtx, cancel := pgContext(ctx)
	defer cancel()

	out := make([]ComparisonSummary, 0, minInt(limit, 32))
	_ = appstorekit.WithTenantTx(opCtx, s.pool, scope, func(txCtx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, baseline_id, title, recommended_name, scenario_count, created_at
			FROM sandbox_comparisons
			WHERE org_id = $1 AND space_id = $2
			ORDER BY created_at DESC, id DESC
			LIMIT $3`, scope.OrgID, scope.SpaceID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sm ComparisonSummary
			if err := rows.Scan(&sm.ID, &sm.BaselineID, &sm.Title, &sm.RecommendedName, &sm.ScenarioCount, &sm.CreatedAt); err != nil {
				continue
			}
			out = append(out, sm)
		}
		return rows.Err()
	})
	return out
}

func (s *PGStore) Stats() StorageStats {
	ctx, cancel := pgContext(context.Background())
	defer cancel()
	var st StorageStats
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM sandbox_baselines`).Scan(&st.BaselineCount)
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM sandbox_snapshots`).Scan(&st.SnapshotCount)
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM sandbox_comparisons`).Scan(&st.ComparisonCount)
	return st
}
