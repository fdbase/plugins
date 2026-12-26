package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
)

type briefEntry struct {
	summary BriefSummary
	brief   MorningBriefResult
}

type tenantCockpitData struct {
	thresholds  CockpitThresholds
	history     []AnalysisRecord
	briefs      []briefEntry
	latestBrief *MorningBriefResult
}

// CockpitStore guards per-tenant runtime configuration, analysis history, and morning brief snapshots
// in memory with sync.RWMutex so concurrent wire tool & HTTP calls remain race-free and strictly isolated.
type CockpitStore struct {
	mu       sync.RWMutex
	defaults CockpitThresholds
	tenants  map[string]*tenantCockpitData
	seq      uint64
	briefSeq uint64
	now      func() time.Time
}

var _ CockpitStorage = (*CockpitStore)(nil)

// NewCockpitStore initializes a concurrency-safe tenant-partitioned in-memory store.
func NewCockpitStore(thresholds CockpitThresholds, now func() time.Time) *CockpitStore {
	if now == nil {
		now = time.Now
	}
	norm := thresholds.normalized()
	return &CockpitStore{
		defaults: norm,
		tenants:  make(map[string]*tenantCockpitData),
		now:      now,
	}
}

// StorageMode identifies this store as the zero-PG in-memory backend.
func (s *CockpitStore) StorageMode() string { return appstorekit.StorageModeMemory }

// Close satisfies CockpitStorage lifecycle symmetry.
func (s *CockpitStore) Close() {}

func (s *CockpitStore) getOrCreateTenantLocked(scope appstorekit.TenantScope) *tenantCockpitData {
	key := tenantSettingsID(scope)
	td, ok := s.tenants[key]
	if !ok {
		td = &tenantCockpitData{
			thresholds: s.defaults,
			history:    make([]AnalysisRecord, 0, minInt(s.defaults.MaxHistoryRecords, 64)),
			briefs:     make([]briefEntry, 0, 16),
		}
		s.tenants[key] = td
	}
	return td
}

// Thresholds returns a value copy of the tenant's active thresholds.
func (s *CockpitStore) Thresholds(_ context.Context, scope appstorekit.TenantScope) (CockpitThresholds, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return CockpitThresholds{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if td, ok := s.tenants[tenantSettingsID(norm)]; ok {
		return td.thresholds, nil
	}
	return s.defaults, nil
}

// UpdateThresholds applies a partial patch atomically for the given tenant after strict validation.
func (s *CockpitStore) UpdateThresholds(_ context.Context, scope appstorekit.TenantScope, patch ThresholdPatch) (CockpitThresholds, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return CockpitThresholds{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	td := s.getOrCreateTenantLocked(norm)
	next, err := applyThresholdPatch(td.thresholds, patch)
	if err != nil {
		return CockpitThresholds{}, err
	}
	td.thresholds = next
	if len(td.history) > next.MaxHistoryRecords {
		td.history = append([]AnalysisRecord(nil), td.history[len(td.history)-next.MaxHistoryRecords:]...)
	}
	return td.thresholds, nil
}

// RecordAnalysis appends an immutable record to the tenant's bounded history buffer.
func (s *CockpitStore) RecordAnalysis(_ context.Context, scope appstorekit.TenantScope, toolName, asOfDate, healthSignal, summary string) (AnalysisRecord, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return AnalysisRecord{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	td := s.getOrCreateTenantLocked(norm)
	s.seq++
	rec := AnalysisRecord{
		ID:           fmt.Sprintf("run-%06d", s.seq),
		OrgID:        norm.OrgID,
		SpaceID:      norm.SpaceID,
		ToolName:     toolName,
		AsOfDate:     asOfDate,
		HealthSignal: normalizeHealthSignal(healthSignal),
		Summary:      summary,
		CreatedAt:    s.now().UTC(),
	}
	td.history = append(td.history, rec)
	if maxN := td.thresholds.MaxHistoryRecords; maxN > 0 && len(td.history) > maxN {
		td.history = append([]AnalysisRecord(nil), td.history[len(td.history)-maxN:]...)
	}
	return rec, nil
}

// SaveLatestBrief stores the most recent generated morning brief and appends to the tenant's brief history.
func (s *CockpitStore) SaveLatestBrief(_ context.Context, scope appstorekit.TenantScope, brief *MorningBriefResult) error {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return err
	}
	if brief == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	td := s.getOrCreateTenantLocked(norm)
	cp := *brief
	td.latestBrief = &cp

	s.briefSeq++
	id := fmt.Sprintf("brf-%06d", s.briefSeq)
	entry := briefEntry{
		summary: BriefSummary{
			ID:           id,
			OrgID:        norm.OrgID,
			SpaceID:      norm.SpaceID,
			AsOfDate:     cp.AsOfDate,
			CompanyName:  cp.CompanyName,
			Currency:     cp.Currency,
			HealthSignal: normalizeHealthSignal(cp.HealthSignal),
			Headline:     cp.Headline,
			CreatedAt:    s.now().UTC(),
		},
		brief: cp,
	}
	td.briefs = append(td.briefs, entry)
	maxN := td.thresholds.MaxHistoryRecords
	if maxN <= 0 {
		maxN = defaultMaxHistoryRecords
	}
	if len(td.briefs) > maxN {
		td.briefs = append([]briefEntry(nil), td.briefs[len(td.briefs)-maxN:]...)
	}
	return nil
}

// LatestBrief returns a copy of the tenant's latest morning brief, if one has been generated.
func (s *CockpitStore) LatestBrief(_ context.Context, scope appstorekit.TenantScope) (*MorningBriefResult, bool, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	td, ok := s.tenants[tenantSettingsID(norm)]
	if !ok || td.latestBrief == nil {
		return nil, false, nil
	}
	cp := *td.latestBrief
	return &cp, true, nil
}

// GetBrief retrieves a specific persisted brief snapshot by ID strictly within the tenant boundary.
func (s *CockpitStore) GetBrief(_ context.Context, scope appstorekit.TenantScope, id string) (*MorningBriefResult, bool, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	td, ok := s.tenants[tenantSettingsID(norm)]
	if !ok {
		return nil, false, nil
	}
	for i := len(td.briefs) - 1; i >= 0; i-- {
		if td.briefs[i].summary.ID == id {
			cp := td.briefs[i].brief
			return &cp, true, nil
		}
	}
	return nil, false, nil
}

// ListBriefs returns the tenant's recent brief summaries (newest first), capped by limit if > 0.
func (s *CockpitStore) ListBriefs(_ context.Context, scope appstorekit.TenantScope, limit int) ([]BriefSummary, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	td, ok := s.tenants[tenantSettingsID(norm)]
	if !ok || len(td.briefs) == 0 {
		return []BriefSummary{}, nil
	}
	n := len(td.briefs)
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]BriefSummary, 0, limit)
	for i := n - 1; i >= n-limit; i-- {
		out = append(out, td.briefs[i].summary)
	}
	return out, nil
}

// History returns the tenant's recent analysis records (newest first), capped by limit if > 0.
func (s *CockpitStore) History(_ context.Context, scope appstorekit.TenantScope, limit int) ([]AnalysisRecord, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	td, ok := s.tenants[tenantSettingsID(norm)]
	if !ok || len(td.history) == 0 {
		return []AnalysisRecord{}, nil
	}
	n := len(td.history)
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]AnalysisRecord, 0, limit)
	for i := n - 1; i >= n-limit; i-- {
		out = append(out, td.history[i])
	}
	return out, nil
}

// Stats returns the tenant's history length and whether a morning brief is cached.
func (s *CockpitStore) Stats(_ context.Context, scope appstorekit.TenantScope) (int, bool, error) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return 0, false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	td, ok := s.tenants[tenantSettingsID(norm)]
	if !ok {
		return 0, false, nil
	}
	return len(td.history), td.latestBrief != nil, nil
}
