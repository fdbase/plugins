package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

type persistedState struct {
	Version int                        `json:"version"`
	Plans   map[string]*HandoverPlan   `json:"plans"`
	Assets  map[string]*LiveAssetState `json:"assets"`
}

// HandoverStore manages handover plans and live asset ownership states with
// sync.RWMutex concurrency protection and optional atomic JSON file persistence.
type HandoverStore struct {
	mu        sync.RWMutex
	stateFile string
	plans     map[string]*HandoverPlan
	assets    map[string]*LiveAssetState
}

// validateStateFilePath rejects null/control bytes, parent-directory traversal segments, and bare root/current paths.
func validateStateFilePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsRune(trimmed, '\x00') || strings.ContainsAny(trimmed, "\r\n") {
		return "", errors.New("state_file contains forbidden control characters")
	}
	for _, seg := range strings.Split(filepath.ToSlash(trimmed), "/") {
		if seg == ".." {
			return "", errors.New("state_file path traversal segment \"..\" is forbidden")
		}
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned == "." || cleaned == "/" {
		return "", fmt.Errorf("state_file cannot be %q", cleaned)
	}
	return cleaned, nil
}

// NewHandoverStore creates an in-memory store, optionally backed by an atomic local JSON file.
func NewHandoverStore(stateFile string) (*HandoverStore, error) {
	cleaned, err := validateStateFilePath(stateFile)
	if err != nil {
		return nil, err
	}

	s := &HandoverStore{
		stateFile: cleaned,
		plans:     make(map[string]*HandoverPlan),
		assets:    make(map[string]*LiveAssetState),
	}

	if cleaned != "" {
		if err := s.loadLocked(); err != nil {
			return nil, err
		}
	}
	return s, nil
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
	if ps.Plans != nil {
		s.plans = ps.Plans
	}
	if ps.Assets != nil {
		s.assets = ps.Assets
	}
	return nil
}

// persistLocked atomically writes state via temp-file + fsync + rename.
func (s *HandoverStore) persistLocked() error {
	if s.stateFile == "" {
		return nil
	}
	dir := filepath.Dir(s.stateFile)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create state directory %q: %w", dir, err)
	}

	payload, err := json.MarshalIndent(persistedState{
		Version: 1,
		Plans:   s.plans,
		Assets:  s.assets,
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

// GetPlan returns a deep copy of a plan by ID.
func (s *HandoverStore) GetPlan(planID string) (*HandoverPlan, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.plans[strings.TrimSpace(planID)]
	if !ok {
		return nil, false
	}
	return deepClonePlan(p), true
}

// GetAsset returns a deep copy of a live asset state by ID.
func (s *HandoverStore) GetAsset(assetID string) (*LiveAssetState, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.assets[strings.TrimSpace(assetID)]
	if !ok {
		return nil, false
	}
	return deepCloneLiveAsset(a), true
}

// ListPlans returns summaries of all stored plans sorted by CreatedAt desc, PlanID asc.
func (s *HandoverStore) ListPlans() []PlanListItem {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]PlanListItem, 0, len(s.plans))
	for _, p := range s.plans {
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

// Stats returns aggregate store counters for health reporting.
func (s *HandoverStore) Stats() StoreStats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := StoreStats{
		TotalPlans:    len(s.plans),
		TrackedAssets: len(s.assets),
	}
	for _, p := range s.plans {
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

// Mutate runs fn atomically under write lock; if fn succeeds, persists to disk,
// rolling back in-memory mutations automatically if disk persistence fails.
func (s *HandoverStore) Mutate(fn func(plans map[string]*HandoverPlan, assets map[string]*LiveAssetState) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var backup []byte
	if s.stateFile != "" {
		backup, _ = json.Marshal(persistedState{
			Version: 1,
			Plans:   s.plans,
			Assets:  s.assets,
		})
	}

	if err := fn(s.plans, s.assets); err != nil {
		return err
	}

	if err := s.persistLocked(); err != nil {
		if len(backup) > 0 {
			var restored persistedState
			if uErr := json.Unmarshal(backup, &restored); uErr == nil {
				if restored.Plans == nil {
					restored.Plans = make(map[string]*HandoverPlan)
				}
				if restored.Assets == nil {
					restored.Assets = make(map[string]*LiveAssetState)
				}
				s.plans = restored.Plans
				s.assets = restored.Assets
			}
		}
		return err
	}
	return nil
}
