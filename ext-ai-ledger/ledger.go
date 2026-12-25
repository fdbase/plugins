package main

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultCurrency           = "CNY"
	defaultHourlyRateCents    = int64(15000) // ¥150.00 / hour
	defaultWarnBps            = int64(8000)  // 80.00%
	defaultSpikeMultiplierBps = int64(25000) // 2.50x daily baseline
	defaultSpikeMinCents      = int64(500)   // ¥5.00 daily floor
	defaultDepartment         = "未分配部门"
	defaultEmployee           = "系统自动"
	defaultProject            = "通用项目"
	defaultPluginSlug         = "direct-chat"
	defaultTaskType           = "general"
	utf8BOM                   = "\xEF\xBB\xBF"
)

// LedgerSettings holds configurable accounting and anomaly thresholds.
type LedgerSettings struct {
	DefaultCurrency    string    `json:"default_currency"`
	HourlyRateCents    int64     `json:"hourly_rate_cents"`
	DefaultWarnBps     int64     `json:"default_warn_bps"`
	SpikeMultiplierBps int64     `json:"spike_multiplier_bps"`
	SpikeMinCents      int64     `json:"spike_min_cents"`
	UpdatedAt          time.Time `json:"updated_at,omitempty"`
}

// SettingsPatch updates one or more LedgerSettings fields.
type SettingsPatch struct {
	DefaultCurrency    *string   `json:"default_currency,omitempty"`
	HourlyRateCents    *int64    `json:"hourly_rate_cents,omitempty"`
	HourlyRate         FlexCents `json:"hourly_rate,omitempty"`
	DefaultWarnBps     *int64    `json:"default_warn_bps,omitempty"`
	SpikeMultiplierBps *int64    `json:"spike_multiplier_bps,omitempty"`
	SpikeMinCents      *int64    `json:"spike_min_cents,omitempty"`
	SpikeMin           FlexCents `json:"spike_min,omitempty"`
}

func (s LedgerSettings) normalized() LedgerSettings {
	out := s
	out.DefaultCurrency = normalizeCurrency(out.DefaultCurrency)
	if out.HourlyRateCents <= 0 {
		out.HourlyRateCents = defaultHourlyRateCents
	}
	if out.DefaultWarnBps < 1 || out.DefaultWarnBps > 10000 {
		out.DefaultWarnBps = defaultWarnBps
	}
	if out.SpikeMultiplierBps < 12000 {
		out.SpikeMultiplierBps = defaultSpikeMultiplierBps
	}
	if out.SpikeMinCents < 0 {
		out.SpikeMinCents = defaultSpikeMinCents
	}
	return out
}

func applySettingsPatch(cur LedgerSettings, patch SettingsPatch) (LedgerSettings, error) {
	next := cur.normalized()
	if patch.DefaultCurrency != nil {
		if strings.TrimSpace(*patch.DefaultCurrency) == "" {
			return LedgerSettings{}, errors.New("default_currency cannot be empty")
		}
		next.DefaultCurrency = normalizeCurrency(*patch.DefaultCurrency)
	}
	if patch.HourlyRateCents != nil {
		if *patch.HourlyRateCents <= 0 {
			return LedgerSettings{}, errors.New("hourly_rate_cents must be > 0")
		}
		next.HourlyRateCents = *patch.HourlyRateCents
	} else if patch.HourlyRate.Set {
		if patch.HourlyRate.Cents <= 0 {
			return LedgerSettings{}, errors.New("hourly_rate must be > 0")
		}
		next.HourlyRateCents = patch.HourlyRate.Cents
	}
	if patch.DefaultWarnBps != nil {
		if *patch.DefaultWarnBps < 1 || *patch.DefaultWarnBps > 10000 {
			return LedgerSettings{}, errors.New("default_warn_bps must be between 1 and 10000")
		}
		next.DefaultWarnBps = *patch.DefaultWarnBps
	}
	if patch.SpikeMultiplierBps != nil {
		if *patch.SpikeMultiplierBps < 12000 || *patch.SpikeMultiplierBps > 200000 {
			return LedgerSettings{}, errors.New("spike_multiplier_bps must be between 12000 and 200000")
		}
		next.SpikeMultiplierBps = *patch.SpikeMultiplierBps
	}
	if patch.SpikeMinCents != nil {
		if *patch.SpikeMinCents < 0 {
			return LedgerSettings{}, errors.New("spike_min_cents must be >= 0")
		}
		next.SpikeMinCents = *patch.SpikeMinCents
	} else if patch.SpikeMin.Set {
		if patch.SpikeMin.Cents < 0 {
			return LedgerSettings{}, errors.New("spike_min must be >= 0")
		}
		next.SpikeMinCents = patch.SpikeMin.Cents
	}
	return next, nil
}

// UsageEvent represents one persisted, exact-integer AI workload and cost record.
type UsageEvent struct {
	ID             string    `json:"id"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	PeriodMonth    string    `json:"period_month"`
	OccurredAt     time.Time `json:"occurred_at"`
	Department     string    `json:"department"`
	Employee       string    `json:"employee"`
	Project        string    `json:"project"`
	PluginSlug     string    `json:"plugin_slug"`
	Model          string    `json:"model"`
	TaskType       string    `json:"task_type"`
	Status         string    `json:"status"` // "completed" | "failed"
	InputTokens    int64     `json:"input_tokens"`
	OutputTokens   int64     `json:"output_tokens"`
	CachedTokens   int64     `json:"cached_tokens"`
	CostMicroUnits int64     `json:"cost_micro_units"` // 1,000,000 = 1.00 major unit
	CostCents      int64     `json:"cost_cents"`       // rounded integer cents
	CostDisplay    string    `json:"cost_display"`
	Currency       string    `json:"currency"`
	PricingSource  string    `json:"pricing_source"` // "explicit" | "catalog" | "default_fallback"
	SavedMinutes   int64     `json:"saved_minutes"`
	Note           string    `json:"note,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// RecordUsageRequest is the input payload for tool.ledger.record_usage and POST /usage.
type RecordUsageRequest struct {
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	OccurredAt     string    `json:"occurred_at,omitempty"`
	Department     string    `json:"department,omitempty"`
	Employee       string    `json:"employee,omitempty"`
	Project        string    `json:"project,omitempty"`
	PluginSlug     string    `json:"plugin_slug,omitempty"`
	Model          string    `json:"model"`
	TaskType       string    `json:"task_type,omitempty"`
	Status         string    `json:"status,omitempty"`
	InputTokens    int64     `json:"input_tokens,omitempty"`
	OutputTokens   int64     `json:"output_tokens,omitempty"`
	CachedTokens   int64     `json:"cached_tokens,omitempty"`
	CostMicroUnits *int64    `json:"cost_micro_units,omitempty"`
	CostCents      *int64    `json:"cost_cents,omitempty"`
	Cost           FlexMicro `json:"cost,omitempty"`
	Currency       string    `json:"currency,omitempty"`
	SavedMinutes   int64     `json:"saved_minutes,omitempty"`
	Note           string    `json:"note,omitempty"`
}

// RecordUsageResult wraps the saved event with idempotency status and live alert hints.
type RecordUsageResult struct {
	Event           UsageEvent `json:"event"`
	Deduplicated    bool       `json:"deduplicated"`
	ActiveAlerts    int        `json:"active_alerts"`
	SuggestThrottle bool       `json:"suggest_throttle"`
}

// UsageFilter filters stored usage events.
type UsageFilter struct {
	PeriodMonth string
	Department  string
	Employee    string
	Project     string
	Model       string
	PluginSlug  string
	Status      string
	Limit       int
}

// BudgetPolicy defines a monthly (or recurring "*") spend guardrail.
type BudgetPolicy struct {
	ID             string    `json:"id"`
	ScopeType      string    `json:"scope_type"`   // "global" | "department" | "project" | "employee"
	ScopeValue     string    `json:"scope_value"`  // "*" for global
	PeriodMonth    string    `json:"period_month"` // "YYYY-MM" or "*"
	HardCapCents   int64     `json:"hard_cap_cents"`
	HardCapMicro   int64     `json:"hard_cap_micro_units"`
	HardCapDisplay string    `json:"hard_cap_display"`
	WarnBps        int64     `json:"warn_bps"` // default 8000 = 80.00%
	WarnPct        string    `json:"warn_pct"`
	Currency       string    `json:"currency"`
	Enabled        bool      `json:"enabled"`
	Note           string    `json:"note,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// SetBudgetRequest is the input payload for tool.ledger.set_budget and POST /budgets.
type SetBudgetRequest struct {
	ScopeType    string    `json:"scope_type"`
	ScopeValue   string    `json:"scope_value,omitempty"`
	PeriodMonth  string    `json:"period_month,omitempty"`
	HardCapCents *int64    `json:"hard_cap_cents,omitempty"`
	HardCap      FlexCents `json:"hard_cap,omitempty"`
	WarnBps      *int64    `json:"warn_bps,omitempty"`
	Currency     string    `json:"currency,omitempty"`
	Enabled      *bool     `json:"enabled,omitempty"`
	Note         string    `json:"note,omitempty"`
}

// ROIMetrics holds 100% pure integer ROI calculations.
type ROIMetrics struct {
	HourlyRateCents            int64  `json:"hourly_rate_cents"`
	HourlyRateDisplay          string `json:"hourly_rate_display"`
	SavedMinutes               int64  `json:"saved_minutes"`
	SavedHoursDisplay          string `json:"saved_hours_display"`
	EstimatedLaborSavedMicro   int64  `json:"estimated_labor_saved_micro_units"`
	EstimatedLaborSavedCents   int64  `json:"estimated_labor_saved_cents"`
	EstimatedLaborSavedDisplay string `json:"estimated_labor_saved_display"`
	NetSavingsMicro            int64  `json:"net_savings_micro_units"`
	NetSavingsCents            int64  `json:"net_savings_cents"`
	NetSavingsDisplay          string `json:"net_savings_display"`
	ROIBps                     int64  `json:"roi_bps"`
	NetROIBps                  int64  `json:"net_roi_bps"`
	ROIValid                   bool   `json:"roi_valid"`
	ROIMultipleDisplay         string `json:"roi_multiple_display"`
}

// SummaryRequest queries monthly totals and ROI.
type SummaryRequest struct {
	PeriodMonth     string `json:"period_month,omitempty"`
	Department      string `json:"department,omitempty"`
	Project         string `json:"project,omitempty"`
	Employee        string `json:"employee,omitempty"`
	HourlyRateCents *int64 `json:"hourly_rate_cents,omitempty"`
}

// SummaryResult is returned by tool.ledger.summary and GET/POST /summary.
type SummaryResult struct {
	PeriodMonth           string       `json:"period_month"`
	Currency              string       `json:"currency"`
	TotalTasks            int64        `json:"total_tasks"`
	CompletedTasks        int64        `json:"completed_tasks"`
	FailedTasks           int64        `json:"failed_tasks"`
	SuccessRateBps        int64        `json:"success_rate_bps"`
	SuccessRatePct        string       `json:"success_rate_pct"`
	InputTokens           int64        `json:"input_tokens"`
	OutputTokens          int64        `json:"output_tokens"`
	CachedTokens          int64        `json:"cached_tokens"`
	TotalTokens           int64        `json:"total_tokens"`
	TotalCostMicro        int64        `json:"total_cost_micro_units"`
	TotalCostCents        int64        `json:"total_cost_cents"`
	TotalCostDisplay      string       `json:"total_cost_display"`
	FailedCostMicro       int64        `json:"failed_cost_micro_units"`
	FailedCostCents       int64        `json:"failed_cost_cents"`
	FailedCostDisplay     string       `json:"failed_cost_display"`
	AvgCostPerTaskMicro   int64        `json:"avg_cost_per_task_micro_units"`
	AvgCostPerTaskDisplay string       `json:"avg_cost_per_task_display"`
	ROI                   ROIMetrics   `json:"roi"`
	HealthSignal          string       `json:"health_signal"` // "green" | "yellow" | "red"
	BudgetUtilizationBps  int64        `json:"budget_utilization_bps"`
	BudgetUtilizationPct  string       `json:"budget_utilization_pct"`
	ActiveAlertCount      int          `json:"active_alert_count"`
	SuggestThrottle       bool         `json:"suggest_throttle"`
	DailySeries           []DailyPoint `json:"daily_series"`
}

// DailyPoint summarizes one calendar day's spend and task count.
type DailyPoint struct {
	Date           string `json:"date"`
	TaskCount      int64  `json:"task_count"`
	CostMicroUnits int64  `json:"cost_micro_units"`
	CostCents      int64  `json:"cost_cents"`
	CostDisplay    string `json:"cost_display"`
	SavedMinutes   int64  `json:"saved_minutes"`
}

// BreakdownRequest queries multi-dimensional attribution breakdown.
type BreakdownRequest struct {
	PeriodMonth     string `json:"period_month,omitempty"`
	GroupBy         string `json:"group_by,omitempty"` // "department" | "employee" | "project" | "model" | "plugin" | "task_type"
	Department      string `json:"department,omitempty"`
	Project         string `json:"project,omitempty"`
	Employee        string `json:"employee,omitempty"`
	Limit           int    `json:"limit,omitempty"`
	HourlyRateCents *int64 `json:"hourly_rate_cents,omitempty"`
}

// BreakdownRow summarizes one entity along a chosen dimension.
type BreakdownRow struct {
	Key                  string     `json:"key"`
	TaskCount            int64      `json:"task_count"`
	CompletedTasks       int64      `json:"completed_tasks"`
	FailedTasks          int64      `json:"failed_tasks"`
	SuccessRateBps       int64      `json:"success_rate_bps"`
	SuccessRatePct       string     `json:"success_rate_pct"`
	InputTokens          int64      `json:"input_tokens"`
	OutputTokens         int64      `json:"output_tokens"`
	CachedTokens         int64      `json:"cached_tokens"`
	TotalTokens          int64      `json:"total_tokens"`
	CostMicroUnits       int64      `json:"cost_micro_units"`
	CostCents            int64      `json:"cost_cents"`
	CostDisplay          string     `json:"cost_display"`
	ShareBps             int64      `json:"share_bps"`
	SharePct             string     `json:"share_pct"`
	ROI                  ROIMetrics `json:"roi"`
	BudgetHardCapCents   int64      `json:"budget_hard_cap_cents,omitempty"`
	BudgetHardCapDisplay string     `json:"budget_hard_cap_display,omitempty"`
	BudgetUtilizationBps int64      `json:"budget_utilization_bps,omitempty"`
	BudgetUtilizationPct string     `json:"budget_utilization_pct,omitempty"`
	BudgetStatus         string     `json:"budget_status,omitempty"` // "ok" | "warning" | "exceeded" | ""
}

// BreakdownResult is returned by tool.ledger.breakdown and GET/POST /breakdown.
type BreakdownResult struct {
	PeriodMonth      string         `json:"period_month"`
	GroupBy          string         `json:"group_by"`
	Currency         string         `json:"currency"`
	TotalCostMicro   int64          `json:"total_cost_micro_units"`
	TotalCostCents   int64          `json:"total_cost_cents"`
	TotalCostDisplay string         `json:"total_cost_display"`
	RowCount         int            `json:"row_count"`
	Rows             []BreakdownRow `json:"rows"`
}

// CheckAlertsRequest configures budget & spike evaluation for a period.
type CheckAlertsRequest struct {
	PeriodMonth string `json:"period_month,omitempty"`
}

// BudgetStatus reports live utilization against one active budget policy.
type BudgetStatus struct {
	BudgetID         string `json:"budget_id"`
	ScopeType        string `json:"scope_type"`
	ScopeValue       string `json:"scope_value"`
	PeriodMonth      string `json:"period_month"`
	SpentMicroUnits  int64  `json:"spent_micro_units"`
	SpentCents       int64  `json:"spent_cents"`
	SpentDisplay     string `json:"spent_display"`
	HardCapCents     int64  `json:"hard_cap_cents"`
	HardCapDisplay   string `json:"hard_cap_display"`
	RemainingCents   int64  `json:"remaining_cents"`
	RemainingDisplay string `json:"remaining_display"`
	WarnBps          int64  `json:"warn_bps"`
	WarnPct          string `json:"warn_pct"`
	UtilizationBps   int64  `json:"utilization_bps"`
	UtilizationPct   string `json:"utilization_pct"`
	Status           string `json:"status"` // "ok" | "warning" | "exceeded"
	SuggestThrottle  bool   `json:"suggest_throttle"`
}

// LedgerAlert represents one budget guardrail or spend spike alert.
type LedgerAlert struct {
	AlertType        string `json:"alert_type"` // "warning" | "exceeded" | "spike_anomaly"
	Severity         string `json:"severity"`   // "critical" | "high"
	ScopeType        string `json:"scope_type"`
	ScopeValue       string `json:"scope_value"`
	PeriodMonth      string `json:"period_month"`
	Date             string `json:"date,omitempty"`
	Title            string `json:"title"`
	Message          string `json:"message"`
	Recommendation   string `json:"recommendation"`
	SpentCents       int64  `json:"spent_cents"`
	SpentDisplay     string `json:"spent_display"`
	ThresholdCents   int64  `json:"threshold_cents"`
	ThresholdDisplay string `json:"threshold_display"`
	UtilizationBps   int64  `json:"utilization_bps"`
	UtilizationPct   string `json:"utilization_pct"`
	SuggestThrottle  bool   `json:"suggest_throttle"`
}

// AlertsResult is returned by tool.ledger.check_alerts and GET/POST /alerts.
type AlertsResult struct {
	PeriodMonth     string         `json:"period_month"`
	Currency        string         `json:"currency"`
	HealthSignal    string         `json:"health_signal"` // "green" | "yellow" | "red"
	SuggestThrottle bool           `json:"suggest_throttle"`
	TotalAlerts     int            `json:"total_alerts"`
	ExceededCount   int            `json:"exceeded_count"`
	WarningCount    int            `json:"warning_count"`
	SpikeCount      int            `json:"spike_count"`
	Alerts          []LedgerAlert  `json:"alerts"`
	BudgetStatuses  []BudgetStatus `json:"budget_statuses"`
}

// ExportStatementRequest configures CSV / Markdown cost allocation statement export.
type ExportStatementRequest struct {
	PeriodMonth     string `json:"period_month,omitempty"`
	GroupBy         string `json:"group_by,omitempty"` // "department" | "project" | "employee" | "model"
	Format          string `json:"format,omitempty"`   // "both" | "csv" | "markdown"
	HourlyRateCents *int64 `json:"hourly_rate_cents,omitempty"`
}

// ExportStatementResult contains Excel-friendly UTF-8 BOM CSV and/or plain-Chinese Markdown digest.
type ExportStatementResult struct {
	PeriodMonth      string          `json:"period_month"`
	GroupBy          string          `json:"group_by"`
	Format           string          `json:"format"`
	Currency         string          `json:"currency"`
	CSVFilename      string          `json:"csv_filename,omitempty"`
	CSVContent       string          `json:"csv_content,omitempty"`
	MarkdownFilename string          `json:"markdown_filename,omitempty"`
	MarkdownContent  string          `json:"markdown_content,omitempty"`
	Summary          SummaryResult   `json:"summary"`
	Breakdown        BreakdownResult `json:"breakdown"`
	Alerts           AlertsResult    `json:"alerts"`
}

// PrepareUsageEvent validates and normalizes a RecordUsageRequest into a pure-integer UsageEvent.
func PrepareUsageEvent(req RecordUsageRequest, settings LedgerSettings, catalog map[string]PricingRule, now func() time.Time) (UsageEvent, error) {
	settings = settings.normalized()
	if req.InputTokens < 0 || req.OutputTokens < 0 || req.CachedTokens < 0 {
		return UsageEvent{}, errors.New("token counts must be >= 0")
	}
	if req.SavedMinutes < 0 {
		return UsageEvent{}, errors.New("saved_minutes must be >= 0")
	}
	model := NormalizeModelName(req.Model)
	if strings.TrimSpace(req.Model) == "" {
		return UsageEvent{}, errors.New("model is required")
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status == "" {
		status = "completed"
	}
	if status != "completed" && status != "failed" {
		return UsageEvent{}, fmt.Errorf("invalid status %q: expected completed or failed", req.Status)
	}
	occurredAt, err := ParseOccurredAt(req.OccurredAt, now)
	if err != nil {
		return UsageEvent{}, err
	}
	currency := normalizeCurrency(req.Currency)
	if strings.TrimSpace(req.Currency) == "" {
		currency = settings.DefaultCurrency
	}

	var costMicro int64
	var pricingSource string
	switch {
	case req.CostMicroUnits != nil:
		if *req.CostMicroUnits < 0 {
			return UsageEvent{}, errors.New("cost_micro_units must be >= 0")
		}
		costMicro = *req.CostMicroUnits
		pricingSource = "explicit"
	case req.CostCents != nil:
		if *req.CostCents < 0 {
			return UsageEvent{}, errors.New("cost_cents must be >= 0")
		}
		m, convErr := CentsToMicro(*req.CostCents)
		if convErr != nil {
			return UsageEvent{}, convErr
		}
		costMicro = m
		pricingSource = "explicit"
	case req.Cost.Set:
		if req.Cost.Micro < 0 {
			return UsageEvent{}, errors.New("cost must be >= 0")
		}
		costMicro = req.Cost.Micro
		pricingSource = "explicit"
	default:
		rule, src := LookupPricingRule(model, catalog)
		m, calcErr := CalculateTokenCostMicro(req.InputTokens, req.OutputTokens, req.CachedTokens, rule)
		if calcErr != nil {
			return UsageEvent{}, calcErr
		}
		costMicro = m
		pricingSource = src
	}

	// Failed tasks still incur token cost, but do not claim human labor time saved.
	savedMinutes := req.SavedMinutes
	if status == "failed" {
		savedMinutes = 0
	}

	dept := strings.TrimSpace(req.Department)
	if dept == "" {
		dept = defaultDepartment
	}
	emp := strings.TrimSpace(req.Employee)
	if emp == "" {
		emp = defaultEmployee
	}
	proj := strings.TrimSpace(req.Project)
	if proj == "" {
		proj = defaultProject
	}
	plugSlug := strings.TrimSpace(req.PluginSlug)
	if plugSlug == "" {
		plugSlug = defaultPluginSlug
	}
	taskType := strings.TrimSpace(req.TaskType)
	if taskType == "" {
		taskType = defaultTaskType
	}

	costCents := MicroToCents(costMicro)
	return UsageEvent{
		IdempotencyKey: strings.TrimSpace(req.IdempotencyKey),
		PeriodMonth:    occurredAt.UTC().Format("2006-01"),
		OccurredAt:     occurredAt.UTC(),
		Department:     dept,
		Employee:       emp,
		Project:        proj,
		PluginSlug:     plugSlug,
		Model:          model,
		TaskType:       taskType,
		Status:         status,
		InputTokens:    req.InputTokens,
		OutputTokens:   req.OutputTokens,
		CachedTokens:   req.CachedTokens,
		CostMicroUnits: costMicro,
		CostCents:      costCents,
		CostDisplay:    FormatMoneyMicro(costMicro, currency),
		Currency:       currency,
		PricingSource:  pricingSource,
		SavedMinutes:   savedMinutes,
		Note:           strings.TrimSpace(req.Note),
	}, nil
}

// PrepareBudgetPolicy validates and normalizes a SetBudgetRequest.
func PrepareBudgetPolicy(req SetBudgetRequest, settings LedgerSettings, now func() time.Time) (BudgetPolicy, error) {
	settings = settings.normalized()
	scopeType := strings.ToLower(strings.TrimSpace(req.ScopeType))
	switch scopeType {
	case "global", "department", "project", "employee":
	default:
		return BudgetPolicy{}, fmt.Errorf("invalid scope_type %q: expected global, department, project, or employee", req.ScopeType)
	}

	scopeValue := strings.TrimSpace(req.ScopeValue)
	if scopeType == "global" {
		scopeValue = "*"
	} else if scopeValue == "" {
		return BudgetPolicy{}, fmt.Errorf("scope_value is required for scope_type %q", scopeType)
	}

	periodMonth, err := ParseBudgetPeriodMonth(req.PeriodMonth)
	if err != nil {
		return BudgetPolicy{}, err
	}

	var hardCapCents int64
	if req.HardCapCents != nil {
		hardCapCents = *req.HardCapCents
	} else if req.HardCap.Set {
		hardCapCents = req.HardCap.Cents
	} else {
		return BudgetPolicy{}, errors.New("hard_cap_cents or hard_cap is required")
	}
	if hardCapCents <= 0 {
		return BudgetPolicy{}, errors.New("hard_cap_cents must be > 0")
	}
	hardCapMicro, err := CentsToMicro(hardCapCents)
	if err != nil {
		return BudgetPolicy{}, err
	}

	warnBps := settings.DefaultWarnBps
	if req.WarnBps != nil {
		if *req.WarnBps < 1 || *req.WarnBps > 10000 {
			return BudgetPolicy{}, errors.New("warn_bps must be between 1 and 10000")
		}
		warnBps = *req.WarnBps
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	currency := settings.DefaultCurrency
	if strings.TrimSpace(req.Currency) != "" {
		currency = normalizeCurrency(req.Currency)
	}

	ts := time.Now().UTC()
	if now != nil {
		ts = now().UTC()
	}

	id := fmt.Sprintf("%s:%s:%s", scopeType, scopeValue, periodMonth)
	return BudgetPolicy{
		ID:             id,
		ScopeType:      scopeType,
		ScopeValue:     scopeValue,
		PeriodMonth:    periodMonth,
		HardCapCents:   hardCapCents,
		HardCapMicro:   hardCapMicro,
		HardCapDisplay: FormatMoneyCents(hardCapCents, currency),
		WarnBps:        warnBps,
		WarnPct:        FormatBpsPercent(warnBps, true),
		Currency:       currency,
		Enabled:        enabled,
		Note:           strings.TrimSpace(req.Note),
		UpdatedAt:      ts,
	}, nil
}

// ComputeROI calculates pure-integer labor savings, net savings, and ROI basis points.
func ComputeROI(savedMinutes, costMicro, hourlyRateCents int64, currency string) ROIMetrics {
	if hourlyRateCents <= 0 {
		hourlyRateCents = defaultHourlyRateCents
	}
	if savedMinutes < 0 {
		savedMinutes = 0
	}

	// labor_saved_micro = round_half_away(saved_minutes * hourly_rate_cents * 10000 / 60)
	laborMicroBig := new(big.Int).Mul(big.NewInt(savedMinutes), big.NewInt(hourlyRateCents))
	laborMicroBig.Mul(laborMicroBig, big.NewInt(MicroUnitsPerCent))
	laborMicroBig.Add(laborMicroBig, big.NewInt(30))
	laborMicroBig.Quo(laborMicroBig, big.NewInt(60))
	laborMicro := laborMicroBig.Int64()

	// labor_saved_cents = round_half_away(saved_minutes * hourly_rate_cents / 60)
	laborCentsBig := new(big.Int).Mul(big.NewInt(savedMinutes), big.NewInt(hourlyRateCents))
	laborCentsBig.Add(laborCentsBig, big.NewInt(30))
	laborCentsBig.Quo(laborCentsBig, big.NewInt(60))
	laborCents := laborCentsBig.Int64()

	costCents := MicroToCents(costMicro)
	netMicro := laborMicro - costMicro
	netCents := laborCents - costCents

	roiBps, roiValid := CalcRatioBps(laborMicro, costMicro)
	netROIBps, _ := CalcRatioBps(netMicro, costMicro)

	return ROIMetrics{
		HourlyRateCents:            hourlyRateCents,
		HourlyRateDisplay:          FormatMoneyCents(hourlyRateCents, currency),
		SavedMinutes:               savedMinutes,
		SavedHoursDisplay:          FormatMinutesAsHours(savedMinutes),
		EstimatedLaborSavedMicro:   laborMicro,
		EstimatedLaborSavedCents:   laborCents,
		EstimatedLaborSavedDisplay: FormatMoneyCents(laborCents, currency),
		NetSavingsMicro:            netMicro,
		NetSavingsCents:            netCents,
		NetSavingsDisplay:          FormatMoneyCents(netCents, currency),
		ROIBps:                     roiBps,
		NetROIBps:                  netROIBps,
		ROIValid:                   roiValid,
		ROIMultipleDisplay:         FormatROIMultiple(roiBps, roiValid),
	}
}

// BuildSummary computes the monthly executive summary, daily series, ROI, and live alert indicators.
func BuildSummary(periodMonth string, events []UsageEvent, budgets []BudgetPolicy, settings LedgerSettings, hourlyOverride *int64) SummaryResult {
	settings = settings.normalized()
	hourlyRate := settings.HourlyRateCents
	if hourlyOverride != nil && *hourlyOverride > 0 {
		hourlyRate = *hourlyOverride
	}
	cur := settings.DefaultCurrency

	var totalTasks, completedTasks, failedTasks int64
	var inputTok, outputTok, cachedTok int64
	var totalMicro, failedMicro, savedMinutes int64

	dailyMap := make(map[string]*DailyPoint)
	for _, ev := range events {
		totalTasks++
		if ev.Status == "failed" {
			failedTasks++
			failedMicro += ev.CostMicroUnits
		} else {
			completedTasks++
			savedMinutes += ev.SavedMinutes
		}
		inputTok += ev.InputTokens
		outputTok += ev.OutputTokens
		cachedTok += ev.CachedTokens
		totalMicro += ev.CostMicroUnits

		day := ev.OccurredAt.UTC().Format("2006-01-02")
		dp, ok := dailyMap[day]
		if !ok {
			dp = &DailyPoint{Date: day}
			dailyMap[day] = dp
		}
		dp.TaskCount++
		dp.CostMicroUnits += ev.CostMicroUnits
		if ev.Status != "failed" {
			dp.SavedMinutes += ev.SavedMinutes
		}
	}

	daily := make([]DailyPoint, 0, len(dailyMap))
	for _, dp := range dailyMap {
		dp.CostCents = MicroToCents(dp.CostMicroUnits)
		dp.CostDisplay = FormatMoneyMicro(dp.CostMicroUnits, cur)
		daily = append(daily, *dp)
	}
	sort.Slice(daily, func(i, j int) bool { return daily[i].Date < daily[j].Date })

	totalCents := MicroToCents(totalMicro)
	failedCents := MicroToCents(failedMicro)
	var avgMicro int64
	if totalTasks > 0 {
		avgBig := new(big.Int).Add(big.NewInt(totalMicro), big.NewInt(totalTasks/2))
		avgBig.Quo(avgBig, big.NewInt(totalTasks))
		avgMicro = avgBig.Int64()
	}

	srBps, srValid := CalcRatioBps(completedTasks, totalTasks)
	roi := ComputeROI(savedMinutes, totalMicro, hourlyRate, cur)

	alerts := EvaluateAlerts(periodMonth, events, budgets, settings)
	var maxUtilBps int64
	var hasBudget bool
	for _, bs := range alerts.BudgetStatuses {
		if !hasBudget || bs.UtilizationBps > maxUtilBps {
			maxUtilBps = bs.UtilizationBps
			hasBudget = true
		}
	}
	// Prefer global budget utilization for top-level KPI if a global policy exists.
	for _, bs := range alerts.BudgetStatuses {
		if bs.ScopeType == "global" {
			maxUtilBps = bs.UtilizationBps
			hasBudget = true
			break
		}
	}

	return SummaryResult{
		PeriodMonth:           periodMonth,
		Currency:              cur,
		TotalTasks:            totalTasks,
		CompletedTasks:        completedTasks,
		FailedTasks:           failedTasks,
		SuccessRateBps:        srBps,
		SuccessRatePct:        FormatBpsPercent(srBps, srValid),
		InputTokens:           inputTok,
		OutputTokens:          outputTok,
		CachedTokens:          cachedTok,
		TotalTokens:           inputTok + outputTok + cachedTok,
		TotalCostMicro:        totalMicro,
		TotalCostCents:        totalCents,
		TotalCostDisplay:      FormatMoneyMicro(totalMicro, cur),
		FailedCostMicro:       failedMicro,
		FailedCostCents:       failedCents,
		FailedCostDisplay:     FormatMoneyMicro(failedMicro, cur),
		AvgCostPerTaskMicro:   avgMicro,
		AvgCostPerTaskDisplay: FormatMoneyMicro(avgMicro, cur),
		ROI:                   roi,
		HealthSignal:          alerts.HealthSignal,
		BudgetUtilizationBps:  maxUtilBps,
		BudgetUtilizationPct:  FormatBpsPercent(maxUtilBps, hasBudget),
		ActiveAlertCount:      alerts.TotalAlerts,
		SuggestThrottle:       alerts.SuggestThrottle,
		DailySeries:           daily,
	}
}

// NormalizeGroupBy canonicalizes a breakdown dimension name.
func NormalizeGroupBy(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "department", nil
	}
	switch s {
	case "department", "employee", "project", "model", "plugin", "plugin_slug", "task_type":
		if s == "plugin_slug" {
			return "plugin", nil
		}
		return s, nil
	default:
		return "", fmt.Errorf("invalid group_by %q: expected department, employee, project, model, plugin, or task_type", raw)
	}
}

// BuildBreakdown computes exact multi-dimensional cost, workload, ROI, and budget utilization attribution.
func BuildBreakdown(periodMonth, groupBy string, events []UsageEvent, budgets []BudgetPolicy, settings LedgerSettings, hourlyOverride *int64, limit int) BreakdownResult {
	settings = settings.normalized()
	hourlyRate := settings.HourlyRateCents
	if hourlyOverride != nil && *hourlyOverride > 0 {
		hourlyRate = *hourlyOverride
	}
	cur := settings.DefaultCurrency

	type agg struct {
		key          string
		tasks        int64
		completed    int64
		failed       int64
		inputTok     int64
		outputTok    int64
		cachedTok    int64
		costMicro    int64
		savedMinutes int64
	}
	groups := make(map[string]*agg)
	var grandMicro int64
	for _, ev := range events {
		var key string
		switch groupBy {
		case "employee":
			key = ev.Employee
		case "project":
			key = ev.Project
		case "model":
			key = ev.Model
		case "plugin":
			key = ev.PluginSlug
		case "task_type":
			key = ev.TaskType
		default:
			key = ev.Department
		}
		if strings.TrimSpace(key) == "" {
			key = "未分类"
		}
		g, ok := groups[key]
		if !ok {
			g = &agg{key: key}
			groups[key] = g
		}
		g.tasks++
		if ev.Status == "failed" {
			g.failed++
		} else {
			g.completed++
			g.savedMinutes += ev.SavedMinutes
		}
		g.inputTok += ev.InputTokens
		g.outputTok += ev.OutputTokens
		g.cachedTok += ev.CachedTokens
		g.costMicro += ev.CostMicroUnits
		grandMicro += ev.CostMicroUnits
	}

	// Match active budgets for department/project/employee scopes.
	activeBudgets := resolveEffectiveBudgets(periodMonth, budgets)
	budgetByScopeVal := make(map[string]BudgetPolicy)
	for _, b := range activeBudgets {
		if b.ScopeType == groupBy {
			budgetByScopeVal[b.ScopeValue] = b
		}
	}

	rows := make([]BreakdownRow, 0, len(groups))
	for _, g := range groups {
		costCents := MicroToCents(g.costMicro)
		srBps, srValid := CalcRatioBps(g.completed, g.tasks)
		shareBps, shareValid := CalcRatioBps(g.costMicro, grandMicro)
		row := BreakdownRow{
			Key:            g.key,
			TaskCount:      g.tasks,
			CompletedTasks: g.completed,
			FailedTasks:    g.failed,
			SuccessRateBps: srBps,
			SuccessRatePct: FormatBpsPercent(srBps, srValid),
			InputTokens:    g.inputTok,
			OutputTokens:   g.outputTok,
			CachedTokens:   g.cachedTok,
			TotalTokens:    g.inputTok + g.outputTok + g.cachedTok,
			CostMicroUnits: g.costMicro,
			CostCents:      costCents,
			CostDisplay:    FormatMoneyMicro(g.costMicro, cur),
			ShareBps:       shareBps,
			SharePct:       FormatBpsPercent(shareBps, shareValid),
			ROI:            ComputeROI(g.savedMinutes, g.costMicro, hourlyRate, cur),
		}
		if b, ok := budgetByScopeVal[g.key]; ok {
			uBps, uValid := CalcRatioBps(g.costMicro, b.HardCapMicro)
			row.BudgetHardCapCents = b.HardCapCents
			row.BudgetHardCapDisplay = FormatMoneyCents(b.HardCapCents, cur)
			row.BudgetUtilizationBps = uBps
			row.BudgetUtilizationPct = FormatBpsPercent(uBps, uValid)
			switch {
			case g.costMicro >= b.HardCapMicro:
				row.BudgetStatus = "exceeded"
			case uBps >= b.WarnBps:
				row.BudgetStatus = "warning"
			default:
				row.BudgetStatus = "ok"
			}
		}
		rows = append(rows, row)
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CostMicroUnits != rows[j].CostMicroUnits {
			return rows[i].CostMicroUnits > rows[j].CostMicroUnits
		}
		if rows[i].TaskCount != rows[j].TaskCount {
			return rows[i].TaskCount > rows[j].TaskCount
		}
		return rows[i].Key < rows[j].Key
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}

	return BreakdownResult{
		PeriodMonth:      periodMonth,
		GroupBy:          groupBy,
		Currency:         cur,
		TotalCostMicro:   grandMicro,
		TotalCostCents:   MicroToCents(grandMicro),
		TotalCostDisplay: FormatMoneyMicro(grandMicro, cur),
		RowCount:         len(rows),
		Rows:             rows,
	}
}

// resolveEffectiveBudgets picks enabled policies for periodMonth (month-specific overrides recurring "*").
func resolveEffectiveBudgets(periodMonth string, all []BudgetPolicy) []BudgetPolicy {
	type scopeKey struct {
		scopeType  string
		scopeValue string
	}
	chosen := make(map[scopeKey]BudgetPolicy)
	for _, b := range all {
		if !b.Enabled {
			continue
		}
		if b.PeriodMonth != periodMonth && b.PeriodMonth != "*" {
			continue
		}
		k := scopeKey{scopeType: b.ScopeType, scopeValue: b.ScopeValue}
		prev, exists := chosen[k]
		// Month-specific policy takes precedence over wildcard "*" policy.
		if !exists || (prev.PeriodMonth == "*" && b.PeriodMonth == periodMonth) {
			chosen[k] = b
		}
	}
	out := make([]BudgetPolicy, 0, len(chosen))
	for _, b := range chosen {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ScopeType != out[j].ScopeType {
			return scopeOrder(out[i].ScopeType) < scopeOrder(out[j].ScopeType)
		}
		return out[i].ScopeValue < out[j].ScopeValue
	})
	return out
}

func scopeOrder(st string) int {
	switch st {
	case "global":
		return 0
	case "department":
		return 1
	case "project":
		return 2
	default:
		return 3
	}
}

func scopeLabelZH(scopeType, scopeValue string) string {
	switch scopeType {
	case "global":
		return "全公司总预算"
	case "department":
		return "部门「" + scopeValue + "」"
	case "project":
		return "项目「" + scopeValue + "」"
	case "employee":
		return "员工「" + scopeValue + "」"
	default:
		return scopeValue
	}
}

// EvaluateAlerts checks all active budget policies and detects daily spend spikes.
func EvaluateAlerts(periodMonth string, events []UsageEvent, budgets []BudgetPolicy, settings LedgerSettings) AlertsResult {
	settings = settings.normalized()
	cur := settings.DefaultCurrency
	activeBudgets := resolveEffectiveBudgets(periodMonth, budgets)

	var totalMicro int64
	byDept := make(map[string]int64)
	byProj := make(map[string]int64)
	byEmp := make(map[string]int64)
	byDay := make(map[string]int64)
	dayTopDept := make(map[string]map[string]int64)

	for _, ev := range events {
		totalMicro += ev.CostMicroUnits
		byDept[ev.Department] += ev.CostMicroUnits
		byProj[ev.Project] += ev.CostMicroUnits
		byEmp[ev.Employee] += ev.CostMicroUnits
		day := ev.OccurredAt.UTC().Format("2006-01-02")
		byDay[day] += ev.CostMicroUnits
		if dayTopDept[day] == nil {
			dayTopDept[day] = make(map[string]int64)
		}
		dayTopDept[day][ev.Department] += ev.CostMicroUnits
	}

	statuses := make([]BudgetStatus, 0, len(activeBudgets))
	alerts := make([]LedgerAlert, 0)
	var exceededCount, warningCount, spikeCount int
	var suggestThrottle bool

	for _, b := range activeBudgets {
		var spentMicro int64
		switch b.ScopeType {
		case "global":
			spentMicro = totalMicro
		case "department":
			spentMicro = byDept[b.ScopeValue]
		case "project":
			spentMicro = byProj[b.ScopeValue]
		case "employee":
			spentMicro = byEmp[b.ScopeValue]
		}
		spentCents := MicroToCents(spentMicro)
		remainingCents := b.HardCapCents - spentCents
		uBps, uValid := CalcRatioBps(spentMicro, b.HardCapMicro)
		uPct := FormatBpsPercent(uBps, uValid)

		status := "ok"
		throttle := false
		if spentMicro >= b.HardCapMicro {
			status = "exceeded"
			throttle = true
			suggestThrottle = true
			exceededCount++
			label := scopeLabelZH(b.ScopeType, b.ScopeValue)
			alerts = append(alerts, LedgerAlert{
				AlertType:        "exceeded",
				Severity:         "critical",
				ScopeType:        b.ScopeType,
				ScopeValue:       b.ScopeValue,
				PeriodMonth:      periodMonth,
				Title:            fmt.Sprintf("%s已超月度硬上限（%s）", label, uPct),
				Message:          fmt.Sprintf("%s 本月累计花费 %s，已超过硬上限 %s。", label, FormatMoneyCents(spentCents, cur), FormatMoneyCents(b.HardCapCents, cur)),
				Recommendation:   "建议立即开启模型降级/限流保护，或由负责人审批临时追加预算。",
				SpentCents:       spentCents,
				SpentDisplay:     FormatMoneyCents(spentCents, cur),
				ThresholdCents:   b.HardCapCents,
				ThresholdDisplay: FormatMoneyCents(b.HardCapCents, cur),
				UtilizationBps:   uBps,
				UtilizationPct:   uPct,
				SuggestThrottle:  true,
			})
		} else if uBps >= b.WarnBps {
			status = "warning"
			warningCount++
			label := scopeLabelZH(b.ScopeType, b.ScopeValue)
			alerts = append(alerts, LedgerAlert{
				AlertType:        "warning",
				Severity:         "high",
				ScopeType:        b.ScopeType,
				ScopeValue:       b.ScopeValue,
				PeriodMonth:      periodMonth,
				Title:            fmt.Sprintf("%s触及预算预警线（%s）", label, uPct),
				Message:          fmt.Sprintf("%s 本月已花费 %s，达到月度上限 %s 的 %s（预警线 %s）。", label, FormatMoneyCents(spentCents, cur), FormatMoneyCents(b.HardCapCents, cur), uPct, FormatBpsPercent(b.WarnBps, true)),
				Recommendation:   "建议检查高耗模型调用占比，优先将常规任务切换至高性价比模型。",
				SpentCents:       spentCents,
				SpentDisplay:     FormatMoneyCents(spentCents, cur),
				ThresholdCents:   b.HardCapCents,
				ThresholdDisplay: FormatMoneyCents(b.HardCapCents, cur),
				UtilizationBps:   uBps,
				UtilizationPct:   uPct,
				SuggestThrottle:  false,
			})
		}

		statuses = append(statuses, BudgetStatus{
			BudgetID:         b.ID,
			ScopeType:        b.ScopeType,
			ScopeValue:       b.ScopeValue,
			PeriodMonth:      periodMonth,
			SpentMicroUnits:  spentMicro,
			SpentCents:       spentCents,
			SpentDisplay:     FormatMoneyCents(spentCents, cur),
			HardCapCents:     b.HardCapCents,
			HardCapDisplay:   FormatMoneyCents(b.HardCapCents, cur),
			RemainingCents:   remainingCents,
			RemainingDisplay: FormatMoneyCents(remainingCents, cur),
			WarnBps:          b.WarnBps,
			WarnPct:          FormatBpsPercent(b.WarnBps, true),
			UtilizationBps:   uBps,
			UtilizationPct:   uPct,
			Status:           status,
			SuggestThrottle:  throttle,
		})
	}

	// Spike anomaly detection: compare each active day against the mean of all other active days in the month.
	if len(byDay) >= 2 {
		days := make([]string, 0, len(byDay))
		var sumAllDays int64
		for d, m := range byDay {
			days = append(days, d)
			sumAllDays += m
		}
		sort.Strings(days)
		minSpikeMicro := settings.SpikeMinCents * MicroUnitsPerCent
		otherCount := int64(len(days) - 1)

		for _, d := range days {
			dayMicro := byDay[d]
			if dayMicro < minSpikeMicro {
				continue
			}
			otherSum := sumAllDays - dayMicro
			if otherSum <= 0 {
				continue
			}
			baselineMicro := otherSum / otherCount
			if baselineMicro <= 0 {
				continue
			}
			// Compare exact big.Int: dayMicro * 10000 >= baselineMicro * spikeMultiplierBps
			lhs := new(big.Int).Mul(big.NewInt(dayMicro), big.NewInt(10000))
			rhs := new(big.Int).Mul(big.NewInt(baselineMicro), big.NewInt(settings.SpikeMultiplierBps))
			if lhs.Cmp(rhs) < 0 {
				continue
			}
			ratioBps, _ := CalcRatioBps(dayMicro, baselineMicro)
			spikeThrottle := ratioBps >= 40000 // >= 4.00x daily baseline recommends circuit-breaker throttle
			if spikeThrottle {
				suggestThrottle = true
			}
			topDept := ""
			var topDeptMicro int64
			for dept, dm := range dayTopDept[d] {
				if dm > topDeptMicro || (dm == topDeptMicro && dept < topDept) {
					topDept = dept
					topDeptMicro = dm
				}
			}
			dayCents := MicroToCents(dayMicro)
			baseCents := MicroToCents(baselineMicro)
			spikeCount++
			sev := "high"
			if spikeThrottle {
				sev = "critical"
			}
			alerts = append(alerts, LedgerAlert{
				AlertType:        "spike_anomaly",
				Severity:         sev,
				ScopeType:        "global",
				ScopeValue:       topDept,
				PeriodMonth:      periodMonth,
				Date:             d,
				Title:            fmt.Sprintf("%s 单日花费异常突增（%s 基准均值）", d, FormatROIMultiple(ratioBps, true)),
				Message:          fmt.Sprintf("%s 单日花费 %s，达到同月其余活跃日均值 %s 的 %s，主要来源部门为「%s」。", d, FormatMoneyCents(dayCents, cur), FormatMoneyCents(baseCents, cur), FormatROIMultiple(ratioBps, true), topDept),
				Recommendation:   "请核查当日是否存在循环重试、批量脚本误触或异常长上下文调用。",
				SpentCents:       dayCents,
				SpentDisplay:     FormatMoneyCents(dayCents, cur),
				ThresholdCents:   baseCents,
				ThresholdDisplay: FormatMoneyCents(baseCents, cur),
				UtilizationBps:   ratioBps,
				UtilizationPct:   FormatROIMultiple(ratioBps, true),
				SuggestThrottle:  spikeThrottle,
			})
		}
	}

	sort.Slice(alerts, func(i, j int) bool {
		si := severityRank(alerts[i].Severity)
		sj := severityRank(alerts[j].Severity)
		if si != sj {
			return si < sj
		}
		return alerts[i].UtilizationBps > alerts[j].UtilizationBps
	})

	signal := "green"
	if exceededCount > 0 || suggestThrottle {
		signal = "red"
	} else if warningCount > 0 || spikeCount > 0 {
		signal = "yellow"
	}

	return AlertsResult{
		PeriodMonth:     periodMonth,
		Currency:        cur,
		HealthSignal:    signal,
		SuggestThrottle: suggestThrottle,
		TotalAlerts:     len(alerts),
		ExceededCount:   exceededCount,
		WarningCount:    warningCount,
		SpikeCount:      spikeCount,
		Alerts:          alerts,
		BudgetStatuses:  statuses,
	}
}

func severityRank(s string) int {
	if s == "critical" {
		return 0
	}
	return 1
}

// BuildExportStatement generates Excel-friendly UTF-8 BOM CSV and/or plain-Chinese Markdown executive digest.
func BuildExportStatement(periodMonth, groupBy, format string, events []UsageEvent, budgets []BudgetPolicy, settings LedgerSettings, hourlyOverride *int64) (ExportStatementResult, error) {
	normGroup, err := NormalizeGroupBy(groupBy)
	if err != nil {
		return ExportStatementResult{}, err
	}
	fmtMode := strings.ToLower(strings.TrimSpace(format))
	if fmtMode == "" {
		fmtMode = "both"
	}
	if fmtMode != "csv" && fmtMode != "markdown" && fmtMode != "both" {
		return ExportStatementResult{}, fmt.Errorf("invalid format %q: expected csv, markdown, or both", format)
	}

	summary := BuildSummary(periodMonth, events, budgets, settings, hourlyOverride)
	breakdown := BuildBreakdown(periodMonth, normGroup, events, budgets, settings, hourlyOverride, 0)
	alerts := EvaluateAlerts(periodMonth, events, budgets, settings)

	res := ExportStatementResult{
		PeriodMonth: periodMonth,
		GroupBy:     normGroup,
		Format:      fmtMode,
		Currency:    summary.Currency,
		Summary:     summary,
		Breakdown:   breakdown,
		Alerts:      alerts,
	}

	if fmtMode == "csv" || fmtMode == "both" {
		res.CSVFilename = fmt.Sprintf("ai-cost-allocation-%s-%s.csv", periodMonth, normGroup)
		res.CSVContent = renderAllocationCSV(periodMonth, breakdown, summary)
	}
	if fmtMode == "markdown" || fmtMode == "both" {
		res.MarkdownFilename = fmt.Sprintf("ai-cost-digest-%s-%s.md", periodMonth, normGroup)
		res.MarkdownContent = renderExecutiveMarkdown(periodMonth, normGroup, summary, breakdown, alerts)
	}
	return res, nil
}

func sanitizeCSVCell(s string) string {
	if s == "" {
		return ""
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	default:
		return s
	}
}

func renderAllocationCSV(periodMonth string, bd BreakdownResult, sum SummaryResult) string {
	var buf bytes.Buffer
	buf.WriteString(utf8BOM)
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{
		"账期",
		"分摊维度",
		"分摊对象",
		"任务总数",
		"完成任务数",
		"失败任务数",
		"输入Token",
		"输出Token",
		"缓存Token",
		"AI总花费(" + bd.Currency + ")",
		"花费占比",
		"节省工时(小时)",
		"折算人工节省(" + bd.Currency + ")",
		"净节省(" + bd.Currency + ")",
		"回本倍数",
		"预算上限(" + bd.Currency + ")",
		"预算水位",
	})
	dimLabel := groupByLabelZH(bd.GroupBy)
	for _, r := range bd.Rows {
		capStr := ""
		utilStr := ""
		if r.BudgetHardCapCents > 0 {
			capStr = FormatDecimalCents(r.BudgetHardCapCents)
			utilStr = r.BudgetUtilizationPct
		}
		_ = w.Write([]string{
			periodMonth,
			dimLabel,
			sanitizeCSVCell(r.Key),
			strconv.FormatInt(r.TaskCount, 10),
			strconv.FormatInt(r.CompletedTasks, 10),
			strconv.FormatInt(r.FailedTasks, 10),
			strconv.FormatInt(r.InputTokens, 10),
			strconv.FormatInt(r.OutputTokens, 10),
			strconv.FormatInt(r.CachedTokens, 10),
			FormatDecimalMicro(r.CostMicroUnits),
			r.SharePct,
			r.ROI.SavedHoursDisplay,
			FormatDecimalCents(r.ROI.EstimatedLaborSavedCents),
			FormatDecimalCents(r.ROI.NetSavingsCents),
			r.ROI.ROIMultipleDisplay,
			capStr,
			utilStr,
		})
	}
	_ = w.Write([]string{
		periodMonth,
		dimLabel,
		"合计",
		strconv.FormatInt(sum.TotalTasks, 10),
		strconv.FormatInt(sum.CompletedTasks, 10),
		strconv.FormatInt(sum.FailedTasks, 10),
		strconv.FormatInt(sum.InputTokens, 10),
		strconv.FormatInt(sum.OutputTokens, 10),
		strconv.FormatInt(sum.CachedTokens, 10),
		FormatDecimalMicro(sum.TotalCostMicro),
		"100.00%",
		sum.ROI.SavedHoursDisplay,
		FormatDecimalCents(sum.ROI.EstimatedLaborSavedCents),
		FormatDecimalCents(sum.ROI.NetSavingsCents),
		sum.ROI.ROIMultipleDisplay,
		"",
		sum.BudgetUtilizationPct,
	})
	w.Flush()
	return buf.String()
}

func groupByLabelZH(g string) string {
	switch g {
	case "employee":
		return "员工"
	case "project":
		return "项目"
	case "model":
		return "模型"
	case "plugin":
		return "插件工具"
	case "task_type":
		return "任务类型"
	default:
		return "部门"
	}
}

func renderExecutiveMarkdown(periodMonth, groupBy string, sum SummaryResult, bd BreakdownResult, alerts AlertsResult) string {
	var b strings.Builder
	dim := groupByLabelZH(groupBy)
	fmt.Fprintf(&b, "# AI 工作量与花费分摊月报（%s · 按%s）\n\n", periodMonth, dim)

	statusText := "绿灯 · 预算与花费平稳"
	if alerts.HealthSignal == "red" {
		statusText = "红灯 · 存在超限或高危突增，建议限流"
	} else if alerts.HealthSignal == "yellow" {
		statusText = "黄灯 · 已触及预算预警线或发现花费波动"
	}
	fmt.Fprintf(&b, "- **经营状态**：%s\n", statusText)
	fmt.Fprintf(&b, "- **本月 AI 总花费**：%s（共 %d 笔任务，完成 %d 笔 / 失败 %d 笔，成功率 %s）\n",
		sum.TotalCostDisplay, sum.TotalTasks, sum.CompletedTasks, sum.FailedTasks, sum.SuccessRatePct)
	fmt.Fprintf(&b, "- **折算节省人工**：%s 小时（按时薪 %s 折算人工价值 %s，扣除 AI 花费后净节省 %s，回本倍数 **%s**）\n",
		sum.ROI.SavedHoursDisplay, sum.ROI.HourlyRateDisplay, sum.ROI.EstimatedLaborSavedDisplay, sum.ROI.NetSavingsDisplay, sum.ROI.ROIMultipleDisplay)
	if alerts.SuggestThrottle {
		b.WriteString("- **限流熔断建议**：**建议立即限流或切换高性价比模型**（存在预算超限或日花费剧烈突增）\n")
	}
	b.WriteString("\n")

	fmt.Fprintf(&b, "## 按%s成本分摊明细\n\n", dim)
	if len(bd.Rows) == 0 {
		b.WriteString("本期暂无 AI 用量记录。\n\n")
	} else {
		fmt.Fprintf(&b, "| %s | AI 花费 | 占比 | 完成/总任务 | 节省工时(h) | 折算人工价值 | 回本倍数 | 预算水位 |\n", dim)
		b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
		for _, r := range bd.Rows {
			util := "-"
			if r.BudgetUtilizationPct != "" {
				util = r.BudgetUtilizationPct
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %d/%d | %s | %s | %s | %s |\n",
				escapeMarkdownCell(r.Key), r.CostDisplay, r.SharePct, r.CompletedTasks, r.TaskCount,
				r.ROI.SavedHoursDisplay, r.ROI.EstimatedLaborSavedDisplay, r.ROI.ROIMultipleDisplay, util)
		}
		b.WriteString("\n")
	}

	b.WriteString("## 预算红线与异常预警\n\n")
	if len(alerts.Alerts) == 0 {
		b.WriteString("本期无超预算或异常突增告警。\n")
	} else {
		for _, a := range alerts.Alerts {
			tag := "预警"
			if a.Severity == "critical" {
				tag = "红灯"
			}
			fmt.Fprintf(&b, "- **[%s] %s**：%s %s\n", tag, a.Title, a.Message, a.Recommendation)
		}
	}
	return b.String()
}

func escapeMarkdownCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}
