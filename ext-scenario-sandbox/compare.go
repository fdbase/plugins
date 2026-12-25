package main

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ScenarioCandidate describes one candidate scenario in a side-by-side comparison.
type ScenarioCandidate struct {
	Name  string           `json:"name"`
	Shock ShockParamsInput `json:"shock"`
}

// ScenarioComparisonItem is one ranked row in a side-by-side comparison result.
type ScenarioComparisonItem struct {
	Rank                    int              `json:"rank"`
	ScenarioName            string           `json:"scenario_name"`
	ProjectedRevenueCents   int64            `json:"projected_revenue_cents"`
	ProjectedRevenueDisplay string           `json:"projected_revenue_display"`
	ProjectedProfitCents    int64            `json:"projected_profit_cents"`
	ProjectedProfitDisplay  string           `json:"projected_profit_display"`
	ProjectedMarginBps      int64            `json:"projected_margin_bps"`
	ProjectedMarginPct      string           `json:"projected_margin_pct"`
	DeltaProfitCents        int64            `json:"delta_profit_cents"`
	DeltaProfitDisplay      string           `json:"delta_profit_display"`
	DeltaMarginBps          int64            `json:"delta_margin_bps"`
	DeltaMarginDisplay      string           `json:"delta_margin_display"`
	MinCashCents            int64            `json:"min_cash_cents"`
	MinCashDisplay          string           `json:"min_cash_display"`
	CashOutWeek             int              `json:"cash_out_week"`
	BreakEvenRevenueCents   int64            `json:"break_even_revenue_cents"`
	BreakEvenDeltaCents     int64            `json:"break_even_delta_cents"`
	BreakEvenDeltaDisplay   string           `json:"break_even_delta_display"`
	VerdictColor            string           `json:"verdict_color"`
	VerdictLabel            string           `json:"verdict_label"`
	RiskAdjustedScore       int64            `json:"risk_adjusted_score"`
	Detail                  SimulationResult `json:"detail"`
}

// ComparisonResult holds a ranked 2..5 scenario comparison against a shared baseline.
type ComparisonResult struct {
	ID                  string                   `json:"id,omitempty"`
	Title               string                   `json:"title"`
	BaselineID          string                   `json:"baseline_id"`
	BaselineName        string                   `json:"baseline_name"`
	CompanyName         string                   `json:"company_name"`
	Currency            string                   `json:"currency"`
	PeriodLabel         string                   `json:"period_label"`
	BaselineProfitCents int64                    `json:"baseline_profit_cents"`
	BaselineMarginBps   int64                    `json:"baseline_margin_bps"`
	RecommendedName     string                   `json:"recommended_name"`
	RecommendationNote  string                   `json:"recommendation_note"`
	Items               []ScenarioComparisonItem `json:"items"`
	CreatedAt           time.Time                `json:"created_at"`
}

// CompareScenarios evaluates 2..5 candidate scenarios against base, computes deltas,
// ranks them by pure-integer risk-adjusted score, and recommends the best plan.
func CompareScenarios(base BaselineModel, title string, candidates []ScenarioCandidate, th SandboxThresholds, now time.Time) (ComparisonResult, error) {
	if len(candidates) < 2 || len(candidates) > 5 {
		return ComparisonResult{}, errors.New("多方案对比需要提供 2 至 5 个备选方案")
	}
	normTh := th.normalized()
	baseSim := SimulateScenario(base, "当前基线", ShockParams{}, normTh)
	cur := normalizeCurrency(base.Currency)

	items := make([]ScenarioComparisonItem, 0, len(candidates))
	for i, c := range candidates {
		name := strings.TrimSpace(c.Name)
		if name == "" {
			name = fmt.Sprintf("方案 %d", i+1)
		}
		shock, err := c.Shock.Normalize()
		if err != nil {
			return ComparisonResult{}, fmt.Errorf("方案「%s」参数有误: %w", name, err)
		}
		res := SimulateScenario(base, name, shock, normTh)
		score := computeRiskAdjustedScore(res, baseSim, normTh)
		beDeltaDisp := "N/A"
		if res.BreakEven.Reachable && baseSim.BreakEven.Reachable {
			beDeltaDisp = FormatSignedMoneyCents(res.BreakEven.DeltaVsBaselineCents, cur)
		} else if !res.BreakEven.Reachable {
			beDeltaDisp = "无法打平"
		}
		items = append(items, ScenarioComparisonItem{
			ScenarioName:            name,
			ProjectedRevenueCents:   res.ProjectedRevenueCents,
			ProjectedRevenueDisplay: res.ProjectedRevenueDisplay,
			ProjectedProfitCents:    res.ProjectedNetProfitCents,
			ProjectedProfitDisplay:  res.ProjectedNetProfitDisplay,
			ProjectedMarginBps:      res.ProjectedNetMarginBps,
			ProjectedMarginPct:      res.ProjectedNetMarginPct,
			DeltaProfitCents:        res.DeltaProfitCents,
			DeltaProfitDisplay:      res.DeltaProfitDisplay,
			DeltaMarginBps:          res.DeltaMarginBps,
			DeltaMarginDisplay:      res.DeltaMarginDisplay,
			MinCashCents:            res.Cashflow12W.MinCashCents,
			MinCashDisplay:          res.Cashflow12W.MinCashDisplay,
			CashOutWeek:             res.Cashflow12W.CashOutWeek,
			BreakEvenRevenueCents:   res.BreakEven.RevenueCents,
			BreakEvenDeltaCents:     res.BreakEven.DeltaVsBaselineCents,
			BreakEvenDeltaDisplay:   beDeltaDisp,
			VerdictColor:            res.Verdict.Color,
			VerdictLabel:            res.Verdict.Label,
			RiskAdjustedScore:       score,
			Detail:                  res,
		})
	}

	sort.SliceStable(items, func(i, j int) bool {
		if items[i].RiskAdjustedScore != items[j].RiskAdjustedScore {
			return items[i].RiskAdjustedScore > items[j].RiskAdjustedScore
		}
		if items[i].ProjectedProfitCents != items[j].ProjectedProfitCents {
			return items[i].ProjectedProfitCents > items[j].ProjectedProfitCents
		}
		return items[i].MinCashCents > items[j].MinCashCents
	})
	for i := range items {
		items[i].Rank = i + 1
	}

	if strings.TrimSpace(title) == "" {
		title = fmt.Sprintf("%s 多方案经营对比", base.Name)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	best := items[0]
	recNote := fmt.Sprintf("综合盈利与 12 周现金安全，优先推荐「%s」：%s预计净利 %s（较基线 %s），净利率 %s，最低现金槽位 %s，风险评级「%s」。",
		best.ScenarioName, baseSim.PeriodLabel, best.ProjectedProfitDisplay, best.DeltaProfitDisplay,
		best.ProjectedMarginPct, best.MinCashDisplay, best.VerdictLabel)
	if best.VerdictColor == "red" {
		recNote = fmt.Sprintf("所有备选方案均存在亏损或断流风险；相对损失最小的是「%s」（净利 %s，最低现金 %s），建议继续调整参数后再决策。",
			best.ScenarioName, best.ProjectedProfitDisplay, best.MinCashDisplay)
	}

	return ComparisonResult{
		Title:               strings.TrimSpace(title),
		BaselineID:          base.ID,
		BaselineName:        base.Name,
		CompanyName:         base.CompanyName,
		Currency:            cur,
		PeriodLabel:         baseSim.PeriodLabel,
		BaselineProfitCents: baseSim.ProjectedNetProfitCents,
		BaselineMarginBps:   baseSim.ProjectedNetMarginBps,
		RecommendedName:     best.ScenarioName,
		RecommendationNote:  recNote,
		Items:               items,
		CreatedAt:           now.UTC(),
	}, nil
}

// computeRiskAdjustedScore ranks scenarios using pure integer arithmetic.
// Safe plans (green) rank strictly above caution (yellow) and danger (red), with profit & cash safety tie-breaking.
func computeRiskAdjustedScore(res, baseSim SimulationResult, th SandboxThresholds) int64 {
	var tierBonus int64
	switch res.Verdict.Color {
	case "green":
		tierBonus = 100000
	case "yellow":
		tierBonus = 40000
	default:
		tierBonus = -50000
	}

	// Profit score relative to baseline revenue (in basis points, capped).
	scaleDen := maxInt64(baseSim.ProjectedRevenueCents, 100000)
	profitBps, _ := CalcRatioBps(res.ProjectedNetProfitCents, scaleDen)
	profitScore := clampInt64(profitBps*4, -40000, 40000)

	// Margin quality bonus.
	marginScore := clampInt64(res.ProjectedNetMarginBps*2, -20000, 20000)

	// Cash buffer score.
	var cashScore int64
	if res.Cashflow12W.CashOutWeek > 0 {
		// Earlier cash-out is penalized more severely.
		cashScore = -int64(13-res.Cashflow12W.CashOutWeek) * 3000
	} else if res.Cashflow12W.SafetyBufferCents > 0 {
		ratioBps, _ := CalcRatioBps(res.Cashflow12W.MinCashCents, res.Cashflow12W.SafetyBufferCents)
		cashScore = clampInt64(ratioBps, 0, 15000)
	} else if res.Cashflow12W.MinCashCents >= 0 {
		cashScore = 5000
	}

	// Penalty if net margin falls below healthy threshold.
	if res.ProjectedNetMarginValid && res.ProjectedNetMarginBps < th.HealthyMarginBps {
		marginScore -= (th.HealthyMarginBps - res.ProjectedNetMarginBps)
	}

	return tierBonus + profitScore + marginScore + cashScore
}

// ExportBriefResult returns executive Markdown and/or CSV output for sharing.
type ExportBriefResult struct {
	Title           string `json:"title"`
	Format          string `json:"format"` // "markdown" | "csv" | "both"
	Markdown        string `json:"markdown,omitempty"`
	CSV             string `json:"csv,omitempty"`
	RecommendedName string `json:"recommended_name"`
}

// BuildExecutiveBrief renders plain-Chinese Markdown and exact-decimal CSV reports.
func BuildExecutiveBrief(base BaselineModel, comp *ComparisonResult, single *SimulationResult, format string) ExportBriefResult {
	fmtMode := strings.ToLower(strings.TrimSpace(format))
	if fmtMode != "markdown" && fmtMode != "csv" && fmtMode != "both" {
		fmtMode = "both"
	}

	var title, recName string
	var rows []ScenarioComparisonItem
	if comp != nil {
		title = comp.Title
		recName = comp.RecommendedName
		rows = comp.Items
	} else if single != nil {
		title = fmt.Sprintf("%s · %s 推演简报", base.Name, single.ScenarioName)
		recName = single.ScenarioName
		beDelta := "N/A"
		if single.BreakEven.Reachable {
			beDelta = FormatSignedMoneyCents(single.BreakEven.DeltaVsBaselineCents, base.Currency)
		}
		rows = []ScenarioComparisonItem{
			{
				Rank:                    1,
				ScenarioName:            single.ScenarioName,
				ProjectedRevenueCents:   single.ProjectedRevenueCents,
				ProjectedRevenueDisplay: single.ProjectedRevenueDisplay,
				ProjectedProfitCents:    single.ProjectedNetProfitCents,
				ProjectedProfitDisplay:  single.ProjectedNetProfitDisplay,
				ProjectedMarginBps:      single.ProjectedNetMarginBps,
				ProjectedMarginPct:      single.ProjectedNetMarginPct,
				DeltaProfitCents:        single.DeltaProfitCents,
				DeltaProfitDisplay:      single.DeltaProfitDisplay,
				DeltaMarginBps:          single.DeltaMarginBps,
				DeltaMarginDisplay:      single.DeltaMarginDisplay,
				MinCashCents:            single.Cashflow12W.MinCashCents,
				MinCashDisplay:          single.Cashflow12W.MinCashDisplay,
				CashOutWeek:             single.Cashflow12W.CashOutWeek,
				BreakEvenRevenueCents:   single.BreakEven.RevenueCents,
				BreakEvenDeltaCents:     single.BreakEven.DeltaVsBaselineCents,
				BreakEvenDeltaDisplay:   beDelta,
				VerdictColor:            single.Verdict.Color,
				VerdictLabel:            single.Verdict.Label,
				Detail:                  *single,
			},
		}
	}

	out := ExportBriefResult{
		Title:           title,
		Format:          fmtMode,
		RecommendedName: recName,
	}

	if fmtMode == "markdown" || fmtMode == "both" {
		out.Markdown = renderBriefMarkdown(base, comp, rows, title)
	}
	if fmtMode == "csv" || fmtMode == "both" {
		out.CSV = renderBriefCSV(rows)
	}
	return out
}

func renderBriefMarkdown(base BaselineModel, comp *ComparisonResult, rows []ScenarioComparisonItem, title string) string {
	var b strings.Builder
	cur := normalizeCurrency(base.Currency)
	b.WriteString("# " + title + "\n\n")
	b.WriteString(fmt.Sprintf("- **主体与基线**：%s / %s（%s口径，结算币种 %s）\n",
		base.CompanyName, base.Name, periodLabelZh(base.PeriodType), cur))
	b.WriteString(fmt.Sprintf("- **基线核心盘面**：营收 %s｜采购成本 %s｜运费 %s｜固定开销 %s｜期初现金 %s｜应收 %d 天 / 应付 %d 天\n\n",
		FormatMoneyCents(base.RevenueCents, cur),
		FormatMoneyCents(base.UnitCostCents, cur),
		FormatMoneyCents(base.FreightCostCents, cur),
		FormatMoneyCents(base.FixedOverheadCents, cur),
		FormatMoneyCents(base.StartingCashCents, cur),
		base.ARDays, base.APDays))

	if comp != nil && comp.RecommendationNote != "" {
		b.WriteString("## 决策建议\n\n")
		b.WriteString(comp.RecommendationNote + "\n\n")
	}

	b.WriteString("## 方案测算对比\n\n")
	b.WriteString("| 排名 | 方案名称 | 预计净营收 | 预计净利 | 较基线净利差 | 预计净利率 | 盈亏平衡线 | 12周最低现金 | 风险结论 |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |\n")
	for _, r := range rows {
		cashNote := r.MinCashDisplay
		if r.CashOutWeek > 0 {
			cashNote = fmt.Sprintf("%s（第%d周断流）", r.MinCashDisplay, r.CashOutWeek)
		}
		b.WriteString(fmt.Sprintf("| #%d | %s | %s | %s | %s | %s | %s | %s | %s |\n",
			r.Rank, r.ScenarioName, r.ProjectedRevenueDisplay, r.ProjectedProfitDisplay,
			r.DeltaProfitDisplay, r.ProjectedMarginPct, r.Detail.BreakEven.RevenueDisplay,
			cashNote, r.VerdictLabel))
	}

	if len(rows) > 0 {
		top := rows[0].Detail
		b.WriteString("\n## 首选方案关键细节（" + top.ScenarioName + "）\n\n")
		b.WriteString("- " + top.Verdict.Headline + "\n")
		for _, reason := range top.Verdict.Reasons {
			b.WriteString("- 依据：" + reason + "\n")
		}
		for _, rec := range top.Verdict.Recommendations {
			b.WriteString("- 行动建议：" + rec + "\n")
		}
		if top.Sensitivity.MostSensitiveLabel != "" {
			b.WriteString(fmt.Sprintf("- 最大利润敏感因子：**%s**\n", top.Sensitivity.MostSensitiveLabel))
		}
	}
	return b.String()
}

func renderBriefCSV(rows []ScenarioComparisonItem) string {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{
		"排名",
		"方案名称",
		"预计净营收",
		"预计净利",
		"较基线净利差",
		"预计净利率",
		"盈亏平衡营收",
		"12周最低现金",
		"断流预警周",
		"风险结论",
	})
	for _, r := range rows {
		beVal := FormatDecimalCents(r.BreakEvenRevenueCents)
		if !r.Detail.BreakEven.Reachable {
			beVal = "N/A"
		}
		_ = w.Write([]string{
			strconv.Itoa(r.Rank),
			r.ScenarioName,
			FormatDecimalCents(r.ProjectedRevenueCents),
			FormatDecimalCents(r.ProjectedProfitCents),
			FormatDecimalCents(r.DeltaProfitCents),
			r.ProjectedMarginPct,
			beVal,
			FormatDecimalCents(r.MinCashCents),
			strconv.Itoa(r.CashOutWeek),
			r.VerdictLabel,
		})
	}
	w.Flush()
	return buf.String()
}
