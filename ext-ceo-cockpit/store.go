package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
)

const (
	defaultCurrency              = "CNY"
	defaultLowMarginThresholdBps = int64(1500) // 15.00%
	defaultStagnantDaysThreshold = 90
	defaultHighRiskOverdueDays   = 60
	defaultConsecutiveLossOrders = 2
	defaultMaxHistoryRecords     = 200
)

// CockpitThresholds holds runtime-configurable alert and analysis thresholds.
type CockpitThresholds struct {
	DefaultCurrency          string `json:"default_currency"`
	LowMarginThresholdBps    int64  `json:"low_margin_threshold_bps"`
	StagnantDaysThreshold    int    `json:"stagnant_days_threshold"`
	HighRiskOverdueDays      int    `json:"high_risk_overdue_days"`
	ConsecutiveLossMinOrders int    `json:"consecutive_loss_min_orders"`
	MaxHistoryRecords        int    `json:"max_history_records"`
}

// DefaultThresholds returns sensible defaults for small/medium trading & manufacturing firms.
func DefaultThresholds() CockpitThresholds {
	return CockpitThresholds{
		DefaultCurrency:          defaultCurrency,
		LowMarginThresholdBps:    defaultLowMarginThresholdBps,
		StagnantDaysThreshold:    defaultStagnantDaysThreshold,
		HighRiskOverdueDays:      defaultHighRiskOverdueDays,
		ConsecutiveLossMinOrders: defaultConsecutiveLossOrders,
		MaxHistoryRecords:        defaultMaxHistoryRecords,
	}
}

func (t CockpitThresholds) normalized() CockpitThresholds {
	d := DefaultThresholds()
	if t.DefaultCurrency == "" {
		t.DefaultCurrency = d.DefaultCurrency
	} else {
		t.DefaultCurrency = normalizeCurrency(t.DefaultCurrency)
	}
	if t.LowMarginThresholdBps < 0 || t.LowMarginThresholdBps > 10000 {
		t.LowMarginThresholdBps = d.LowMarginThresholdBps
	}
	if t.StagnantDaysThreshold <= 0 {
		t.StagnantDaysThreshold = d.StagnantDaysThreshold
	}
	if t.HighRiskOverdueDays <= 0 {
		t.HighRiskOverdueDays = d.HighRiskOverdueDays
	}
	if t.ConsecutiveLossMinOrders < 2 {
		t.ConsecutiveLossMinOrders = d.ConsecutiveLossMinOrders
	}
	if t.MaxHistoryRecords <= 0 {
		t.MaxHistoryRecords = d.MaxHistoryRecords
	}
	return t
}

// Validate checks explicit threshold updates sent over http.invoke.
func (t CockpitThresholds) Validate() error {
	if t.LowMarginThresholdBps < 0 || t.LowMarginThresholdBps > 10000 {
		return fmt.Errorf("low_margin_threshold_bps must be between 0 and 10000, got %d", t.LowMarginThresholdBps)
	}
	if t.StagnantDaysThreshold < 7 || t.StagnantDaysThreshold > 1095 {
		return fmt.Errorf("stagnant_days_threshold must be between 7 and 1095, got %d", t.StagnantDaysThreshold)
	}
	if t.HighRiskOverdueDays < 1 || t.HighRiskOverdueDays > 365 {
		return fmt.Errorf("high_risk_overdue_days must be between 1 and 365, got %d", t.HighRiskOverdueDays)
	}
	if t.ConsecutiveLossMinOrders < 2 || t.ConsecutiveLossMinOrders > 20 {
		return fmt.Errorf("consecutive_loss_min_orders must be between 2 and 20, got %d", t.ConsecutiveLossMinOrders)
	}
	if t.MaxHistoryRecords < 10 || t.MaxHistoryRecords > 5000 {
		return fmt.Errorf("max_history_records must be between 10 and 5000, got %d", t.MaxHistoryRecords)
	}
	return nil
}

// ThresholdPatch allows partial runtime updates via POST /config.
type ThresholdPatch struct {
	DefaultCurrency          *string `json:"default_currency,omitempty"`
	LowMarginThresholdBps    *int64  `json:"low_margin_threshold_bps,omitempty"`
	StagnantDaysThreshold    *int    `json:"stagnant_days_threshold,omitempty"`
	HighRiskOverdueDays      *int    `json:"high_risk_overdue_days,omitempty"`
	ConsecutiveLossMinOrders *int    `json:"consecutive_loss_min_orders,omitempty"`
	MaxHistoryRecords        *int    `json:"max_history_records,omitempty"`
}

func applyThresholdPatch(base CockpitThresholds, patch ThresholdPatch) (CockpitThresholds, error) {
	next := base
	if patch.DefaultCurrency != nil {
		if strings.TrimSpace(*patch.DefaultCurrency) == "" {
			return CockpitThresholds{}, errors.New("default_currency must not be empty")
		}
		next.DefaultCurrency = normalizeCurrency(*patch.DefaultCurrency)
	}
	if patch.LowMarginThresholdBps != nil {
		next.LowMarginThresholdBps = *patch.LowMarginThresholdBps
	}
	if patch.StagnantDaysThreshold != nil {
		next.StagnantDaysThreshold = *patch.StagnantDaysThreshold
	}
	if patch.HighRiskOverdueDays != nil {
		next.HighRiskOverdueDays = *patch.HighRiskOverdueDays
	}
	if patch.ConsecutiveLossMinOrders != nil {
		next.ConsecutiveLossMinOrders = *patch.ConsecutiveLossMinOrders
	}
	if patch.MaxHistoryRecords != nil {
		next.MaxHistoryRecords = *patch.MaxHistoryRecords
	}
	if err := next.Validate(); err != nil {
		return CockpitThresholds{}, err
	}
	return next, nil
}

func normalizeHealthSignal(sig string) string {
	switch strings.ToLower(strings.TrimSpace(sig)) {
	case "red":
		return "red"
	case "yellow":
		return "yellow"
	default:
		return "green"
	}
}

func tenantSettingsID(scope appstorekit.TenantScope) string {
	norm := scope.Normalized()
	return norm.OrgID + ":" + norm.SpaceID
}

// AnalysisRecord is an immutable audit summary of a completed cockpit analysis.
type AnalysisRecord struct {
	ID           string    `json:"id"`
	OrgID        string    `json:"org_id,omitempty"`
	SpaceID      string    `json:"space_id,omitempty"`
	ToolName     string    `json:"tool_name"`
	AsOfDate     string    `json:"as_of_date,omitempty"`
	HealthSignal string    `json:"health_signal,omitempty"`
	Summary      string    `json:"summary"`
	CreatedAt    time.Time `json:"created_at"`
}

// BriefSummary describes one persisted morning brief snapshot for trend switching.
type BriefSummary struct {
	ID           string    `json:"id"`
	OrgID        string    `json:"org_id,omitempty"`
	SpaceID      string    `json:"space_id,omitempty"`
	AsOfDate     string    `json:"as_of_date"`
	CompanyName  string    `json:"company_name"`
	Currency     string    `json:"currency"`
	HealthSignal string    `json:"health_signal"`
	Headline     string    `json:"headline"`
	CreatedAt    time.Time `json:"created_at"`
}

// CockpitStorage defines the dual-mode tenant-isolated persistence contract
// (in-memory fallback and PG17 app_ceo_cockpit with FORCE RLS).
type CockpitStorage interface {
	StorageMode() string
	Close()
	Thresholds(ctx context.Context, scope appstorekit.TenantScope) (CockpitThresholds, error)
	UpdateThresholds(ctx context.Context, scope appstorekit.TenantScope, patch ThresholdPatch) (CockpitThresholds, error)
	RecordAnalysis(ctx context.Context, scope appstorekit.TenantScope, toolName, asOfDate, healthSignal, summary string) (AnalysisRecord, error)
	SaveLatestBrief(ctx context.Context, scope appstorekit.TenantScope, brief *MorningBriefResult) error
	LatestBrief(ctx context.Context, scope appstorekit.TenantScope) (*MorningBriefResult, bool, error)
	GetBrief(ctx context.Context, scope appstorekit.TenantScope, id string) (*MorningBriefResult, bool, error)
	ListBriefs(ctx context.Context, scope appstorekit.TenantScope, limit int) ([]BriefSummary, error)
	History(ctx context.Context, scope appstorekit.TenantScope, limit int) ([]AnalysisRecord, error)
	Stats(ctx context.Context, scope appstorekit.TenantScope) (int, bool, error)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
