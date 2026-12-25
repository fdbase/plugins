package main

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// CustomerCreditSnapshot captures a customer's credit limit and current AR balance
// for detecting abnormal credit-overrun shipment releases.
type CustomerCreditSnapshot struct {
	CustomerID             string    `json:"customer_id"`
	CustomerName           string    `json:"customer_name,omitempty"`
	CreditLimitCents       *int64    `json:"credit_limit_cents,omitempty"`
	CreditLimit            FlexCents `json:"credit_limit,omitempty"`
	CurrentARBalanceCents  *int64    `json:"current_ar_balance_cents,omitempty"`
	CurrentARBalance       FlexCents `json:"current_ar_balance,omitempty"`
	Overdue90PlusCents     *int64    `json:"overdue_90_plus_cents,omitempty"`
	Overdue90Plus          FlexCents `json:"overdue_90_plus,omitempty"`
}

// AnomalyAlertsRequest is the input for cockpit.anomaly_alerts.
type AnomalyAlertsRequest struct {
	AsOfDate                 string                   `json:"as_of_date,omitempty"`
	Currency                 string                   `json:"currency,omitempty"`
	LowMarginThresholdBps    *int64                   `json:"low_margin_threshold_bps,omitempty"`
	ConsecutiveLossMinOrders *int                     `json:"consecutive_loss_min_orders,omitempty"`
	Orders                   []ProfitOrderInput       `json:"orders"`
	CustomerCredits          []CustomerCreditSnapshot `json:"customer_credits,omitempty"`
}

// RiskAlert represents a concrete, evidence-backed executive risk warning.
type RiskAlert struct {
	AlertID         string         `json:"alert_id"`
	RuleCode        string         `json:"rule_code"` // loss_order | low_margin_order | consecutive_loss_customer | credit_overrun_shipment | overdue_customer_shipment | high_cost_leakage
	Severity        string         `json:"severity"`  // critical | high | medium
	Title           string         `json:"title"`
	Summary         string         `json:"summary"`
	CustomerID      string         `json:"customer_id,omitempty"`
	CustomerName    string         `json:"customer_name,omitempty"`
	SalespersonName string         `json:"salesperson_name,omitempty"`
	OrderIDs        []string       `json:"order_ids"`
	ImpactCents     int64          `json:"impact_cents"`
	ImpactDisplay   string         `json:"impact_display"`
	Evidence        map[string]any `json:"evidence"`
	SuggestedAction string         `json:"suggested_action"`
}

// AnomalyAlertsSummary aggregates alert counts and financial exposure.
type AnomalyAlertsSummary struct {
	TotalAlerts         int    `json:"total_alerts"`
	CriticalCount       int    `json:"critical_count"`
	HighCount           int    `json:"high_count"`
	MediumCount         int    `json:"medium_count"`
	AffectedOrderCount  int    `json:"affected_order_count"`
	TotalExposureCents  int64  `json:"total_exposure_cents"`
	TotalExposureDisp   string `json:"total_exposure_display"`
}

// AnomalyAlertsResult is the structured output of cockpit.anomaly_alerts.
type AnomalyAlertsResult struct {
	AsOfDate                 string               `json:"as_of_date"`
	Currency                 string               `json:"currency"`
	LowMarginThresholdBps    int64                `json:"low_margin_threshold_bps"`
	LowMarginThresholdPct    string               `json:"low_margin_threshold_pct"`
	ConsecutiveLossMinOrders int                  `json:"consecutive_loss_min_orders"`
	Summary                  AnomalyAlertsSummary `json:"summary"`
	Alerts                   []RiskAlert          `json:"alerts"`
}

const (
	RuleLossOrder               = "loss_order"
	RuleLowMarginOrder          = "low_margin_order"
	RuleConsecutiveLossCustomer = "consecutive_loss_customer"
	RuleCreditOverrunShipment   = "credit_overrun_shipment"
	RuleOverdueCustomerShipment = "overdue_customer_shipment"
	RuleHighCostLeakage         = "high_cost_leakage"
)

// AnalyzeAnomalyAlerts scans orders and customer credit envelopes for loss orders,
// low-margin breaches, consecutive-loss customers, abnormal credit-overrun shipments,
// and severe hidden-cost erosion.
func AnalyzeAnomalyAlerts(req AnomalyAlertsRequest, defaults CockpitThresholds, now func() time.Time) (*AnomalyAlertsResult, error) {
	if len(req.Orders) == 0 {
		return nil, errors.New("orders must not be empty")
	}
	asOf, err := ResolveAsOfDate(req.AsOfDate, now)
	if err != nil {
		return nil, fmt.Errorf("invalid as_of_date: %w", err)
	}
	currency := normalizeCurrency(firstNonEmpty(req.Currency, defaults.DefaultCurrency))

	lowMarginBps := defaults.LowMarginThresholdBps
	if req.LowMarginThresholdBps != nil {
		if *req.LowMarginThresholdBps < 0 || *req.LowMarginThresholdBps > 10000 {
			return nil, fmt.Errorf("low_margin_threshold_bps must be between 0 and 10000, got %d", *req.LowMarginThresholdBps)
		}
		lowMarginBps = *req.LowMarginThresholdBps
	}

	consecMin := defaults.ConsecutiveLossMinOrders
	if req.ConsecutiveLossMinOrders != nil {
		if *req.ConsecutiveLossMinOrders < 2 || *req.ConsecutiveLossMinOrders > 50 {
			return nil, fmt.Errorf("consecutive_loss_min_orders must be between 2 and 50, got %d", *req.ConsecutiveLossMinOrders)
		}
		consecMin = *req.ConsecutiveLossMinOrders
	}

	// Run exact profit engine first to guarantee 100% consistent cent-level numbers.
	profitRes, err := AnalyzeProfitBreakdown(ProfitBreakdownRequest{
		Currency:              currency,
		LowMarginThresholdBps: &lowMarginBps,
		GroupBy:               "order",
		Orders:                req.Orders,
	}, defaults)
	if err != nil {
		return nil, err
	}

	lineByOrder := make(map[string]OrderProfitLine, len(profitRes.ByOrder))
	for _, l := range profitRes.ByOrder {
		lineByOrder[l.OrderID] = l
	}

	// Index optional customer credit snapshots by customer_id (and name fallback).
	type creditInfo struct {
		limitCents        int64
		arBalanceCents    int64
		overdue90PlusCents int64
	}
	creditMap := make(map[string]creditInfo, len(req.CustomerCredits))
	for _, cc := range req.CustomerCredits {
		cid, _ := normalizeDimension(cc.CustomerID, cc.CustomerName, "")
		if cid == "" {
			continue
		}
		creditMap[cid] = creditInfo{
			limitCents:         resolveCents(cc.CreditLimitCents, cc.CreditLimit),
			arBalanceCents:     resolveCents(cc.CurrentARBalanceCents, cc.CurrentARBalance),
			overdue90PlusCents: resolveCents(cc.Overdue90PlusCents, cc.Overdue90Plus),
		}
	}

	alerts := make([]RiskAlert, 0)
	affectedOrders := make(map[string]struct{})
	var totalExposure int64

	// Group order profit lines per customer to detect consecutive loss streaks.
	type custOrderRec struct {
		line OrderProfitLine
		seq  int
	}
	byCustomer := make(map[string][]custOrderRec)

	for idx, ord := range req.Orders {
		oid := strings.TrimSpace(ord.OrderID)
		line := lineByOrder[oid]
		byCustomer[line.CustomerID] = append(byCustomer[line.CustomerID], custOrderRec{line: line, seq: idx})

		// Rule 1: Direct Loss Order (red light)
		if line.IsLoss {
			lossAbs := -line.TrueNetProfitCents
			affectedOrders[oid] = struct{}{}
			totalExposure += lossAbs
			alerts = append(alerts, RiskAlert{
				AlertID:         fmt.Sprintf("ALR-LOSS-%s", oid),
				RuleCode:        RuleLossOrder,
				Severity:        "critical",
				Title:           fmt.Sprintf("亏损订单红灯：%s", oid),
				Summary:         fmt.Sprintf("订单 %s（客户 %s，产品 %s）真实净毛利为 %s（毛利率 %s），主要失血点为「%s」。", oid, line.CustomerName, line.ProductName, line.TrueNetProfitDisplay, line.TrueMarginPct, line.PrimaryCostDriver),
				CustomerID:      line.CustomerID,
				CustomerName:    line.CustomerName,
				SalespersonName: line.SalespersonName,
				OrderIDs:        []string{oid},
				ImpactCents:     lossAbs,
				ImpactDisplay:   FormatMoneyCents(lossAbs, currency),
				Evidence: map[string]any{
					"order_id":                  oid,
					"gross_revenue_cents":       line.GrossRevenueCents,
					"net_revenue_cents":         line.NetRevenueCents,
					"total_cost_cents":          line.TotalCostCents,
					"book_gross_profit_cents":   line.BookGrossProfitCents,
					"true_net_profit_cents":     line.TrueNetProfitCents,
					"hidden_cost_leakage_cents": line.HiddenCostLeakageCents,
					"true_margin_bps":           line.TrueMarginBps,
					"true_margin_pct":           line.TrueMarginPct,
					"primary_cost_driver":       line.PrimaryCostDriver,
				},
				SuggestedAction: fmt.Sprintf("立即复盘订单 %s 报价底线与%s分摊规则，未结返点或后续同款报价须重新核价。", oid, line.PrimaryCostDriver),
			})
		} else if line.IsLowMargin {
			// Rule 2: Below Low-Margin Threshold (yellow/high alert)
			gapBps := lowMarginBps - line.TrueMarginBps
			if !line.MarginValid {
				gapBps = lowMarginBps
			}
			// Profit shortfall relative to target margin: targetProfit - actualProfit
			shortfall := int64(0)
			if line.NetRevenueCents > 0 {
				targetProfit := (line.NetRevenueCents * lowMarginBps) / 10000
				if targetProfit > line.TrueNetProfitCents {
					shortfall = targetProfit - line.TrueNetProfitCents
				}
			}
			affectedOrders[oid] = struct{}{}
			totalExposure += shortfall
			alerts = append(alerts, RiskAlert{
				AlertID:         fmt.Sprintf("ALR-LOWM-%s", oid),
				RuleCode:        RuleLowMarginOrder,
				Severity:        "high",
				Title:           fmt.Sprintf("低毛利破线预警：%s", oid),
				Summary:         fmt.Sprintf("订单 %s（客户 %s）真实毛利率仅 %s，低于警戒线 %s（差 %s），距目标毛利少赚 %s。", oid, line.CustomerName, line.TrueMarginPct, FormatBpsPercent(lowMarginBps, true), FormatBpsPercent(gapBps, true), FormatMoneyCents(shortfall, currency)),
				CustomerID:      line.CustomerID,
				CustomerName:    line.CustomerName,
				SalespersonName: line.SalespersonName,
				OrderIDs:        []string{oid},
				ImpactCents:     shortfall,
				ImpactDisplay:   FormatMoneyCents(shortfall, currency),
				Evidence: map[string]any{
					"order_id":                 oid,
					"net_revenue_cents":        line.NetRevenueCents,
					"true_net_profit_cents":    line.TrueNetProfitCents,
					"true_margin_bps":          line.TrueMarginBps,
					"true_margin_pct":          line.TrueMarginPct,
					"low_margin_threshold_bps": lowMarginBps,
					"margin_gap_bps":           gapBps,
					"profit_shortfall_cents":   shortfall,
					"primary_cost_driver":      line.PrimaryCostDriver,
				},
				SuggestedAction: fmt.Sprintf("核查业务员 %s 对客户 %s 的折扣与%s审批记录，下一单前上调底价。", line.SalespersonName, line.CustomerName, line.PrimaryCostDriver),
			})
		}

		// Rule 5: Severe Hidden Cost Leakage ("账面赚、实际被隐性费用吃掉一半以上")
		if !line.IsLoss && line.BookGrossProfitCents > 0 && line.HiddenCostLeakageCents > 0 && line.HiddenCostLeakageCents*2 >= line.BookGrossProfitCents {
			leakShareBps, valid := CalcRatioBps(line.HiddenCostLeakageCents, line.BookGrossProfitCents)
			affectedOrders[oid] = struct{}{}
			alerts = append(alerts, RiskAlert{
				AlertID:         fmt.Sprintf("ALR-LEAK-%s", oid),
				RuleCode:        RuleHighCostLeakage,
				Severity:        "medium",
				Title:           fmt.Sprintf("隐性成本吞噬告警：%s", oid),
				Summary:         fmt.Sprintf("订单 %s 账面毛利 %s，但被海运/退货/返点/汇损/杂费吃掉 %s（占账面毛利 %s），实际仅剩 %s。", oid, FormatMoneyCents(line.BookGrossProfitCents, currency), FormatMoneyCents(line.HiddenCostLeakageCents, currency), FormatBpsPercent(leakShareBps, valid), line.TrueNetProfitDisplay),
				CustomerID:      line.CustomerID,
				CustomerName:    line.CustomerName,
				SalespersonName: line.SalespersonName,
				OrderIDs:        []string{oid},
				ImpactCents:     line.HiddenCostLeakageCents,
				ImpactDisplay:   FormatMoneyCents(line.HiddenCostLeakageCents, currency),
				Evidence: map[string]any{
					"order_id":                  oid,
					"book_gross_profit_cents":   line.BookGrossProfitCents,
					"true_net_profit_cents":     line.TrueNetProfitCents,
					"hidden_cost_leakage_cents": line.HiddenCostLeakageCents,
					"leakage_share_bps":         leakShareBps,
					"freight_cost_cents":        line.FreightCostCents,
					"return_refund_cents":       line.ReturnRefundCents,
					"customer_rebate_cents":     line.CustomerRebateCents,
					"fx_loss_cents":             line.FXLossCents,
					"misc_cost_cents":           line.MiscCostCents,
				},
				SuggestedAction: fmt.Sprintf("排查订单 %s 的「%s」是否异常偏高，并把隐性费用前置纳入报价测算。", oid, line.PrimaryCostDriver),
			})
		}

		// Rule 4: Credit-Overrun Shipment / Abnormal Release Detection
		isShipped := isOrderShipped(ord)
		if isShipped {
			creditLimit := resolveCents(ord.CustomerCreditLimitCents, ord.CustomerCreditLimit)
			arBalance := resolveCents(ord.CustomerARBalanceCents, ord.CustomerARBalance)
			overdue90 := int64(0)
			if snap, ok := creditMap[line.CustomerID]; ok {
				if creditLimit == 0 {
					creditLimit = snap.limitCents
				}
				if arBalance == 0 && ord.CustomerARBalanceCents == nil && !ord.CustomerARBalance.Set {
					arBalance = snap.arBalanceCents
				}
				overdue90 = snap.overdue90PlusCents
			}

			if creditLimit > 0 {
				effectiveExposure := arBalance
				if !ord.ARIncludesCurrentOrder && line.NetRevenueCents > 0 {
					effectiveExposure = arBalance + line.NetRevenueCents
				}
				if effectiveExposure > creditLimit {
					overrun := effectiveExposure - creditLimit
					affectedOrders[oid] = struct{}{}
					totalExposure += overrun
					approverNote := "未登记放行审批人"
					if a := strings.TrimSpace(ord.ApprovedBy); a != "" {
						approverNote = "放行审批人：" + a
					}
					if r := strings.TrimSpace(ord.ReleaseOverrideReason); r != "" {
						approverNote += "（特批理由：" + r + "）"
					}
					alerts = append(alerts, RiskAlert{
						AlertID:         fmt.Sprintf("ALR-CRED-%s", oid),
						RuleCode:        RuleCreditOverrunShipment,
						Severity:        "critical",
						Title:           fmt.Sprintf("超信用额度反常放行：%s", oid),
						Summary:         fmt.Sprintf("客户 %s 信用额度为 %s，发货订单 %s 后总应收敞口达 %s，超额 %s 仍被放行发货；%s。", line.CustomerName, FormatMoneyCents(creditLimit, currency), oid, FormatMoneyCents(effectiveExposure, currency), FormatMoneyCents(overrun, currency), approverNote),
						CustomerID:      line.CustomerID,
						CustomerName:    line.CustomerName,
						SalespersonName: line.SalespersonName,
						OrderIDs:        []string{oid},
						ImpactCents:     overrun,
						ImpactDisplay:   FormatMoneyCents(overrun, currency),
						Evidence: map[string]any{
							"order_id":                  oid,
							"credit_limit_cents":        creditLimit,
							"customer_ar_balance_cents": arBalance,
							"effective_exposure_cents":  effectiveExposure,
							"overrun_cents":             overrun,
							"approved_by":               strings.TrimSpace(ord.ApprovedBy),
							"release_override_reason":   strings.TrimSpace(ord.ReleaseOverrideReason),
						},
						SuggestedAction: fmt.Sprintf("立即核实订单 %s 放行审批权限，暂停客户 %s 后续赊销发货直至回款降至授信额度内。", oid, line.CustomerName),
					})
				}
			}

			if overdue90 > 0 {
				affectedOrders[oid] = struct{}{}
				alerts = append(alerts, RiskAlert{
					AlertID:         fmt.Sprintf("ALR-ODSH-%s", oid),
					RuleCode:        RuleOverdueCustomerShipment,
					Severity:        "high",
					Title:           fmt.Sprintf("高危逾期客户仍放行发货：%s", oid),
					Summary:         fmt.Sprintf("客户 %s 尚有逾期 90 天以上未回款 %s，但新订单 %s（净额 %s）仍被放行发货。", line.CustomerName, FormatMoneyCents(overdue90, currency), oid, line.NetRevenueDisplay),
					CustomerID:      line.CustomerID,
					CustomerName:    line.CustomerName,
					SalespersonName: line.SalespersonName,
					OrderIDs:        []string{oid},
					ImpactCents:     overdue90,
					ImpactDisplay:   FormatMoneyCents(overdue90, currency),
					Evidence: map[string]any{
						"order_id":              oid,
						"overdue_90_plus_cents": overdue90,
						"order_net_rev_cents":   line.NetRevenueCents,
						"approved_by":           strings.TrimSpace(ord.ApprovedBy),
					},
					SuggestedAction: fmt.Sprintf("财务立即冻结客户 %s 信用额度，要求先结清 90 天以上陈欠再安排后续出货。", line.CustomerName),
				})
			}
		}
	}

	// Rule 3: Consecutive Loss Customer Detection (chronologically sorted per customer).
	custKeys := make([]string, 0, len(byCustomer))
	for k := range byCustomer {
		custKeys = append(custKeys, k)
	}
	sort.Strings(custKeys)

	for _, cid := range custKeys {
		recs := byCustomer[cid]
		if len(recs) < consecMin {
			continue
		}
		sort.Slice(recs, func(i, j int) bool {
			di := recs[i].line.OrderDate
			dj := recs[j].line.OrderDate
			if di != dj {
				if di == "" {
					return false
				}
				if dj == "" {
					return true
				}
				return di < dj
			}
			if recs[i].line.OrderID != recs[j].line.OrderID {
				return recs[i].line.OrderID < recs[j].line.OrderID
			}
			return recs[i].seq < recs[j].seq
		})

		var (
			curStreak      []OrderProfitLine
			bestStreak     []OrderProfitLine
			bestLossAbs    int64
			curLossAbs     int64
			ongoingStreak  bool
		)
		for _, r := range recs {
			if r.line.IsLoss {
				curStreak = append(curStreak, r.line)
				curLossAbs += -r.line.TrueNetProfitCents
				if len(curStreak) > len(bestStreak) || (len(curStreak) == len(bestStreak) && curLossAbs > bestLossAbs) {
					bestStreak = append([]OrderProfitLine(nil), curStreak...)
					bestLossAbs = curLossAbs
				}
			} else {
				curStreak = nil
				curLossAbs = 0
			}
		}
		if len(curStreak) >= consecMin {
			ongoingStreak = true
			// Prefer reporting the active ongoing streak if it meets threshold.
			bestStreak = curStreak
			bestLossAbs = curLossAbs
		}

		if len(bestStreak) >= consecMin {
			streakOrderIDs := make([]string, 0, len(bestStreak))
			for _, l := range bestStreak {
				streakOrderIDs = append(streakOrderIDs, l.OrderID)
				affectedOrders[l.OrderID] = struct{}{}
			}
			custName := bestStreak[0].CustomerName
			salesName := bestStreak[len(bestStreak)-1].SalespersonName
			streakLabel := "近期曾连续亏损"
			if ongoingStreak {
				streakLabel = "当前正处于连续亏损"
			}
			alerts = append(alerts, RiskAlert{
				AlertID:         fmt.Sprintf("ALR-CLSC-%s", cid),
				RuleCode:        RuleConsecutiveLossCustomer,
				Severity:        "critical",
				Title:           fmt.Sprintf("连续亏损客户告警：%s（连续 %d 单亏损）", custName, len(bestStreak)),
				Summary:         fmt.Sprintf("客户 %s %s %d 单（订单：%s），累计真实亏损 %s，继续接单存在持续失血风险。", custName, streakLabel, len(bestStreak), strings.Join(streakOrderIDs, "、"), FormatMoneyCents(bestLossAbs, currency)),
				CustomerID:      cid,
				CustomerName:    custName,
				SalespersonName: salesName,
				OrderIDs:        streakOrderIDs,
				ImpactCents:     bestLossAbs,
				ImpactDisplay:   FormatMoneyCents(bestLossAbs, currency),
				Evidence: map[string]any{
					"customer_id":              cid,
					"customer_name":            custName,
					"consecutive_loss_orders":  len(bestStreak),
					"ongoing_streak":           ongoingStreak,
					"cumulative_loss_cents":    bestLossAbs,
					"streak_order_ids":         streakOrderIDs,
					"threshold_min_orders":     consecMin,
				},
				SuggestedAction: fmt.Sprintf("立即约谈客户 %s 责任业务员与商务负责人，暂停低价续单并重新核定价格与返点条款。", custName),
			})
		}
	}

	sort.Slice(alerts, func(i, j int) bool {
		si := severityRank(alerts[i].Severity)
		sj := severityRank(alerts[j].Severity)
		if si != sj {
			return si > sj
		}
		if alerts[i].ImpactCents != alerts[j].ImpactCents {
			return alerts[i].ImpactCents > alerts[j].ImpactCents
		}
		return alerts[i].AlertID < alerts[j].AlertID
	})

	var summary AnomalyAlertsSummary
	summary.TotalAlerts = len(alerts)
	summary.AffectedOrderCount = len(affectedOrders)
	summary.TotalExposureCents = totalExposure
	summary.TotalExposureDisp = FormatMoneyCents(totalExposure, currency)
	for _, a := range alerts {
		switch a.Severity {
		case "critical":
			summary.CriticalCount++
		case "high":
			summary.HighCount++
		default:
			summary.MediumCount++
		}
	}

	return &AnomalyAlertsResult{
		AsOfDate:                 asOf.Format("2006-01-02"),
		Currency:                 currency,
		LowMarginThresholdBps:    lowMarginBps,
		LowMarginThresholdPct:    FormatBpsPercent(lowMarginBps, true),
		ConsecutiveLossMinOrders: consecMin,
		Summary:                  summary,
		Alerts:                   alerts,
	}, nil
}

func isOrderShipped(ord ProfitOrderInput) bool {
	if ord.Shipped {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(ord.FulfillmentStatus)) {
	case "shipped", "released", "in_transit", "delivered", "completed":
		return true
	default:
		return false
	}
}

func severityRank(sev string) int {
	switch sev {
	case "critical":
		return 3
	case "high":
		return 2
	case "medium":
		return 1
	default:
		return 0
	}
}
