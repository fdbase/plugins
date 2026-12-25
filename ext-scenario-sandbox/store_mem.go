package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// MemStore provides a thread-safe zero-PG fallback store for unit tests and local runs.
type MemStore struct {
	mu          sync.RWMutex
	thresholds  SandboxThresholds
	baselines   map[string]BaselineModel
	snapshots   map[string]ScenarioSnapshot
	snapOrder   []string
	comparisons map[string]ComparisonResult
	compOrder   []string
	now         func() time.Time
	baseSeq     atomic.Uint64
	snapSeq     atomic.Uint64
	compSeq     atomic.Uint64
}

var _ SandboxStorage = (*MemStore)(nil)

// NewMemStore creates a new in-memory sandbox store.
func NewMemStore(defaults SandboxThresholds, now func() time.Time) *MemStore {
	if now == nil {
		now = time.Now
	}
	return &MemStore{
		thresholds:  defaults.normalized(),
		baselines:   make(map[string]BaselineModel),
		snapshots:   make(map[string]ScenarioSnapshot),
		comparisons: make(map[string]ComparisonResult),
		now:         now,
	}
}

func (s *MemStore) StorageMode() string { return StorageModeMemory }

func (s *MemStore) Close() {}

func (s *MemStore) Thresholds() SandboxThresholds {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.thresholds
}

func (s *MemStore) UpdateThresholds(patch ThresholdPatch) (SandboxThresholds, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := applyThresholdPatch(s.thresholds, patch)
	if err != nil {
		return SandboxThresholds{}, err
	}
	s.thresholds = next
	return next, nil
}

func (s *MemStore) SaveBaseline(base BaselineModel) (BaselineModel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	if strings.TrimSpace(base.ID) == "" {
		seq := s.baseSeq.Add(1)
		base.ID = fmt.Sprintf("base-%06d", seq)
	}
	if existing, ok := s.baselines[base.ID]; ok {
		base.CreatedAt = existing.CreatedAt
	} else if base.CreatedAt.IsZero() {
		base.CreatedAt = now
	}
	base.UpdatedAt = now
	s.baselines[base.ID] = base
	return base, nil
}

func (s *MemStore) GetBaseline(id string) (BaselineModel, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.baselines[strings.TrimSpace(id)]
	return b, ok
}

func (s *MemStore) ListBaselines(limit int) []BaselineModel {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 {
		limit = 50
	}
	out := make([]BaselineModel, 0, len(s.baselines))
	for _, b := range s.baselines {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (s *MemStore) DeleteBaseline(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := strings.TrimSpace(id)
	if _, ok := s.baselines[key]; !ok {
		return false
	}
	delete(s.baselines, key)
	return true
}

func (s *MemStore) SaveSnapshot(snap ScenarioSnapshot) (ScenarioSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	seq := s.snapSeq.Add(1)
	if strings.TrimSpace(snap.ID) == "" {
		snap.ID = fmt.Sprintf("snap-%06d", seq)
	}
	if snap.CreatedAt.IsZero() {
		snap.CreatedAt = now
	}
	s.snapshots[snap.ID] = snap
	s.snapOrder = append(s.snapOrder, snap.ID)
	maxKeep := s.thresholds.MaxSnapshots
	if maxKeep > 0 && len(s.snapOrder) > maxKeep {
		evict := s.snapOrder[0]
		s.snapOrder = s.snapOrder[1:]
		delete(s.snapshots, evict)
	}
	return snap, nil
}

func (s *MemStore) GetSnapshot(id string) (ScenarioSnapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sn, ok := s.snapshots[strings.TrimSpace(id)]
	return sn, ok
}

func (s *MemStore) ListSnapshots(baselineID string, limit int) []SnapshotSummary {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 {
		limit = 50
	}
	filterBase := strings.TrimSpace(baselineID)
	out := make([]SnapshotSummary, 0, minInt(limit, len(s.snapOrder)))
	for i := len(s.snapOrder) - 1; i >= 0 && len(out) < limit; i-- {
		sn, ok := s.snapshots[s.snapOrder[i]]
		if !ok {
			continue
		}
		if filterBase != "" && sn.BaselineID != filterBase {
			continue
		}
		out = append(out, snapshotToSummary(sn))
	}
	return out
}

func (s *MemStore) SaveComparison(comp ComparisonResult) (ComparisonResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	seq := s.compSeq.Add(1)
	if strings.TrimSpace(comp.ID) == "" {
		comp.ID = fmt.Sprintf("cmp-%06d", seq)
	}
	if comp.CreatedAt.IsZero() {
		comp.CreatedAt = now
	}
	s.comparisons[comp.ID] = comp
	s.compOrder = append(s.compOrder, comp.ID)
	return comp, nil
}

func (s *MemStore) GetComparison(id string) (ComparisonResult, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.comparisons[strings.TrimSpace(id)]
	return c, ok
}

func (s *MemStore) ListComparisons(limit int) []ComparisonSummary {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 {
		limit = 20
	}
	out := make([]ComparisonSummary, 0, minInt(limit, len(s.compOrder)))
	for i := len(s.compOrder) - 1; i >= 0 && len(out) < limit; i-- {
		c, ok := s.comparisons[s.compOrder[i]]
		if !ok {
			continue
		}
		out = append(out, ComparisonSummary{
			ID:              c.ID,
			BaselineID:      c.BaselineID,
			Title:           c.Title,
			RecommendedName: c.RecommendedName,
			ScenarioCount:   len(c.Items),
			CreatedAt:       c.CreatedAt,
		})
	}
	return out
}

func (s *MemStore) Stats() StorageStats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return StorageStats{
		BaselineCount:   len(s.baselines),
		SnapshotCount:   len(s.snapshots),
		ComparisonCount: len(s.comparisons),
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
