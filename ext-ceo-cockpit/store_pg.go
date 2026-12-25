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

// PGStore persists cockpit settings, analysis runs, and morning brief snapshots
// exclusively inside isolated PostgreSQL 17 schema `app_ceo_cockpit`.
type PGStore struct {
	pool     *pgxpool.Pool
	mu       sync.RWMutex
	cached   CockpitThresholds
	now      func() time.Time
	seq      atomic.Uint64
	briefSeq atomic.Uint64
}

var _ CockpitStorage = (*PGStore)(nil)

// NewPGStore connects using FDBASE_PLUGIN_DATABASE_URL (or FDBASE_APP_DSN), pins
// `search_path=app_ceo_cockpit`, applies embedded SQL migrations, and seeds default settings.
func NewPGStore(ctx context.Context, databaseURL string, defaults CockpitThresholds, now func() time.Time) (*PGStore, error) {
	dsn := strings.TrimSpace(databaseURL)
	if dsn == "" {
		return nil, errors.New("ext-ceo-cockpit: FDBASE_PLUGIN_DATABASE_URL is empty")
	}
	if now == nil {
		now = time.Now
	}
	norm := defaults.normalized()

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("ext-ceo-cockpit: parse database url: %w", err)
	}
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = AppCockpitSchemaName
	cfg.MaxConns = 16
	cfg.MinConns = 1

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("ext-ceo-cockpit: open pgxpool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ext-ceo-cockpit: ping pg17 app_ceo_cockpit: %w", err)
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
		return nil, fmt.Errorf("ext-ceo-cockpit: init settings: %w", err)
	}
	return s, nil
}

func (s *PGStore) ensureAndLoadSettings(ctx context.Context, defaults CockpitThresholds) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO cockpit_settings (
			id, default_currency, low_margin_threshold_bps, stagnant_days_threshold,
			high_risk_overdue_days, consecutive_loss_min_orders, max_history_records, updated_at
		) VALUES ('default', $1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO NOTHING`,
		defaults.DefaultCurrency,
		defaults.LowMarginThresholdBps,
		defaults.StagnantDaysThreshold,
		defaults.HighRiskOverdueDays,
		defaults.ConsecutiveLossMinOrders,
		defaults.MaxHistoryRecords,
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

func (s *PGStore) loadSettings(ctx context.Context) (CockpitThresholds, error) {
	var t CockpitThresholds
	err := s.pool.QueryRow(ctx, `
		SELECT default_currency, low_margin_threshold_bps, stagnant_days_threshold,
		       high_risk_overdue_days, consecutive_loss_min_orders, max_history_records
		FROM cockpit_settings
		WHERE id = 'default'`).Scan(
		&t.DefaultCurrency,
		&t.LowMarginThresholdBps,
		&t.StagnantDaysThreshold,
		&t.HighRiskOverdueDays,
		&t.ConsecutiveLossMinOrders,
		&t.MaxHistoryRecords,
	)
	if err != nil {
		return CockpitThresholds{}, err
	}
	return t.normalized(), nil
}

// StorageMode identifies this store as the isolated PostgreSQL 17 backend.
func (s *PGStore) StorageMode() string { return "pg17" }

// Close cleanly releases the underlying pgxpool.
func (s *PGStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

// Thresholds reads the active thresholds from PG17 (falling back to cached copy on transient errors).
func (s *PGStore) Thresholds() CockpitThresholds {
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

// UpdateThresholds atomically validates and persists a partial threshold update.
func (s *PGStore) UpdateThresholds(patch ThresholdPatch) (CockpitThresholds, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()

	cur := s.Thresholds()
	next, err := applyThresholdPatch(cur, patch)
	if err != nil {
		return CockpitThresholds{}, err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO cockpit_settings (
			id, default_currency, low_margin_threshold_bps, stagnant_days_threshold,
			high_risk_overdue_days, consecutive_loss_min_orders, max_history_records, updated_at
		) VALUES ('default', $1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO UPDATE SET
			default_currency = EXCLUDED.default_currency,
			low_margin_threshold_bps = EXCLUDED.low_margin_threshold_bps,
			stagnant_days_threshold = EXCLUDED.stagnant_days_threshold,
			high_risk_overdue_days = EXCLUDED.high_risk_overdue_days,
			consecutive_loss_min_orders = EXCLUDED.consecutive_loss_min_orders,
			max_history_records = EXCLUDED.max_history_records,
			updated_at = EXCLUDED.updated_at`,
		next.DefaultCurrency,
		next.LowMarginThresholdBps,
		next.StagnantDaysThreshold,
		next.HighRiskOverdueDays,
		next.ConsecutiveLossMinOrders,
		next.MaxHistoryRecords,
		s.now().UTC(),
	)
	if err != nil {
		return CockpitThresholds{}, fmt.Errorf("persist cockpit settings: %w", err)
	}
	s.mu.Lock()
	s.cached = next
	s.mu.Unlock()
	return next, nil
}

// RecordAnalysis inserts an immutable analysis audit row into cockpit_analysis_runs.
func (s *PGStore) RecordAnalysis(toolName, asOfDate, healthSignal, summary string) AnalysisRecord {
	now := s.now().UTC()
	seq := s.seq.Add(1)
	rec := AnalysisRecord{
		ID:           fmt.Sprintf("run-%d-%06d", now.UnixNano(), seq),
		ToolName:     toolName,
		AsOfDate:     asOfDate,
		HealthSignal: normalizeHealthSignal(healthSignal),
		Summary:      summary,
		CreatedAt:    now,
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	_, err := s.pool.Exec(ctx, `
		INSERT INTO cockpit_analysis_runs (
			id, org_id, space_id, tool_name, as_of_date, health_signal, summary, payload, created_at
		) VALUES ($1, '', '', $2, $3, $4, $5, '{}'::jsonb, $6)`,
		rec.ID, rec.ToolName, rec.AsOfDate, rec.HealthSignal, rec.Summary, rec.CreatedAt,
	)
	if err != nil {
		slog.Warn("ext-ceo-cockpit: persist analysis run failed", "tool", toolName, "error", err)
	}
	return rec
}

// SaveLatestBrief persists a full morning brief snapshot into cockpit_brief_snapshots.
func (s *PGStore) SaveLatestBrief(brief *MorningBriefResult) {
	if brief == nil {
		return
	}
	raw, err := json.Marshal(brief)
	if err != nil {
		slog.Warn("ext-ceo-cockpit: marshal morning brief failed", "error", err)
		return
	}
	now := s.now().UTC()
	seq := s.briefSeq.Add(1)
	id := fmt.Sprintf("brf-%d-%06d", now.UnixNano(), seq)
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	_, err = s.pool.Exec(ctx, `
		INSERT INTO cockpit_brief_snapshots (
			id, org_id, space_id, as_of_date, company_name, currency, health_signal, headline, brief_payload, created_at
		) VALUES ($1, '', '', $2, $3, $4, $5, $6, $7, $8)`,
		id,
		brief.AsOfDate,
		brief.CompanyName,
		normalizeCurrency(brief.Currency),
		normalizeHealthSignal(brief.HealthSignal),
		brief.Headline,
		raw,
		now,
	)
	if err != nil {
		slog.Warn("ext-ceo-cockpit: persist morning brief snapshot failed", "error", err)
	}
}

// LatestBrief fetches the most recent morning brief snapshot from PG17.
func (s *PGStore) LatestBrief() (*MorningBriefResult, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT brief_payload
		FROM cockpit_brief_snapshots
		ORDER BY created_at DESC, id DESC
		LIMIT 1`).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) || err != nil {
		return nil, false
	}
	var out MorningBriefResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, false
	}
	return &out, true
}

// GetBrief fetches a specific morning brief snapshot by ID from PG17.
func (s *PGStore) GetBrief(id string) (*MorningBriefResult, bool) {
	if strings.TrimSpace(id) == "" {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT brief_payload
		FROM cockpit_brief_snapshots
		WHERE id = $1`, id).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) || err != nil {
		return nil, false
	}
	var out MorningBriefResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, false
	}
	return &out, true
}

// ListBriefs returns recent morning brief summaries (newest first).
func (s *PGStore) ListBriefs(limit int) []BriefSummary {
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, `
		SELECT id, as_of_date, company_name, currency, health_signal, headline, created_at
		FROM cockpit_brief_snapshots
		ORDER BY created_at DESC, id DESC
		LIMIT $1`, limit)
	if err != nil {
		return []BriefSummary{}
	}
	defer rows.Close()
	out := make([]BriefSummary, 0, minInt(limit, 32))
	for rows.Next() {
		var b BriefSummary
		if err := rows.Scan(&b.ID, &b.AsOfDate, &b.CompanyName, &b.Currency, &b.HealthSignal, &b.Headline, &b.CreatedAt); err != nil {
			continue
		}
		out = append(out, b)
	}
	return out
}

// History returns recent analysis runs (newest first).
func (s *PGStore) History(limit int) []AnalysisRecord {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, `
		SELECT id, tool_name, as_of_date, health_signal, summary, created_at
		FROM cockpit_analysis_runs
		ORDER BY created_at DESC, id DESC
		LIMIT $1`, limit)
	if err != nil {
		return []AnalysisRecord{}
	}
	defer rows.Close()
	out := make([]AnalysisRecord, 0, minInt(limit, 64))
	for rows.Next() {
		var r AnalysisRecord
		if err := rows.Scan(&r.ID, &r.ToolName, &r.AsOfDate, &r.HealthSignal, &r.Summary, &r.CreatedAt); err != nil {
			continue
		}
		out = append(out, r)
	}
	return out
}

// Stats returns total analysis runs and whether at least one morning brief exists.
func (s *PGStore) Stats() (int, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
	defer cancel()
	var count int
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM cockpit_analysis_runs`).Scan(&count)
	var hasBrief bool
	_ = s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM cockpit_brief_snapshots)`).Scan(&hasBrief)
	return count, hasBrief
}
