package main

import (
	"fmt"
	"sync"
	"time"
)

type briefEntry struct {
	summary BriefSummary
	brief   MorningBriefResult
}

// CockpitStore guards runtime configuration, analysis history, and morning brief snapshots
// in memory with sync.RWMutex so concurrent wire tool & HTTP calls remain race-free.
type CockpitStore struct {
	mu          sync.RWMutex
	thresholds  CockpitThresholds
	history     []AnalysisRecord
	briefs      []briefEntry
	latestBrief *MorningBriefResult
	seq         uint64
	briefSeq    uint64
	now         func() time.Time
}

var _ CockpitStorage = (*CockpitStore)(nil)

// NewCockpitStore initializes a concurrency-safe in-memory store with normalized thresholds.
func NewCockpitStore(thresholds CockpitThresholds, now func() time.Time) *CockpitStore {
	if now == nil {
		now = time.Now
	}
	norm := thresholds.normalized()
	return &CockpitStore{
		thresholds: norm,
		history:    make([]AnalysisRecord, 0, minInt(norm.MaxHistoryRecords, 64)),
		briefs:     make([]briefEntry, 0, 16),
		now:        now,
	}
}

// StorageMode identifies this store as the zero-PG in-memory backend.
func (s *CockpitStore) StorageMode() string { return "memory" }

// Close satisfies CockpitStorage lifecycle symmetry.
func (s *CockpitStore) Close() {}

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

	next, err := applyThresholdPatch(s.thresholds, patch)
	if err != nil {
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
		HealthSignal: normalizeHealthSignal(healthSignal),
		Summary:      summary,
		CreatedAt:    s.now().UTC(),
	}
	s.history = append(s.history, rec)
	if maxN := s.thresholds.MaxHistoryRecords; maxN > 0 && len(s.history) > maxN {
		s.history = append([]AnalysisRecord(nil), s.history[len(s.history)-maxN:]...)
	}
	return rec
}

// SaveLatestBrief stores the most recent generated morning brief and appends to brief history.
func (s *CockpitStore) SaveLatestBrief(brief *MorningBriefResult) {
	if brief == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *brief
	s.latestBrief = &cp

	s.briefSeq++
	id := fmt.Sprintf("brf-%06d", s.briefSeq)
	entry := briefEntry{
		summary: BriefSummary{
			ID:           id,
			AsOfDate:     cp.AsOfDate,
			CompanyName:  cp.CompanyName,
			Currency:     cp.Currency,
			HealthSignal: normalizeHealthSignal(cp.HealthSignal),
			Headline:     cp.Headline,
			CreatedAt:    s.now().UTC(),
		},
		brief: cp,
	}
	s.briefs = append(s.briefs, entry)
	maxN := s.thresholds.MaxHistoryRecords
	if maxN <= 0 {
		maxN = defaultMaxHistoryRecords
	}
	if len(s.briefs) > maxN {
		s.briefs = append([]briefEntry(nil), s.briefs[len(s.briefs)-maxN:]...)
	}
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

// GetBrief retrieves a specific persisted brief snapshot by ID.
func (s *CockpitStore) GetBrief(id string) (*MorningBriefResult, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := len(s.briefs) - 1; i >= 0; i-- {
		if s.briefs[i].summary.ID == id {
			cp := s.briefs[i].brief
			return &cp, true
		}
	}
	return nil, false
}

// ListBriefs returns recent brief summaries (newest first), capped by limit if > 0.
func (s *CockpitStore) ListBriefs(limit int) []BriefSummary {
	s.mu.RLock()
	defer s.mu.RUnlock()

	n := len(s.briefs)
	if n == 0 {
		return []BriefSummary{}
	}
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]BriefSummary, 0, limit)
	for i := n - 1; i >= n-limit; i-- {
		out = append(out, s.briefs[i].summary)
	}
	return out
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
