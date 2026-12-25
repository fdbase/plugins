package main

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	PeriodMonthly   = "monthly"
	PeriodQuarterly = "quarterly"

	VerdictSteady  = "steady"
	VerdictCaution = "caution"
	VerdictDanger  = "danger"

	VerdictLabelSteady  = "稳健可干"
	VerdictLabelCaution = "谨慎微调"
	VerdictLabelDanger  = "现金流或亏损预警"

	defaultCurrency           = "CNY"
	defaultHealthyMarginBps   = 1200
	defaultCautionMarginBps   = 500
	defaultMinCashBufferWeeks = 4
	defaultMaxSnapshots       = 300
	defaultARDays             = 30
	defaultAPDays             = 30
	defaultVolumeUnits        = 1000
)

// SandboxThresholds holds workspace-configurable verdict guardrails in integer basis points and weeks.
type SandboxThresholds struct {
	DefaultCurrency    string `json:"default_currency"`
	HealthyMarginBps   int64  `json:"healthy_margin_bps"`
	CautionMarginBps   int64  `json:"caution_margin_bps"`
	MinCashBufferWeeks int    `json:"min_cash_buffer_weeks"`
	MaxSnapshots       int    `json:"max_snapshots"`
}

func defaultSandboxThresholds() SandboxThresholds {
	return SandboxThresholds{
		DefaultCurrency:    defaultCurrency,
		HealthyMarginBps:   defaultHealthyMarginBps,
		CautionMarginBps:   defaultCautionMarginBps,
		MinCashBufferWeeks: defaultMinCashBufferWeeks,
		MaxSnapshots:       defaultMaxSnapshots,
	}
}

func (t SandboxThresholds) normalized() SandboxThresholds {
	out := t
	out.DefaultCurrency = normalizeCurrency(out.DefaultCurrency)
	if out.HealthyMarginBps <= 0 || out.HealthyMarginBps > bpsBase {
		out.HealthyMarginBps = defaultHealthyMarginBps
	}
	if out.CautionMarginBps < 0 || out.CautionMarginBps > out.HealthyMarginBps {
		out.CautionMarginBps = minInt64(defaultCautionMarginBps, out.HealthyMarginBps)
	}
	if out.MinCashBufferWeeks < 1 || out.MinCashBufferWeeks > 26 {
		out.MinCashBufferWeeks = defaultMinCashBufferWeeks
	}
	if out.MaxSnapshots < 20 || out.MaxSnapshots > 5000 {
		out.MaxSnapshots = defaultMaxSnapshots
	}
	return out
}

// ThresholdPatch supports partial updates via REST /config.
type ThresholdPatch struct {
	DefaultCurrency    *string `json:"default_currency,omitempty"`
	HealthyMarginBps   *int64  `json:"healthy_margin_bps,omitempty"`
	CautionMarginBps   *int64  `json:"caution_margin_bps,omitempty"`
	MinCashBufferWeeks *int    `json:"min_cash_buffer_weeks,omitempty"`
	MaxSnapshots       *int    `json:"max_snapshots,omitempty"`
}

func applyThresholdPatch(cur SandboxThresholds, patch ThresholdPatch) (SandboxThresholds, error) {
	next := cur.normalized()
	if patch.DefaultCurrency != nil {
		next.DefaultCurrency = normalizeCurrency(*patch.DefaultCurrency)
	}
	if patch.HealthyMarginBps != nil {
		if *patch.HealthyMarginBps < 0 || *patch.HealthyMarginBps > bpsBase {
			return SandboxThresholds{}, errors.New("healthy_margin_bps must be between 0 and 10000")
		}
		next.HealthyMarginBps = *patch.HealthyMarginBps
	}
	if patch.CautionMarginBps != nil {
		if *patch.CautionMarginBps < 0 || *patch.CautionMarginBps > bpsBase {
			return SandboxThresholds{}, errors.New("caution_margin_bps must be between 0 and 10000")
		}
		next.CautionMarginBps = *patch.CautionMarginBps
	}
	if next.CautionMarginBps > next.HealthyMarginBps {
		return SandboxThresholds{}, errors.New("caution_margin_bps cannot exceed healthy_margin_bps")
	}
	if patch.MinCashBufferWeeks != nil {
		if *patch.MinCashBufferWeeks < 1 || *patch.MinCashBufferWeeks > 26 {
			return SandboxThresholds{}, errors.New("min_cash_buffer_weeks must be between 1 and 26")
		}
		next.MinCashBufferWeeks = *patch.MinCashBufferWeeks
	}
	if patch.MaxSnapshots != nil {
		if *patch.MaxSnapshots < 20 || *patch.MaxSnapshots > 5000 {
			return SandboxThresholds{}, errors.New("max_snapshots must be between 20 and 5000")
		}
		next.MaxSnapshots = *patch.MaxSnapshots
	}
	return next, nil
}

// BaselineInput accepts exact integer cents (*_cents) or exact decimal major-unit aliases (FlexCents).
type BaselineInput struct {
	ID                  string    `json:"id,omitempty"`
	Name                string    `json:"name"`
	CompanyName         string    `json:"company_name,omitempty"`
	Currency            string    `json:"currency,omitempty"`
	PeriodType          string    `json:"period_type,omitempty"` // "monthly" | "quarterly"
	VolumeUnits         *int64    `json:"volume_units,omitempty"`
	RevenueCents        *int64    `json:"revenue_cents,omitempty"`
	Revenue             FlexCents `json:"revenue,omitempty"`
	UnitCostCents       *int64    `json:"unit_cost_cents,omitempty"`
	UnitCost            FlexCents `json:"unit_cost,omitempty"`
	FreightCostCents    *int64    `json:"freight_cost_cents,omitempty"`
	FreightCost         FlexCents `json:"freight_cost,omitempty"`
	ReturnsRebatesCents *int64    `json:"returns_rebates_cents,omitempty"`
	ReturnsRebates      FlexCents `json:"returns_rebates,omitempty"`
	FixedOverheadCents  *int64    `json:"fixed_overhead_cents,omitempty"`
	FixedOverhead       FlexCents `json:"fixed_overhead,omitempty"`
	FXExposureCents     *int64    `json:"fx_exposure_cents,omitempty"`
	FXExposure          FlexCents `json:"fx_exposure,omitempty"`
	ARDays              *int      `json:"ar_days,omitempty"`
	APDays              *int      `json:"ap_days,omitempty"`
	StartingCashCents   *int64    `json:"starting_cash_cents,omitempty"`
	StartingCash        FlexCents `json:"starting_cash,omitempty"`
	CreditLimitCents    *int64    `json:"credit_limit_cents,omitempty"`
	CreditLimit         FlexCents `json:"credit_limit,omitempty"`
	Notes               string    `json:"notes,omitempty"`
}

// BaselineModel is a normalized, validated operating baseline with pure int64 money amounts.
type BaselineModel struct {
	ID                  string    `json:"id"`
	Name                string    `json:"name"`
	CompanyName         string    `json:"company_name"`
	Currency            string    `json:"currency"`
	PeriodType          string    `json:"period_type"`
	VolumeUnits         int64     `json:"volume_units"`
	RevenueCents        int64     `json:"revenue_cents"`
	UnitCostCents       int64     `json:"unit_cost_cents"`
	FreightCostCents    int64     `json:"freight_cost_cents"`
	ReturnsRebatesCents int64     `json:"returns_rebates_cents"`
	FixedOverheadCents  int64     `json:"fixed_overhead_cents"`
	FXExposureCents     int64     `json:"fx_exposure_cents"`
	ARDays              int       `json:"ar_days"`
	APDays              int       `json:"ap_days"`
	StartingCashCents   int64     `json:"starting_cash_cents"`
	CreditLimitCents    int64     `json:"credit_limit_cents"`
	Notes               string    `json:"notes,omitempty"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// ParseBaseline validates and converts a BaselineInput into a pure integer-cent BaselineModel.
func ParseBaseline(in BaselineInput, fallbackCurrency string, now time.Time) (BaselineModel, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = "默认经营基线"
	}
	company := strings.TrimSpace(in.CompanyName)
	if company == "" {
		company = "本公司"
	}
	cur := strings.TrimSpace(in.Currency)
	if cur == "" {
		cur = fallbackCurrency
	}
	cur = normalizeCurrency(cur)

	periodType := normalizePeriodType(in.PeriodType)

	revenue := resolveCents(in.RevenueCents, in.Revenue)
	unitCost := resolveCents(in.UnitCostCents, in.UnitCost)
	freight := resolveCents(in.FreightCostCents, in.FreightCost)
	returns := resolveCents(in.ReturnsRebatesCents, in.ReturnsRebates)
	fixed := resolveCents(in.FixedOverheadCents, in.FixedOverhead)
	fxExp := resolveCents(in.FXExposureCents, in.FXExposure)
	startCash := resolveCents(in.StartingCashCents, in.StartingCash)
	creditLimit := resolveCents(in.CreditLimitCents, in.CreditLimit)

	if revenue < 0 {
		return BaselineModel{}, errors.New("营收金额不能为负数")
	}
	if unitCost < 0 || freight < 0 || returns < 0 || fixed < 0 || fxExp < 0 || creditLimit < 0 {
		return BaselineModel{}, errors.New("成本、运费、退货返点、固定开销、外币敞口与授信额度不能为负数")
	}
	if returns > revenue && revenue > 0 {
		return BaselineModel{}, errors.New("退货返点金额不能高于基线营收")
	}

	var vol int64 = defaultVolumeUnits
	if in.VolumeUnits != nil {
		if *in.VolumeUnits < 0 {
			return BaselineModel{}, errors.New("基线销量不能为负数")
		}
		vol = *in.VolumeUnits
	} else if revenue == 0 {
		vol = 0
	}

	arDays := defaultARDays
	if in.ARDays != nil {
		if *in.ARDays < 0 || *in.ARDays > 365 {
			return BaselineModel{}, errors.New("应收账期天数需在 0 到 365 天之间")
		}
		arDays = *in.ARDays
	}
	apDays := defaultAPDays
	if in.APDays != nil {
		if *in.APDays < 0 || *in.APDays > 365 {
			return BaselineModel{}, errors.New("应付账期天数需在 0 到 365 天之间")
		}
		apDays = *in.APDays
	}

	if now.IsZero() {
		now = time.Now().UTC()
	}

	return BaselineModel{
		ID:                  strings.TrimSpace(in.ID),
		Name:                name,
		CompanyName:         company,
		Currency:            cur,
		PeriodType:          periodType,
		VolumeUnits:         vol,
		RevenueCents:        revenue,
		UnitCostCents:       unitCost,
		FreightCostCents:    freight,
		ReturnsRebatesCents: returns,
		FixedOverheadCents:  fixed,
		FXExposureCents:     fxExp,
		ARDays:              arDays,
		APDays:              apDays,
		StartingCashCents:   startCash,
		CreditLimitCents:    creditLimit,
		Notes:               strings.TrimSpace(in.Notes),
		CreatedAt:           now.UTC(),
		UpdatedAt:           now.UTC(),
	}, nil
}

func normalizePeriodType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "quarterly", "quarter", "q", "季度":
		return PeriodQuarterly
	default:
		return PeriodMonthly
	}
}

func periodDaysFor(periodType string) int64 {
	if periodType == PeriodQuarterly {
		return 90
	}
	return 30
}

func periodLabelZh(periodType string) string {
	if periodType == PeriodQuarterly {
		return "单季"
	}
	return "单月"
}

// ShockParamsInput accepts wire/HTTP shock inputs with either *_cents or FlexCents aliases.
type ShockParamsInput struct {
	PriceChangeBps        int64     `json:"price_change_bps"`
	VolumeChangeBps       int64     `json:"volume_change_bps"`
	MaterialCostShockBps  int64     `json:"material_cost_shock_bps"`
	FreightSurgeBps       int64     `json:"freight_surge_bps"`
	FXSwingBps            int64     `json:"fx_swing_bps"`
	FixedCostDeltaCents   *int64    `json:"fixed_cost_delta_cents,omitempty"`
	FixedCostDelta        FlexCents `json:"fixed_cost_delta,omitempty"`
	PaymentTermsShiftDays int       `json:"payment_terms_shift_days"`
	APTermsShiftDays      int       `json:"ap_terms_shift_days,omitempty"`
	InventoryBurstCents   *int64    `json:"inventory_burst_cents,omitempty"`
	InventoryBurst        FlexCents `json:"inventory_burst,omitempty"`
	InventoryBurstWeek    int       `json:"inventory_burst_week,omitempty"`
}

// ShockParams is the normalized pure-integer what-if parameter set.
type ShockParams struct {
	PriceChangeBps        int64 `json:"price_change_bps"`
	VolumeChangeBps       int64 `json:"volume_change_bps"`
	MaterialCostShockBps  int64 `json:"material_cost_shock_bps"`
	FreightSurgeBps       int64 `json:"freight_surge_bps"`
	FXSwingBps            int64 `json:"fx_swing_bps"`
	FixedCostDeltaCents   int64 `json:"fixed_cost_delta_cents"`
	PaymentTermsShiftDays int   `json:"payment_terms_shift_days"`
	APTermsShiftDays      int   `json:"ap_terms_shift_days"`
	InventoryBurstCents   int64 `json:"inventory_burst_cents"`
	InventoryBurstWeek    int   `json:"inventory_burst_week"`
}

// Normalize validates and converts ShockParamsInput into ShockParams.
func (in ShockParamsInput) Normalize() (ShockParams, error) {
	fixedDelta := resolveCents(in.FixedCostDeltaCents, in.FixedCostDelta)
	invBurst := resolveCents(in.InventoryBurstCents, in.InventoryBurst)
	if invBurst < 0 {
		return ShockParams{}, errors.New("集中备货支出不能为负数")
	}
	burstWeek := in.InventoryBurstWeek
	if burstWeek == 0 {
		burstWeek = 1
	}
	if burstWeek < 1 || burstWeek > 12 {
		return ShockParams{}, errors.New("备货支出发生周次需在 1 到 12 周之间")
	}
	return ShockParams{
		PriceChangeBps:        clampInt64(in.PriceChangeBps, -bpsBase, 100000),
		VolumeChangeBps:       clampInt64(in.VolumeChangeBps, -bpsBase, 100000),
		MaterialCostShockBps:  clampInt64(in.MaterialCostShockBps, -bpsBase, 100000),
		FreightSurgeBps:       clampInt64(in.FreightSurgeBps, -bpsBase, 100000),
		FXSwingBps:            clampInt64(in.FXSwingBps, -50000, 50000),
		FixedCostDeltaCents:   fixedDelta,
		PaymentTermsShiftDays: clampInt(in.PaymentTermsShiftDays, -365, 365),
		APTermsShiftDays:      clampInt(in.APTermsShiftDays, -365, 365),
		InventoryBurstCents:   invBurst,
		InventoryBurstWeek:    burstWeek,
	}, nil
}

// BreakEvenAnalysis reports exact integer-cent break-even revenue and unit volume.
type BreakEvenAnalysis struct {
	Reachable            bool   `json:"reachable"`
	RevenueCents         int64  `json:"revenue_cents"`
	RevenueDisplay       string `json:"revenue_display"`
	VolumeUnits          int64  `json:"volume_units"`
	DeltaVsBaselineCents int64  `json:"delta_vs_baseline_cents"`
	SafetyMarginBps      int64  `json:"safety_margin_bps"`
	SafetyMarginPct      string `json:"safety_margin_pct"`
	Note                 string `json:"note"`
}

// WeeklyCashPoint represents one week in the 12-week rolling cash-flow projection.
type WeeklyCashPoint struct {
	Week                    int    `json:"week"`
	OpeningCashCents        int64  `json:"opening_cash_cents"`
	CashInCents             int64  `json:"cash_in_cents"`
	CashOutCents            int64  `json:"cash_out_cents"`
	NetCashFlowCents        int64  `json:"net_cash_flow_cents"`
	EndingCashCents         int64  `json:"ending_cash_cents"`
	EndingCashDisplay       string `json:"ending_cash_display"`
	AvailableLiquidityCents int64  `json:"available_liquidity_cents"`
	Status                  string `json:"status"` // "healthy" | "tight" | "cash_out"
}

// CashflowProjection12W holds the 12-week rolling cash-flow forecast and cash-out alerts.
type CashflowProjection12W struct {
	EffectiveARDays            int               `json:"effective_ar_days"`
	EffectiveAPDays            int               `json:"effective_ap_days"`
	StartingCashCents          int64             `json:"starting_cash_cents"`
	StartingCashDisplay        string            `json:"starting_cash_display"`
	CreditLimitCents           int64             `json:"credit_limit_cents"`
	MinCashCents               int64             `json:"min_cash_cents"`
	MinCashDisplay             string            `json:"min_cash_display"`
	MinCashWeek                int               `json:"min_cash_week"`
	EndingCashCents            int64             `json:"ending_cash_cents"`
	EndingCashDisplay          string            `json:"ending_cash_display"`
	MinAvailableLiquidityCents int64             `json:"min_available_liquidity_cents"`
	CashOutWeek                int               `json:"cash_out_week"`
	CreditBreachWeek           int               `json:"credit_breach_week"`
	SafetyBufferCents          int64             `json:"safety_buffer_cents"`
	SafetyBufferDisplay        string            `json:"safety_buffer_display"`
	RunwayWeeks                int               `json:"runway_weeks"`
	Weeks                      []WeeklyCashPoint `json:"weeks"`
}

// SensitivityFactor measures how much a single business lever moves profit and minimum cash.
type SensitivityFactor struct {
	Driver                string `json:"driver"`
	Label                 string `json:"label"`
	DownLabel             string `json:"down_label"`
	UpLabel               string `json:"up_label"`
	DownProfitCents       int64  `json:"down_profit_cents"`
	UpProfitCents         int64  `json:"up_profit_cents"`
	DownProfitDeltaCents  int64  `json:"down_profit_delta_cents"`
	UpProfitDeltaCents    int64  `json:"up_profit_delta_cents"`
	ImpactSpreadCents     int64  `json:"impact_spread_cents"`
	ImpactSpreadDisplay   string `json:"impact_spread_display"`
	DownMinCashDeltaCents int64  `json:"down_min_cash_delta_cents"`
	UpMinCashDeltaCents   int64  `json:"up_min_cash_delta_cents"`
}

// SensitivitySummary ranks single-factor profit levers around a scenario.
type SensitivitySummary struct {
	MostSensitiveDriver string              `json:"most_sensitive_driver"`
	MostSensitiveLabel  string              `json:"most_sensitive_label"`
	Factors             []SensitivityFactor `json:"factors"`
}

// RiskVerdict delivers a plain-Chinese management conclusion without technical jargon.
type RiskVerdict struct {
	Code            string   `json:"code"`  // "steady" | "caution" | "danger"
	Color           string   `json:"color"` // "green" | "yellow" | "red"
	Label           string   `json:"label"` // "稳健可干" | "谨慎微调" | "现金流或亏损预警"
	Headline        string   `json:"headline"`
	Reasons         []string `json:"reasons"`
	Recommendations []string `json:"recommendations"`
}

// SimulationResult is the full pure-integer simulation output for a single scenario.
type SimulationResult struct {
	ScenarioName                   string                `json:"scenario_name"`
	BaselineID                     string                `json:"baseline_id"`
	BaselineName                   string                `json:"baseline_name"`
	CompanyName                    string                `json:"company_name"`
	Currency                       string                `json:"currency"`
	PeriodType                     string                `json:"period_type"`
	PeriodLabel                    string                `json:"period_label"`
	Shock                          ShockParams           `json:"shock"`
	ProjectedVolumeUnits           int64                 `json:"projected_volume_units"`
	ProjectedGrossRevenueCents     int64                 `json:"projected_gross_revenue_cents"`
	ProjectedGrossRevenueDisplay   string                `json:"projected_gross_revenue_display"`
	ProjectedReturnsRebatesCents   int64                 `json:"projected_returns_rebates_cents"`
	ProjectedReturnsRebatesDisplay string                `json:"projected_returns_rebates_display"`
	ProjectedRevenueCents          int64                 `json:"projected_revenue_cents"`
	ProjectedRevenueDisplay        string                `json:"projected_revenue_display"`
	ProjectedUnitCostCents         int64                 `json:"projected_unit_cost_cents"`
	ProjectedUnitCostDisplay       string                `json:"projected_unit_cost_display"`
	ProjectedFreightCostCents      int64                 `json:"projected_freight_cost_cents"`
	ProjectedFreightCostDisplay    string                `json:"projected_freight_cost_display"`
	ProjectedFXImpactCents         int64                 `json:"projected_fx_impact_cents"`
	ProjectedFXImpactDisplay       string                `json:"projected_fx_impact_display"`
	ProjectedFixedOverheadCents    int64                 `json:"projected_fixed_overhead_cents"`
	ProjectedFixedOverheadDisplay  string                `json:"projected_fixed_overhead_display"`
	ContributionMarginCents        int64                 `json:"contribution_margin_cents"`
	ContributionMarginDisplay      string                `json:"contribution_margin_display"`
	ContributionMarginBps          int64                 `json:"contribution_margin_bps"`
	ContributionMarginPct          string                `json:"contribution_margin_pct"`
	ProjectedNetProfitCents        int64                 `json:"projected_net_profit_cents"`
	ProjectedNetProfitDisplay      string                `json:"projected_net_profit_display"`
	ProjectedNetMarginBps          int64                 `json:"projected_net_margin_bps"`
	ProjectedNetMarginPct          string                `json:"projected_net_margin_pct"`
	ProjectedNetMarginValid        bool                  `json:"projected_net_margin_valid"`
	BaselineRevenueCents           int64                 `json:"baseline_revenue_cents"`
	BaselineNetProfitCents         int64                 `json:"baseline_net_profit_cents"`
	BaselineNetMarginBps           int64                 `json:"baseline_net_margin_bps"`
	DeltaRevenueCents              int64                 `json:"delta_revenue_cents"`
	DeltaRevenueDisplay            string                `json:"delta_revenue_display"`
	DeltaProfitCents               int64                 `json:"delta_profit_cents"`
	DeltaProfitDisplay             string                `json:"delta_profit_display"`
	DeltaMarginBps                 int64                 `json:"delta_margin_bps"`
	DeltaMarginDisplay             string                `json:"delta_margin_display"`
	BreakEven                      BreakEvenAnalysis     `json:"break_even"`
	Cashflow12W                    CashflowProjection12W `json:"cashflow_12w"`
	Sensitivity                    SensitivitySummary    `json:"sensitivity"`
	Verdict                        RiskVerdict           `json:"verdict"`
}

// SimulateScenario runs a full pure-integer simulation including P&L, break-even, 12-week cashflow,
// single-factor sensitivity ranking, and plain-Chinese risk verdict.
func SimulateScenario(base BaselineModel, scenarioName string, shock ShockParams, thresholds SandboxThresholds) SimulationResult {
	th := thresholds.normalized()
	baseCore := simulateCore(base, ShockParams{}, th)
	res := simulateCore(base, shock, th)
	if strings.TrimSpace(scenarioName) == "" {
		res.ScenarioName = "推演方案"
	} else {
		res.ScenarioName = strings.TrimSpace(scenarioName)
	}
	res.BaselineRevenueCents = baseCore.ProjectedRevenueCents
	res.BaselineNetProfitCents = baseCore.ProjectedNetProfitCents
	res.BaselineNetMarginBps = baseCore.ProjectedNetMarginBps
	res.DeltaRevenueCents = res.ProjectedRevenueCents - baseCore.ProjectedRevenueCents
	res.DeltaRevenueDisplay = FormatSignedMoneyCents(res.DeltaRevenueCents, base.Currency)
	res.DeltaProfitCents = res.ProjectedNetProfitCents - baseCore.ProjectedNetProfitCents
	res.DeltaProfitDisplay = FormatSignedMoneyCents(res.DeltaProfitCents, base.Currency)
	res.DeltaMarginBps = res.ProjectedNetMarginBps - baseCore.ProjectedNetMarginBps
	res.DeltaMarginDisplay = FormatSignedBps(res.DeltaMarginBps)
	if res.BreakEven.Reachable && baseCore.BreakEven.Reachable {
		res.BreakEven.DeltaVsBaselineCents = res.BreakEven.RevenueCents - baseCore.BreakEven.RevenueCents
	}
	res.Sensitivity = computeSensitivity(base, shock, res, th)
	res.Verdict = evaluateVerdict(base, res, baseCore, th)
	return res
}

// simulateCore computes exact P&L, break-even, and 12-week rolling cashflow without recursing into sensitivity.
func simulateCore(base BaselineModel, shock ShockParams, th SandboxThresholds) SimulationResult {
	cur := normalizeCurrency(base.Currency)
	volFactor := maxInt64(0, bpsBase+shock.VolumeChangeBps)
	priceFactor := maxInt64(0, bpsBase+shock.PriceChangeBps)
	matFactor := maxInt64(0, bpsBase+shock.MaterialCostShockBps)
	freightFactor := maxInt64(0, bpsBase+shock.FreightSurgeBps)

	projVol := ScaleByBps(base.VolumeUnits, volFactor)
	projGrossRev := ScaleByTwoBps(base.RevenueCents, volFactor, priceFactor)

	var projReturns int64
	if base.RevenueCents > 0 && base.ReturnsRebatesCents > 0 && projGrossRev > 0 {
		if v, ok := MulDivRound(base.ReturnsRebatesCents, projGrossRev, base.RevenueCents); ok {
			projReturns = v
		}
	}
	projNetRev := projGrossRev - projReturns
	projUnitCost := ScaleByTwoBps(base.UnitCostCents, volFactor, matFactor)
	projFreight := ScaleByTwoBps(base.FreightCostCents, volFactor, freightFactor)

	fxExposureScaled := ScaleByBps(base.FXExposureCents, volFactor)
	projFXImpact := ScaleByBps(fxExposureScaled, shock.FXSwingBps)

	projFixed := maxInt64(0, base.FixedOverheadCents+shock.FixedCostDeltaCents)

	// Contribution Margin = Net Revenue - Unit Cost - Freight - FX Impact.
	cmCents := projNetRev - projUnitCost - projFreight - projFXImpact
	cmBps, cmValid := CalcRatioBps(cmCents, projNetRev)

	netProfit := cmCents - projFixed
	netMarginBps, netMarginValid := CalcRatioBps(netProfit, projNetRev)

	breakEven := computeBreakEven(projNetRev, projVol, cmCents, projFixed, cur)
	cashflow := computeCashflow12W(base, shock, projNetRev, projUnitCost, projFreight, projFXImpact, projFixed, th)

	return SimulationResult{
		BaselineID:                     base.ID,
		BaselineName:                   base.Name,
		CompanyName:                    base.CompanyName,
		Currency:                       cur,
		PeriodType:                     base.PeriodType,
		PeriodLabel:                    periodLabelZh(base.PeriodType),
		Shock:                          shock,
		ProjectedVolumeUnits:           projVol,
		ProjectedGrossRevenueCents:     projGrossRev,
		ProjectedGrossRevenueDisplay:   FormatMoneyCents(projGrossRev, cur),
		ProjectedReturnsRebatesCents:   projReturns,
		ProjectedReturnsRebatesDisplay: FormatMoneyCents(projReturns, cur),
		ProjectedRevenueCents:          projNetRev,
		ProjectedRevenueDisplay:        FormatMoneyCents(projNetRev, cur),
		ProjectedUnitCostCents:         projUnitCost,
		ProjectedUnitCostDisplay:       FormatMoneyCents(projUnitCost, cur),
		ProjectedFreightCostCents:      projFreight,
		ProjectedFreightCostDisplay:    FormatMoneyCents(projFreight, cur),
		ProjectedFXImpactCents:         projFXImpact,
		ProjectedFXImpactDisplay:       FormatSignedMoneyCents(projFXImpact, cur),
		ProjectedFixedOverheadCents:    projFixed,
		ProjectedFixedOverheadDisplay:  FormatMoneyCents(projFixed, cur),
		ContributionMarginCents:        cmCents,
		ContributionMarginDisplay:      FormatMoneyCents(cmCents, cur),
		ContributionMarginBps:          cmBps,
		ContributionMarginPct:          FormatBpsPercent(cmBps, cmValid),
		ProjectedNetProfitCents:        netProfit,
		ProjectedNetProfitDisplay:      FormatMoneyCents(netProfit, cur),
		ProjectedNetMarginBps:          netMarginBps,
		ProjectedNetMarginPct:          FormatBpsPercent(netMarginBps, netMarginValid),
		ProjectedNetMarginValid:        netMarginValid,
		BreakEven:                      breakEven,
		Cashflow12W:                    cashflow,
	}
}

func computeBreakEven(projNetRev, projVol, cmCents, projFixed int64, cur string) BreakEvenAnalysis {
	if projFixed == 0 && cmCents >= 0 {
		return BreakEvenAnalysis{
			Reachable:       true,
			RevenueCents:    0,
			RevenueDisplay:  FormatMoneyCents(0, cur),
			VolumeUnits:     0,
			SafetyMarginBps: bpsBase,
			SafetyMarginPct: FormatBpsPercent(bpsBase, true),
			Note:            "当前固定开销为零，只要保持正向边际收益即盈利",
		}
	}
	if cmCents <= 0 || projNetRev <= 0 {
		return BreakEvenAnalysis{
			Reachable:       false,
			RevenueCents:    0,
			RevenueDisplay:  "无法盈亏平衡",
			VolumeUnits:     0,
			SafetyMarginBps: 0,
			SafetyMarginPct: "N/A",
			Note:            "单笔业务边际贡献为负或销量归零，继续放量反而会扩大亏损",
		}
	}

	beRev, okRev := MulDivRound(projFixed, projNetRev, cmCents)
	if !okRev {
		return BreakEvenAnalysis{
			Reachable:       false,
			RevenueDisplay:  "超出测算上限",
			SafetyMarginPct: "N/A",
			Note:            "边际贡献过低，盈亏平衡营收超出合理经营范围",
		}
	}
	var beVol int64
	if projVol > 0 {
		if v, ok := MulDivCeilPositive(projFixed, projVol, cmCents); ok {
			beVol = v
		}
	}
	safetyBps, safetyValid := CalcRatioBps(projNetRev-beRev, projNetRev)
	note := fmt.Sprintf("需做到 %s 净营收即可打平固定开销", FormatMoneyCents(beRev, cur))
	if projNetRev < beRev {
		shortfall := beRev - projNetRev
		note = fmt.Sprintf("当前营收距离盈亏平衡线还差 %s", FormatMoneyCents(shortfall, cur))
	}
	return BreakEvenAnalysis{
		Reachable:       true,
		RevenueCents:    beRev,
		RevenueDisplay:  FormatMoneyCents(beRev, cur),
		VolumeUnits:     beVol,
		SafetyMarginBps: safetyBps,
		SafetyMarginPct: FormatBpsPercent(safetyBps, safetyValid),
		Note:            note,
	}
}

func computeCashflow12W(
	base BaselineModel,
	shock ShockParams,
	projNetRev, projUnitCost, projFreight, projFXImpact, projFixed int64,
	th SandboxThresholds,
) CashflowProjection12W {
	cur := normalizeCurrency(base.Currency)
	periodDays := periodDaysFor(base.PeriodType)

	effARDays := clampInt(base.ARDays+shock.PaymentTermsShiftDays, 0, 365)
	effAPDays := clampInt(base.APDays+shock.APTermsShiftDays, 0, 365)

	baseARLag := clampInt((base.ARDays+3)/7, 0, 12)
	effARLag := clampInt((effARDays+3)/7, 0, 12)
	baseAPLag := clampInt((base.APDays+3)/7, 0, 12)
	effAPLag := clampInt((effAPDays+3)/7, 0, 12)

	baseWeeklyIn, _ := MulDivRound(base.RevenueCents-base.ReturnsRebatesCents, 7, periodDays)
	baseWeeklyOut, _ := MulDivRound(base.UnitCostCents+base.FreightCostCents, 7, periodDays)
	projWeeklyIn, _ := MulDivRound(projNetRev, 7, periodDays)
	projWeeklyOut, _ := MulDivRound(projUnitCost+projFreight, 7, periodDays)
	projWeeklyFixed, _ := MulDivRound(projFixed, 7, periodDays)
	projWeeklyFX, _ := MulDivRound(projFXImpact, 7, periodDays)

	safetyBuffer := projWeeklyFixed * int64(th.MinCashBufferWeeks)
	burstWeek := shock.InventoryBurstWeek
	if burstWeek < 1 || burstWeek > 12 {
		burstWeek = 1
	}

	weeks := make([]WeeklyCashPoint, 0, 12)
	cash := base.StartingCashCents
	minCash := cash
	minCashWeek := 0
	minAvail := cash + base.CreditLimitCents
	cashOutWeek := 0
	creditBreachWeek := 0

	for w := 1; w <= 12; w++ {
		opening := cash

		// Pre-shock receivables arrive in weeks 1..baseARLag; post-shock receivables start arriving at week effARLag+1.
		var cashIn int64
		if w <= baseARLag {
			cashIn += baseWeeklyIn
		}
		if w > effARLag {
			cashIn += projWeeklyIn
		}
		if projWeeklyFX < 0 {
			cashIn += -projWeeklyFX
		}

		// Pre-shock supplier payables fall due in weeks 1..baseAPLag; post-shock payables start at week effAPLag+1.
		var cashOut int64
		if w <= baseAPLag {
			cashOut += baseWeeklyOut
		}
		if w > effAPLag {
			cashOut += projWeeklyOut
		}
		cashOut += projWeeklyFixed
		if projWeeklyFX > 0 {
			cashOut += projWeeklyFX
		}
		if w == burstWeek && shock.InventoryBurstCents > 0 {
			cashOut += shock.InventoryBurstCents
		}

		netFlow := cashIn - cashOut
		ending := opening + netFlow
		avail := ending + base.CreditLimitCents

		status := "healthy"
		if ending < 0 {
			status = "cash_out"
			if cashOutWeek == 0 {
				cashOutWeek = w
			}
		} else if ending < safetyBuffer {
			status = "tight"
		}
		if avail < 0 && creditBreachWeek == 0 {
			creditBreachWeek = w
		}
		if w == 1 || ending < minCash {
			minCash = ending
			minCashWeek = w
		}
		if w == 1 || avail < minAvail {
			minAvail = avail
		}

		weeks = append(weeks, WeeklyCashPoint{
			Week:                    w,
			OpeningCashCents:        opening,
			CashInCents:             cashIn,
			CashOutCents:            cashOut,
			NetCashFlowCents:        netFlow,
			EndingCashCents:         ending,
			EndingCashDisplay:       FormatMoneyCents(ending, cur),
			AvailableLiquidityCents: avail,
			Status:                  status,
		})
		cash = ending
	}

	runwayWeeks := 12
	if cashOutWeek > 0 {
		runwayWeeks = cashOutWeek - 1
	} else {
		// If still burning cash at week 12, estimate remaining weeks cleanly using integer division.
		steadyWeeklyNet := projWeeklyIn - projWeeklyOut - projWeeklyFixed - projWeeklyFX
		if steadyWeeklyNet < 0 && cash > 0 {
			extra := int(cash / (-steadyWeeklyNet))
			runwayWeeks = 12 + extra
			if runwayWeeks > 99 {
				runwayWeeks = 99
			}
		} else {
			runwayWeeks = 99
		}
	}

	return CashflowProjection12W{
		EffectiveARDays:            effARDays,
		EffectiveAPDays:            effAPDays,
		StartingCashCents:          base.StartingCashCents,
		StartingCashDisplay:        FormatMoneyCents(base.StartingCashCents, cur),
		CreditLimitCents:           base.CreditLimitCents,
		MinCashCents:               minCash,
		MinCashDisplay:             FormatMoneyCents(minCash, cur),
		MinCashWeek:                minCashWeek,
		EndingCashCents:            cash,
		EndingCashDisplay:          FormatMoneyCents(cash, cur),
		MinAvailableLiquidityCents: minAvail,
		CashOutWeek:                cashOutWeek,
		CreditBreachWeek:           creditBreachWeek,
		SafetyBufferCents:          safetyBuffer,
		SafetyBufferDisplay:        FormatMoneyCents(safetyBuffer, cur),
		RunwayWeeks:                runwayWeeks,
		Weeks:                      weeks,
	}
}

func computeSensitivity(base BaselineModel, shock ShockParams, curRes SimulationResult, th SandboxThresholds) SensitivitySummary {
	cur := normalizeCurrency(base.Currency)
	type driverSpec struct {
		key       string
		label     string
		downLabel string
		upLabel   string
		applyDown func(ShockParams) ShockParams
		applyUp   func(ShockParams) ShockParams
	}

	fixedStep := maxInt64(base.FixedOverheadCents/10, 100000) // 10% of fixed overhead or ¥1,000
	specs := []driverSpec{
		{
			key:       "price",
			label:     "销售定价",
			downLabel: "降价 5%",
			upLabel:   "提价 5%",
			applyDown: func(s ShockParams) ShockParams { s.PriceChangeBps = maxInt64(-bpsBase, s.PriceChangeBps-500); return s },
			applyUp:   func(s ShockParams) ShockParams { s.PriceChangeBps += 500; return s },
		},
		{
			key:       "volume",
			label:     "订单销量",
			downLabel: "销量 -10%",
			upLabel:   "销量 +10%",
			applyDown: func(s ShockParams) ShockParams { s.VolumeChangeBps = maxInt64(-bpsBase, s.VolumeChangeBps-1000); return s },
			applyUp:   func(s ShockParams) ShockParams { s.VolumeChangeBps += 1000; return s },
		},
		{
			key:       "material_cost",
			label:     "采购/原材料成本",
			downLabel: "成本涨 5%",
			upLabel:   "成本降 5%",
			applyDown: func(s ShockParams) ShockParams { s.MaterialCostShockBps += 500; return s },
			applyUp:   func(s ShockParams) ShockParams { s.MaterialCostShockBps = maxInt64(-bpsBase, s.MaterialCostShockBps-500); return s },
		},
		{
			key:       "freight",
			label:     "海运与物流费用",
			downLabel: "运费涨 20%",
			upLabel:   "运费降 20%",
			applyDown: func(s ShockParams) ShockParams { s.FreightSurgeBps += 2000; return s },
			applyUp:   func(s ShockParams) ShockParams { s.FreightSurgeBps = maxInt64(-bpsBase, s.FreightSurgeBps-2000); return s },
		},
		{
			key:       "fx",
			label:     "汇率波动",
			downLabel: "不利波动 3%",
			upLabel:   "有利波动 3%",
			applyDown: func(s ShockParams) ShockParams { s.FXSwingBps += 300; return s },
			applyUp:   func(s ShockParams) ShockParams { s.FXSwingBps -= 300; return s },
		},
		{
			key:       "fixed_overhead",
			label:     "固定开销/人力",
			downLabel: "固定费用 +10%",
			upLabel:   "固定费用 -10%",
			applyDown: func(s ShockParams) ShockParams { s.FixedCostDeltaCents += fixedStep; return s },
			applyUp:   func(s ShockParams) ShockParams { s.FixedCostDeltaCents -= fixedStep; return s },
		},
		{
			key:       "payment_terms",
			label:     "客户回款账期",
			downLabel: "账期拉长 15 天",
			upLabel:   "账期缩短 15 天",
			applyDown: func(s ShockParams) ShockParams { s.PaymentTermsShiftDays = clampInt(s.PaymentTermsShiftDays+15, -365, 365); return s },
			applyUp:   func(s ShockParams) ShockParams { s.PaymentTermsShiftDays = clampInt(s.PaymentTermsShiftDays-15, -365, 365); return s },
		},
	}

	factors := make([]SensitivityFactor, 0, len(specs))
	for _, sp := range specs {
		downRes := simulateCore(base, sp.applyDown(shock), th)
		upRes := simulateCore(base, sp.applyUp(shock), th)
		downDelta := downRes.ProjectedNetProfitCents - curRes.ProjectedNetProfitCents
		upDelta := upRes.ProjectedNetProfitCents - curRes.ProjectedNetProfitCents
		spread := absInt64(upRes.ProjectedNetProfitCents - downRes.ProjectedNetProfitCents)
		factors = append(factors, SensitivityFactor{
			Driver:                sp.key,
			Label:                 sp.label,
			DownLabel:             sp.downLabel,
			UpLabel:               sp.upLabel,
			DownProfitCents:       downRes.ProjectedNetProfitCents,
			UpProfitCents:         upRes.ProjectedNetProfitCents,
			DownProfitDeltaCents:  downDelta,
			UpProfitDeltaCents:    upDelta,
			ImpactSpreadCents:     spread,
			ImpactSpreadDisplay:   FormatMoneyCents(spread, cur),
			DownMinCashDeltaCents: downRes.Cashflow12W.MinCashCents - curRes.Cashflow12W.MinCashCents,
			UpMinCashDeltaCents:   upRes.Cashflow12W.MinCashCents - curRes.Cashflow12W.MinCashCents,
		})
	}

	sort.SliceStable(factors, func(i, j int) bool {
		if factors[i].ImpactSpreadCents != factors[j].ImpactSpreadCents {
			return factors[i].ImpactSpreadCents > factors[j].ImpactSpreadCents
		}
		cashSpreadI := absInt64(factors[i].UpMinCashDeltaCents - factors[i].DownMinCashDeltaCents)
		cashSpreadJ := absInt64(factors[j].UpMinCashDeltaCents - factors[j].DownMinCashDeltaCents)
		return cashSpreadI > cashSpreadJ
	})

	topDriver, topLabel := "", ""
	if len(factors) > 0 {
		topDriver = factors[0].Driver
		topLabel = factors[0].Label
	}
	return SensitivitySummary{
		MostSensitiveDriver: topDriver,
		MostSensitiveLabel:  topLabel,
		Factors:             factors,
	}
}

func evaluateVerdict(base BaselineModel, res, baseCore SimulationResult, th SandboxThresholds) RiskVerdict {
	cur := normalizeCurrency(base.Currency)
	reasons := make([]string, 0, 4)
	recs := make([]string, 0, 4)

	isDanger := false
	isCaution := false

	if !res.BreakEven.Reachable {
		isDanger = true
		reasons = append(reasons, "边际贡献为负或订单归零，业务无法通过放量实现盈亏平衡")
		recs = append(recs, "立即停止无底线降价，优先核查采购成本与运费结构，确保单笔业务先产生正毛利")
	}
	if res.ProjectedNetProfitCents < 0 {
		isDanger = true
		reasons = append(reasons, fmt.Sprintf("%s预计亏损 %s（净利率 %s）", res.PeriodLabel, FormatMoneyCents(-res.ProjectedNetProfitCents, cur), res.ProjectedNetMarginPct))
		recs = append(recs, "收紧折扣幅度或压缩固定开支，把营收拉回盈亏平衡线之上")
	}
	if res.Cashflow12W.CashOutWeek > 0 {
		isDanger = true
		if res.Cashflow12W.CreditBreachWeek > 0 {
			reasons = append(reasons, fmt.Sprintf("第 %d 周账面现金断流，第 %d 周连同授信额度也将穿底（最低现金 %s）",
				res.Cashflow12W.CashOutWeek, res.Cashflow12W.CreditBreachWeek, res.Cashflow12W.MinCashDisplay))
		} else {
			reasons = append(reasons, fmt.Sprintf("第 %d 周将出现账面现金断流（最低现金槽位 %s），需动用授信兜底",
				res.Cashflow12W.CashOutWeek, res.Cashflow12W.MinCashDisplay))
		}
		recs = append(recs, "拆分大额备货为分批采购，同步向大客户收取预付款或缩短应收账期")
	}

	if !isDanger {
		if res.ProjectedNetMarginValid && res.ProjectedNetMarginBps < th.HealthyMarginBps {
			isCaution = true
			if res.ProjectedNetMarginBps < th.CautionMarginBps {
				reasons = append(reasons, fmt.Sprintf("预计净利率仅 %s，低于 %s 的薄利底线，抗波动空间极窄",
					res.ProjectedNetMarginPct, FormatBpsPercent(th.CautionMarginBps, true)))
			} else {
				reasons = append(reasons, fmt.Sprintf("预计净利率 %s 低于 %s 稳健目标线",
					res.ProjectedNetMarginPct, FormatBpsPercent(th.HealthyMarginBps, true)))
			}
			recs = append(recs, "建议通过阶梯报价、配套增值服务或谈低采购单价补足利润安全垫")
		}
		if res.Cashflow12W.MinCashCents < res.Cashflow12W.SafetyBufferCents {
			isCaution = true
			reasons = append(reasons, fmt.Sprintf("第 %d 周最低现金槽位 %s 低于 %d 周固定开销安全垫（%s）",
				res.Cashflow12W.MinCashWeek, res.Cashflow12W.MinCashDisplay, th.MinCashBufferWeeks, res.Cashflow12W.SafetyBufferDisplay))
			recs = append(recs, "在现金低谷周之前提前安排回款催收或与核心供应商协商延后付款账期")
		}
		if baseCore.ProjectedNetProfitCents > 0 && res.DeltaProfitCents < 0 {
			dropBps, ok := CalcRatioBps(-res.DeltaProfitCents, baseCore.ProjectedNetProfitCents)
			if ok && dropBps >= 1500 {
				isCaution = true
				reasons = append(reasons, fmt.Sprintf("相比当前基线，预计净利缩水 %s（下降 %s）",
					FormatMoneyCents(-res.DeltaProfitCents, cur), FormatBpsPercent(dropBps, true)))
				recs = append(recs, "小范围试点验证销量弹性后再全面铺开，避免一次性牺牲过多利润")
			}
		}
	}

	if isDanger {
		return RiskVerdict{
			Code:            VerdictDanger,
			Color:           "red",
			Label:           VerdictLabelDanger,
			Headline:        fmt.Sprintf("【%s】该方案存在亏损或 12 周内现金断流风险，不建议直接执行。", VerdictLabelDanger),
			Reasons:         reasons,
			Recommendations: recs,
		}
	}
	if isCaution {
		if len(recs) == 0 {
			recs = append(recs, "建议微调售价、账期或备货节奏，把净利率与现金槽位拉回安全区")
		}
		return RiskVerdict{
			Code:            VerdictCaution,
			Color:           "yellow",
			Label:           VerdictLabelCaution,
			Headline:        fmt.Sprintf("【%s】方案总体可赚钱，但利润厚度或现金安全垫偏紧，建议微调后再落。", VerdictLabelCaution),
			Reasons:         reasons,
			Recommendations: recs,
		}
	}

	reasons = append(reasons, fmt.Sprintf("%s预计净利 %s（净利率 %s），高于稳健门槛", res.PeriodLabel, res.ProjectedNetProfitDisplay, res.ProjectedNetMarginPct))
	reasons = append(reasons, fmt.Sprintf("未来 12 周最低现金槽位 %s（第 %d 周），全程高于安全现金垫", res.Cashflow12W.MinCashDisplay, res.Cashflow12W.MinCashWeek))
	if res.Sensitivity.MostSensitiveLabel != "" {
		recs = append(recs, fmt.Sprintf("落地执行时重点盯紧「%s」，它对最终净利影响最大", res.Sensitivity.MostSensitiveLabel))
	}
	recs = append(recs, "可按该方案推进，并按周复核实际回款进度与原料成本波动")

	return RiskVerdict{
		Code:            VerdictSteady,
		Color:           "green",
		Label:           VerdictLabelSteady,
		Headline:        fmt.Sprintf("【%s】盈利与 12 周现金流均处于安全区间，可以按方案落地执行。", VerdictLabelSteady),
		Reasons:         reasons,
		Recommendations: recs,
	}
}

// SensitivityGridRequest builds both single-factor tornado sensitivity and a 2D Price x Volume matrix.
type SensitivityGridRequest struct {
	BaselineID       string            `json:"baseline_id,omitempty"`
	Baseline         *BaselineInput    `json:"baseline,omitempty"`
	Shock            ShockParamsInput  `json:"shock,omitempty"`
	PriceStepsBps    []int64           `json:"price_steps_bps,omitempty"`
	VolumeStepsBps   []int64           `json:"volume_steps_bps,omitempty"`
}

// SensitivityGridCell is one cell of the 2D Price x Volume profit & cash verdict matrix.
type SensitivityGridCell struct {
	PriceChangeBps    int64  `json:"price_change_bps"`
	VolumeChangeBps   int64  `json:"volume_change_bps"`
	NetProfitCents    int64  `json:"net_profit_cents"`
	NetProfitDisplay  string `json:"net_profit_display"`
	NetMarginBps      int64  `json:"net_margin_bps"`
	NetMarginPct      string `json:"net_margin_pct"`
	MinCashCents      int64  `json:"min_cash_cents"`
	CashOutWeek       int    `json:"cash_out_week"`
	VerdictColor      string `json:"verdict_color"`
	VerdictLabel      string `json:"verdict_label"`
}

// SensitivityGridResult contains ranked single-factor levers plus a 2D Price x Volume matrix.
type SensitivityGridResult struct {
	BaselineID          string                  `json:"baseline_id"`
	BaselineName        string                  `json:"baseline_name"`
	Currency            string                  `json:"currency"`
	MostSensitiveDriver string                  `json:"most_sensitive_driver"`
	MostSensitiveLabel  string                  `json:"most_sensitive_label"`
	Factors             []SensitivityFactor     `json:"factors"`
	PriceStepsBps       []int64                 `json:"price_steps_bps"`
	VolumeStepsBps      []int64                 `json:"volume_steps_bps"`
	Matrix              [][]SensitivityGridCell `json:"matrix"`
}

// AnalyzeSensitivityGrid builds the tornado sensitivity ranking and 2D Price x Volume profit grid.
func AnalyzeSensitivityGrid(base BaselineModel, shock ShockParams, priceSteps, volumeSteps []int64, th SandboxThresholds) SensitivityGridResult {
	normTh := th.normalized()
	sim := SimulateScenario(base, "敏感度基准", shock, normTh)
	baseCore := simulateCore(base, ShockParams{}, normTh)

	if len(priceSteps) == 0 {
		priceSteps = []int64{-1000, -500, 0, 500, 1000}
	}
	if len(volumeSteps) == 0 {
		volumeSteps = []int64{-2000, -1000, 0, 1000, 2000}
	}
	if len(priceSteps) > 7 {
		priceSteps = priceSteps[:7]
	}
	if len(volumeSteps) > 7 {
		volumeSteps = volumeSteps[:7]
	}

	matrix := make([][]SensitivityGridCell, 0, len(priceSteps))
	for _, pStep := range priceSteps {
		row := make([]SensitivityGridCell, 0, len(volumeSteps))
		for _, vStep := range volumeSteps {
			cellShock := shock
			cellShock.PriceChangeBps = clampInt64(shock.PriceChangeBps+pStep, -bpsBase, 100000)
			cellShock.VolumeChangeBps = clampInt64(shock.VolumeChangeBps+vStep, -bpsBase, 100000)
			cRes := simulateCore(base, cellShock, normTh)
			v := evaluateVerdict(base, cRes, baseCore, normTh)
			row = append(row, SensitivityGridCell{
				PriceChangeBps:   cellShock.PriceChangeBps,
				VolumeChangeBps:  cellShock.VolumeChangeBps,
				NetProfitCents:   cRes.ProjectedNetProfitCents,
				NetProfitDisplay: cRes.ProjectedNetProfitDisplay,
				NetMarginBps:     cRes.ProjectedNetMarginBps,
				NetMarginPct:     cRes.ProjectedNetMarginPct,
				MinCashCents:     cRes.Cashflow12W.MinCashCents,
				CashOutWeek:      cRes.Cashflow12W.CashOutWeek,
				VerdictColor:     v.Color,
				VerdictLabel:     v.Label,
			})
		}
		matrix = append(matrix, row)
	}

	return SensitivityGridResult{
		BaselineID:          base.ID,
		BaselineName:        base.Name,
		Currency:            base.Currency,
		MostSensitiveDriver: sim.Sensitivity.MostSensitiveDriver,
		MostSensitiveLabel:  sim.Sensitivity.MostSensitiveLabel,
		Factors:             sim.Sensitivity.Factors,
		PriceStepsBps:       priceSteps,
		VolumeStepsBps:      volumeSteps,
		Matrix:              matrix,
	}
}

// CashflowStressResult summarizes a 12-week cash stress test with prebuilt resilience checks.
type CashflowStressResult struct {
	BaselineID      string                `json:"baseline_id"`
	BaselineName    string                `json:"baseline_name"`
	Currency        string                `json:"currency"`
	ScenarioName    string                `json:"scenario_name"`
	Cashflow12W     CashflowProjection12W `json:"cashflow_12w"`
	Verdict         RiskVerdict           `json:"verdict"`
	StressTests     []StressCaseSummary   `json:"stress_tests"`
}

// StressCaseSummary captures one standardized extreme-stress check on 12-week cash runway.
type StressCaseSummary struct {
	Name             string `json:"name"`
	Description      string `json:"description"`
	MinCashCents     int64  `json:"min_cash_cents"`
	MinCashDisplay   string `json:"min_cash_display"`
	MinCashWeek      int    `json:"min_cash_week"`
	CashOutWeek      int    `json:"cash_out_week"`
	CreditBreachWeek int    `json:"credit_breach_week"`
	VerdictColor     string `json:"verdict_color"`
	VerdictLabel     string `json:"verdict_label"`
}

// AnalyzeCashflowStress runs a targeted 12-week cashflow projection plus 3 standard extreme stress tests.
func AnalyzeCashflowStress(base BaselineModel, scenarioName string, shock ShockParams, th SandboxThresholds) CashflowStressResult {
	normTh := th.normalized()
	if strings.TrimSpace(scenarioName) == "" {
		scenarioName = "当前现金流压测"
	}
	mainRes := SimulateScenario(base, scenarioName, shock, normTh)

	// 3 built-in stress presets stacked onto current shock to expose hidden cash cliffs.
	burstAmt := maxInt64(base.UnitCostCents/2, 5000000) // half a period's COGS or ¥50,000
	presets := []struct {
		name string
		desc string
		mod  func(ShockParams) ShockParams
	}{
		{
			name: "大客户账期再拖 30 天",
			desc: "在当前方案基础上，客户回款账期额外延后 30 天",
			mod: func(s ShockParams) ShockParams {
				s.PaymentTermsShiftDays = clampInt(s.PaymentTermsShiftDays+30, -365, 365)
				return s
			},
		},
		{
			name: "淡季销量下滑 30%",
			desc: "在当前方案基础上，订单销量额外下跌 30%",
			mod: func(s ShockParams) ShockParams {
				s.VolumeChangeBps = maxInt64(-bpsBase, s.VolumeChangeBps-3000)
				return s
			},
		},
		{
			name: "集中备货现金冲击",
			desc: fmt.Sprintf("第 1 周额外垫资备货 %s", FormatMoneyCents(burstAmt, base.Currency)),
			mod: func(s ShockParams) ShockParams {
				s.InventoryBurstCents += burstAmt
				return s
			},
		},
	}

	stressCases := make([]StressCaseSummary, 0, len(presets))
	for _, pr := range presets {
		r := SimulateScenario(base, pr.name, pr.mod(shock), normTh)
		stressCases = append(stressCases, StressCaseSummary{
			Name:             pr.name,
			Description:      pr.desc,
			MinCashCents:     r.Cashflow12W.MinCashCents,
			MinCashDisplay:   r.Cashflow12W.MinCashDisplay,
			MinCashWeek:      r.Cashflow12W.MinCashWeek,
			CashOutWeek:      r.Cashflow12W.CashOutWeek,
			CreditBreachWeek: r.Cashflow12W.CreditBreachWeek,
			VerdictColor:     r.Verdict.Color,
			VerdictLabel:     r.Verdict.Label,
		})
	}

	return CashflowStressResult{
		BaselineID:   base.ID,
		BaselineName: base.Name,
		Currency:     base.Currency,
		ScenarioName: scenarioName,
		Cashflow12W:  mainRes.Cashflow12W,
		Verdict:      mainRes.Verdict,
		StressTests:  stressCases,
	}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
