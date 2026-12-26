package main

import "context"

// LedgerStore abstracts tenant-scoped isolated PostgreSQL 17 (`app_ai_ledger`) and in-memory persistence.
type LedgerStore interface {
	StorageMode() string
	Close()

	// Settings
	Settings(ctx context.Context) LedgerSettings
	UpdateSettings(ctx context.Context, patch SettingsPatch) (LedgerSettings, error)

	// Pricing Catalog
	PricingCatalog(ctx context.Context) map[string]PricingRule
	UpsertPricingRule(ctx context.Context, rule PricingRule) (PricingRule, error)

	// Usage Events (with tenant-scoped idempotency_key deduplication)
	RecordUsage(ctx context.Context, ev UsageEvent) (UsageEvent, bool, error)
	ListUsage(ctx context.Context, filter UsageFilter) ([]UsageEvent, error)
	ListUsageByPeriod(ctx context.Context, periodMonth string) ([]UsageEvent, error)

	// Budget Policies
	UpsertBudget(ctx context.Context, policy BudgetPolicy) (BudgetPolicy, error)
	ListBudgets(ctx context.Context) ([]BudgetPolicy, error)
	DeleteBudget(ctx context.Context, id string) (bool, error)

	// Health / Telemetry counts
	Stats() (eventCount int, budgetCount int)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
