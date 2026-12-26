package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/fdbase/plugins/internal/appstorekit"
)

type tenantHandoverState struct {
	Plans  map[string]*HandoverPlan   `json:"plans"`
	Assets map[string]*LiveAssetState `json:"assets"`
}

type persistedState struct {
	Version int                             `json:"version"`
	Tenants map[string]*tenantHandoverState `json:"tenants,omitempty"`
}

// HandoverStore manages per-tenant handover plans and live asset ownership states with
// sync.RWMutex concurrency protection and optional atomic JSON file persistence.
type HandoverStore struct {
	mu        sync.RWMutex
	stateFile string
	tenants   map[string]*tenantHandoverState
}

var _ HandoverStorage = (*HandoverStore)(nil)

// NewHandoverStore creates a tenant-partitioned in-memory store, optionally backed by an atomic local JSON file.
func NewHandoverStore(stateFile string) (*HandoverStore, error) {
	cleaned, err := validateStatePath(stateFile)
	if err != nil {
		return nil, err
	}

	s := &HandoverStore{
		stateFile: cleaned,
		tenants:   make(map[string]*tenantHandoverState),
	}

	if cleaned != "" {
		if err := s.loadLocked(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Mode reports "file" when backed by a local state file, otherwise "memory".
func (s *HandoverStore) Mode() string {
	if s != nil && s.stateFile != "" {
		return StorageModeFile
	}
	return StorageModeMemory
}

// Close is a safe no-op for the local memory/JSON fallback store.
func (s *HandoverStore) Close() {}

func (s *HandoverStore) getOrCreateTenantLocked(scope appstorekit.TenantScope) *tenantHandoverState {
	key := handoverTenantKey(scope)
	ts, ok := s.tenants[key]
	if !ok {
		ts = &tenantHandoverState{
			Plans:  make(map[string]*HandoverPlan),
			Assets: make(map[string]*LiveAssetState),
		}
		s.tenants[key] = ts
	}
	if ts.Plans == nil {
		ts.Plans = make(map[string]*HandoverPlan)
	}
	if ts.Assets == nil {
		ts.Assets = make(map[string]*LiveAssetState)
	}
	return ts
}

func (s *HandoverStore) loadLocked() error {
	raw, err := os.ReadFile(s.stateFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read handover state file %q: %w", s.stateFile, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var ps persistedState
	if err := json.Unmarshal(raw, &ps); err != nil {
		return fmt.Errorf("parse handover state file %q: %w", s.stateFile, err)
	}
	if ps.Tenants != nil {
		for k, v := range ps.Tenants {
			if v == nil {
				continue
			}
			if v.Plans == nil {
				v.Plans = make(map[string]*HandoverPlan)
			}
			if v.Assets == nil {
				v.Assets = make(map[string]*LiveAssetState)
			}
			s.tenants[k] = v
		}
	}
	return nil
}

// persistLocked atomically writes state via temp-file + fsync + rename with 0700/0600 permissions.
func (s *HandoverStore) persistLocked() error {
	if s.stateFile == "" {
		return nil
	}
	dir := filepath.Dir(s.stateFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state directory %q: %w", dir, err)
	}

	payload, err := json.MarshalIndent(persistedState{
		Version: 2,
		Tenants: s.tenants,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal handover state: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".handover-state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp state file: %w", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp state file: %w", err)
	}
	if err := os.Rename(tmpPath, s.stateFile); err != nil {
		return fmt.Errorf("atomic rename state file: %w", err)
	}
	cleanup = false
	return nil
}

// GetPlan returns a deep copy of a tenant-scoped plan by ID.
func (s *HandoverStore) GetPlan(_ context.Context, scope appstorekit.TenantScope, planID string) (*HandoverPlan, bool) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ts, ok := s.tenants[handoverTenantKey(norm)]
	if !ok {
		return nil, false
	}
	p, ok := ts.Plans[strings.TrimSpace(planID)]
	if !ok {
		return nil, false
	}
	return deepClonePlan(p), true
}

// GetAsset returns a deep copy of a tenant-scoped live asset state by ID.
func (s *HandoverStore) GetAsset(_ context.Context, scope appstorekit.TenantScope, assetID string) (*LiveAssetState, bool) {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ts, ok := s.tenants[handoverTenantKey(norm)]
	if !ok {
		return nil, false
	}
	a, ok := ts.Assets[strings.TrimSpace(assetID)]
	if !ok {
		return nil, false
	}
	return deepCloneLiveAsset(a), true
}

// ListPlans returns summaries of all stored plans within the tenant sorted by CreatedAt desc, PlanID asc.
func (s *HandoverStore) ListPlans(_ context.Context, scope appstorekit.TenantScope) []PlanListItem {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return []PlanListItem{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ts, ok := s.tenants[handoverTenantKey(norm)]
	if !ok {
		return []PlanListItem{}
	}
	out := make([]PlanListItem, 0, len(ts.Plans))
	for _, p := range ts.Plans {
		out = append(out, PlanListItem{
			PlanID:       p.PlanID,
			HandoverType: p.HandoverType,
			Status:       p.Status,
			FromEmployee: p.FromEmployee,
			ToEmployee:   p.ToEmployee,
			TotalAssets:  p.Summary.TotalAssets,
			BlockerCount: p.Summary.BlockerCount,
			WarningCount: p.Summary.WarningCount,
			CreatedAt:    p.CreatedAt,
			UpdatedAt:    p.UpdatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].PlanID < out[j].PlanID
	})
	return out
}

// ListAssets returns all tracked live assets within the tenant sorted by AssetID asc.
func (s *HandoverStore) ListAssets(_ context.Context, scope appstorekit.TenantScope) []LiveAssetState {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return []LiveAssetState{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ts, ok := s.tenants[handoverTenantKey(norm)]
	if !ok {
		return []LiveAssetState{}
	}
	out := make([]LiveAssetState, 0, len(ts.Assets))
	for _, a := range ts.Assets {
		if cp := deepCloneLiveAsset(a); cp != nil {
			out = append(out, *cp)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].AssetID < out[j].AssetID
	})
	return out
}

// Stats returns tenant-scoped aggregate store counters for health & mobile summary reporting.
func (s *HandoverStore) Stats(_ context.Context, scope appstorekit.TenantScope) StoreStats {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return StoreStats{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ts, ok := s.tenants[handoverTenantKey(norm)]
	if !ok {
		return StoreStats{}
	}
	st := StoreStats{
		TotalPlans:    len(ts.Plans),
		TrackedAssets: len(ts.Assets),
	}
	for _, p := range ts.Plans {
		switch p.Status {
		case PlanStatusDraft:
			st.DraftPlans++
		case PlanStatusBlocked:
			st.BlockedPlans++
		case PlanStatusExecuted:
			st.ExecutedPlans++
		case PlanStatusRolledBack:
			st.RolledBackPlans++
		}
	}
	return st
}

// Mutate runs fn atomically under write lock scoped strictly to the tenant's partition;
// if fn succeeds, persists to disk, rolling back in-memory mutations automatically if disk persistence fails.
func (s *HandoverStore) Mutate(_ context.Context, scope appstorekit.TenantScope, fn func(plans map[string]*HandoverPlan, assets map[string]*LiveAssetState) error) error {
	norm := scope.Normalized()
	if err := norm.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var backup []byte
	if s.stateFile != "" {
		backup, _ = json.Marshal(persistedState{
			Version: 2,
			Tenants: s.tenants,
		})
	}

	ts := s.getOrCreateTenantLocked(norm)
	if err := fn(ts.Plans, ts.Assets); err != nil {
		return err
	}

	if err := s.persistLocked(); err != nil {
		if len(backup) > 0 {
			var restored persistedState
			if uErr := json.Unmarshal(backup, &restored); uErr == nil {
				if restored.Tenants == nil {
					restored.Tenants = make(map[string]*tenantHandoverState)
				}
				s.tenants = restored.Tenants
			}
		}
		return err
	}
	return nil
}
