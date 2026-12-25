package main

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// InventoryItemInput represents a stocked SKU or raw material batch.
type InventoryItemInput struct {
	SKU               string    `json:"sku"`
	ProductName       string    `json:"product_name,omitempty"`
	Warehouse         string    `json:"warehouse,omitempty"`
	Quantity          int64     `json:"quantity"`
	UnitCostCents     *int64    `json:"unit_cost_cents,omitempty"`
	UnitCost          FlexCents `json:"unit_cost,omitempty"`
	StockValueCents   *int64    `json:"stock_value_cents,omitempty"`
	StockValue        FlexCents `json:"stock_value,omitempty"`
	LastMovementDate  string    `json:"last_movement_date,omitempty"`
	DaysSinceMovement *int      `json:"days_since_movement,omitempty"`
}

// DeliveryOrderInput represents an order currently in fulfillment or transit.
type DeliveryOrderInput struct {
	OrderID              string    `json:"order_id"`
	CustomerID           string    `json:"customer_id,omitempty"`
	CustomerName         string    `json:"customer_name,omitempty"`
	SKU                  string    `json:"sku,omitempty"`
	ProductName          string    `json:"product_name,omitempty"`
	OwnerName            string    `json:"owner_name,omitempty"`
	OrderValueCents      *int64    `json:"order_value_cents,omitempty"`
	OrderValue           FlexCents `json:"order_value,omitempty"`
	PromisedDate         string    `json:"promised_date"`
	EstimatedArrivalDate string    `json:"estimated_arrival_date,omitempty"`
	Status               string    `json:"status,omitempty"` // pending | in_production | in_transit | customs_hold | delayed | delivered
	ProgressPct          *int      `json:"progress_pct,omitempty"`
}

// StagnantInventoryRequest is the input for cockpit.stagnant_inventory.
type StagnantInventoryRequest struct {
	AsOfDate              string               `json:"as_of_date,omitempty"`
	Currency              string               `json:"currency,omitempty"`
	StagnantDaysThreshold *int                 `json:"stagnant_days_threshold,omitempty"`
	AtRiskWindowDays      *int                 `json:"at_risk_window_days,omitempty"`
	Inventory             []InventoryItemInput `json:"inventory,omitempty"`
	Deliveries            []DeliveryOrderInput `json:"deliveries,omitempty"`
}

// StagnantItemDetail describes one slow-moving or dead-stock SKU tying up working capital.
type StagnantItemDetail struct {
	SKU               string `json:"sku"`
	ProductName       string `json:"product_name"`
	Warehouse         string `json:"warehouse,omitempty"`
	Quantity          int64  `json:"quantity"`
	UnitCostCents     int64  `json:"unit_cost_cents"`
	StockValueCents   int64  `json:"stock_value_cents"`
	StockValueDisplay string `json:"stock_value_display"`
	LastMovementDate  string `json:"last_movement_date,omitempty"`
	DaysIdle          int    `json:"days_idle"`
	AgeTier           string `json:"age_tier"`
	RiskLevel         string `json:"risk_level"` // "medium" | "high" | "critical"
	SuggestedAction   string `json:"suggested_action"`
}

// StagnantAgeTier summarizes capital tied up in stagnant stock by idle age bracket.
type StagnantAgeTier struct {
	Key          string `json:"key"`
	Label        string `json:"label"`
	SKUCount     int    `json:"sku_count"`
	ValueCents   int64  `json:"value_cents"`
	ValueDisplay string `json:"value_display"`
}

// DeliveryRiskDetail describes a delayed or at-risk fulfillment order.
type DeliveryRiskDetail struct {
	OrderID              string `json:"order_id"`
	CustomerID           string `json:"customer_id"`
	CustomerName         string `json:"customer_name"`
	SKU                  string `json:"sku,omitempty"`
	ProductName          string `json:"product_name,omitempty"`
	OwnerName            string `json:"owner_name,omitempty"`
	OrderValueCents      int64  `json:"order_value_cents"`
	OrderValueDisplay    string `json:"order_value_display"`
	PromisedDate         string `json:"promised_date"`
	EstimatedArrivalDate string `json:"estimated_arrival_date,omitempty"`
	Status               string `json:"status"`
	OverdueDays          int    `json:"overdue_days"`
	DaysUntilDue         int    `json:"days_until_due"`
	RiskCategory         string `json:"risk_category"` // "delayed" | "at_risk"
	RiskLevel            string `json:"risk_level"`    // "medium" | "high" | "critical"
	Reason               string `json:"reason"`
}

// StagnantInventorySummary summarizes stock health and stagnant capital tie-up.
type StagnantInventorySummary struct {
	TotalSKUCount        int               `json:"total_sku_count"`
	TotalStockValueCents int64             `json:"total_stock_value_cents"`
	StagnantSKUCount     int               `json:"stagnant_sku_count"`
	StagnantValueCents   int64             `json:"stagnant_value_cents"`
	StagnantShareBps     int64             `json:"stagnant_share_bps"`
	StagnantSharePct     string            `json:"stagnant_share_pct"`
	TotalStockDisplay    string            `json:"total_stock_value_display"`
	StagnantValueDisplay string            `json:"stagnant_value_display"`
	AgeTiers             []StagnantAgeTier `json:"age_tiers"`
}

// DeliveryRiskSummary summarizes delayed and at-risk order deliveries.
type DeliveryRiskSummary struct {
	TrackedOrderCount   int    `json:"tracked_order_count"`
	DeliveredCount      int    `json:"delivered_count"`
	DelayedCount        int    `json:"delayed_count"`
	AtRiskCount         int    `json:"at_risk_count"`
	DelayedValueCents   int64  `json:"delayed_value_cents"`
	AtRiskValueCents    int64  `json:"at_risk_value_cents"`
	DelayedValueDisplay string `json:"delayed_value_display"`
	AtRiskValueDisplay  string `json:"at_risk_value_display"`
}

// StagnantInventoryResult is the structured output of cockpit.stagnant_inventory.
type StagnantInventoryResult struct {
	AsOfDate              string                   `json:"as_of_date"`
	Currency              string                   `json:"currency"`
	StagnantDaysThreshold int                      `json:"stagnant_days_threshold"`
	AtRiskWindowDays      int                      `json:"at_risk_window_days"`
	InventorySummary      StagnantInventorySummary `json:"inventory_summary"`
	StagnantItems         []StagnantItemDetail     `json:"stagnant_items"`
	DeliverySummary       DeliveryRiskSummary      `json:"delivery_summary"`
	DelayedDeliveries     []DeliveryRiskDetail     `json:"delayed_deliveries"`
	AtRiskDeliveries      []DeliveryRiskDetail     `json:"at_risk_deliveries"`
}

// AnalyzeStagnantInventory scans idle stock tying up cash and overdue/at-risk delivery orders.
func AnalyzeStagnantInventory(req StagnantInventoryRequest, defaults CockpitThresholds, now func() time.Time) (*StagnantInventoryResult, error) {
	if len(req.Inventory) == 0 && len(req.Deliveries) == 0 {
		return nil, errors.New("at least one of inventory or deliveries must be provided")
	}
	asOf, err := ResolveAsOfDate(req.AsOfDate, now)
	if err != nil {
		return nil, fmt.Errorf("invalid as_of_date: %w", err)
	}
	currency := normalizeCurrency(firstNonEmpty(req.Currency, defaults.DefaultCurrency))

	stagnantDays := defaults.StagnantDaysThreshold
	if req.StagnantDaysThreshold != nil {
		if *req.StagnantDaysThreshold < 1 || *req.StagnantDaysThreshold > 3650 {
			return nil, fmt.Errorf("stagnant_days_threshold must be between 1 and 3650, got %d", *req.StagnantDaysThreshold)
		}
		stagnantDays = *req.StagnantDaysThreshold
	}
	atRiskWindow := 7
	if req.AtRiskWindowDays != nil {
		if *req.AtRiskWindowDays < 1 || *req.AtRiskWindowDays > 90 {
			return nil, fmt.Errorf("at_risk_window_days must be between 1 and 90, got %d", *req.AtRiskWindowDays)
		}
		atRiskWindow = *req.AtRiskWindowDays
	}

	tiers := []StagnantAgeTier{
		{Key: "stagnant_base_180", Label: fmt.Sprintf("%d-180 天未动销", stagnantDays)},
		{Key: "stagnant_181_365", Label: "181-365 天未动销"},
		{Key: "stagnant_365_plus", Label: "365 天以上呆料"},
	}

	var (
		invSummary    StagnantInventorySummary
		stagnantItems = make([]StagnantItemDetail, 0)
	)

	for i, item := range req.Inventory {
		sku := strings.TrimSpace(item.SKU)
		if sku == "" {
			return nil, fmt.Errorf("inventory[%d]: sku is required", i)
		}
		if item.Quantity < 0 {
			return nil, fmt.Errorf("inventory[%d] (%s): quantity must be >= 0", i, sku)
		}
		unitCost := resolveCents(item.UnitCostCents, item.UnitCost)
		if unitCost < 0 {
			return nil, fmt.Errorf("inventory[%d] (%s): unit_cost must be >= 0", i, sku)
		}
		var stockVal int64
		if item.StockValueCents != nil || item.StockValue.Set {
			stockVal = resolveCents(item.StockValueCents, item.StockValue)
		} else {
			stockVal = item.Quantity * unitCost
		}
		if stockVal < 0 {
			return nil, fmt.Errorf("inventory[%d] (%s): stock_value must be >= 0", i, sku)
		}

		daysIdle := 0
		lastMoveStr := strings.TrimSpace(item.LastMovementDate)
		if lastMoveStr != "" {
			lastMove, err := ParseBusinessDate(lastMoveStr)
			if err != nil {
				return nil, fmt.Errorf("inventory[%d] (%s): invalid last_movement_date: %w", i, sku, err)
			}
			daysIdle = DaysBetween(lastMove, asOf)
			if daysIdle < 0 {
				daysIdle = 0
			}
			lastMoveStr = lastMove.Format("2006-01-02")
		} else if item.DaysSinceMovement != nil {
			daysIdle = *item.DaysSinceMovement
			if daysIdle < 0 {
				daysIdle = 0
			}
		}

		invSummary.TotalSKUCount++
		invSummary.TotalStockValueCents += stockVal

		if item.Quantity > 0 && stockVal > 0 && daysIdle >= stagnantDays {
			invSummary.StagnantSKUCount++
			invSummary.StagnantValueCents += stockVal

			var tierIdx int
			var riskLevel, suggestion string
			switch {
			case daysIdle > 365:
				tierIdx = 2
				riskLevel = "critical"
				suggestion = "超一年未动销，建议专项折价清仓或财务复核跌价准备"
			case daysIdle > 180:
				tierIdx = 1
				riskLevel = "high"
				suggestion = "超半年积压，建议优先打包促销、替代领料或跨仓调拨"
			default:
				tierIdx = 0
				riskLevel = "medium"
				suggestion = "已触发呆滞警戒，建议业务与计划部核对后续订单消化计划"
			}
			tiers[tierIdx].SKUCount++
			tiers[tierIdx].ValueCents += stockVal

			_, prodName := normalizeDimension(sku, item.ProductName, sku)
			stagnantItems = append(stagnantItems, StagnantItemDetail{
				SKU:               sku,
				ProductName:       prodName,
				Warehouse:         strings.TrimSpace(item.Warehouse),
				Quantity:          item.Quantity,
				UnitCostCents:     unitCost,
				StockValueCents:   stockVal,
				StockValueDisplay: FormatMoneyCents(stockVal, currency),
				LastMovementDate:  lastMoveStr,
				DaysIdle:          daysIdle,
				AgeTier:           tiers[tierIdx].Label,
				RiskLevel:         riskLevel,
				SuggestedAction:   suggestion,
			})
		}
	}

	for i := range tiers {
		tiers[i].ValueDisplay = FormatMoneyCents(tiers[i].ValueCents, currency)
	}
	invSummary.AgeTiers = tiers
	shareBps, shareValid := CalcRatioBps(invSummary.StagnantValueCents, invSummary.TotalStockValueCents)
	invSummary.StagnantShareBps = shareBps
	invSummary.StagnantSharePct = FormatBpsPercent(shareBps, shareValid)
	invSummary.TotalStockDisplay = FormatMoneyCents(invSummary.TotalStockValueCents, currency)
	invSummary.StagnantValueDisplay = FormatMoneyCents(invSummary.StagnantValueCents, currency)

	sort.Slice(stagnantItems, func(i, j int) bool {
		if stagnantItems[i].StockValueCents != stagnantItems[j].StockValueCents {
			return stagnantItems[i].StockValueCents > stagnantItems[j].StockValueCents
		}
		if stagnantItems[i].DaysIdle != stagnantItems[j].DaysIdle {
			return stagnantItems[i].DaysIdle > stagnantItems[j].DaysIdle
		}
		return stagnantItems[i].SKU < stagnantItems[j].SKU
	})

	var (
		delSummary        DeliveryRiskSummary
		delayedDeliveries = make([]DeliveryRiskDetail, 0)
		atRiskDeliveries  = make([]DeliveryRiskDetail, 0)
	)

	for i, d := range req.Deliveries {
		orderID := strings.TrimSpace(d.OrderID)
		if orderID == "" {
			return nil, fmt.Errorf("deliveries[%d]: order_id is required", i)
		}
		promised, err := ParseBusinessDate(d.PromisedDate)
		if err != nil {
			return nil, fmt.Errorf("deliveries[%d] (%s): invalid promised_date: %w", i, orderID, err)
		}
		orderVal := resolveCents(d.OrderValueCents, d.OrderValue)
		if orderVal < 0 {
			return nil, fmt.Errorf("deliveries[%d] (%s): order_value must be >= 0", i, orderID)
		}
		status := strings.ToLower(strings.TrimSpace(d.Status))
		if status == "" {
			status = "in_transit"
		}

		delSummary.TrackedOrderCount++
		if status == "delivered" || status == "completed" {
			delSummary.DeliveredCount++
			continue
		}

		var eta time.Time
		var hasETA bool
		if strings.TrimSpace(d.EstimatedArrivalDate) != "" {
			parsedETA, err := ParseBusinessDate(d.EstimatedArrivalDate)
			if err != nil {
				return nil, fmt.Errorf("deliveries[%d] (%s): invalid estimated_arrival_date: %w", i, orderID, err)
			}
			eta = parsedETA
			hasETA = true
		}

		overdueDays := DaysBetween(promised, asOf)
		daysUntilDue := DaysBetween(asOf, promised)
		custID, custName := normalizeDimension(d.CustomerID, d.CustomerName, "未标注客户")

		if overdueDays > 0 || status == "delayed" {
			riskLevel := "high"
			if overdueDays >= 15 {
				riskLevel = "critical"
			} else if overdueDays <= 3 && status != "delayed" {
				riskLevel = "medium"
			}
			reason := fmt.Sprintf("已超约定交期 %d 天仍未签收（当前状态：%s）", maxInt(overdueDays, 0), localizeDeliveryStatus(status))
			if overdueDays <= 0 && status == "delayed" {
				reason = "物流/生产已标记延期，需立即跟进客户沟通与补救"
			}
			delSummary.DelayedCount++
			delSummary.DelayedValueCents += orderVal
			delayedDeliveries = append(delayedDeliveries, DeliveryRiskDetail{
				OrderID:              orderID,
				CustomerID:           custID,
				CustomerName:         custName,
				SKU:                  strings.TrimSpace(d.SKU),
				ProductName:          strings.TrimSpace(d.ProductName),
				OwnerName:            strings.TrimSpace(d.OwnerName),
				OrderValueCents:      orderVal,
				OrderValueDisplay:    FormatMoneyCents(orderVal, currency),
				PromisedDate:         promised.Format("2006-01-02"),
				EstimatedArrivalDate: formatOptionalDate(eta, hasETA),
				Status:               status,
				OverdueDays:          maxInt(overdueDays, 0),
				DaysUntilDue:         daysUntilDue,
				RiskCategory:         "delayed",
				RiskLevel:            riskLevel,
				Reason:               reason,
			})
			continue
		}

		// Not yet past promised date: check if ETA slips past promised date, customs hold,
		// or due within atRiskWindow with incomplete progress.
		var reasons []string
		riskLevel := "medium"
		if hasETA && eta.After(promised) {
			slipDays := DaysBetween(promised, eta)
			reasons = append(reasons, fmt.Sprintf("预计到达日(%s)将晚于约定交期 %d 天", eta.Format("2006-01-02"), slipDays))
			riskLevel = "high"
		}
		if status == "customs_hold" {
			reasons = append(reasons, "货物处于清关滞留状态，存在延期违约风险")
			riskLevel = "high"
		}
		if daysUntilDue <= atRiskWindow {
			if d.ProgressPct != nil && *d.ProgressPct < 80 {
				reasons = append(reasons, fmt.Sprintf("距交期仅剩 %d 天但当前进度仅 %d%%", daysUntilDue, *d.ProgressPct))
				if daysUntilDue <= 3 {
					riskLevel = "high"
				}
			} else if status == "pending" || status == "in_production" {
				reasons = append(reasons, fmt.Sprintf("距交期仅剩 %d 天且尚未发运（%s）", daysUntilDue, localizeDeliveryStatus(status)))
				if daysUntilDue <= 3 {
					riskLevel = "high"
				}
			}
		}

		if len(reasons) > 0 {
			delSummary.AtRiskCount++
			delSummary.AtRiskValueCents += orderVal
			atRiskDeliveries = append(atRiskDeliveries, DeliveryRiskDetail{
				OrderID:              orderID,
				CustomerID:           custID,
				CustomerName:         custName,
				SKU:                  strings.TrimSpace(d.SKU),
				ProductName:          strings.TrimSpace(d.ProductName),
				OwnerName:            strings.TrimSpace(d.OwnerName),
				OrderValueCents:      orderVal,
				OrderValueDisplay:    FormatMoneyCents(orderVal, currency),
				PromisedDate:         promised.Format("2006-01-02"),
				EstimatedArrivalDate: formatOptionalDate(eta, hasETA),
				Status:               status,
				OverdueDays:          0,
				DaysUntilDue:         daysUntilDue,
				RiskCategory:         "at_risk",
				RiskLevel:            riskLevel,
				Reason:               strings.Join(reasons, "；"),
			})
		}
	}

	delSummary.DelayedValueDisplay = FormatMoneyCents(delSummary.DelayedValueCents, currency)
	delSummary.AtRiskValueDisplay = FormatMoneyCents(delSummary.AtRiskValueCents, currency)

	sort.Slice(delayedDeliveries, func(i, j int) bool {
		if delayedDeliveries[i].OverdueDays != delayedDeliveries[j].OverdueDays {
			return delayedDeliveries[i].OverdueDays > delayedDeliveries[j].OverdueDays
		}
		if delayedDeliveries[i].OrderValueCents != delayedDeliveries[j].OrderValueCents {
			return delayedDeliveries[i].OrderValueCents > delayedDeliveries[j].OrderValueCents
		}
		return delayedDeliveries[i].OrderID < delayedDeliveries[j].OrderID
	})

	sort.Slice(atRiskDeliveries, func(i, j int) bool {
		if atRiskDeliveries[i].DaysUntilDue != atRiskDeliveries[j].DaysUntilDue {
			return atRiskDeliveries[i].DaysUntilDue < atRiskDeliveries[j].DaysUntilDue
		}
		if atRiskDeliveries[i].OrderValueCents != atRiskDeliveries[j].OrderValueCents {
			return atRiskDeliveries[i].OrderValueCents > atRiskDeliveries[j].OrderValueCents
		}
		return atRiskDeliveries[i].OrderID < atRiskDeliveries[j].OrderID
	})

	return &StagnantInventoryResult{
		AsOfDate:              asOf.Format("2006-01-02"),
		Currency:              currency,
		StagnantDaysThreshold: stagnantDays,
		AtRiskWindowDays:      atRiskWindow,
		InventorySummary:      invSummary,
		StagnantItems:         stagnantItems,
		DeliverySummary:       delSummary,
		DelayedDeliveries:     delayedDeliveries,
		AtRiskDeliveries:      atRiskDeliveries,
	}, nil
}

func formatOptionalDate(t time.Time, ok bool) string {
	if !ok {
		return ""
	}
	return t.Format("2006-01-02")
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func localizeDeliveryStatus(status string) string {
	switch status {
	case "pending":
		return "待排产"
	case "in_production":
		return "生产中"
	case "in_transit":
		return "在途运输"
	case "customs_hold":
		return "清关滞留"
	case "delayed":
		return "已延期"
	case "delivered", "completed":
		return "已签收"
	default:
		return status
	}
}
