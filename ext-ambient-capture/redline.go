package main

import (
	"fmt"
	"math"
	"strings"
)

// EvaluateRedlines recomputes exact totals, applies optional cost catalog lookup,
// calculates exact basis-point gross margins, and generates plain-language pre-check alerts.
func EvaluateRedlines(d *OrderDraft, minMarginPct float64, costCatalog map[string]int64) {
	if d == nil {
		return
	}
	if minMarginPct < 0 {
		minMarginPct = 0
	}
	minMarginBps := int64(math.Round(minMarginPct * 100))

	alerts := make([]RedlineAlert, 0, 6)

	// 1. Apply cost catalog lookup and recompute exact line subtotals.
	var totalCents int64
	var totalCostCents int64
	var pricedCostLines int
	for i := range d.Items {
		it := &d.Items[i]
		it.Name = strings.TrimSpace(it.Name)
		it.SKU = strings.TrimSpace(it.SKU)
		if strings.TrimSpace(it.Unit) == "" {
			it.Unit = "件"
		}
		if it.CostPriceCents <= 0 && len(costCatalog) > 0 {
			if c, ok := lookupCost(costCatalog, it.SKU, it.Name); ok && c > 0 {
				it.CostPriceCents = c
			}
		}

		if it.Name == "" || it.Quantity <= 0 || it.UnitPriceCents <= 0 {
			alerts = append(alerts, RedlineAlert{
				Code:      AlertMissingRequiredField,
				Severity:  SeverityError,
				Field:     fmt.Sprintf("items[%d]", i),
				MessageZH: fmt.Sprintf("第 %d 行商品「%s」缺少有效品名、数量或单价，请核对补充。", i+1, fallbackStr(it.Name, "未命名商品")),
				MessageEN: fmt.Sprintf("Line %d (%q) is missing a valid name, quantity, or unit price.", i+1, fallbackStr(it.Name, "unnamed")),
			})
			it.SubtotalCents = 0
			continue
		}

		it.SubtotalCents = it.Quantity * it.UnitPriceCents
		totalCents += it.SubtotalCents

		// Check line-level math mismatch if raw document wrote an explicit line subtotal.
		if it.StatedSubtotalCents > 0 && it.StatedSubtotalCents != it.SubtotalCents {
			diff := it.StatedSubtotalCents - it.SubtotalCents
			alerts = append(alerts, RedlineAlert{
				Code:     AlertAmountMismatch,
				Severity: SeverityError,
				Field:    fmt.Sprintf("items[%d].subtotal_cents", i),
				Expected: formatMoney(d.Currency, it.SubtotalCents),
				Actual:   formatMoney(d.Currency, it.StatedSubtotalCents),
				MessageZH: fmt.Sprintf(
					"第 %d 行「%s」小计金额核算不一致：数量 %d × 单价 %s = %s，但原文写的是 %s（差额 %s），请核对。",
					i+1, it.Name, it.Quantity,
					formatMoney(d.Currency, it.UnitPriceCents),
					formatMoney(d.Currency, it.SubtotalCents),
					formatMoney(d.Currency, it.StatedSubtotalCents),
					formatMoney(d.Currency, diff),
				),
				MessageEN: fmt.Sprintf(
					"Line %d (%s) subtotal mismatch: %d x %s = %s, but source states %s (diff %s).",
					i+1, it.Name, it.Quantity,
					formatMoney(d.Currency, it.UnitPriceCents),
					formatMoney(d.Currency, it.SubtotalCents),
					formatMoney(d.Currency, it.StatedSubtotalCents),
					formatMoney(d.Currency, diff),
				),
			})
		}

		// Line-level margin calculation using exact integer basis points.
		if it.CostPriceCents > 0 {
			pricedCostLines++
			lineCost := it.Quantity * it.CostPriceCents
			totalCostCents += lineCost
			lineMarginBps := ((it.UnitPriceCents - it.CostPriceCents) * 10000) / it.UnitPriceCents
			it.MarginPct = formatBpsPct(lineMarginBps)

			if lineMarginBps < minMarginBps {
				sev := SeverityWarning
				zhHint := fmt.Sprintf(
					"第 %d 行「%s」毛利率为 %s，低于底线 %s（单价 %s，成本 %s），请确认是否特批。",
					i+1, it.Name, formatBpsPct(lineMarginBps), formatBpsPct(minMarginBps),
					formatMoney(d.Currency, it.UnitPriceCents), formatMoney(d.Currency, it.CostPriceCents),
				)
				enHint := fmt.Sprintf(
					"Line %d (%s) gross margin is %s, below threshold %s (unit price %s, cost %s).",
					i+1, it.Name, formatBpsPct(lineMarginBps), formatBpsPct(minMarginBps),
					formatMoney(d.Currency, it.UnitPriceCents), formatMoney(d.Currency, it.CostPriceCents),
				)
				if lineMarginBps < 0 {
					sev = SeverityError
					zhHint = fmt.Sprintf(
						"第 %d 行「%s」报价低于成本价（毛利率 %s，单价 %s，成本 %s），存在亏本风险！",
						i+1, it.Name, formatBpsPct(lineMarginBps),
						formatMoney(d.Currency, it.UnitPriceCents), formatMoney(d.Currency, it.CostPriceCents),
					)
					enHint = fmt.Sprintf(
						"Line %d (%s) is priced below cost (margin %s, unit price %s, cost %s).",
						i+1, it.Name, formatBpsPct(lineMarginBps),
						formatMoney(d.Currency, it.UnitPriceCents), formatMoney(d.Currency, it.CostPriceCents),
					)
				}
				alerts = append(alerts, RedlineAlert{
					Code:      AlertLowMargin,
					Severity:  sev,
					Field:     fmt.Sprintf("items[%d].margin_pct", i),
					Expected:  ">= " + formatBpsPct(minMarginBps),
					Actual:    formatBpsPct(lineMarginBps),
					MessageZH: zhHint,
					MessageEN: enHint,
				})
			}
		} else {
			it.MarginPct = ""
		}
	}

	if len(d.Items) > 0 {
		d.TotalCents = totalCents
	} else if d.StatedTotalCents > 0 {
		d.TotalCents = d.StatedTotalCents
	} else {
		d.TotalCents = 0
	}
	d.TotalDisplay = formatMoney(d.Currency, d.TotalCents)

	// 2. Required field checks.
	if strings.TrimSpace(d.CustomerName) == "" {
		alerts = append(alerts, RedlineAlert{
			Code:      AlertMissingRequiredField,
			Severity:  SeverityError,
			Field:     "customer_name",
			MessageZH: "未识别到客户名称，请补充客户/公司名称后再确认入库。",
			MessageEN: "Customer name is missing. Please fill in the customer or company name before confirming.",
		})
	}
	if len(d.Items) == 0 {
		alerts = append(alerts, RedlineAlert{
			Code:      AlertMissingRequiredField,
			Severity:  SeverityError,
			Field:     "items",
			MessageZH: "未识别到任何商品明细，请至少补充一条品名、数量和单价。",
			MessageEN: "No line items were extracted. Please add at least one product with quantity and unit price.",
		})
	}
	if strings.TrimSpace(d.ContactPhone) == "" && strings.TrimSpace(d.ContactEmail) == "" {
		alerts = append(alerts, RedlineAlert{
			Code:      AlertMissingRequiredField,
			Severity:  SeverityWarning,
			Field:     "contact",
			MessageZH: "未识别到客户电话或邮箱，建议补充联系方式以便发送报价确认单。",
			MessageEN: "Neither phone nor email was found for the customer; consider adding contact details.",
		})
	}
	if strings.TrimSpace(d.DeliveryDate) == "" {
		alerts = append(alerts, RedlineAlert{
			Code:      AlertMissingRequiredField,
			Severity:  SeverityWarning,
			Field:     "delivery_date",
			MessageZH: "未识别到明确交期日期，建议与客户确认交付时间。",
			MessageEN: "Delivery date was not specified; consider confirming the target ship/delivery date.",
		})
	}

	// 3. Order-level total reconciliation check.
	if len(d.Items) > 0 && d.StatedTotalCents > 0 && d.StatedTotalCents != d.TotalCents {
		diff := d.StatedTotalCents - d.TotalCents
		alerts = append(alerts, RedlineAlert{
			Code:     AlertAmountMismatch,
			Severity: SeverityError,
			Field:    "total_cents",
			Expected: formatMoney(d.Currency, d.TotalCents),
			Actual:   formatMoney(d.Currency, d.StatedTotalCents),
			MessageZH: fmt.Sprintf(
				"单据合计金额核算不一致：明细加总为 %s，但原文记录的总价为 %s（差额 %s），请复核后再确认。",
				formatMoney(d.Currency, d.TotalCents),
				formatMoney(d.Currency, d.StatedTotalCents),
				formatMoney(d.Currency, diff),
			),
			MessageEN: fmt.Sprintf(
				"Order total mismatch: line items sum to %s, but source text states %s (diff %s).",
				formatMoney(d.Currency, d.TotalCents),
				formatMoney(d.Currency, d.StatedTotalCents),
				formatMoney(d.Currency, diff),
			),
		})
	}

	// 4. Order-level gross margin check when all items have cost data.
	if pricedCostLines > 0 && pricedCostLines == len(d.Items) && d.TotalCents > 0 {
		d.TotalCostCents = totalCostCents
		d.GrossProfitCents = d.TotalCents - totalCostCents
		orderMarginBps := (d.GrossProfitCents * 10000) / d.TotalCents
		d.MarginPct = formatBpsPct(orderMarginBps)

		if orderMarginBps < minMarginBps {
			sev := SeverityWarning
			if orderMarginBps < 0 {
				sev = SeverityError
			}
			alerts = append(alerts, RedlineAlert{
				Code:     AlertLowMargin,
				Severity: sev,
				Field:    "margin_pct",
				Expected: ">= " + formatBpsPct(minMarginBps),
				Actual:   d.MarginPct,
				MessageZH: fmt.Sprintf(
					"整单毛利率为 %s，低于配置底线 %s（总售价 %s，总成本 %s，毛利 %s），请核实价格或申请特批。",
					d.MarginPct, formatBpsPct(minMarginBps),
					formatMoney(d.Currency, d.TotalCents),
					formatMoney(d.Currency, d.TotalCostCents),
					formatMoney(d.Currency, d.GrossProfitCents),
				),
				MessageEN: fmt.Sprintf(
					"Overall order gross margin is %s, below threshold %s (revenue %s, cost %s, profit %s).",
					d.MarginPct, formatBpsPct(minMarginBps),
					formatMoney(d.Currency, d.TotalCents),
					formatMoney(d.Currency, d.TotalCostCents),
					formatMoney(d.Currency, d.GrossProfitCents),
				),
			})
		}
	} else {
		d.TotalCostCents = 0
		d.GrossProfitCents = 0
		d.MarginPct = ""
	}

	blocking := 0
	for _, a := range alerts {
		if a.Severity == SeverityError {
			blocking++
		}
	}
	d.Alerts = alerts
	d.BlockingAlerts = blocking
	d.NeedsReview = len(alerts) > 0 || d.OverallConfidence < 0.80
}

func lookupCost(catalog map[string]int64, sku, name string) (int64, bool) {
	if sku != "" {
		if v, ok := catalog[sku]; ok {
			return v, true
		}
		for k, v := range catalog {
			if strings.EqualFold(strings.TrimSpace(k), sku) {
				return v, true
			}
		}
	}
	if name != "" {
		if v, ok := catalog[name]; ok {
			return v, true
		}
		lowerName := strings.ToLower(name)
		for k, v := range catalog {
			if strings.ToLower(strings.TrimSpace(k)) == lowerName {
				return v, true
			}
		}
	}
	return 0, false
}

func fallbackStr(s, fb string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fb
}
