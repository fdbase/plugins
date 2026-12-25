package main

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// MorningBriefRequest aggregates the full business snapshot to generate both
// a 60-second plain-language executive morning brief and a render-ready dashboard JSON.
type MorningBriefRequest struct {
	AsOfDate                 string                   `json:"as_of_date,omitempty"`
	CompanyName              string                   `json:"company_name,omitempty"`
	PeriodLabel              string                   `json:"period_label,omitempty"`
	Currency                 string                   `json:"currency,omitempty"`
	LowMarginThresholdBps    *int64                   `json:"low_margin_threshold_bps,omitempty"`
	StagnantDaysThreshold    *int                     `json:"stagnant_days_threshold,omitempty"`
	HighRiskOverdueDays      *int                     `json:"high_risk_overdue_days,omitempty"`
	ConsecutiveLossMinOrders *int                     `json:"consecutive_loss_min_orders,omitempty"`
	Orders                   []ProfitOrderInput       `json:"orders,omitempty"`
	Invoices                 []ReceivableInvoiceInput `json:"invoices,omitempty"`
	Inventory                []InventoryItemInput     `json:"inventory,omitempty"`
	Deliveries               []DeliveryOrderInput     `json:"deliveries,omitempty"`
	CustomerCredits          []CustomerCreditSnapshot `json:"customer_credits,omitempty"`
}

// DashboardKPICard is a render-ready top-level KPI card for the cockpit view.
type DashboardKPICard struct {
	ID           string `json:"id"`
	Label        string `json:"label"`
	ValueDisplay string `json:"value_display"`
	ValueCents   *int64 `json:"value_cents,omitempty"`
	ValueCount   *int   `json:"value_count,omitempty"`
	Unit         string `json:"unit,omitempty"`
	Status       string `json:"status"` // "green" | "yellow" | "red"
	Subtitle     string `json:"subtitle,omitempty"`
}

// DashboardChartPoint is a single data point in a chart series.
type DashboardChartPoint struct {
	Label        string `json:"label"`
	Value        int64  `json:"value"`
	ValueDisplay string `json:"value_display"`
	Status       string `json:"status,omitempty"`
}

// DashboardChartSpec is a render-ready declarative chart definition.
type DashboardChartSpec struct {
	ID         string                `json:"id"`
	Title      string                `json:"title"`
	ChartType  string                `json:"chart_type"` // "bar" | "donut" | "breakdown_bar"
	Unit       string                `json:"unit"`
	ValueScale string                `json:"value_scale"` // "cents" | "count"
	Points     []DashboardChartPoint `json:"points"`
}

// DashboardTableColumn defines one column in a render-ready detail table.
type DashboardTableColumn struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Align string `json:"align,omitempty"` // "left" | "right" | "center"
}

// DashboardTableSpec is a render-ready declarative detail table.
type DashboardTableSpec struct {
	ID      string                 `json:"id"`
	Title   string                 `json:"title"`
	Columns []DashboardTableColumn `json:"columns"`
	Rows    []map[string]any       `json:"rows"`
}

// DeclarativeDashboard is the complete render-ready structured cockpit payload.
type DeclarativeDashboard struct {
	SchemaVersion string               `json:"schema_version"`
	Title         string               `json:"title"`
	Subtitle      string               `json:"subtitle"`
	AsOfDate      string               `json:"as_of_date"`
	Currency      string               `json:"currency"`
	HealthSignal  string               `json:"health_signal"` // "green" | "yellow" | "red"
	Headline      string               `json:"headline"`
	KPICards      []DashboardKPICard   `json:"kpi_cards"`
	Charts        []DashboardChartSpec `json:"charts"`
	Tables        []DashboardTableSpec `json:"tables"`
}

// MorningBriefSections bundles the full drill-down results of every engine that ran.
type MorningBriefSections struct {
	Profit      *ProfitBreakdownResult   `json:"profit,omitempty"`
	Receivables *ReceivablesAgingResult  `json:"receivables,omitempty"`
	Inventory   *StagnantInventoryResult `json:"inventory,omitempty"`
	Alerts      *AnomalyAlertsResult     `json:"alerts,omitempty"`
}

// MorningBriefResult is the structured output of cockpit.morning_brief.
type MorningBriefResult struct {
	AsOfDate       string               `json:"as_of_date"`
	CompanyName    string               `json:"company_name"`
	PeriodLabel    string               `json:"period_label"`
	Currency       string               `json:"currency"`
	HealthSignal   string               `json:"health_signal"` // "green" | "yellow" | "red"
	Headline       string               `json:"headline"`
	MarkdownBrief  string               `json:"markdown_brief"`
	TopActionItems []string             `json:"top_action_items"`
	Dashboard      DeclarativeDashboard `json:"dashboard"`
	Sections       MorningBriefSections `json:"sections"`
}

// GenerateMorningBrief runs all applicable cockpit engines and compiles a 60-second
// plain-language executive brief plus a declarative dashboard JSON structure.
func GenerateMorningBrief(req MorningBriefRequest, defaults CockpitThresholds, now func() time.Time) (*MorningBriefResult, error) {
	if len(req.Orders) == 0 && len(req.Invoices) == 0 && len(req.Inventory) == 0 && len(req.Deliveries) == 0 {
		return nil, errors.New("at least one dataset (orders, invoices, inventory, or deliveries) is required")
	}
	asOf, err := ResolveAsOfDate(req.AsOfDate, now)
	if err != nil {
		return nil, fmt.Errorf("invalid as_of_date: %w", err)
	}
	asOfStr := asOf.Format("2006-01-02")
	currency := normalizeCurrency(firstNonEmpty(req.Currency, defaults.DefaultCurrency))
	company := firstNonEmpty(req.CompanyName, "本公司")
	period := firstNonEmpty(req.PeriodLabel, "截至 "+asOfStr)

	var sections MorningBriefSections
	if len(req.Orders) > 0 {
		pRes, err := AnalyzeProfitBreakdown(ProfitBreakdownRequest{
			Currency:              currency,
			LowMarginThresholdBps: req.LowMarginThresholdBps,
			GroupBy:               "all",
			Orders:                req.Orders,
		}, defaults)
		if err != nil {
			return nil, err
		}
		sections.Profit = pRes

		aRes, err := AnalyzeAnomalyAlerts(AnomalyAlertsRequest{
			AsOfDate:                 asOfStr,
			Currency:                 currency,
			LowMarginThresholdBps:    req.LowMarginThresholdBps,
			ConsecutiveLossMinOrders: req.ConsecutiveLossMinOrders,
			Orders:                   req.Orders,
			CustomerCredits:          req.CustomerCredits,
		}, defaults, now)
		if err != nil {
			return nil, err
		}
		sections.Alerts = aRes
	}

	if len(req.Invoices) > 0 {
		rRes, err := AnalyzeReceivablesAging(ReceivablesAgingRequest{
			AsOfDate:            asOfStr,
			Currency:            currency,
			HighRiskOverdueDays: req.HighRiskOverdueDays,
			Invoices:            req.Invoices,
		}, defaults, now)
		if err != nil {
			return nil, err
		}
		sections.Receivables = rRes
	}

	if len(req.Inventory) > 0 || len(req.Deliveries) > 0 {
		iRes, err := AnalyzeStagnantInventory(StagnantInventoryRequest{
			AsOfDate:              asOfStr,
			Currency:              currency,
			StagnantDaysThreshold: req.StagnantDaysThreshold,
			Inventory:             req.Inventory,
			Deliveries:            req.Deliveries,
		}, defaults, now)
		if err != nil {
			return nil, err
		}
		sections.Inventory = iRes
	}

	healthSignal := computeOverallHealthSignal(sections, defaults)
	headline := buildHeadline(company, period, healthSignal, sections)
	actions := buildTopActionItems(sections, currency)
	mdBrief := renderMarkdownMorningBrief(company, period, asOfStr, healthSignal, headline, sections, actions, currency)
	dashboard := buildDeclarativeDashboard(company, period, asOfStr, currency, healthSignal, headline, sections)

	return &MorningBriefResult{
		AsOfDate:       asOfStr,
		CompanyName:    company,
		PeriodLabel:    period,
		Currency:       currency,
		HealthSignal:   healthSignal,
		Headline:       headline,
		MarkdownBrief:  mdBrief,
		TopActionItems: actions,
		Dashboard:      dashboard,
		Sections:       sections,
	}, nil
}

func computeOverallHealthSignal(sec MorningBriefSections, defaults CockpitThresholds) string {
	if sec.Profit != nil && (sec.Profit.Summary.TrueNetProfitCents < 0 || sec.Profit.Summary.LossOrderCount > 0) {
		return "red"
	}
	if sec.Alerts != nil && sec.Alerts.Summary.CriticalCount > 0 {
		return "red"
	}
	if sec.Receivables != nil && sec.Receivables.HighRiskOverdueCents > 0 {
		return "red"
	}
	if sec.Inventory != nil && sec.Inventory.DeliverySummary.DelayedCount > 0 {
		return "yellow"
	}
	if sec.Profit != nil && sec.Profit.Summary.MarginValid && sec.Profit.Summary.TrueMarginBps < defaults.LowMarginThresholdBps {
		return "yellow"
	}
	if sec.Alerts != nil && sec.Alerts.Summary.HighCount > 0 {
		return "yellow"
	}
	if sec.Receivables != nil && sec.Receivables.TotalOverdueCents > 0 {
		return "yellow"
	}
	if sec.Inventory != nil && sec.Inventory.InventorySummary.StagnantValueCents > 0 {
		return "yellow"
	}
	return "green"
}

func buildHeadline(company, period, signal string, sec MorningBriefSections) string {
	signalWord := "经营稳健（绿灯）"
	switch signal {
	case "red":
		signalWord = "存在高危出血项，需今日拍板止血（红灯）"
	case "yellow":
		signalWord = "整体盈利但有隐性风险需盯防（黄灯）"
	}
	parts := []string{fmt.Sprintf("%s（%s）：%s", company, period, signalWord)}
	if sec.Profit != nil {
		parts = append(parts, fmt.Sprintf("真实净毛利 %s（毛利率 %s）", sec.Profit.Summary.TrueNetProfitDisplay, sec.Profit.Summary.TrueMarginPct))
	}
	if sec.Receivables != nil && sec.Receivables.TotalOverdueCents > 0 {
		parts = append(parts, fmt.Sprintf("逾期应收 %s", sec.Receivables.TotalOverdueDisplay))
	}
	if sec.Inventory != nil && sec.Inventory.InventorySummary.StagnantValueCents > 0 {
		parts = append(parts, fmt.Sprintf("呆滞库存压款 %s", sec.Inventory.InventorySummary.StagnantValueDisplay))
	}
	return strings.Join(parts, "；") + "。"
}

func buildTopActionItems(sec MorningBriefSections, currency string) []string {
	actions := make([]string, 0, 5)
	if sec.Alerts != nil {
		for _, a := range sec.Alerts.Alerts {
			if len(actions) >= 3 {
				break
			}
			if a.Severity == "critical" || a.Severity == "high" {
				actions = append(actions, fmt.Sprintf("[%s] %s — %s", localizeSeverity(a.Severity), a.Title, a.SuggestedAction))
			}
		}
	}
	if sec.Receivables != nil && len(sec.Receivables.TopRiskCustomers) > 0 {
		top := sec.Receivables.TopRiskCustomers[0]
		actions = append(actions, fmt.Sprintf("[催收] 重点追讨客户「%s」逾期欠款 %s（最长已超期 %d 天，单据：%s）。", top.CustomerName, top.TotalOverdueDisplay, top.MaxOverdueDays, strings.Join(top.OverdueInvoiceIDs, "、")))
	}
	if sec.Inventory != nil && len(sec.Inventory.DelayedDeliveries) > 0 {
		d := sec.Inventory.DelayedDeliveries[0]
		actions = append(actions, fmt.Sprintf("[保交付] 立即督办超期订单 %s（客户「%s」，金额 %s，已延误 %d 天）。", d.OrderID, d.CustomerName, d.OrderValueDisplay, d.OverdueDays))
	} else if sec.Inventory != nil && len(sec.Inventory.StagnantItems) > 0 {
		s := sec.Inventory.StagnantItems[0]
		actions = append(actions, fmt.Sprintf("[清库存] 重点消化呆滞料 %s（%s），已 %d 天未动销，占用资金 %s。", s.SKU, s.ProductName, s.DaysIdle, FormatMoneyCents(s.StockValueCents, currency)))
	}
	if len(actions) == 0 {
		actions = append(actions, "当前毛利、回款与履约指标均在安全范围内，保持日常周度复盘即可。")
	}
	return actions
}

func renderMarkdownMorningBrief(
	company, period, asOfStr, signal, headline string,
	sec MorningBriefSections,
	actions []string,
	currency string,
) string {
	var b strings.Builder
	badge := "🟢 绿灯"
	switch signal {
	case "red":
		badge = "🔴 红灯"
	case "yellow":
		badge = "🟡 黄灯"
	}
	fmt.Fprintf(&b, "# %s · 老板 60 秒经营晨报（%s）\n\n", company, asOfStr)
	fmt.Fprintf(&b, "**总评：%s** | 统计区间：%s\n\n", badge, period)
	fmt.Fprintf(&b, "> %s\n\n", headline)

	b.WriteString("## 一、核心经营数字\n\n")
	if sec.Profit != nil {
		ps := sec.Profit.Summary
		fmt.Fprintf(&b, "- **真实到手净毛利**：**%s**（真实毛利率 **%s**，共 %d 单；其中亏损红灯 **%d** 单、低毛利黄灯 **%d** 单）\n",
			ps.TrueNetProfitDisplay, ps.TrueMarginPct, ps.OrderCount, ps.LossOrderCount, ps.LowMarginOrderCount)
		fmt.Fprintf(&b, "- **净收入与隐性费用**：毛收入 %s → 净收入 **%s**；账面毛利 %s（%s），但被海运、退货、返点、汇损与杂费吃掉 **%s**\n",
			ps.GrossRevenueDisplay, ps.NetRevenueDisplay, FormatMoneyCents(ps.BookGrossProfitCents, currency), ps.BookMarginPct, ps.HiddenLeakageDisplay)
	}
	if sec.Receivables != nil {
		rs := sec.Receivables
		fmt.Fprintf(&b, "- **应收与逾期资金**：未收总额 **%s**，其中逾期 **%s**（逾期占比 %s），超 %d 天高危逾期 **%s**\n",
			rs.TotalReceivablesDisplay, rs.TotalOverdueDisplay, rs.OverdueRatePct, rs.HighRiskOverdueDays, rs.HighRiskOverdueDisplay)
	}
	if sec.Inventory != nil {
		is := sec.Inventory.InventorySummary
		ds := sec.Inventory.DeliverySummary
		if is.TotalSKUCount > 0 {
			fmt.Fprintf(&b, "- **呆滞库存压款**：%d 个 SKU 超过 %d 天未动销，占用资金 **%s**（占总库存 %s）\n",
				is.StagnantSKUCount, sec.Inventory.StagnantDaysThreshold, is.StagnantValueDisplay, is.StagnantSharePct)
		}
		if ds.TrackedOrderCount > 0 {
			fmt.Fprintf(&b, "- **交付履约雷达**：已超期 **%d** 单（涉资 %s），临期高风险 **%d** 单（涉资 %s）\n",
				ds.DelayedCount, ds.DelayedValueDisplay, ds.AtRiskCount, ds.AtRiskValueDisplay)
		}
	}

	b.WriteString("\n## 二、今日必盯风险清单\n\n")
	riskPrinted := 0
	if sec.Alerts != nil && len(sec.Alerts.Alerts) > 0 {
		for _, a := range sec.Alerts.Alerts {
			if riskPrinted >= 5 {
				break
			}
			fmt.Fprintf(&b, "%d. **[%s] %s**：%s（影响金额：%s）\n", riskPrinted+1, localizeSeverity(a.Severity), a.Title, a.Summary, a.ImpactDisplay)
			riskPrinted++
		}
	}
	if riskPrinted == 0 {
		b.WriteString("今日无红灯或高危异常订单。\n")
	}

	if sec.Receivables != nil && len(sec.Receivables.TopRiskCustomers) > 0 {
		b.WriteString("\n## 三、重点催收逾期客户 Top 榜\n\n")
		limit := len(sec.Receivables.TopRiskCustomers)
		if limit > 5 {
			limit = 5
		}
		for i := 0; i < limit; i++ {
			c := sec.Receivables.TopRiskCustomers[i]
			fmt.Fprintf(&b, "%d. **%s**：逾期 **%s**（高危逾期 %s，最长超期 %d 天，单据：%s）\n",
				i+1, c.CustomerName, c.TotalOverdueDisplay, c.HighRiskOverdueDisplay, c.MaxOverdueDays, strings.Join(c.OverdueInvoiceIDs, "、"))
		}
	}

	b.WriteString("\n## 四、建议老板今日拍板事项\n\n")
	for i, act := range actions {
		fmt.Fprintf(&b, "%d. %s\n", i+1, act)
	}
	return b.String()
}

func buildDeclarativeDashboard(
	company, period, asOfStr, currency, signal, headline string,
	sec MorningBriefSections,
) DeclarativeDashboard {
	kpis := make([]DashboardKPICard, 0, 6)
	charts := make([]DashboardChartSpec, 0, 4)
	tables := make([]DashboardTableSpec, 0, 4)

	if sec.Profit != nil {
		ps := sec.Profit.Summary
		netRev := ps.NetRevenueCents
		trueProfit := ps.TrueNetProfitCents
		leak := ps.HiddenCostLeakageCents
		profitStatus := "green"
		if trueProfit < 0 || ps.LossOrderCount > 0 {
			profitStatus = "red"
		} else if ps.LowMarginOrderCount > 0 {
			profitStatus = "yellow"
		}
		kpis = append(kpis,
			DashboardKPICard{
				ID:           "kpi_net_revenue",
				Label:        "订单净收入",
				ValueDisplay: ps.NetRevenueDisplay,
				ValueCents:   &netRev,
				Unit:         currency,
				Status:       "green",
				Subtitle:     fmt.Sprintf("共 %d 笔订单，毛收入 %s", ps.OrderCount, ps.GrossRevenueDisplay),
			},
			DashboardKPICard{
				ID:           "kpi_true_net_profit",
				Label:        "真实到手净毛利",
				ValueDisplay: ps.TrueNetProfitDisplay,
				ValueCents:   &trueProfit,
				Unit:         currency,
				Status:       profitStatus,
				Subtitle:     fmt.Sprintf("真实毛利率 %s（账面 %s），亏损 %d 单", ps.TrueMarginPct, ps.BookMarginPct, ps.LossOrderCount),
			},
			DashboardKPICard{
				ID:           "kpi_hidden_leakage",
				Label:        "隐性费用吞噬",
				ValueDisplay: ps.HiddenLeakageDisplay,
				ValueCents:   &leak,
				Unit:         currency,
				Status:       leakageStatus(ps.HiddenCostLeakageCents, ps.BookGrossProfitCents),
				Subtitle:     "海运物流 + 退货退款 + 客户返点 + 汇损 + 杂费",
			},
		)

		// Chart 1: Customer True Profit Comparison Bar Chart
		custPoints := make([]DashboardChartPoint, 0, len(sec.Profit.ByCustomer))
		for _, c := range sec.Profit.ByCustomer {
			custPoints = append(custPoints, DashboardChartPoint{
				Label:        c.Name,
				Value:        c.TrueNetProfitCents,
				ValueDisplay: c.TrueNetProfitDisplay,
				Status:       c.Status,
			})
		}
		charts = append(charts, DashboardChartSpec{
			ID:         "chart_customer_true_profit",
			Title:      "各客户真实净毛利对比",
			ChartType:  "bar",
			Unit:       currency,
			ValueScale: "cents",
			Points:     custPoints,
		})

		// Chart 2: Pass-Through Cost Composition Donut
		costItems := []struct {
			label string
			val   int64
		}{
			{"采购/制造成本", ps.ProcurementCostCents},
			{"海运/物流费", ps.FreightCostCents},
			{"退货退款", ps.ReturnRefundCents},
			{"客户返点", ps.CustomerRebateCents},
			{"汇率损失", maxInt64(ps.FXLossCents, 0)},
			{"委外/包材杂费", ps.MiscCostCents},
		}
		costPoints := make([]DashboardChartPoint, 0, len(costItems))
		for _, ci := range costItems {
			if ci.val <= 0 {
				continue
			}
			costPoints = append(costPoints, DashboardChartPoint{
				Label:        ci.label,
				Value:        ci.val,
				ValueDisplay: FormatMoneyCents(ci.val, currency),
			})
		}
		charts = append(charts, DashboardChartSpec{
			ID:         "chart_cost_breakdown",
			Title:      "全成本穿透构成",
			ChartType:  "donut",
			Unit:       currency,
			ValueScale: "cents",
			Points:     costPoints,
		})

		// Table 1: Loss & Low Margin Orders
		orderRows := make([]map[string]any, 0)
		for _, l := range sec.Profit.ByOrder {
			if !l.IsLoss && !l.IsLowMargin {
				continue
			}
			orderRows = append(orderRows, map[string]any{
				"order_id":        l.OrderID,
				"customer_name":   l.CustomerName,
				"product_name":    l.ProductName,
				"salesperson":     l.SalespersonName,
				"net_revenue":     l.NetRevenueDisplay,
				"true_net_profit": l.TrueNetProfitDisplay,
				"true_margin_pct": l.TrueMarginPct,
				"primary_driver":  l.PrimaryCostDriver,
				"status":          l.Status,
			})
		}
		tables = append(tables, DashboardTableSpec{
			ID:    "table_abnormal_margin_orders",
			Title: "亏损与低毛利异常订单明细",
			Columns: []DashboardTableColumn{
				{Key: "order_id", Label: "订单号", Align: "left"},
				{Key: "customer_name", Label: "客户", Align: "left"},
				{Key: "product_name", Label: "产品", Align: "left"},
				{Key: "salesperson", Label: "业务员", Align: "left"},
				{Key: "net_revenue", Label: "净收入", Align: "right"},
				{Key: "true_net_profit", Label: "真实净毛利", Align: "right"},
				{Key: "true_margin_pct", Label: "真实毛利率", Align: "right"},
				{Key: "primary_driver", Label: "主要失血点", Align: "left"},
				{Key: "status", Label: "信号灯", Align: "center"},
			},
			Rows: orderRows,
		})
	}

	if sec.Receivables != nil {
		rs := sec.Receivables
		overdueAmt := rs.TotalOverdueCents
		arStatus := "green"
		if rs.HighRiskOverdueCents > 0 {
			arStatus = "red"
		} else if rs.TotalOverdueCents > 0 {
			arStatus = "yellow"
		}
		kpis = append(kpis, DashboardKPICard{
			ID:           "kpi_overdue_receivables",
			Label:        "逾期应收账款",
			ValueDisplay: rs.TotalOverdueDisplay,
			ValueCents:   &overdueAmt,
			Unit:         currency,
			Status:       arStatus,
			Subtitle:     fmt.Sprintf("应收总额 %s（逾期占比 %s），高危逾期 %s", rs.TotalReceivablesDisplay, rs.OverdueRatePct, rs.HighRiskOverdueDisplay),
		})

		// Chart 3: Receivables Aging 5-Bucket Bar Chart
		agePoints := make([]DashboardChartPoint, 0, len(rs.Buckets))
		for _, bk := range rs.Buckets {
			st := "green"
			if bk.RiskLevel == "critical" || bk.RiskLevel == "high" {
				st = "red"
			} else if bk.RiskLevel == "medium" || bk.RiskLevel == "low" {
				st = "yellow"
			}
			agePoints = append(agePoints, DashboardChartPoint{
				Label:        bk.Label,
				Value:        bk.AmountCents,
				ValueDisplay: bk.AmountDisplay,
				Status:       st,
			})
		}
		charts = append(charts, DashboardChartSpec{
			ID:         "chart_receivables_aging",
			Title:      "应收账款五档账龄分布",
			ChartType:  "bar",
			Unit:       currency,
			ValueScale: "cents",
			Points:     agePoints,
		})

		// Table 2: High-Risk Overdue Customers
		custRows := make([]map[string]any, 0, len(rs.TopRiskCustomers))
		for _, c := range rs.TopRiskCustomers {
			custRows = append(custRows, map[string]any{
				"customer_name":      c.CustomerName,
				"total_overdue":      c.TotalOverdueDisplay,
				"high_risk_overdue":  c.HighRiskOverdueDisplay,
				"max_overdue_days":   c.MaxOverdueDays,
				"overdue_invoices":   strings.Join(c.OverdueInvoiceIDs, ", "),
				"risk_level":         c.RiskLevel,
			})
		}
		tables = append(tables, DashboardTableSpec{
			ID:    "table_top_overdue_customers",
			Title: "高危逾期客户 Top 榜",
			Columns: []DashboardTableColumn{
				{Key: "customer_name", Label: "客户名称", Align: "left"},
				{Key: "total_overdue", Label: "逾期总额", Align: "right"},
				{Key: "high_risk_overdue", Label: "高危逾期金额", Align: "right"},
				{Key: "max_overdue_days", Label: "最长逾期(天)", Align: "right"},
				{Key: "overdue_invoices", Label: "涉及单据", Align: "left"},
				{Key: "risk_level", Label: "风险等级", Align: "center"},
			},
			Rows: custRows,
		})
	}

	if sec.Inventory != nil {
		is := sec.Inventory.InventorySummary
		ds := sec.Inventory.DeliverySummary
		if is.TotalSKUCount > 0 {
			stagVal := is.StagnantValueCents
			stStatus := "green"
			if is.StagnantShareBps >= 2000 {
				stStatus = "red"
			} else if is.StagnantValueCents > 0 {
				stStatus = "yellow"
			}
			kpis = append(kpis, DashboardKPICard{
				ID:           "kpi_stagnant_inventory",
				Label:        "呆滞库存占款",
				ValueDisplay: is.StagnantValueDisplay,
				ValueCents:   &stagVal,
				Unit:         currency,
				Status:       stStatus,
				Subtitle:     fmt.Sprintf("%d/%d 个 SKU 呆滞（占比 %s）", is.StagnantSKUCount, is.TotalSKUCount, is.StagnantSharePct),
			})

			tierPoints := make([]DashboardChartPoint, 0, len(is.AgeTiers))
			for _, t := range is.AgeTiers {
				tierPoints = append(tierPoints, DashboardChartPoint{
					Label:        t.Label,
					Value:        t.ValueCents,
					ValueDisplay: t.ValueDisplay,
				})
			}
			charts = append(charts, DashboardChartSpec{
				ID:         "chart_stagnant_age_tiers",
				Title:      "呆滞库存未动销时长分布",
				ChartType:  "breakdown_bar",
				Unit:       currency,
				ValueScale: "cents",
				Points:     tierPoints,
			})
		}

		if ds.TrackedOrderCount > 0 {
			delayedCnt := ds.DelayedCount
			delStatus := "green"
			if ds.DelayedCount > 0 {
				delStatus = "red"
			} else if ds.AtRiskCount > 0 {
				delStatus = "yellow"
			}
			kpis = append(kpis, DashboardKPICard{
				ID:           "kpi_delayed_deliveries",
				Label:        "延期交付订单",
				ValueDisplay: fmt.Sprintf("%d 单", ds.DelayedCount),
				ValueCount:   &delayedCnt,
				Unit:         "单",
				Status:       delStatus,
				Subtitle:     fmt.Sprintf("已延误涉资 %s；临期高风险 %d 单（%s）", ds.DelayedValueDisplay, ds.AtRiskCount, ds.AtRiskValueDisplay),
			})
		}

		invRows := make([]map[string]any, 0, len(sec.Inventory.StagnantItems))
		for _, item := range sec.Inventory.StagnantItems {
			invRows = append(invRows, map[string]any{
				"sku":              item.SKU,
				"product_name":     item.ProductName,
				"warehouse":        item.Warehouse,
				"quantity":         item.Quantity,
				"days_idle":        item.DaysIdle,
				"stock_value":      item.StockValueDisplay,
				"suggested_action": item.SuggestedAction,
			})
		}
		if len(invRows) > 0 {
			tables = append(tables, DashboardTableSpec{
				ID:    "table_stagnant_inventory",
				Title: "呆滞库存明细清单",
				Columns: []DashboardTableColumn{
					{Key: "sku", Label: "物料/SKU", Align: "left"},
					{Key: "product_name", Label: "品名", Align: "left"},
					{Key: "warehouse", Label: "仓库", Align: "left"},
					{Key: "quantity", Label: "库存数", Align: "right"},
					{Key: "days_idle", Label: "未动销(天)", Align: "right"},
					{Key: "stock_value", Label: "占用资金", Align: "right"},
					{Key: "suggested_action", Label: "处置建议", Align: "left"},
				},
				Rows: invRows,
			})
		}
	}

	if sec.Alerts != nil && len(sec.Alerts.Alerts) > 0 {
		alertRows := make([]map[string]any, 0, len(sec.Alerts.Alerts))
		for _, a := range sec.Alerts.Alerts {
			alertRows = append(alertRows, map[string]any{
				"alert_id":         a.AlertID,
				"severity":         localizeSeverity(a.Severity),
				"title":            a.Title,
				"order_ids":        strings.Join(a.OrderIDs, ", "),
				"impact":           a.ImpactDisplay,
				"suggested_action": a.SuggestedAction,
			})
		}
		tables = append(tables, DashboardTableSpec{
			ID:    "table_risk_alerts",
			Title: "风控异常告警台账",
			Columns: []DashboardTableColumn{
				{Key: "alert_id", Label: "告警编号", Align: "left"},
				{Key: "severity", Label: "等级", Align: "center"},
				{Key: "title", Label: "风险事项", Align: "left"},
				{Key: "order_ids", Label: "关联订单", Align: "left"},
				{Key: "impact", Label: "影响金额", Align: "right"},
				{Key: "suggested_action", Label: "建议动作", Align: "left"},
			},
			Rows: alertRows,
		})
	}

	return DeclarativeDashboard{
		SchemaVersion: "cockpit.dashboard/v1",
		Title:         fmt.Sprintf("%s · 老板真实毛利驾驶舱", company),
		Subtitle:      fmt.Sprintf("%s · 基准日 %s", period, asOfStr),
		AsOfDate:      asOfStr,
		Currency:      currency,
		HealthSignal:  signal,
		Headline:      headline,
		KPICards:      kpis,
		Charts:        charts,
		Tables:        tables,
	}
}

func leakageStatus(leakCents, bookProfitCents int64) string {
	if leakCents <= 0 {
		return "green"
	}
	if bookProfitCents <= 0 || leakCents*2 >= bookProfitCents {
		return "red"
	}
	if leakCents*4 >= bookProfitCents {
		return "yellow"
	}
	return "green"
}

func localizeSeverity(sev string) string {
	switch sev {
	case "critical":
		return "红灯高危"
	case "high":
		return "橙灯预警"
	case "medium":
		return "黄灯关注"
	default:
		return sev
	}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
