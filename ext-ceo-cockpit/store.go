package main

import (
	"errors"
	"fmt"
	"sync"
	"time"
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

// AnalysisRecord is an immutable audit summary of a completed cockpit analysis.
type AnalysisRecord struct {
	ID           string    `json:"id"`
	ToolName     string    `json:"tool_name"`
	AsOfDate     string    `json:"as_of_date,omitempty"`
	HealthSignal string    `json:"health_signal,omitempty"`
	Summary      string    `json:"summary"`
	CreatedAt    time.Time `json:"created_at"`
}

// CockpitStore guards runtime configuration, analysis history, and the latest morning brief
// with sync.RWMutex so concurrent wire tool & HTTP calls remain race-free.
type CockpitStore struct {
	mu          sync.RWMutex
	thresholds  CockpitThresholds
	history     []AnalysisRecord
	latestBrief *MorningBriefResult
	seq         uint64
	now         func() time.Time
}

// NewCockpitStore initializes a concurrency-safe store with normalized thresholds.
func NewCockpitStore(thresholds CockpitThresholds, now func() time.Time) *CockpitStore {
	if now == nil {
		now = time.Now
	}
	norm := thresholds.normalized()
	return &CockpitStore{
		thresholds: norm,
		history:    make([]AnalysisRecord, 0, minInt(norm.MaxHistoryRecords, 64)),
		now:        now,
	}
}

// Thresholds returns a value copy of the current thresholds.
func (s *CockpitStore) Thresholds() CockpitThresholds {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.thresholds
}

// UpdateThresholds applies a partial patch atomically after strict validation.
func (s *CockpitStore) UpdateThresholds(patch ThresholdPatch) (CockpitThresholds, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.thresholds
	if patch.DefaultCurrency != nil {
		if c := normalizeCurrency(*patch.DefaultCurrency); c == "" {
			return CockpitThresholds{}, errors.New("default_currency must not be empty")
		} else {
			next.DefaultCurrency = c
		}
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
	s.thresholds = next
	if len(s.history) > next.MaxHistoryRecords {
		s.history = append([]AnalysisRecord(nil), s.history[len(s.history)-next.MaxHistoryRecords:]...)
	}
	return s.thresholds, nil
}

// RecordAnalysis appends an immutable record to the bounded history buffer.
func (s *CockpitStore) RecordAnalysis(toolName, asOfDate, healthSignal, summary string) AnalysisRecord {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.seq++
	rec := AnalysisRecord{
		ID:           fmt.Sprintf("run-%06d", s.seq),
		ToolName:     toolName,
		AsOfDate:     asOfDate,
		HealthSignal: healthSignal,
		Summary:      summary,
		CreatedAt:    s.now().UTC(),
	}
	s.history = append(s.history, rec)
	if maxN := s.thresholds.MaxHistoryRecords; maxN > 0 && len(s.history) > maxN {
		s.history = append([]AnalysisRecord(nil), s.history[len(s.history)-maxN:]...)
	}
	return rec
}

// SaveLatestBrief stores the most recent generated morning brief.
func (s *CockpitStore) SaveLatestBrief(brief *MorningBriefResult) {
	if brief == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *brief
	s.latestBrief = &cp
}

// LatestBrief returns a copy of the latest morning brief, if one has been generated.
func (s *CockpitStore) LatestBrief() (*MorningBriefResult, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.latestBrief == nil {
		return nil, false
	}
	cp := *s.latestBrief
	return &cp, true
}

// History returns recent analysis records (newest first), capped by limit if > 0.
func (s *CockpitStore) History(limit int) []AnalysisRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()

	n := len(s.history)
	if n == 0 {
		return []AnalysisRecord{}
	}
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]AnalysisRecord, 0, limit)
	for i := n - 1; i >= n-limit; i-- {
		out = append(out, s.history[i])
	}
	return out
}

// Stats returns the current history length and whether a morning brief is cached.
func (s *CockpitStore) Stats() (int, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.history), s.latestBrief != nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
