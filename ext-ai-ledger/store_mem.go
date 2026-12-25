package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// MemStore provides a concurrency-safe in-memory LedgerStore fallback when no PG17 DSN is configured.
type MemStore struct {
	mu       sync.RWMutex
	settings LedgerSettings
	pricing  map[string]PricingRule
	events   []UsageEvent
	byIdem   map[string]int // idempotency_key -> index in events
	budgets  map[string]BudgetPolicy
	now      func() time.Time
	seq      atomic.Uint64
}

var _ LedgerStore = (*MemStore)(nil)

// NewMemStore initializes an in-memory store seeded with default settings and model pricing catalog.
func NewMemStore(defaults LedgerSettings, now func() time.Time) *MemStore {
	if now == nil {
		now = time.Now
	}
	ts := now().UTC()
	norm := defaults.normalized()
	norm.UpdatedAt = ts

	pricing := make(map[string]PricingRule)
	for _, r := range DefaultPricingCatalog() {
		r.UpdatedAt = ts
		pricing[r.Model] = r
	}

	return &MemStore{
		settings: norm,
		pricing:  pricing,
		events:   make([]UsageEvent, 0, 128),
		byIdem:   make(map[string]int),
		budgets:  make(map[string]BudgetPolicy),
		now:      now,
	}
}

func (s *MemStore) StorageMode() string { return "memory" }

func (s *MemStore) Close() {}

func (s *MemStore) Settings() LedgerSettings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.settings
}

func (s *MemStore) UpdateSettings(patch SettingsPatch) (LedgerSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := applySettingsPatch(s.settings, patch)
	if err != nil {
		return LedgerSettings{}, err
	}
	next.UpdatedAt = s.now().UTC()
	s.settings = next
	return next, nil
}

func (s *MemStore) PricingCatalog() map[string]PricingRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]PricingRule, len(s.pricing))
	for k, v := range s.pricing {
		out[k] = v
	}
	return out
}

func (s *MemStore) UpsertPricingRule(rule PricingRule) (PricingRule, error) {
	valid, err := ValidatePricingRule(rule)
	if err != nil {
		return PricingRule{}, err
	}
	valid.UpdatedAt = s.now().UTC()
	s.mu.Lock()
	s.pricing[valid.Model] = valid
	s.mu.Unlock()
	return valid, nil
}

// RecordUsage appends a usage event atomically, deduplicating on non-empty idempotency_key.
// Returns (storedEvent, deduplicated, error).
func (s *MemStore) RecordUsage(ev UsageEvent) (UsageEvent, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if ev.IdempotencyKey != "" {
		if idx, exists := s.byIdem[ev.IdempotencyKey]; exists {
			return s.events[idx], true, nil
		}
	}

	ts := s.now().UTC()
	seq := s.seq.Add(1)
	if strings.TrimSpace(ev.ID) == "" {
		ev.ID = fmt.Sprintf("usg-%d-%06d", ts.UnixNano(), seq)
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = ts
	}
	s.events = append(s.events, ev)
	if ev.IdempotencyKey != "" {
		s.byIdem[ev.IdempotencyKey] = len(s.events) - 1
	}
	return ev, false, nil
}

func (s *MemStore) ListUsage(filter UsageFilter) ([]UsageEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 2000 {
		limit = 2000
	}

	out := make([]UsageEvent, 0, minInt(len(s.events), limit))
	for i := len(s.events) - 1; i >= 0; i-- {
		ev := s.events[i]
		if !matchesUsageFilter(ev, filter) {
			continue
		}
		out = append(out, ev)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].OccurredAt.Equal(out[j].OccurredAt) {
			return out[i].OccurredAt.After(out[j].OccurredAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *MemStore) ListUsageByPeriod(periodMonth string) ([]UsageEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]UsageEvent, 0, len(s.events))
	for _, ev := range s.events {
		if ev.PeriodMonth == periodMonth {
			out = append(out, ev)
		}
	}
	return out, nil
}

func matchesUsageFilter(ev UsageEvent, f UsageFilter) bool {
	if f.PeriodMonth != "" && ev.PeriodMonth != f.PeriodMonth {
		return false
	}
	if f.Department != "" && !strings.EqualFold(ev.Department, f.Department) {
		return false
	}
	if f.Employee != "" && !strings.EqualFold(ev.Employee, f.Employee) {
		return false
	}
	if f.Project != "" && !strings.EqualFold(ev.Project, f.Project) {
		return false
	}
	if f.Model != "" && !strings.EqualFold(ev.Model, f.Model) {
		return false
	}
	if f.PluginSlug != "" && !strings.EqualFold(ev.PluginSlug, f.PluginSlug) {
		return false
	}
	if f.Status != "" && !strings.EqualFold(ev.Status, f.Status) {
		return false
	}
	return true
}

func (s *MemStore) UpsertBudget(policy BudgetPolicy) (BudgetPolicy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	policy.UpdatedAt = s.now().UTC()
	s.budgets[policy.ID] = policy
	return policy, nil
}

func (s *MemStore) ListBudgets() ([]BudgetPolicy, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]BudgetPolicy, 0, len(s.budgets))
	for _, b := range s.budgets {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ScopeType != out[j].ScopeType {
			return scopeOrder(out[i].ScopeType) < scopeOrder(out[j].ScopeType)
		}
		if out[i].ScopeValue != out[j].ScopeValue {
			return out[i].ScopeValue < out[j].ScopeValue
		}
		return out[i].PeriodMonth < out[j].PeriodMonth
	})
	return out, nil
}

func (s *MemStore) DeleteBudget(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.budgets[id]; !ok {
		return false, nil
	}
	delete(s.budgets, id)
	return true, nil
}

func (s *MemStore) Stats() (int, int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.events), len(s.budgets)
}
