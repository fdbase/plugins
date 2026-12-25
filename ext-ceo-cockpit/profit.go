package main

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ProfitOrderInput represents one order's revenue and full pass-through cost items.
// Every monetary field accepts exact integer cents (*_cents) or exact decimal major units.
type ProfitOrderInput struct {
	OrderID         string `json:"order_id"`
	OrderDate       string `json:"order_date,omitempty"`
	CustomerID      string `json:"customer_id,omitempty"`
	CustomerName    string `json:"customer_name,omitempty"`
	SKU             string `json:"sku,omitempty"`
	ProductName     string `json:"product_name,omitempty"`
	SalespersonID   string `json:"salesperson_id,omitempty"`
	SalespersonName string `json:"salesperson_name,omitempty"`
	Currency        string `json:"currency,omitempty"`

	// Exact integer cent fields (preferred for zero-drift ERP accounting).
	GrossRevenueCents    *int64 `json:"gross_revenue_cents,omitempty"`
	ProcurementCostCents *int64 `json:"procurement_cost_cents,omitempty"`
	FreightCostCents     *int64 `json:"freight_cost_cents,omitempty"`
	ReturnRefundCents    *int64 `json:"return_refund_cents,omitempty"`
	CustomerRebateCents  *int64 `json:"customer_rebate_cents,omitempty"`
	FXLossCents          *int64 `json:"fx_loss_cents,omitempty"` // Positive = exchange loss, negative = exchange gain.
	MiscCostCents        *int64 `json:"misc_cost_cents,omitempty"`

	// Exact decimal major-unit aliases (parsed as pure integer cents without float64).
	GrossRevenue    FlexCents `json:"gross_revenue,omitempty"`
	ProcurementCost FlexCents `json:"procurement_cost,omitempty"`
	FreightCost     FlexCents `json:"freight_cost,omitempty"`
	ReturnRefund    FlexCents `json:"return_refund,omitempty"`
	CustomerRebate  FlexCents `json:"customer_rebate,omitempty"`
	FXLoss          FlexCents `json:"fx_loss,omitempty"`
	MiscCost        FlexCents `json:"misc_cost,omitempty"`

	// Optional release/credit metadata used by anomaly detection when shared across tools.
	Shipped                   bool      `json:"shipped,omitempty"`
	FulfillmentStatus         string    `json:"fulfillment_status,omitempty"`
	CustomerCreditLimitCents  *int64    `json:"customer_credit_limit_cents,omitempty"`
	CustomerCreditLimit       FlexCents `json:"customer_credit_limit,omitempty"`
	CustomerARBalanceCents    *int64    `json:"customer_ar_balance_cents,omitempty"`
	CustomerARBalance         FlexCents `json:"customer_ar_balance,omitempty"`
	ARIncludesCurrentOrder    bool      `json:"ar_includes_current_order,omitempty"`
	ApprovedBy                string    `json:"approved_by,omitempty"`
	ReleaseOverrideReason     string    `json:"release_override_reason,omitempty"`
}

// ProfitBreakdownRequest is the input for cockpit.profit_breakdown.
type ProfitBreakdownRequest struct {
	Currency              string             `json:"currency,omitempty"`
	LowMarginThresholdBps *int64             `json:"low_margin_threshold_bps,omitempty"`
	GroupBy               string             `json:"group_by,omitempty"` // "all" | "customer" | "product" | "salesperson" | "order"
	Orders                []ProfitOrderInput `json:"orders"`
}

// OrderProfitLine holds the exact cent-level profit breakdown for a single order.
type OrderProfitLine struct {
	OrderID         string `json:"order_id"`
	OrderDate       string `json:"order_date,omitempty"`
	CustomerID      string `json:"customer_id"`
	CustomerName    string `json:"customer_name"`
	SKU             string `json:"sku"`
	ProductName     string `json:"product_name"`
	SalespersonID   string `json:"salesperson_id"`
	SalespersonName string `json:"salesperson_name"`

	GrossRevenueCents       int64 `json:"gross_revenue_cents"`
	ReturnRefundCents       int64 `json:"return_refund_cents"`
	CustomerRebateCents     int64 `json:"customer_rebate_cents"`
	NetRevenueCents         int64 `json:"net_revenue_cents"`
	ProcurementCostCents    int64 `json:"procurement_cost_cents"`
	FreightCostCents        int64 `json:"freight_cost_cents"`
	FXLossCents             int64 `json:"fx_loss_cents"`
	MiscCostCents           int64 `json:"misc_cost_cents"`
	TotalCostCents          int64 `json:"total_cost_cents"`
	BookGrossProfitCents    int64 `json:"book_gross_profit_cents"`
	TrueNetProfitCents      int64 `json:"true_net_profit_cents"`
	HiddenCostLeakageCents  int64 `json:"hidden_cost_leakage_cents"`
	TrueMarginBps           int64 `json:"true_margin_bps"`
	MarginValid             bool  `json:"margin_valid"`
	TrueMarginPct           string `json:"true_margin_pct"`
	NetRevenueDisplay       string `json:"net_revenue_display"`
	TrueNetProfitDisplay    string `json:"true_net_profit_display"`
	Status                  string `json:"status"` // "red" | "yellow" | "green"
	IsLoss                  bool   `json:"is_loss"`
	IsLowMargin             bool   `json:"is_low_margin"`
	PrimaryCostDriver       string `json:"primary_cost_driver"`
}

// DimensionProfitSummary aggregates true profit along one business dimension
// (customer, product/SKU, or salesperson).
type DimensionProfitSummary struct {
	Key                    string `json:"key"`
	Name                   string `json:"name"`
	OrderCount             int    `json:"order_count"`
	LossOrderCount         int    `json:"loss_order_count"`
	LowMarginOrderCount    int    `json:"low_margin_order_count"`
	GrossRevenueCents      int64  `json:"gross_revenue_cents"`
	ReturnRefundCents      int64  `json:"return_refund_cents"`
	CustomerRebateCents    int64  `json:"customer_rebate_cents"`
	NetRevenueCents        int64  `json:"net_revenue_cents"`
	ProcurementCostCents   int64  `json:"procurement_cost_cents"`
	FreightCostCents       int64  `json:"freight_cost_cents"`
	FXLossCents            int64  `json:"fx_loss_cents"`
	MiscCostCents          int64  `json:"misc_cost_cents"`
	TotalCostCents         int64  `json:"total_cost_cents"`
	BookGrossProfitCents   int64  `json:"book_gross_profit_cents"`
	TrueNetProfitCents     int64  `json:"true_net_profit_cents"`
	HiddenCostLeakageCents int64  `json:"hidden_cost_leakage_cents"`
	TrueMarginBps          int64  `json:"true_margin_bps"`
	MarginValid            bool   `json:"margin_valid"`
	TrueMarginPct          string `json:"true_margin_pct"`
	NetRevenueDisplay      string `json:"net_revenue_display"`
	TrueNetProfitDisplay   string `json:"true_net_profit_display"`
	Status                 string `json:"status"` // "red" | "yellow" | "green"
	IsLoss                 bool   `json:"is_loss"`
}

// ProfitOverallSummary is the top-level KPI summary across all analyzed orders.
type ProfitOverallSummary struct {
	OrderCount             int    `json:"order_count"`
	LossOrderCount         int    `json:"loss_order_count"`
	LowMarginOrderCount    int    `json:"low_margin_order_count"`
	HealthyOrderCount      int    `json:"healthy_order_count"`
	GrossRevenueCents      int64  `json:"gross_revenue_cents"`
	ReturnRefundCents      int64  `json:"return_refund_cents"`
	CustomerRebateCents    int64  `json:"customer_rebate_cents"`
	NetRevenueCents        int64  `json:"net_revenue_cents"`
	ProcurementCostCents   int64  `json:"procurement_cost_cents"`
	FreightCostCents       int64  `json:"freight_cost_cents"`
	FXLossCents            int64  `json:"fx_loss_cents"`
	MiscCostCents          int64  `json:"misc_cost_cents"`
	TotalCostCents         int64  `json:"total_cost_cents"`
	BookGrossProfitCents   int64  `json:"book_gross_profit_cents"`
	TrueNetProfitCents     int64  `json:"true_net_profit_cents"`
	HiddenCostLeakageCents int64  `json:"hidden_cost_leakage_cents"`
	BookMarginBps          int64  `json:"book_margin_bps"`
	BookMarginPct          string `json:"book_margin_pct"`
	TrueMarginBps          int64  `json:"true_margin_bps"`
	MarginValid            bool   `json:"margin_valid"`
	TrueMarginPct          string `json:"true_margin_pct"`
	GrossRevenueDisplay    string `json:"gross_revenue_display"`
	NetRevenueDisplay      string `json:"net_revenue_display"`
	TrueNetProfitDisplay   string `json:"true_net_profit_display"`
	HiddenLeakageDisplay   string `json:"hidden_cost_leakage_display"`
}

// ProfitBreakdownResult is the full structured output of cockpit.profit_breakdown.
type ProfitBreakdownResult struct {
	Currency              string                   `json:"currency"`
	LowMarginThresholdBps int64                    `json:"low_margin_threshold_bps"`
	LowMarginThresholdPct string                   `json:"low_margin_threshold_pct"`
	Summary               ProfitOverallSummary     `json:"summary"`
	LossOrders            []OrderProfitLine        `json:"loss_orders"`
	ByOrder               []OrderProfitLine        `json:"by_order,omitempty"`
	ByCustomer            []DimensionProfitSummary `json:"by_customer,omitempty"`
	ByProduct             []DimensionProfitSummary `json:"by_product,omitempty"`
	BySalesperson         []DimensionProfitSummary `json:"by_salesperson,omitempty"`
}

// AnalyzeProfitBreakdown computes exact integer-cent pass-through true net profit
// across order, customer, product/SKU, and salesperson dimensions.
func AnalyzeProfitBreakdown(req ProfitBreakdownRequest, defaults CockpitThresholds) (*ProfitBreakdownResult, error) {
	if len(req.Orders) == 0 {
		return nil, errors.New("orders must not be empty")
	}
	currency := normalizeCurrency(firstNonEmpty(req.Currency, defaults.DefaultCurrency))
	lowMarginBps := defaults.LowMarginThresholdBps
	if req.LowMarginThresholdBps != nil {
		if *req.LowMarginThresholdBps < 0 || *req.LowMarginThresholdBps > 10000 {
			return nil, fmt.Errorf("low_margin_threshold_bps must be between 0 and 10000, got %d", *req.LowMarginThresholdBps)
		}
		lowMarginBps = *req.LowMarginThresholdBps
	}

	groupBy := strings.ToLower(strings.TrimSpace(req.GroupBy))
	if groupBy == "" {
		groupBy = "all"
	}
	switch groupBy {
	case "all", "customer", "product", "salesperson", "order":
	default:
		return nil, fmt.Errorf("unsupported group_by %q: expected all|customer|product|salesperson|order", req.GroupBy)
	}

	lines := make([]OrderProfitLine, 0, len(req.Orders))
	lossOrders := make([]OrderProfitLine, 0)
	var summary ProfitOverallSummary

	custMap := make(map[string]*DimensionProfitSummary)
	prodMap := make(map[string]*DimensionProfitSummary)
	salesMap := make(map[string]*DimensionProfitSummary)

	for i, ord := range req.Orders {
		orderID := strings.TrimSpace(ord.OrderID)
		if orderID == "" {
			return nil, fmt.Errorf("orders[%d]: order_id is required", i)
		}
		gross := resolveCents(ord.GrossRevenueCents, ord.GrossRevenue)
		procurement := resolveCents(ord.ProcurementCostCents, ord.ProcurementCost)
		freight := resolveCents(ord.FreightCostCents, ord.FreightCost)
		refund := resolveCents(ord.ReturnRefundCents, ord.ReturnRefund)
		rebate := resolveCents(ord.CustomerRebateCents, ord.CustomerRebate)
		fxLoss := resolveCents(ord.FXLossCents, ord.FXLoss)
		misc := resolveCents(ord.MiscCostCents, ord.MiscCost)

		if gross < 0 {
			return nil, fmt.Errorf("orders[%d] (%s): gross_revenue_cents must be >= 0", i, orderID)
		}
		if procurement < 0 || freight < 0 || refund < 0 || rebate < 0 || misc < 0 {
			return nil, fmt.Errorf("orders[%d] (%s): cost/refund/rebate amounts must be >= 0 (fx_loss may be negative for FX gain)", i, orderID)
		}

		netRev := gross - refund - rebate
		totalCost := procurement + freight + fxLoss + misc
		bookProfit := gross - procurement
		trueProfit := netRev - totalCost
		hiddenLeakage := bookProfit - trueProfit

		marginBps, marginValid := CalcRatioBps(trueProfit, netRev)
		isLoss := trueProfit < 0
		isLowMargin := !isLoss && (!marginValid || marginBps < lowMarginBps)

		status := "green"
		if isLoss {
			status = "red"
		} else if isLowMargin {
			status = "yellow"
		}

		custID, custName := normalizeDimension(ord.CustomerID, ord.CustomerName, "未标注客户")
		sku, prodName := normalizeDimension(ord.SKU, ord.ProductName, "未标注产品")
		salesID, salesName := normalizeDimension(ord.SalespersonID, ord.SalespersonName, "未标注业务员")

		line := OrderProfitLine{
			OrderID:                orderID,
			OrderDate:              strings.TrimSpace(ord.OrderDate),
			CustomerID:             custID,
			CustomerName:           custName,
			SKU:                    sku,
			ProductName:            prodName,
			SalespersonID:          salesID,
			SalespersonName:        salesName,
			GrossRevenueCents:      gross,
			ReturnRefundCents:      refund,
			CustomerRebateCents:    rebate,
			NetRevenueCents:        netRev,
			ProcurementCostCents:   procurement,
			FreightCostCents:       freight,
			FXLossCents:            fxLoss,
			MiscCostCents:          misc,
			TotalCostCents:         totalCost,
			BookGrossProfitCents:   bookProfit,
			TrueNetProfitCents:     trueProfit,
			HiddenCostLeakageCents: hiddenLeakage,
			TrueMarginBps:          marginBps,
			MarginValid:            marginValid,
			TrueMarginPct:          FormatBpsPercent(marginBps, marginValid),
			NetRevenueDisplay:      FormatMoneyCents(netRev, currency),
			TrueNetProfitDisplay:   FormatMoneyCents(trueProfit, currency),
			Status:                 status,
			IsLoss:                 isLoss,
			IsLowMargin:            isLowMargin,
			PrimaryCostDriver:      identifyPrimaryCostDriver(procurement, freight, refund, rebate, fxLoss, misc),
		}
		lines = append(lines, line)
		if isLoss {
			lossOrders = append(lossOrders, line)
		}

		summary.OrderCount++
		if isLoss {
			summary.LossOrderCount++
		} else if isLowMargin {
			summary.LowMarginOrderCount++
		} else {
			summary.HealthyOrderCount++
		}
		summary.GrossRevenueCents += gross
		summary.ReturnRefundCents += refund
		summary.CustomerRebateCents += rebate
		summary.NetRevenueCents += netRev
		summary.ProcurementCostCents += procurement
		summary.FreightCostCents += freight
		summary.FXLossCents += fxLoss
		summary.MiscCostCents += misc
		summary.TotalCostCents += totalCost
		summary.BookGrossProfitCents += bookProfit
		summary.TrueNetProfitCents += trueProfit
		summary.HiddenCostLeakageCents += hiddenLeakage

		accumulateDimension(custMap, custID, custName, line)
		accumulateDimension(prodMap, sku, prodName, line)
		accumulateDimension(salesMap, salesID, salesName, line)
	}

	bookMarginBps, bookValid := CalcRatioBps(summary.BookGrossProfitCents, summary.GrossRevenueCents)
	trueMarginBps, trueValid := CalcRatioBps(summary.TrueNetProfitCents, summary.NetRevenueCents)
	summary.BookMarginBps = bookMarginBps
	summary.BookMarginPct = FormatBpsPercent(bookMarginBps, bookValid)
	summary.TrueMarginBps = trueMarginBps
	summary.MarginValid = trueValid
	summary.TrueMarginPct = FormatBpsPercent(trueMarginBps, trueValid)
	summary.GrossRevenueDisplay = FormatMoneyCents(summary.GrossRevenueCents, currency)
	summary.NetRevenueDisplay = FormatMoneyCents(summary.NetRevenueCents, currency)
	summary.TrueNetProfitDisplay = FormatMoneyCents(summary.TrueNetProfitCents, currency)
	summary.HiddenLeakageDisplay = FormatMoneyCents(summary.HiddenCostLeakageCents, currency)

	// Sort loss orders worst-loss first.
	sort.Slice(lossOrders, func(i, j int) bool {
		if lossOrders[i].TrueNetProfitCents != lossOrders[j].TrueNetProfitCents {
			return lossOrders[i].TrueNetProfitCents < lossOrders[j].TrueNetProfitCents
		}
		return lossOrders[i].OrderID < lossOrders[j].OrderID
	})

	// Sort all orders by true net profit ascending so loss/risk orders surface first.
	sort.Slice(lines, func(i, j int) bool {
		if lines[i].TrueNetProfitCents != lines[j].TrueNetProfitCents {
			return lines[i].TrueNetProfitCents < lines[j].TrueNetProfitCents
		}
		return lines[i].OrderID < lines[j].OrderID
	})

	res := &ProfitBreakdownResult{
		Currency:              currency,
		LowMarginThresholdBps: lowMarginBps,
		LowMarginThresholdPct: FormatBpsPercent(lowMarginBps, true),
		Summary:               summary,
		LossOrders:            lossOrders,
	}

	if groupBy == "all" || groupBy == "order" {
		res.ByOrder = lines
	}
	if groupBy == "all" || groupBy == "customer" {
		res.ByCustomer = finalizeDimensions(custMap, currency, lowMarginBps)
	}
	if groupBy == "all" || groupBy == "product" {
		res.ByProduct = finalizeDimensions(prodMap, currency, lowMarginBps)
	}
	if groupBy == "all" || groupBy == "salesperson" {
		res.BySalesperson = finalizeDimensions(salesMap, currency, lowMarginBps)
	}

	return res, nil
}

func normalizeDimension(id, name, fallback string) (string, string) {
	id = strings.TrimSpace(id)
	name = strings.TrimSpace(name)
	if id == "" && name == "" {
		return fallback, fallback
	}
	if id == "" {
		return name, name
	}
	if name == "" {
		return id, id
	}
	return id, name
}

func accumulateDimension(m map[string]*DimensionProfitSummary, key, name string, line OrderProfitLine) {
	agg, ok := m[key]
	if !ok {
		agg = &DimensionProfitSummary{
			Key:  key,
			Name: name,
		}
		m[key] = agg
	}
	agg.OrderCount++
	if line.IsLoss {
		agg.LossOrderCount++
	} else if line.IsLowMargin {
		agg.LowMarginOrderCount++
	}
	agg.GrossRevenueCents += line.GrossRevenueCents
	agg.ReturnRefundCents += line.ReturnRefundCents
	agg.CustomerRebateCents += line.CustomerRebateCents
	agg.NetRevenueCents += line.NetRevenueCents
	agg.ProcurementCostCents += line.ProcurementCostCents
	agg.FreightCostCents += line.FreightCostCents
	agg.FXLossCents += line.FXLossCents
	agg.MiscCostCents += line.MiscCostCents
	agg.TotalCostCents += line.TotalCostCents
	agg.BookGrossProfitCents += line.BookGrossProfitCents
	agg.TrueNetProfitCents += line.TrueNetProfitCents
	agg.HiddenCostLeakageCents += line.HiddenCostLeakageCents
}

func finalizeDimensions(m map[string]*DimensionProfitSummary, currency string, lowMarginBps int64) []DimensionProfitSummary {
	out := make([]DimensionProfitSummary, 0, len(m))
	for _, agg := range m {
		marginBps, valid := CalcRatioBps(agg.TrueNetProfitCents, agg.NetRevenueCents)
		agg.TrueMarginBps = marginBps
		agg.MarginValid = valid
		agg.TrueMarginPct = FormatBpsPercent(marginBps, valid)
		agg.NetRevenueDisplay = FormatMoneyCents(agg.NetRevenueCents, currency)
		agg.TrueNetProfitDisplay = FormatMoneyCents(agg.TrueNetProfitCents, currency)
		agg.IsLoss = agg.TrueNetProfitCents < 0
		if agg.IsLoss {
			agg.Status = "red"
		} else if !valid || marginBps < lowMarginBps {
			agg.Status = "yellow"
		} else {
			agg.Status = "green"
		}
		out = append(out, *agg)
	}
	// Sort by true net profit descending so top earners and bottom losers are immediately visible.
	sort.Slice(out, func(i, j int) bool {
		if out[i].TrueNetProfitCents != out[j].TrueNetProfitCents {
			return out[i].TrueNetProfitCents > out[j].TrueNetProfitCents
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func identifyPrimaryCostDriver(procurement, freight, refund, rebate, fxLoss, misc int64) string {
	type item struct {
		label string
		val   int64
	}
	// Prioritize non-procurement pass-through leakage drivers first when diagnosing profit erosion;
	// fall back to procurement cost if non-procurement items are zero.
	hidden := []item{
		{"海运/物流费", freight},
		{"退货退款", refund},
		{"客户返点", rebate},
		{"汇率损失", fxLoss},
		{"委外/包材杂费", misc},
	}
	bestLabel := "采购/制造成本"
	bestVal := int64(0)
	for _, it := range hidden {
		if it.val > bestVal {
			bestVal = it.val
			bestLabel = it.label
		}
	}
	if bestVal > 0 && bestVal*4 >= procurement {
		return bestLabel
	}
	if procurement > 0 {
		return "采购/制造成本"
	}
	if bestVal > 0 {
		return bestLabel
	}
	return "无明显异常成本"
}
