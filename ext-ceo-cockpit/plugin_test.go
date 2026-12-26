package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func fixedNow() time.Time {
	return time.Date(2026, 12, 25, 8, 30, 0, 0, time.UTC)
}

func i64(v int64) *int64 { return &v }
func iPtr(v int) *int    { return &v }

func TestManifestCompliance_ToolList_AndPlainLanguage(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	m := plug.ManifestV2()
	if err := m.Validate(); err != nil {
		t.Fatalf("ManifestV2.Validate: %v", err)
	}
	if m.ID != "fdbase.ext-ceo-cockpit" || m.Slug != "ext-ceo-cockpit" || m.Version != "0.9.0" {
		t.Fatalf("unexpected manifest identity: id=%q slug=%q ver=%q", m.ID, m.Slug, m.Version)
	}
	if m.License != "Apache-2.0" {
		t.Fatalf("expected Apache-2.0 license, got %q", m.License)
	}
	if m.Runtime.Tier != extsdk.TierSidecar {
		t.Fatalf("expected sidecar tier, got %q", m.Runtime.Tier)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		t.Fatalf("expected empty egressDomains for offline plugin, got %v", m.Permissions.EgressDomains)
	}
	if m.Name["zh-CN"] != "老板真实毛利驾驶舱" || m.Name["en"] != "Executive Profit Cockpit" {
		t.Fatalf("unexpected bilingual names: %+v", m.Name)
	}

	// Ensure user-facing Chinese description contains zero technical jargon.
	forbiddenJargon := []string{"Ontology", "OSP", "PSP", "HITL", "Tone IR", "Sidecar", "sidecar"}
	descZH := m.Description["zh-CN"]
	for _, word := range forbiddenJargon {
		if strings.Contains(descZH, word) {
			t.Fatalf("description.zh-CN contains forbidden technical jargon %q: %s", word, descZH)
		}
	}

	ctx := context.Background()
	rawList, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list rpcErr: %v", rpcErr)
	}
	var listed []extsdk.ToolSpec
	if err := json.Unmarshal(rawList, &listed); err != nil {
		t.Fatalf("unmarshal tool.list: %v", err)
	}
	if len(listed) != 5 {
		t.Fatalf("expected 5 tools, got %d", len(listed))
	}
	wantTools := map[string]bool{
		ToolProfitBreakdown:   false,
		ToolReceivablesAging:  false,
		ToolStagnantInventory: false,
		ToolAnomalyAlerts:     false,
		ToolMorningBrief:      false,
	}
	for _, spec := range listed {
		if err := spec.Validate(); err != nil {
			t.Fatalf("invalid tool spec %q: %v", spec.Name, err)
		}
		if !spec.ReadOnly || spec.RiskLevel != extsdk.RiskL0 {
			t.Fatalf("tool %q must be ReadOnly L0, got %+v", spec.Name, spec)
		}
		if _, ok := wantTools[spec.Name]; !ok {
			t.Fatalf("unexpected tool %q", spec.Name)
		}
		wantTools[spec.Name] = true
	}
	for name, seen := range wantTools {
		if !seen {
			t.Fatalf("missing tool %q in tool.list", name)
		}
	}

	rawHealth, rpcErr := plug.Dispatch(ctx, wireclient.MethodPluginHealth, nil)
	if rpcErr != nil {
		t.Fatalf("plugin.health rpcErr: %v", rpcErr)
	}
	var health extsdk.HealthStatus
	if err := json.Unmarshal(rawHealth, &health); err != nil {
		t.Fatalf("unmarshal health: %v", err)
	}
	if !health.Healthy || health.State != "ready" {
		t.Fatalf("unexpected health status: %+v", health)
	}
}

func TestExactIntegerCentMath_NoFloatDrift(t *testing.T) {
	// Classic binary float trap: 0.1 + 0.2 == 0.30000000000000004 in float64,
	// and 19.99 * 100 == 1998.9999999999998 in IEEE-754 float64.
	c1, err := ParseDecimalToCents("0.1")
	if err != nil {
		t.Fatalf("ParseDecimalToCents(0.1): %v", err)
	}
	c2, err := ParseDecimalToCents("0.2")
	if err != nil {
		t.Fatalf("ParseDecimalToCents(0.2): %v", err)
	}
	if c1+c2 != 30 {
		t.Fatalf("expected 30 cents, got %d", c1+c2)
	}

	cases := []struct {
		raw  string
		want int64
	}{
		{"19.99", 1999},
		{"-1250.50", -125050},
		{"¥1,234,567.89", 123456789},
		{"$99.9", 9990},
		{"10.005", 1001},  // half away from zero
		{"-10.005", -1001}, // half away from zero
		{"0", 0},
		{"10000000000.01", 1000000000001},
	}
	for _, tc := range cases {
		got, err := ParseDecimalToCents(tc.raw)
		if err != nil {
			t.Fatalf("ParseDecimalToCents(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ParseDecimalToCents(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}

	// Reject scientific notation or invalid strings.
	for _, bad := range []string{"", "abc", "1e5", "12.34.56", "NaN"} {
		if _, err := ParseDecimalToCents(bad); err == nil {
			t.Fatalf("expected error for invalid decimal %q", bad)
		}
	}

	// Huge 100-billion-yuan ratio must not overflow int64.
	bps, valid := CalcRatioBps(2500000000000, 10000000000000)
	if !valid || bps != 2500 {
		t.Fatalf("CalcRatioBps huge values: got (%d, %v), want (2500, true)", bps, valid)
	}
	if _, valid := CalcRatioBps(-5000, 0); valid {
		t.Fatalf("expected valid=false when denominator is 0")
	}

	if got := FormatMoneyCents(-1234567, "CNY"); got != "-¥12,345.67" {
		t.Fatalf("FormatMoneyCents(-1234567, CNY) = %q, want -¥12,345.67", got)
	}
	if got := FormatMoneyCents(123456, "USD"); got != "$1,234.56" {
		t.Fatalf("FormatMoneyCents(123456, USD) = %q, want $1,234.56", got)
	}
}

func TestProfitBreakdown_PassThroughFourDimensionsAndRedFlags(t *testing.T) {
	// Include both exact *_cents and decimal string inputs, plus negative FX gain and a full-refund zero-net-rev order.
	rawArgs := `{
		"currency": "CNY",
		"low_margin_threshold_bps": 1500,
		"group_by": "all",
		"orders": [
			{
				"order_id": "SO-1001",
				"order_date": "2026-12-01",
				"customer_id": "C-ALPHA",
				"customer_name": "阿尔法外贸",
				"sku": "SKU-A",
				"product_name": "无刷电机 A",
				"salesperson_id": "S-LIN",
				"salesperson_name": "林伟",
				"gross_revenue_cents": 10000000,
				"procurement_cost_cents": 6800000,
				"freight_cost_cents": 1600000,
				"return_refund_cents": 800000,
				"customer_rebate_cents": 500000,
				"fx_loss_cents": 450000,
				"misc_cost_cents": 200000
			},
			{
				"order_id": "SO-1002",
				"order_date": "2026-12-05",
				"customer_id": "C-BETA",
				"customer_name": "贝塔机电",
				"sku": "SKU-A",
				"product_name": "无刷电机 A",
				"salesperson_id": "S-LIN",
				"salesperson_name": "林伟",
				"gross_revenue": "200000.00",
				"procurement_cost": "130000.00",
				"freight_cost": "12000.00",
				"return_refund": "0.00",
				"customer_rebate": "5000.00",
				"fx_loss": "-2000.00",
				"misc_cost": "3000.00"
			},
			{
				"order_id": "SO-1003",
				"order_date": "2026-12-08",
				"customer_id": "C-BETA",
				"customer_name": "贝塔机电",
				"sku": "SKU-B",
				"product_name": "控制器 B",
				"salesperson_id": "S-CHEN",
				"salesperson_name": "陈敏",
				"gross_revenue_cents": 10000000,
				"procurement_cost_cents": 7800000,
				"freight_cost_cents": 700000,
				"return_refund_cents": 0,
				"customer_rebate_cents": 300000,
				"fx_loss_cents": 100000,
				"misc_cost_cents": 100000
			},
			{
				"order_id": "SO-1004",
				"order_date": "2026-12-10",
				"customer_id": "C-ALPHA",
				"customer_name": "阿尔法外贸",
				"sku": "SKU-B",
				"product_name": "控制器 B",
				"salesperson_id": "S-CHEN",
				"salesperson_name": "陈敏",
				"gross_revenue_cents": 5000000,
				"procurement_cost_cents": 0,
				"freight_cost_cents": 300000,
				"return_refund_cents": 5000000
			}
		]
	}`

	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	res := invokeWireTool(t, plug, context.Background(), ToolProfitBreakdown, json.RawMessage(rawArgs))
	if res.IsError {
		t.Fatalf("profit_breakdown returned error: %s", res.Content)
	}

	var out ProfitBreakdownResult
	if err := json.Unmarshal(res.Data, &out); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}

	// Verify exact cent calculations:
	// SO-1001: netRev = 10000000 - 800000 - 500000 = 8700000; cost = 6800000+1600000+450000+200000 = 9050000; profit = -350000 (red)
	// SO-1002: netRev = 20000000 - 500000 = 19500000; cost = 13000000+1200000-200000+300000 = 14300000; profit = +5200000 (26.67%, green)
	// SO-1003: netRev = 10000000 - 300000 = 9700000; cost = 7800000+700000+100000+100000 = 8700000; profit = +1000000 (10.31%, yellow < 15%)
	// SO-1004: netRev = 5000000 - 5000000 = 0; cost = 300000; profit = -300000 (margin_valid=false, red)
	// Totals: netRev = 37900000, trueProfit = 5550000, lossOrders = 2, lowMargin = 1, healthy = 1.
	if out.Summary.OrderCount != 4 || out.Summary.LossOrderCount != 2 || out.Summary.LowMarginOrderCount != 1 || out.Summary.HealthyOrderCount != 1 {
		t.Fatalf("unexpected order counts: %+v", out.Summary)
	}
	if out.Summary.NetRevenueCents != 37900000 {
		t.Fatalf("NetRevenueCents = %d, want 37900000", out.Summary.NetRevenueCents)
	}
	if out.Summary.TrueNetProfitCents != 5550000 {
		t.Fatalf("TrueNetProfitCents = %d, want 5550000", out.Summary.TrueNetProfitCents)
	}
	if len(out.LossOrders) != 2 || out.LossOrders[0].OrderID != "SO-1001" || out.LossOrders[1].OrderID != "SO-1004" {
		t.Fatalf("unexpected loss orders ranking: %+v", out.LossOrders)
	}
	if out.LossOrders[1].MarginValid || out.LossOrders[1].TrueMarginPct != "N/A" {
		t.Fatalf("SO-1004 with zero net revenue must have margin_valid=false and N/A, got %+v", out.LossOrders[1])
	}

	// Verify 4-dimension exact reconciliation: every dimension's sum must match summary to the exact cent.
	for dimName, slice := range map[string][]DimensionProfitSummary{
		"customer":    out.ByCustomer,
		"product":     out.ByProduct,
		"salesperson": out.BySalesperson,
	} {
		if len(slice) != 2 {
			t.Fatalf("dimension %s expected 2 entries, got %d", dimName, len(slice))
		}
		var sumNet, sumProfit int64
		for _, d := range slice {
			sumNet += d.NetRevenueCents
			sumProfit += d.TrueNetProfitCents
		}
		if sumNet != out.Summary.NetRevenueCents || sumProfit != out.Summary.TrueNetProfitCents {
			t.Fatalf("dimension %s cent reconciliation failed: got (%d, %d), want (%d, %d)",
				dimName, sumNet, sumProfit, out.Summary.NetRevenueCents, out.Summary.TrueNetProfitCents)
		}
	}

	// C-ALPHA should be red (-650000 cents = -¥6,500.00).
	if out.ByCustomer[1].Key != "C-ALPHA" || out.ByCustomer[1].Status != "red" || out.ByCustomer[1].TrueNetProfitCents != -650000 {
		t.Fatalf("expected C-ALPHA to be red with -650000 cents, got %+v", out.ByCustomer[1])
	}
}

func TestReceivablesAging_FiveBucketsAndTopRiskCustomers(t *testing.T) {
	req := ReceivablesAgingRequest{
		AsOfDate:            "2026-12-25",
		Currency:            "CNY",
		HighRiskOverdueDays: iPtr(60),
		Invoices: []ReceivableInvoiceInput{
			// Exact due date -> 0 overdue days -> current
			{InvoiceID: "INV-01", CustomerID: "C1", CustomerName: "顺达实业", DueDate: "2026-12-25", OutstandingCents: i64(100000)},
			// 1 day overdue -> 1-30
			{InvoiceID: "INV-02", CustomerID: "C1", CustomerName: "顺达实业", DueDate: "2026-12-24", OutstandingCents: i64(200000)},
			// 30 days overdue -> 1-30
			{InvoiceID: "INV-03", CustomerID: "C2", CustomerName: "瑞丰贸易", DueDate: "2026-11-25", OutstandingCents: i64(300000)},
			// 31 days overdue -> 31-60
			{InvoiceID: "INV-04", CustomerID: "C2", CustomerName: "瑞丰贸易", DueDate: "2026-11-24", OutstandingCents: i64(400000)},
			// 60 days overdue -> 31-60 (and >= highRiskDays 60)
			{InvoiceID: "INV-05", CustomerID: "C3", CustomerName: "宏图出口", DueDate: "2026-10-26", TotalAmountCents: i64(700000), PaidAmountCents: i64(200000)},
			// 61 days overdue -> 61-90
			{InvoiceID: "INV-06", CustomerID: "C3", CustomerName: "宏图出口", DueDate: "2026-10-25", OutstandingCents: i64(600000)},
			// 90 days overdue -> 61-90
			{InvoiceID: "INV-07", CustomerID: "C4", CustomerName: "恒信机电", DueDate: "2026-09-26", OutstandingCents: i64(700000)},
			// 91 days overdue -> 90+
			{InvoiceID: "INV-08", CustomerID: "C4", CustomerName: "恒信机电", DueDate: "2026-09-25", OutstandingCents: i64(800000)},
			// Fully paid -> skipped from open receivables
			{InvoiceID: "INV-09", CustomerID: "C1", CustomerName: "顺达实业", DueDate: "2026-08-01", TotalAmountCents: i64(500000), PaidAmountCents: i64(500000)},
		},
	}

	res, err := AnalyzeReceivablesAging(req, DefaultThresholds(), fixedNow)
	if err != nil {
		t.Fatalf("AnalyzeReceivablesAging: %v", err)
	}
	if res.SettledInvoiceCount != 1 || res.OpenInvoiceCount != 8 || res.OverdueInvoiceCount != 7 {
		t.Fatalf("unexpected invoice counts: settled=%d open=%d overdue=%d", res.SettledInvoiceCount, res.OpenInvoiceCount, res.OverdueInvoiceCount)
	}
	if res.TotalReceivablesCents != 3600000 {
		t.Fatalf("TotalReceivablesCents = %d, want 3600000", res.TotalReceivablesCents)
	}
	if res.TotalOverdueCents != 3500000 {
		t.Fatalf("TotalOverdueCents = %d, want 3500000", res.TotalOverdueCents)
	}
	// High risk (>= 60 days): INV-05 (500k) + INV-06 (600k) + INV-07 (700k) + INV-08 (800k) = 2,600,000
	if res.HighRiskOverdueCents != 2600000 {
		t.Fatalf("HighRiskOverdueCents = %d, want 2600000", res.HighRiskOverdueCents)
	}

	wantBuckets := []int64{100000, 500000, 900000, 1300000, 800000}
	if len(res.Buckets) != 5 {
		t.Fatalf("expected 5 buckets, got %d", len(res.Buckets))
	}
	for i, want := range wantBuckets {
		if res.Buckets[i].AmountCents != want {
			t.Fatalf("bucket[%d] (%s) = %d, want %d", i, res.Buckets[i].Key, res.Buckets[i].AmountCents, want)
		}
	}

	// Top risk customer must be C4 (1,500,000 high-risk overdue, 91 max days), followed by C3 (1,100,000).
	if len(res.TopRiskCustomers) != 4 {
		t.Fatalf("expected 4 overdue customers, got %d", len(res.TopRiskCustomers))
	}
	if res.TopRiskCustomers[0].CustomerID != "C4" || res.TopRiskCustomers[0].RiskLevel != "critical" || res.TopRiskCustomers[0].MaxOverdueDays != 91 {
		t.Fatalf("unexpected top risk customer[0]: %+v", res.TopRiskCustomers[0])
	}
	if res.TopRiskCustomers[1].CustomerID != "C3" || res.TopRiskCustomers[1].HighRiskOverdueCents != 1100000 {
		t.Fatalf("unexpected top risk customer[1]: %+v", res.TopRiskCustomers[1])
	}
}

func TestStagnantInventory_AndDelayedDeliveries(t *testing.T) {
	req := StagnantInventoryRequest{
		AsOfDate:              "2026-12-25",
		Currency:              "CNY",
		StagnantDaysThreshold: iPtr(90),
		AtRiskWindowDays:      iPtr(7),
		Inventory: []InventoryItemInput{
			// 89 days idle -> healthy
			{SKU: "SKU-FRESH", ProductName: "热销轴承", Warehouse: "宁波一仓", Quantity: 100, UnitCostCents: i64(5000), LastMovementDate: "2026-09-27"},
			// 90 days idle -> stagnant (base-180)
			{SKU: "SKU-SLOW", ProductName: "老款外壳", Warehouse: "宁波一仓", Quantity: 200, UnitCostCents: i64(3000), LastMovementDate: "2026-09-26"},
			// 200 days idle -> stagnant (181-365)
			{SKU: "SKU-OLD", ProductName: "定制齿轮", Warehouse: "宁波二仓", Quantity: 50, UnitCostCents: i64(20000), LastMovementDate: "2026-06-08"},
			// 400 days idle -> stagnant (365+ critical)
			{SKU: "SKU-DEAD", ProductName: "停产主板", Warehouse: "宁波二仓", Quantity: 30, StockValueCents: i64(1500000), DaysSinceMovement: iPtr(400)},
		},
		Deliveries: []DeliveryOrderInput{
			// Already 10 days past promised_date
			{OrderID: "DO-01", CustomerID: "C1", CustomerName: "欧陆客户", OrderValueCents: i64(8000000), PromisedDate: "2026-12-15", Status: "in_transit"},
			// Promised in 3 days, ETA slips 5 days late
			{OrderID: "DO-02", CustomerID: "C2", CustomerName: "北美客户", OrderValueCents: i64(5000000), PromisedDate: "2026-12-28", EstimatedArrivalDate: "2027-01-02", Status: "in_transit"},
			// Customs hold before due date -> at risk
			{OrderID: "DO-03", CustomerID: "C3", CustomerName: "东南亚客户", OrderValueCents: i64(3000000), PromisedDate: "2027-01-10", Status: "customs_hold"},
			// Due in 4 days, still in_production with 40% progress -> at risk
			{OrderID: "DO-04", CustomerID: "C4", CustomerName: "本地客户", OrderValueCents: i64(2000000), PromisedDate: "2026-12-29", Status: "in_production", ProgressPct: iPtr(40)},
			// Delivered -> ignored from risk lists
			{OrderID: "DO-05", CustomerID: "C1", CustomerName: "欧陆客户", OrderValueCents: i64(1000000), PromisedDate: "2026-12-01", Status: "delivered"},
		},
	}

	res, err := AnalyzeStagnantInventory(req, DefaultThresholds(), fixedNow)
	if err != nil {
		t.Fatalf("AnalyzeStagnantInventory: %v", err)
	}
	// Total stock = 500,000 + 600,000 + 1,000,000 + 1,500,000 = 3,600,000
	// Stagnant = 600,000 + 1,000,000 + 1,500,000 = 3,100,000
	if res.InventorySummary.TotalSKUCount != 4 || res.InventorySummary.StagnantSKUCount != 3 {
		t.Fatalf("unexpected SKU counts: %+v", res.InventorySummary)
	}
	if res.InventorySummary.TotalStockValueCents != 3600000 || res.InventorySummary.StagnantValueCents != 3100000 {
		t.Fatalf("unexpected stock values: %+v", res.InventorySummary)
	}
	if res.StagnantItems[0].SKU != "SKU-DEAD" || res.StagnantItems[0].RiskLevel != "critical" {
		t.Fatalf("expected SKU-DEAD ranked first as critical, got %+v", res.StagnantItems[0])
	}
	if res.DeliverySummary.DelayedCount != 1 || res.DeliverySummary.AtRiskCount != 3 || res.DeliverySummary.DeliveredCount != 1 {
		t.Fatalf("unexpected delivery summary: %+v", res.DeliverySummary)
	}
	if res.DelayedDeliveries[0].OrderID != "DO-01" || res.DelayedDeliveries[0].OverdueDays != 10 {
		t.Fatalf("unexpected delayed delivery: %+v", res.DelayedDeliveries[0])
	}
}

func TestAnomalyAlerts_Loss_LowMargin_ConsecutiveLoss_CreditOverrun_AndLeakage(t *testing.T) {
	req := AnomalyAlertsRequest{
		AsOfDate:                 "2026-12-25",
		Currency:                 "CNY",
		LowMarginThresholdBps:    i64(1500),
		ConsecutiveLossMinOrders: iPtr(2),
		CustomerCredits: []CustomerCreditSnapshot{
			{
				CustomerID:            "C-RISKY",
				CustomerName:          "高危赊销客户",
				CreditLimitCents:      i64(10000000),
				CurrentARBalanceCents: i64(9000000),
				Overdue90PlusCents:    i64(2500000),
			},
		},
		Orders: []ProfitOrderInput{
			// Deliberately pass out-of-chronological order to verify streak sorting!
			{
				OrderID:               "SO-R2",
				OrderDate:             "2026-12-12",
				CustomerID:            "C-RISKY",
				CustomerName:          "高危赊销客户",
				ProductName:           "A型泵",
				SalespersonName:       "张三",
				GrossRevenueCents:     i64(5000000),
				ProcurementCostCents:  i64(4500000),
				FreightCostCents:      i64(800000),
				Shipped:               true,
				ApprovedBy:            "销售经理李四",
				ReleaseOverrideReason: "老客户口头承诺下周付款",
			},
			{
				OrderID:              "SO-R1",
				OrderDate:            "2026-12-03",
				CustomerID:           "C-RISKY",
				CustomerName:         "高危赊销客户",
				ProductName:          "A型泵",
				SalespersonName:      "张三",
				GrossRevenueCents:    i64(4000000),
				ProcurementCostCents: i64(3800000),
				FreightCostCents:     i64(500000),
				Shipped:              false,
			},
			// Low-margin + high hidden cost leakage order: book profit 3,000,000, hidden leakage 2,200,000 (>50%), true profit 800,000 (8.89% < 15%)
			{
				OrderID:              "SO-LOW",
				OrderDate:            "2026-12-15",
				CustomerID:           "C-NORM",
				CustomerName:         "普通客户",
				ProductName:          "B型阀",
				SalespersonName:      "王五",
				GrossRevenueCents:    i64(10000000),
				ProcurementCostCents: i64(7000000),
				FreightCostCents:     i64(1200000),
				CustomerRebateCents:  i64(1000000),
			},
		},
	}

	res, err := AnalyzeAnomalyAlerts(req, DefaultThresholds(), fixedNow)
	if err != nil {
		t.Fatalf("AnalyzeAnomalyAlerts: %v", err)
	}

	rulesSeen := make(map[string]RiskAlert)
	for _, a := range res.Alerts {
		rulesSeen[a.RuleCode+":"+strings.Join(a.OrderIDs, ",")] = a
	}

	// Verify every required anomaly rule fired with concrete order IDs & evidence.
	mustExist := []string{
		RuleLossOrder + ":SO-R1",
		RuleLossOrder + ":SO-R2",
		RuleConsecutiveLossCustomer + ":SO-R1,SO-R2",
		RuleCreditOverrunShipment + ":SO-R2",
		RuleOverdueCustomerShipment + ":SO-R2",
		RuleLowMarginOrder + ":SO-LOW",
		RuleHighCostLeakage + ":SO-LOW",
	}
	for _, key := range mustExist {
		if _, ok := rulesSeen[key]; !ok {
			t.Fatalf("expected anomaly %q not found; got alerts: %+v", key, res.Alerts)
		}
	}

	credAlert := rulesSeen[RuleCreditOverrunShipment+":SO-R2"]
	// AR 9,000,000 + SO-R2 netRev 5,000,000 = 14,000,000 > credit limit 10,000,000 -> overrun 4,000,000
	if credAlert.ImpactCents != 4000000 {
		t.Fatalf("credit overrun ImpactCents = %d, want 4000000", credAlert.ImpactCents)
	}
	if !strings.Contains(credAlert.Summary, "销售经理李四") {
		t.Fatalf("credit overrun summary should include approver evidence: %s", credAlert.Summary)
	}
}

func TestMorningBrief_MarkdownAndDeclarativeDashboard_AndGreenSignal(t *testing.T) {
	t.Run("red_alert_full_brief", func(t *testing.T) {
		res, err := GenerateMorningBrief(MorningBriefRequest{
			AsOfDate:    "2026-12-25",
			CompanyName: "星核工贸集团",
			PeriodLabel: "2026 年 12 月",
			Currency:    "CNY",
			Orders: []ProfitOrderInput{
				{
					OrderID:              "SO-01",
					OrderDate:            "2026-12-02",
					CustomerID:           "C-A",
					CustomerName:         "欧洲客户 A",
					SKU:                  "SKU-1",
					ProductName:          "主力产品",
					SalespersonName:      "林伟",
					GrossRevenueCents:    i64(20000000),
					ProcurementCostCents: i64(12000000),
					FreightCostCents:     i64(1500000),
					CustomerRebateCents:  i64(500000),
				},
				{
					OrderID:              "SO-02",
					OrderDate:            "2026-12-10",
					CustomerID:           "C-B",
					CustomerName:         "问题客户 B",
					SKU:                  "SKU-2",
					ProductName:          "低价款",
					SalespersonName:      "张三",
					GrossRevenueCents:    i64(5000000),
					ProcurementCostCents: i64(4600000),
					FreightCostCents:     i64(900000),
				},
			},
			Invoices: []ReceivableInvoiceInput{
				{InvoiceID: "INV-99", CustomerID: "C-B", CustomerName: "问题客户 B", DueDate: "2026-09-01", OutstandingCents: i64(4500000)},
			},
			Inventory: []InventoryItemInput{
				{SKU: "MAT-99", ProductName: "滞销配件", Warehouse: "主仓", Quantity: 100, UnitCostCents: i64(15000), DaysSinceMovement: iPtr(185)},
			},
			Deliveries: []DeliveryOrderInput{
				{OrderID: "DO-88", CustomerID: "C-A", CustomerName: "欧洲客户 A", OrderValueCents: i64(3000000), PromisedDate: "2026-12-20", Status: "in_transit"},
			},
		}, DefaultThresholds(), fixedNow)
		if err != nil {
			t.Fatalf("GenerateMorningBrief: %v", err)
		}
		if res.HealthSignal != "red" {
			t.Fatalf("expected red health signal, got %q", res.HealthSignal)
		}
		// Plain-language Markdown checks (zero technical jargon).
		for _, wantSubstr := range []string{"星核工贸集团", "老板 60 秒经营晨报", "SO-02", "INV-99", "DO-88", "真实到手净毛利"} {
			if !strings.Contains(res.MarkdownBrief, wantSubstr) {
				t.Fatalf("markdown_brief missing %q:\n%s", wantSubstr, res.MarkdownBrief)
			}
		}
		for _, jargon := range []string{"Ontology", "OSP", "PSP", "HITL", "Tone IR", "Sidecar"} {
			if strings.Contains(res.MarkdownBrief, jargon) {
				t.Fatalf("markdown_brief leaked technical jargon %q", jargon)
			}
		}
		// Declarative dashboard structure verification.
		if res.Dashboard.SchemaVersion != "cockpit.dashboard/v1" {
			t.Fatalf("unexpected dashboard schema_version: %q", res.Dashboard.SchemaVersion)
		}
		if len(res.Dashboard.KPICards) < 5 {
			t.Fatalf("expected >= 5 KPI cards, got %d", len(res.Dashboard.KPICards))
		}
		if len(res.Dashboard.Charts) != 4 {
			t.Fatalf("expected 4 charts (customer profit, cost breakdown, aging, stagnant age), got %d", len(res.Dashboard.Charts))
		}
		if len(res.Dashboard.Tables) != 4 {
			t.Fatalf("expected 4 tables, got %d", len(res.Dashboard.Tables))
		}
	})

	t.Run("healthy_green_signal", func(t *testing.T) {
		res, err := GenerateMorningBrief(MorningBriefRequest{
			AsOfDate:    "2026-12-25",
			CompanyName: "稳健科技",
			Orders: []ProfitOrderInput{
				{
					OrderID:              "SO-OK",
					CustomerID:           "C-OK",
					CustomerName:         "优质客户",
					GrossRevenueCents:    i64(10000000),
					ProcurementCostCents: i64(6000000),
					FreightCostCents:     i64(500000),
				},
			},
			Invoices: []ReceivableInvoiceInput{
				{InvoiceID: "INV-OK", CustomerID: "C-OK", CustomerName: "优质客户", DueDate: "2027-01-15", OutstandingCents: i64(1000000)},
			},
		}, DefaultThresholds(), fixedNow)
		if err != nil {
			t.Fatalf("GenerateMorningBrief(green): %v", err)
		}
		if res.HealthSignal != "green" {
			t.Fatalf("expected green health signal, got %q", res.HealthSignal)
		}
	})
}

func TestHTTPInvokeRoutes_AndConcurrentRaceSafety(t *testing.T) {
	plug, err := NewPlugin(Config{Token: "top-secret-token", Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	ctx := context.Background()

	// 1. GET /brief/latest before any brief -> 404
	r404 := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/brief/latest"})
	if r404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 before any brief, got %d", r404.StatusCode)
	}

	// 2. GET /config & POST /config update + validation rejection
	rCfg := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/config"})
	if rCfg.StatusCode != http.StatusOK {
		t.Fatalf("GET /config status = %d", rCfg.StatusCode)
	}
	rBadCfg := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/config",
		Body:   json.RawMessage(`{"low_margin_threshold_bps": 99999}`),
	})
	if rBadCfg.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid config, got %d", rBadCfg.StatusCode)
	}
	rUpdCfg := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/config",
		Body:   json.RawMessage(`{"default_currency":"USD","low_margin_threshold_bps":1800}`),
	})
	if rUpdCfg.StatusCode != http.StatusOK {
		t.Fatalf("POST /config status = %d body=%s", rUpdCfg.StatusCode, string(rUpdCfg.Body))
	}
	var updatedCfg CockpitThresholds
	_ = json.Unmarshal(rUpdCfg.Body, &updatedCfg)
	if updatedCfg.DefaultCurrency != "USD" || updatedCfg.LowMarginThresholdBps != 1800 {
		t.Fatalf("unexpected updated config: %+v", updatedCfg)
	}

	// 3. POST /morning-brief via http.invoke, then GET /brief/latest & GET /history
	briefPayload := json.RawMessage(`{
		"as_of_date": "2026-12-25",
		"company_name": "Acme Export",
		"orders": [
			{"order_id": "SO-1", "customer_id": "C1", "customer_name": "Buyer 1", "gross_revenue_cents": 1000000, "procurement_cost_cents": 700000, "freight_cost_cents": 150000}
		],
		"invoices": [
			{"invoice_id": "INV-1", "customer_id": "C1", "customer_name": "Buyer 1", "due_date": "2026-11-01", "outstanding_cents": 500000}
		]
	}`)
	rBrief := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/morning-brief",
		Body:   briefPayload,
	})
	if rBrief.StatusCode != http.StatusOK {
		t.Fatalf("POST /morning-brief failed: %d %s", rBrief.StatusCode, string(rBrief.Body))
	}
	rLatest := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/brief/latest"})
	if rLatest.StatusCode != http.StatusOK {
		t.Fatalf("GET /brief/latest status = %d", rLatest.StatusCode)
	}

	// 4. Concurrent race test across all 5 tools + HTTP routes + config updates.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			profitArgs := json.RawMessage(`{"orders":[{"order_id":"SO-C","customer_id":"C1","gross_revenue_cents":500000,"procurement_cost_cents":300000,"freight_cost_cents":50000}]}`)
			if res := invokeWireTool(t, plug, ctx, ToolProfitBreakdown, profitArgs); res.IsError {
				t.Errorf("worker %d profit_breakdown err: %s", worker, res.Content)
			}

			agingArgs := json.RawMessage(`{"as_of_date":"2026-12-25","invoices":[{"invoice_id":"I-C","customer_id":"C1","due_date":"2026-10-01","outstanding_cents":200000}]}`)
			if res := invokeWireTool(t, plug, ctx, ToolReceivablesAging, agingArgs); res.IsError {
				t.Errorf("worker %d receivables_aging err: %s", worker, res.Content)
			}

			invArgs := json.RawMessage(`{"as_of_date":"2026-12-25","inventory":[{"sku":"K1","quantity":10,"unit_cost_cents":1000,"days_since_movement":120}]}`)
			if res := invokeWireTool(t, plug, ctx, ToolStagnantInventory, invArgs); res.IsError {
				t.Errorf("worker %d stagnant_inventory err: %s", worker, res.Content)
			}

			alertArgs := json.RawMessage(`{"as_of_date":"2026-12-25","orders":[{"order_id":"SO-A","customer_id":"C1","gross_revenue_cents":100000,"procurement_cost_cents":120000}]}`)
			if res := invokeWireTool(t, plug, ctx, ToolAnomalyAlerts, alertArgs); res.IsError {
				t.Errorf("worker %d anomaly_alerts err: %s", worker, res.Content)
			}

			if res := invokeWireTool(t, plug, ctx, ToolMorningBrief, briefPayload); res.IsError {
				t.Errorf("worker %d morning_brief err: %s", worker, res.Content)
			}

			bps := int64(1400 + worker*50)
			cfgBody, _ := json.Marshal(map[string]any{"low_margin_threshold_bps": bps})
			httpRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodPost, Path: "/config", Body: cfgBody})
			if httpRes.StatusCode != http.StatusOK {
				t.Errorf("worker %d POST /config status = %d", worker, httpRes.StatusCode)
			}

			histRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/history", Query: "limit=10"})
			if histRes.StatusCode != http.StatusOK {
				t.Errorf("worker %d GET /history status = %d", worker, histRes.StatusCode)
			}
		}(i)
	}
	wg.Wait()

	rHealth := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/healthz"})
	if rHealth.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d", rHealth.StatusCode)
	}
	var hMap map[string]any
	_ = json.Unmarshal(rHealth.Body, &hMap)
	if hMap["has_latest_brief"] != true {
		t.Fatalf("expected has_latest_brief=true, got %+v", hMap)
	}
}

func TestValidationErrors_GroupBy_AllHTTPRoutes_AndSecretScrubbing(t *testing.T) {
	plug, err := NewPlugin(Config{Token: "secret-tok-xyz", Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	ctx := context.Background()

	// Unknown tool -> RPC MethodNotFound
	invBytes, _ := json.Marshal(extsdk.ToolInvocation{ToolName: "cockpit.does_not_exist", Arguments: json.RawMessage(`{}`)})
	if _, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolInvoke, invBytes); rpcErr == nil || rpcErr.Code != wireclient.CodeMethodNotFound {
		t.Fatalf("expected CodeMethodNotFound, got %v", rpcErr)
	}

	// Invalid JSON -> RPC InvalidParams
	badInvBytes, _ := json.Marshal(extsdk.ToolInvocation{
		ToolName:  ToolProfitBreakdown,
		Arguments: json.RawMessage(`{not-json}`),
		Principal: testAdminPrincipal(),
	})
	if _, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolInvoke, badInvBytes); rpcErr == nil || rpcErr.Code != wireclient.CodeInvalidParams {
		t.Fatalf("expected CodeInvalidParams, got %v", rpcErr)
	}

	// Business validation errors return ToolResult{IsError: true}
	errorCases := []struct {
		tool string
		args string
	}{
		{ToolProfitBreakdown, `{"orders":[]}`},
		{ToolProfitBreakdown, `{"group_by":"invalid","orders":[{"order_id":"O1","gross_revenue_cents":100}]}`},
		{ToolProfitBreakdown, `{"orders":[{"order_id":"O1","gross_revenue_cents":100,"procurement_cost_cents":-5}]}`},
		{ToolReceivablesAging, `{"as_of_date":"bad-date","invoices":[{"invoice_id":"I1","due_date":"2026-12-01","outstanding_cents":100}]}`},
		{ToolStagnantInventory, `{}`},
		{ToolAnomalyAlerts, `{"orders":[]}`},
		{ToolMorningBrief, `{}`},
	}
	for _, tc := range errorCases {
		res := invokeWireTool(t, plug, ctx, tc.tool, json.RawMessage(tc.args))
		if !res.IsError {
			t.Fatalf("expected IsError=true for %s %s", tc.tool, tc.args)
		}
	}

	// group_by="customer" only populates ByCustomer
	custRes := invokeWireTool(t, plug, ctx, ToolProfitBreakdown, json.RawMessage(`{
		"group_by": "customer",
		"orders": [{"order_id":"O1","customer_id":"C1","customer_name":"客户一","gross_revenue_cents":10000,"procurement_cost_cents":6000}]
	}`))
	if custRes.IsError {
		t.Fatalf("group_by=customer failed: %s", custRes.Content)
	}
	var pb ProfitBreakdownResult
	_ = json.Unmarshal(custRes.Data, &pb)
	if len(pb.ByCustomer) != 1 || len(pb.ByProduct) != 0 || len(pb.BySalesperson) != 0 || len(pb.ByOrder) != 0 {
		t.Fatalf("group_by=customer returned unexpected slices: cust=%d prod=%d sales=%d order=%d",
			len(pb.ByCustomer), len(pb.ByProduct), len(pb.BySalesperson), len(pb.ByOrder))
	}

	// Exercise remaining HTTP POST routes & error statuses.
	httpChecks := []struct {
		method string
		path   string
		body   string
		status int
	}{
		{http.MethodPost, "/profit-breakdown", `{"orders":[{"order_id":"O1","gross_revenue_cents":10000,"procurement_cost_cents":5000}]}`, http.StatusOK},
		{http.MethodPost, "/receivables-aging", `{"as_of_date":"2026-12-25","invoices":[{"invoice_id":"I1","due_date":"2026-12-01","outstanding_cents":5000}]}`, http.StatusOK},
		{http.MethodPost, "/stagnant-inventory", `{"as_of_date":"2026-12-25","inventory":[{"sku":"S1","quantity":5,"unit_cost_cents":1000,"days_since_movement":120}]}`, http.StatusOK},
		{http.MethodPost, "/anomaly-alerts", `{"as_of_date":"2026-12-25","orders":[{"order_id":"O1","gross_revenue_cents":1000,"procurement_cost_cents":1500}]}`, http.StatusOK},
		{http.MethodPost, "/profit-breakdown", `{"orders":[]}`, http.StatusUnprocessableEntity},
		{http.MethodGet, "/unknown-route", ``, http.StatusNotFound},
	}
	for _, hc := range httpChecks {
		out := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
			Method: hc.method,
			Path:   hc.path,
			Body:   json.RawMessage(hc.body),
		})
		if out.StatusCode != hc.status {
			t.Fatalf("http %s %s status=%d want=%d body=%s", hc.method, hc.path, out.StatusCode, hc.status, string(out.Body))
		}
	}

	if scrubbed := scrubSecrets("error with secret-tok-xyz inside", "secret-tok-xyz"); strings.Contains(scrubbed, "secret-tok-xyz") {
		t.Fatalf("scrubSecrets failed to redact secret: %s", scrubbed)
	}
}

func testAdminPrincipal() extsdk.Principal {
	return extsdk.Principal{
		UserID:    "u_ceo_admin",
		OrgID:     "org_acme",
		SpaceSlug: "sp_exec",
		Role:      extsdk.RoleAdmin,
		Scopes:    []string{"space:read", "space:write", "space:admin"},
	}
}

func invokeWireTool(t *testing.T, plug *Plugin, ctx context.Context, toolName string, args json.RawMessage) extsdk.ToolResult {
	t.Helper()
	return invokeWireToolWithPrincipal(t, plug, ctx, toolName, args, testAdminPrincipal())
}

func invokeWireToolWithPrincipal(t *testing.T, plug *Plugin, ctx context.Context, toolName string, args json.RawMessage, principal extsdk.Principal) extsdk.ToolResult {
	t.Helper()
	invBytes, err := json.Marshal(extsdk.ToolInvocation{
		ToolName:  toolName,
		Arguments: args,
		Principal: principal,
	})
	if err != nil {
		t.Fatalf("marshal invocation: %v", err)
	}
	raw, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolInvoke, invBytes)
	if rpcErr != nil {
		t.Fatalf("dispatch %s rpcErr: %v", toolName, rpcErr)
	}
	var out extsdk.ToolResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal tool result: %v", err)
	}
	return out
}

func invokeWireHTTP(t *testing.T, plug *Plugin, ctx context.Context, req wireclient.HTTPInvokeParams) wireclient.HTTPInvokeResult {
	t.Helper()
	if req.Principal.UserID == "" && !req.Principal.IsPublicChannelPrincipal() {
		req.Principal = testAdminPrincipal()
	}
	return invokeWireHTTPRaw(t, plug, ctx, req)
}

func invokeWireHTTPRaw(t *testing.T, plug *Plugin, ctx context.Context, req wireclient.HTTPInvokeParams) wireclient.HTTPInvokeResult {
	t.Helper()
	reqBytes, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal http.invoke: %v", err)
	}
	raw, rpcErr := plug.Dispatch(ctx, wireclient.MethodHTTPInvoke, reqBytes)
	if rpcErr != nil {
		t.Fatalf("dispatch http.invoke %s %s rpcErr: %v", req.Method, req.Path, rpcErr)
	}
	var out wireclient.HTTPInvokeResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal http.invoke result: %v", err)
	}
	return out
}
