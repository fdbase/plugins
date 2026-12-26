package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
)

type sandboxTenantPartition struct {
	thresholds  SandboxThresholds
	baselines   map[string]BaselineModel
	snapshots   map[string]ScenarioSnapshot
	snapOrder   []string
	comparisons map[string]ComparisonResult
	compOrder   []string
}

func newSandboxTenantPartition(defaults SandboxThresholds) *sandboxTenantPartition {
	return &sandboxTenantPartition{
		thresholds:  defaults.normalized(),
		baselines:   make(map[string]BaselineModel),
		snapshots:   make(map[string]ScenarioSnapshot),
		comparisons: make(map[string]ComparisonResult),
	}
}

// MemStore provides a thread-safe, tenant-partitioned ephemeral store for --dev-ephemeral and unit tests.
type MemStore struct {
	mu       sync.RWMutex
	defaults SandboxThresholds
	tenants  map[string]*sandboxTenantPartition
	now      func() time.Time
	baseSeq  atomic.Uint64
	snapSeq  atomic.Uint64
	compSeq  atomic.Uint64
}

var _ SandboxStorage = (*MemStore)(nil)

// NewMemStore creates a new tenant-partitioned in-memory sandbox store.
func NewMemStore(defaults SandboxThresholds, now func() time.Time) *MemStore {
	if now == nil {
		now = time.Now
	}
	return &MemStore{
		defaults: defaults.normalized(),
		tenants:  make(map[string]*sandboxTenantPartition),
		now:      now,
	}
}

func sandboxTenantKey(scope appstorekit.TenantScope) string {
	norm := scope.Normalized()
	return norm.OrgID + "\x00" + norm.SpaceID
}

func (s *MemStore) partitionLocked(scope appstorekit.TenantScope) *sandboxTenantPartition {
	k := sandboxTenantKey(scope)
	p, ok := s.tenants[k]
	if !ok {
		p = newSandboxTenantPartition(s.defaults)
		s.tenants[k] = p
	}
	return p
}

func (s *MemStore) partitionReadLocked(scope appstorekit.TenantScope) *sandboxTenantPartition {
	return s.tenants[sandboxTenantKey(scope)]
}

func (s *MemStore) StorageMode() string { return StorageModeMemory }

func (s *MemStore) Close() {}

func (s *MemStore) Thresholds(ctx context.Context) SandboxThresholds {
	scope, ok := appstorekit.TenantFromContext(ctx)
	if !ok || scope.IsEmpty() {
		return s.defaults
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if part := s.partitionReadLocked(scope); part != nil {
		return part.thresholds
	}
	return s.defaults
}

func (s *MemStore) UpdateThresholds(ctx context.Context, patch ThresholdPatch) (SandboxThresholds, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return SandboxThresholds{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	part := s.partitionLocked(scope)
	next, err := applyThresholdPatch(part.thresholds, patch)
	if err != nil {
		return SandboxThresholds{}, err
	}
	part.thresholds = next
	return next, nil
}

func (s *MemStore) SaveBaseline(ctx context.Context, base BaselineModel) (BaselineModel, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return BaselineModel{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	part := s.partitionLocked(scope)
	now := s.now().UTC()
	if strings.TrimSpace(base.ID) == "" {
		seq := s.baseSeq.Add(1)
		base.ID = fmt.Sprintf("base-%06d", seq)
	}
	if existing, ok := part.baselines[base.ID]; ok {
		base.CreatedAt = existing.CreatedAt
	} else if base.CreatedAt.IsZero() {
		base.CreatedAt = now
	}
	base.UpdatedAt = now
	part.baselines[base.ID] = base
	return base, nil
}

func (s *MemStore) GetBaseline(ctx context.Context, id string) (BaselineModel, bool) {
	scope, ok := appstorekit.TenantFromContext(ctx)
	if !ok || scope.IsEmpty() {
		return BaselineModel{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	part := s.partitionReadLocked(scope)
	if part == nil {
		return BaselineModel{}, false
	}
	b, exists := part.baselines[strings.TrimSpace(id)]
	return b, exists
}

func (s *MemStore) ListBaselines(ctx context.Context, limit int) []BaselineModel {
	scope, ok := appstorekit.TenantFromContext(ctx)
	if !ok || scope.IsEmpty() {
		return []BaselineModel{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	part := s.partitionReadLocked(scope)
	if part == nil {
		return []BaselineModel{}
	}
	if limit <= 0 {
		limit = 50
	}
	out := make([]BaselineModel, 0, len(part.baselines))
	for _, b := range part.baselines {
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

func (s *MemStore) DeleteBaseline(ctx context.Context, id string) bool {
	scope, ok := appstorekit.TenantFromContext(ctx)
	if !ok || scope.IsEmpty() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	part := s.partitionReadLocked(scope)
	if part == nil {
		return false
	}
	key := strings.TrimSpace(id)
	if _, exists := part.baselines[key]; !exists {
		return false
	}
	delete(part.baselines, key)
	return true
}

func (s *MemStore) SaveSnapshot(ctx context.Context, snap ScenarioSnapshot) (ScenarioSnapshot, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return ScenarioSnapshot{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	part := s.partitionLocked(scope)
	now := s.now().UTC()
	seq := s.snapSeq.Add(1)
	if strings.TrimSpace(snap.ID) == "" {
		snap.ID = fmt.Sprintf("snap-%06d", seq)
	}
	if snap.CreatedAt.IsZero() {
		snap.CreatedAt = now
	}
	part.snapshots[snap.ID] = snap
	part.snapOrder = append(part.snapOrder, snap.ID)
	maxKeep := part.thresholds.MaxSnapshots
	if maxKeep > 0 && len(part.snapOrder) > maxKeep {
		evict := part.snapOrder[0]
		part.snapOrder = part.snapOrder[1:]
		delete(part.snapshots, evict)
	}
	return snap, nil
}

func (s *MemStore) GetSnapshot(ctx context.Context, id string) (ScenarioSnapshot, bool) {
	scope, ok := appstorekit.TenantFromContext(ctx)
	if !ok || scope.IsEmpty() {
		return ScenarioSnapshot{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	part := s.partitionReadLocked(scope)
	if part == nil {
		return ScenarioSnapshot{}, false
	}
	sn, exists := part.snapshots[strings.TrimSpace(id)]
	return sn, exists
}

func (s *MemStore) ListSnapshots(ctx context.Context, baselineID string, limit int) []SnapshotSummary {
	scope, ok := appstorekit.TenantFromContext(ctx)
	if !ok || scope.IsEmpty() {
		return []SnapshotSummary{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	part := s.partitionReadLocked(scope)
	if part == nil {
		return []SnapshotSummary{}
	}
	if limit <= 0 {
		limit = 50
	}
	filterBase := strings.TrimSpace(baselineID)
	out := make([]SnapshotSummary, 0, minInt(limit, len(part.snapOrder)))
	for i := len(part.snapOrder) - 1; i >= 0 && len(out) < limit; i-- {
		sn, exists := part.snapshots[part.snapOrder[i]]
		if !exists {
			continue
		}
		if filterBase != "" && sn.BaselineID != filterBase {
			continue
		}
		out = append(out, snapshotToSummary(sn))
	}
	return out
}

func (s *MemStore) SaveComparison(ctx context.Context, comp ComparisonResult) (ComparisonResult, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return ComparisonResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	part := s.partitionLocked(scope)
	now := s.now().UTC()
	seq := s.compSeq.Add(1)
	if strings.TrimSpace(comp.ID) == "" {
		comp.ID = fmt.Sprintf("cmp-%06d", seq)
	}
	if comp.CreatedAt.IsZero() {
		comp.CreatedAt = now
	}
	part.comparisons[comp.ID] = comp
	part.compOrder = append(part.compOrder, comp.ID)
	return comp, nil
}

func (s *MemStore) GetComparison(ctx context.Context, id string) (ComparisonResult, bool) {
	scope, ok := appstorekit.TenantFromContext(ctx)
	if !ok || scope.IsEmpty() {
		return ComparisonResult{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	part := s.partitionReadLocked(scope)
	if part == nil {
		return ComparisonResult{}, false
	}
	c, exists := part.comparisons[strings.TrimSpace(id)]
	return c, exists
}

func (s *MemStore) ListComparisons(ctx context.Context, limit int) []ComparisonSummary {
	scope, ok := appstorekit.TenantFromContext(ctx)
	if !ok || scope.IsEmpty() {
		return []ComparisonSummary{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	part := s.partitionReadLocked(scope)
	if part == nil {
		return []ComparisonSummary{}
	}
	if limit <= 0 {
		limit = 20
	}
	out := make([]ComparisonSummary, 0, minInt(limit, len(part.compOrder)))
	for i := len(part.compOrder) - 1; i >= 0 && len(out) < limit; i-- {
		c, exists := part.comparisons[part.compOrder[i]]
		if !exists {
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
	var st StorageStats
	for _, part := range s.tenants {
		st.BaselineCount += len(part.baselines)
		st.SnapshotCount += len(part.snapshots)
		st.ComparisonCount += len(part.comparisons)
	}
	return st
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
