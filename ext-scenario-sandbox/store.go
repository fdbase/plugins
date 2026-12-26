package main

import (
	"context"
	"time"
)

const (
	StorageModeMemory = "memory"
	StorageModePG17   = "pg17"
)

// ScenarioSnapshot is an immutable saved simulation snapshot linked to a baseline.
type ScenarioSnapshot struct {
	ID                    string           `json:"id"`
	BaselineID            string           `json:"baseline_id"`
	ScenarioName          string           `json:"scenario_name"`
	Currency              string           `json:"currency"`
	ProjectedRevenueCents int64            `json:"projected_revenue_cents"`
	ProjectedProfitCents  int64            `json:"projected_profit_cents"`
	ProjectedMarginBps    int64            `json:"projected_margin_bps"`
	BreakEvenRevenueCents int64            `json:"break_even_revenue_cents"`
	MinCashCents          int64            `json:"min_cash_cents"`
	CashOutWeek           int              `json:"cash_out_week"`
	VerdictColor          string           `json:"verdict_color"`
	VerdictLabel          string           `json:"verdict_label"`
	Shock                 ShockParams      `json:"shock"`
	Result                SimulationResult `json:"result"`
	CreatedAt             time.Time        `json:"created_at"`
}

// SnapshotSummary is a compact listing item for saved snapshots.
type SnapshotSummary struct {
	ID                     string    `json:"id"`
	BaselineID             string    `json:"baseline_id"`
	ScenarioName           string    `json:"scenario_name"`
	Currency               string    `json:"currency"`
	ProjectedRevenueCents  int64     `json:"projected_revenue_cents"`
	ProjectedRevenueDisp   string    `json:"projected_revenue_display"`
	ProjectedProfitCents   int64     `json:"projected_profit_cents"`
	ProjectedProfitDisp    string    `json:"projected_profit_display"`
	ProjectedMarginBps     int64     `json:"projected_margin_bps"`
	ProjectedMarginPct     string    `json:"projected_margin_pct"`
	MinCashCents           int64     `json:"min_cash_cents"`
	MinCashDisp            string    `json:"min_cash_display"`
	CashOutWeek            int       `json:"cash_out_week"`
	VerdictColor           string    `json:"verdict_color"`
	VerdictLabel           string    `json:"verdict_label"`
	CreatedAt              time.Time `json:"created_at"`
}

// ComparisonSummary is a compact listing item for saved multi-scenario comparisons.
type ComparisonSummary struct {
	ID              string    `json:"id"`
	BaselineID      string    `json:"baseline_id"`
	Title           string    `json:"title"`
	RecommendedName string    `json:"recommended_name"`
	ScenarioCount   int       `json:"scenario_count"`
	CreatedAt       time.Time `json:"created_at"`
}

// StorageStats reports counts for /healthz observability.
type StorageStats struct {
	BaselineCount   int `json:"baseline_count"`
	SnapshotCount   int `json:"snapshot_count"`
	ComparisonCount int `json:"comparison_count"`
}

// SandboxStorage abstracts tenant-scoped in-memory and isolated PostgreSQL 17 persistence.
type SandboxStorage interface {
	StorageMode() string
	Thresholds(ctx context.Context) SandboxThresholds
	UpdateThresholds(ctx context.Context, patch ThresholdPatch) (SandboxThresholds, error)

	SaveBaseline(ctx context.Context, base BaselineModel) (BaselineModel, error)
	GetBaseline(ctx context.Context, id string) (BaselineModel, bool)
	ListBaselines(ctx context.Context, limit int) []BaselineModel
	DeleteBaseline(ctx context.Context, id string) bool

	SaveSnapshot(ctx context.Context, snap ScenarioSnapshot) (ScenarioSnapshot, error)
	GetSnapshot(ctx context.Context, id string) (ScenarioSnapshot, bool)
	ListSnapshots(ctx context.Context, baselineID string, limit int) []SnapshotSummary

	SaveComparison(ctx context.Context, comp ComparisonResult) (ComparisonResult, error)
	GetComparison(ctx context.Context, id string) (ComparisonResult, bool)
	ListComparisons(ctx context.Context, limit int) []ComparisonSummary

	Stats() StorageStats
	Close()
}

func snapshotToSummary(s ScenarioSnapshot) SnapshotSummary {
	cur := normalizeCurrency(s.Currency)
	return SnapshotSummary{
		ID:                    s.ID,
		BaselineID:            s.BaselineID,
		ScenarioName:          s.ScenarioName,
		Currency:              cur,
		ProjectedRevenueCents: s.ProjectedRevenueCents,
		ProjectedRevenueDisp:  FormatMoneyCents(s.ProjectedRevenueCents, cur),
		ProjectedProfitCents:  s.ProjectedProfitCents,
		ProjectedProfitDisp:   FormatMoneyCents(s.ProjectedProfitCents, cur),
		ProjectedMarginBps:    s.ProjectedMarginBps,
		ProjectedMarginPct:    FormatBpsPercent(s.ProjectedMarginBps, s.Result.ProjectedNetMarginValid),
		MinCashCents:          s.MinCashCents,
		MinCashDisp:           FormatMoneyCents(s.MinCashCents, cur),
		CashOutWeek:           s.CashOutWeek,
		VerdictColor:          s.VerdictColor,
		VerdictLabel:          s.VerdictLabel,
		CreatedAt:             s.CreatedAt,
	}
}
