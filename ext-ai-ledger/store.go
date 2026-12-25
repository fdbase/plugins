package main

// LedgerStore abstracts isolated PostgreSQL 17 (`app_ai_ledger`) and in-memory persistence.
type LedgerStore interface {
	StorageMode() string
	Close()

	// Settings
	Settings() LedgerSettings
	UpdateSettings(patch SettingsPatch) (LedgerSettings, error)

	// Pricing Catalog
	PricingCatalog() map[string]PricingRule
	UpsertPricingRule(rule PricingRule) (PricingRule, error)

	// Usage Events (with idempotency_key deduplication)
	RecordUsage(ev UsageEvent) (UsageEvent, bool, error)
	ListUsage(filter UsageFilter) ([]UsageEvent, error)
	ListUsageByPeriod(periodMonth string) ([]UsageEvent, error)

	// Budget Policies
	UpsertBudget(policy BudgetPolicy) (BudgetPolicy, error)
	ListBudgets() ([]BudgetPolicy, error)
	DeleteBudget(id string) (bool, error)

	// Health / Telemetry counts
	Stats() (eventCount int, budgetCount int)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
