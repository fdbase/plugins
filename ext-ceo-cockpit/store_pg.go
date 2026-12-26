package main

import (
	"context"
	"encoding/json"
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

// PGStore persists cockpit settings, analysis runs, and morning brief snapshots
// exclusively inside isolated PostgreSQL 17 schema `app_ceo_cockpit` with FORCE RLS.
type PGStore struct {
	pool     *pgxpool.Pool
	defaults CockpitThresholds
	now      func() time.Time
	seq      atomic.Uint64
	briefSeq atomic.Uint64
}

var _ CockpitStorage = (*PGStore)(nil)

// NewPGStore connects via appstorekit.OpenPool (bounded pool, pinned search_path=app_ceo_cockpit)
// and applies embedded SQL migrations with advisory locking.
func NewPGStore(ctx context.Context, databaseURL string, defaults CockpitThresholds, now func() time.Time) (*PGStore, error) {
	if now == nil {
		now = time.Now
	}
	norm := defaults.normalized()

	pool, err := appstorekit.OpenPool(ctx, databaseURL, AppCockpitSchemaName)
	if err != nil {
		return nil, fmt.Errorf("ext-ceo-cockpit: %w", err)
	}
	if err := RunPGMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}

	return &PGStore{
		pool:     pool,
		defaults: norm,
		now:      now,
	}, nil
}

// StorageMode identifies this store as the isolated PostgreSQL 17 backend.
func (s *PGStore) StorageMode() string { return appstorekit.StorageModePG17 }

// Close cleanly releases the underlying pgxpool.
func (s *PGStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, pgOpTimeout)
}

func (s *PGStore) loadSettingsTx(ctx context.Context, tx pgx.Tx, scope appstorekit.TenantScope) (CockpitThresholds, bool, error) {
	var t CockpitThresholds
	err := tx.QueryRow(ctx, `
		SELECT default_currency, low_margin_threshold_bps, stagnant_days_threshold,
		       high_risk_overdue_days, consecutive_loss_min_orders, max_history_records
		FROM cockpit_settings
		WHERE org_id = $1 AND space_id = $2
		LIMIT 1`, scope.OrgID, scope.SpaceID).Scan(
		&t.DefaultCurrency,
		&t.LowMarginThresholdBps,
		&t.StagnantDaysThreshold,
		&t.HighRiskOverdueDays,
		&t.ConsecutiveLossMinOrders,
		&t.MaxHistoryRecords,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.defaults, false, nil
	}
	if err != nil {
		return CockpitThresholds{}, false, err
	}
	return t.normalized(), true, nil
}

// Thresholds reads the active tenant-scoped thresholds from PG17 (falling back to defaults if not yet customized).
func (s *PGStore) Thresholds(ctx context.Context, scope appstorekit.TenantScope) (CockpitThresholds, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return CockpitThresholds{}, err
	}
	opCtx, cancel := withTimeout(ctx)
	defer cancel()

	var result CockpitThresholds
	err := appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		loaded, _, err := s.loadSettingsTx(txCtx, tx, norm)
		if err != nil {
			return err
		}
		result = loaded
		return nil
	})
	if err != nil {
		return CockpitThresholds{}, fmt.Errorf("load cockpit settings: %w", err)
	}
	return result, nil
}

// UpdateThresholds atomically validates and persists a per-tenant partial threshold update.
func (s *PGStore) UpdateThresholds(ctx context.Context, scope appstorekit.TenantScope, patch ThresholdPatch) (CockpitThresholds, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return CockpitThresholds{}, err
	}
	opCtx, cancel := withTimeout(ctx)
	defer cancel()

	var updated CockpitThresholds
	err := appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		cur, _, err := s.loadSettingsTx(txCtx, tx, norm)
		if err != nil {
			return err
		}
		next, err := applyThresholdPatch(cur, patch)
		if err != nil {
			return err
		}
		rowID := tenantSettingsID(norm)
		_, err = tx.Exec(txCtx, `
			INSERT INTO cockpit_settings (
				id, org_id, space_id, default_currency, low_margin_threshold_bps, stagnant_days_threshold,
				high_risk_overdue_days, consecutive_loss_min_orders, max_history_records, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (id) DO UPDATE SET
				default_currency = EXCLUDED.default_currency,
				low_margin_threshold_bps = EXCLUDED.low_margin_threshold_bps,
				stagnant_days_threshold = EXCLUDED.stagnant_days_threshold,
				high_risk_overdue_days = EXCLUDED.high_risk_overdue_days,
				consecutive_loss_min_orders = EXCLUDED.consecutive_loss_min_orders,
				max_history_records = EXCLUDED.max_history_records,
				updated_at = EXCLUDED.updated_at
			WHERE cockpit_settings.org_id = EXCLUDED.org_id AND cockpit_settings.space_id = EXCLUDED.space_id`,
			rowID,
			norm.OrgID,
			norm.SpaceID,
			next.DefaultCurrency,
			next.LowMarginThresholdBps,
			next.StagnantDaysThreshold,
			next.HighRiskOverdueDays,
			next.ConsecutiveLossMinOrders,
			next.MaxHistoryRecords,
			s.now().UTC(),
		)
		if err != nil {
			return fmt.Errorf("persist cockpit settings: %w", err)
		}
		updated = next
		return nil
	})
	if err != nil {
		return CockpitThresholds{}, err
	}
	return updated, nil
}

// RecordAnalysis inserts an immutable tenant-scoped analysis audit row into cockpit_analysis_runs.
func (s *PGStore) RecordAnalysis(ctx context.Context, scope appstorekit.TenantScope, toolName, asOfDate, healthSignal, summary string) (AnalysisRecord, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return AnalysisRecord{}, err
	}
	now := s.now().UTC()
	seq := s.seq.Add(1)
	rec := AnalysisRecord{
		ID:           fmt.Sprintf("run-%d-%06d", now.UnixNano(), seq),
		OrgID:        norm.OrgID,
		SpaceID:      norm.SpaceID,
		ToolName:     toolName,
		AsOfDate:     asOfDate,
		HealthSignal: normalizeHealthSignal(healthSignal),
		Summary:      summary,
		CreatedAt:    now,
	}
	opCtx, cancel := withTimeout(ctx)
	defer cancel()

	err := appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(txCtx, `
			INSERT INTO cockpit_analysis_runs (
				id, org_id, space_id, tool_name, as_of_date, health_signal, summary, payload, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, '{}'::jsonb, $8)`,
			rec.ID, norm.OrgID, norm.SpaceID, rec.ToolName, rec.AsOfDate, rec.HealthSignal, rec.Summary, rec.CreatedAt,
		)
		return err
	})
	if err != nil {
		return rec, fmt.Errorf("persist analysis run: %w", err)
	}
	return rec, nil
}

// SaveLatestBrief persists a full tenant-scoped morning brief snapshot into cockpit_brief_snapshots.
func (s *PGStore) SaveLatestBrief(ctx context.Context, scope appstorekit.TenantScope, brief *MorningBriefResult) error {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return err
	}
	if brief == nil {
		return nil
	}
	raw, err := json.Marshal(brief)
	if err != nil {
		return fmt.Errorf("marshal morning brief: %w", err)
	}
	now := s.now().UTC()
	seq := s.briefSeq.Add(1)
	id := fmt.Sprintf("brf-%d-%06d", now.UnixNano(), seq)
	opCtx, cancel := withTimeout(ctx)
	defer cancel()

	return appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(txCtx, `
			INSERT INTO cockpit_brief_snapshots (
				id, org_id, space_id, as_of_date, company_name, currency, health_signal, headline, brief_payload, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			id,
			norm.OrgID,
			norm.SpaceID,
			brief.AsOfDate,
			brief.CompanyName,
			normalizeCurrency(brief.Currency),
			normalizeHealthSignal(brief.HealthSignal),
			brief.Headline,
			raw,
			now,
		)
		return err
	})
}

// LatestBrief fetches the tenant's most recent morning brief snapshot from PG17.
func (s *PGStore) LatestBrief(ctx context.Context, scope appstorekit.TenantScope) (*MorningBriefResult, bool, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, false, err
	}
	opCtx, cancel := withTimeout(ctx)
	defer cancel()

	var raw []byte
	found := false
	err := appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(txCtx, `
			SELECT brief_payload
			FROM cockpit_brief_snapshots
			WHERE org_id = $1 AND space_id = $2
			ORDER BY created_at DESC, id DESC
			LIMIT 1`, norm.OrgID, norm.SpaceID).Scan(&raw)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil || !found {
		return nil, false, err
	}
	var out MorningBriefResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, false, err
	}
	return &out, true, nil
}

// GetBrief fetches a specific tenant-scoped morning brief snapshot by ID from PG17.
func (s *PGStore) GetBrief(ctx context.Context, scope appstorekit.TenantScope, id string) (*MorningBriefResult, bool, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(id) == "" {
		return nil, false, nil
	}
	opCtx, cancel := withTimeout(ctx)
	defer cancel()

	var raw []byte
	found := false
	err := appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(txCtx, `
			SELECT brief_payload
			FROM cockpit_brief_snapshots
			WHERE org_id = $1 AND space_id = $2 AND id = $3`, norm.OrgID, norm.SpaceID, id).Scan(&raw)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil || !found {
		return nil, false, err
	}
	var out MorningBriefResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, false, err
	}
	return &out, true, nil
}

// ListBriefs returns the tenant's recent morning brief summaries (newest first).
func (s *PGStore) ListBriefs(ctx context.Context, scope appstorekit.TenantScope, limit int) ([]BriefSummary, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	opCtx, cancel := withTimeout(ctx)
	defer cancel()

	out := make([]BriefSummary, 0, minInt(limit, 32))
	err := appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, as_of_date, company_name, currency, health_signal, headline, created_at
			FROM cockpit_brief_snapshots
			WHERE org_id = $1 AND space_id = $2
			ORDER BY created_at DESC, id DESC
			LIMIT $3`, norm.OrgID, norm.SpaceID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var b BriefSummary
			if err := rows.Scan(&b.ID, &b.OrgID, &b.SpaceID, &b.AsOfDate, &b.CompanyName, &b.Currency, &b.HealthSignal, &b.Headline, &b.CreatedAt); err != nil {
				continue
			}
			out = append(out, b)
		}
		return rows.Err()
	})
	if err != nil {
		return []BriefSummary{}, err
	}
	return out, nil
}

// History returns the tenant's recent analysis runs (newest first).
func (s *PGStore) History(ctx context.Context, scope appstorekit.TenantScope, limit int) ([]AnalysisRecord, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	opCtx, cancel := withTimeout(ctx)
	defer cancel()

	out := make([]AnalysisRecord, 0, minInt(limit, 64))
	err := appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(txCtx, `
			SELECT id, org_id, space_id, tool_name, as_of_date, health_signal, summary, created_at
			FROM cockpit_analysis_runs
			WHERE org_id = $1 AND space_id = $2
			ORDER BY created_at DESC, id DESC
			LIMIT $3`, norm.OrgID, norm.SpaceID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r AnalysisRecord
			if err := rows.Scan(&r.ID, &r.OrgID, &r.SpaceID, &r.ToolName, &r.AsOfDate, &r.HealthSignal, &r.Summary, &r.CreatedAt); err != nil {
				continue
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	if err != nil {
		return []AnalysisRecord{}, err
	}
	return out, nil
}

// Stats returns tenant-scoped analysis run count and whether at least one morning brief exists.
func (s *PGStore) Stats(ctx context.Context, scope appstorekit.TenantScope) (int, bool, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return 0, false, err
	}
	opCtx, cancel := withTimeout(ctx)
	defer cancel()

	var count int
	var hasBrief bool
	err := appstorekit.WithTenantTx(opCtx, s.pool, norm, func(txCtx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(txCtx, `SELECT COUNT(*) FROM cockpit_analysis_runs WHERE org_id = $1 AND space_id = $2`, norm.OrgID, norm.SpaceID).Scan(&count); err != nil {
			return err
		}
		if err := tx.QueryRow(txCtx, `SELECT EXISTS(SELECT 1 FROM cockpit_brief_snapshots WHERE org_id = $1 AND space_id = $2)`, norm.OrgID, norm.SpaceID).Scan(&hasBrief); err != nil {
			return err
		}
		return nil
	})
	return count, hasBrief, err
}
