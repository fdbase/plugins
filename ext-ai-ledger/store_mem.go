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

type ledgerTenantBucket struct {
	settings LedgerSettings
	pricing  map[string]PricingRule // tenant-specific overrides on top of shared read-only built-in catalog
	events   []UsageEvent
	byIdem   map[string]int // idempotency_key -> index in events
	budgets  map[string]BudgetPolicy
}

// MemStore provides a concurrency-safe, strictly tenant-partitioned in-memory LedgerStore
// for explicit --dev-ephemeral / test mode.
type MemStore struct {
	mu             sync.RWMutex
	defaultSetting LedgerSettings
	builtinPricing map[string]PricingRule
	tenants        map[string]*ledgerTenantBucket
	now            func() time.Time
	seq            atomic.Uint64
}

var _ LedgerStore = (*MemStore)(nil)

// NewMemStore initializes a tenant-partitioned in-memory store with shared read-only built-in pricing.
func NewMemStore(defaults LedgerSettings, now func() time.Time) *MemStore {
	if now == nil {
		now = time.Now
	}
	ts := now().UTC()
	norm := defaults.normalized()
	norm.UpdatedAt = ts

	builtin := make(map[string]PricingRule)
	for _, r := range DefaultPricingCatalog() {
		r.UpdatedAt = ts
		builtin[r.Model] = r
	}

	return &MemStore{
		defaultSetting: norm,
		builtinPricing: builtin,
		tenants:        make(map[string]*ledgerTenantBucket),
		now:            now,
	}
}

func (s *MemStore) StorageMode() string { return "memory" }

func (s *MemStore) Close() {}

func (s *MemStore) tenantKey(ctx context.Context) (string, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return "", err
	}
	return scope.OrgID + "\x00" + scope.SpaceID, nil
}

func (s *MemStore) bucketLocked(key string) *ledgerTenantBucket {
	b, ok := s.tenants[key]
	if !ok {
		b = &ledgerTenantBucket{
			settings: s.defaultSetting,
			pricing:  make(map[string]PricingRule),
			events:   make([]UsageEvent, 0, 64),
			byIdem:   make(map[string]int),
			budgets:  make(map[string]BudgetPolicy),
		}
		s.tenants[key] = b
	}
	return b
}

func (s *MemStore) Settings(ctx context.Context) LedgerSettings {
	key, err := s.tenantKey(ctx)
	if err != nil {
		return s.defaultSetting
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if b, ok := s.tenants[key]; ok {
		return b.settings
	}
	return s.defaultSetting
}

func (s *MemStore) UpdateSettings(ctx context.Context, patch SettingsPatch) (LedgerSettings, error) {
	key, err := s.tenantKey(ctx)
	if err != nil {
		return LedgerSettings{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.bucketLocked(key)
	next, err := applySettingsPatch(b.settings, patch)
	if err != nil {
		return LedgerSettings{}, err
	}
	next.UpdatedAt = s.now().UTC()
	b.settings = next
	return next, nil
}

func (s *MemStore) PricingCatalog(ctx context.Context) map[string]PricingRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]PricingRule, len(s.builtinPricing))
	for k, v := range s.builtinPricing {
		out[k] = v
	}
	if key, err := s.tenantKey(ctx); err == nil {
		if b, ok := s.tenants[key]; ok {
			for k, v := range b.pricing {
				out[k] = v
			}
		}
	}
	return out
}

func (s *MemStore) UpsertPricingRule(ctx context.Context, rule PricingRule) (PricingRule, error) {
	key, err := s.tenantKey(ctx)
	if err != nil {
		return PricingRule{}, err
	}
	valid, err := ValidatePricingRule(rule)
	if err != nil {
		return PricingRule{}, err
	}
	valid.UpdatedAt = s.now().UTC()
	s.mu.Lock()
	b := s.bucketLocked(key)
	b.pricing[valid.Model] = valid
	s.mu.Unlock()
	return valid, nil
}

// RecordUsage appends a usage event atomically within the tenant partition,
// deduplicating on non-empty idempotency_key.
func (s *MemStore) RecordUsage(ctx context.Context, ev UsageEvent) (UsageEvent, bool, error) {
	key, err := s.tenantKey(ctx)
	if err != nil {
		return UsageEvent{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.bucketLocked(key)

	if ev.IdempotencyKey != "" {
		if idx, exists := b.byIdem[ev.IdempotencyKey]; exists {
			return b.events[idx], true, nil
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
	b.events = append(b.events, ev)
	if ev.IdempotencyKey != "" {
		b.byIdem[ev.IdempotencyKey] = len(b.events) - 1
	}
	return ev, false, nil
}

func (s *MemStore) ListUsage(ctx context.Context, filter UsageFilter) ([]UsageEvent, error) {
	key, err := s.tenantKey(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.tenants[key]
	if !ok {
		return []UsageEvent{}, nil
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 2000 {
		limit = 2000
	}

	out := make([]UsageEvent, 0, minInt(len(b.events), limit))
	for i := len(b.events) - 1; i >= 0; i-- {
		ev := b.events[i]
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

func (s *MemStore) ListUsageByPeriod(ctx context.Context, periodMonth string) ([]UsageEvent, error) {
	key, err := s.tenantKey(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.tenants[key]
	if !ok {
		return []UsageEvent{}, nil
	}
	out := make([]UsageEvent, 0, len(b.events))
	for _, ev := range b.events {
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

func (s *MemStore) UpsertBudget(ctx context.Context, policy BudgetPolicy) (BudgetPolicy, error) {
	key, err := s.tenantKey(ctx)
	if err != nil {
		return BudgetPolicy{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.bucketLocked(key)
	policy.UpdatedAt = s.now().UTC()
	b.budgets[policy.ID] = policy
	return policy, nil
}

func (s *MemStore) ListBudgets(ctx context.Context) ([]BudgetPolicy, error) {
	key, err := s.tenantKey(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.tenants[key]
	if !ok {
		return []BudgetPolicy{}, nil
	}
	out := make([]BudgetPolicy, 0, len(b.budgets))
	for _, item := range b.budgets {
		out = append(out, item)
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

func (s *MemStore) DeleteBudget(ctx context.Context, id string) (bool, error) {
	key, err := s.tenantKey(ctx)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.tenants[key]
	if !ok {
		return false, nil
	}
	if _, exists := b.budgets[id]; !exists {
		return false, nil
	}
	delete(b.budgets, id)
	return true, nil
}

func (s *MemStore) Stats() (int, int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var evCount, bCount int
	for _, b := range s.tenants {
		evCount += len(b.events)
		bCount += len(b.budgets)
	}
	return evCount, bCount
}
