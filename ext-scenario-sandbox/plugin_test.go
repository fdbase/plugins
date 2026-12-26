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
	return time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
}

func testSandboxMember() extsdk.Principal {
	return extsdk.Principal{
		UserID:    "usr_member",
		OrgID:     "org_sb",
		SpaceSlug: "biz",
		Role:      extsdk.RoleMember,
	}
}

func testSandboxAdmin() extsdk.Principal {
	return extsdk.Principal{
		UserID:    "usr_admin",
		OrgID:     "org_sb",
		SpaceSlug: "biz",
		Role:      extsdk.RoleAdmin,
	}
}

func invokeWireHTTP(t *testing.T, plug *Plugin, ctx context.Context, req wireclient.HTTPInvokeParams) wireclient.HTTPInvokeResult {
	t.Helper()
	if req.Principal.UserID == "" && !req.Principal.IsPublicChannelPrincipal() {
		req.Principal = testSandboxMember()
	}
	rawParams, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal HTTPInvokeParams: %v", err)
	}
	rawRes, rpcErr := plug.Dispatch(ctx, wireclient.MethodHTTPInvoke, rawParams)
	if rpcErr != nil {
		t.Fatalf("HTTP dispatch %s %s failed: %v", req.Method, req.Path, rpcErr)
	}
	var out wireclient.HTTPInvokeResult
	if err := json.Unmarshal(rawRes, &out); err != nil {
		t.Fatalf("unmarshal HTTPInvokeResult: %v", err)
	}
	return out
}

func invokeTool(t *testing.T, plug *Plugin, ctx context.Context, toolName string, args any) extsdk.ToolResult {
	t.Helper()
	argBytes, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal tool args: %v", err)
	}
	params, err := json.Marshal(extsdk.ToolInvocation{
		ToolName:  toolName,
		Arguments: argBytes,
		Principal: testSandboxMember(),
	})
	if err != nil {
		t.Fatalf("marshal ToolInvocation: %v", err)
	}
	rawRes, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolInvoke, params)
	if rpcErr != nil {
		t.Fatalf("tool %s rpc error: %v", toolName, rpcErr)
	}
	var res extsdk.ToolResult
	if err := json.Unmarshal(rawRes, &res); err != nil {
		t.Fatalf("unmarshal ToolResult: %v", err)
	}
	return res
}

func sampleBaseline() BaselineModel {
	return BaselineModel{
		ID:                  "base-test-1",
		Name:                "测试产线月度基线",
		CompanyName:         "星核智造",
		Currency:            "CNY",
		PeriodType:          PeriodMonthly,
		VolumeUnits:         1000,
		RevenueCents:        100000000, // ¥1,000,000.00
		UnitCostCents:       60000000,  // ¥600,000.00
		FreightCostCents:    5000000,   // ¥50,000.00
		ReturnsRebatesCents: 2000000,   // ¥20,000.00
		FixedOverheadCents:  15000000,  // ¥150,000.00
		FXExposureCents:     40000000,  // ¥400,000.00
		ARDays:              30,
		APDays:              30,
		StartingCashCents:   30000000, // ¥300,000.00
		CreditLimitCents:    10000000, // ¥100,000.00
		CreatedAt:           fixedNow(),
		UpdatedAt:           fixedNow(),
	}
}

func TestMoneyIntegerMathExactness(t *testing.T) {
	// Classic float64 failure cases: 0.1 + 0.2, 19.99 * 100, half-away-from-zero
	cases := []struct {
		raw  string
		want int64
	}{
		{"0.10", 10},
		{"0.20", 20},
		{"19.99", 1999},
		{"¥1,234,567.89", 123456789},
		{"-$500.05", -50005},
		{"100.005", 10001},
		{"-100.005", -10001},
		{"0", 0},
	}
	for _, tc := range cases {
		got, err := ParseDecimalToCents(tc.raw)
		if err != nil {
			t.Fatalf("ParseDecimalToCents(%q): %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ParseDecimalToCents(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}

	// ScaleByTwoBps avoids intermediate rounding error:
	// 100,000,000 * 1.10 * 0.95 = 104,500,000 exact.
	if got := ScaleByTwoBps(100000000, 11000, 9500); got != 104500000 {
		t.Fatalf("ScaleByTwoBps = %d, want 104500000", got)
	}
	// Large values near int64 bounds must not overflow intermediate multiplication.
	bigAmt := int64(5_000_000_000_000) // ¥50 billion
	if got := ScaleByTwoBps(bigAmt, 10500, 10200); got != 5_355_000_000_000 {
		t.Fatalf("large ScaleByTwoBps = %d, want 5355000000000", got)
	}
	if bps, ok := CalcRatioBps(18000000, 98000000); !ok || bps != 1837 {
		t.Fatalf("CalcRatioBps(18M/98M) = (%d,%v), want (1837,true)", bps, ok)
	}
	if _, ok := CalcRatioBps(100, 0); ok {
		t.Fatal("expected CalcRatioBps with zero denominator to return ok=false")
	}
	if got := FormatMoneyCents(-123456, "CNY"); got != "-¥1,234.56" {
		t.Fatalf("FormatMoneyCents = %q, want -¥1,234.56", got)
	}
}

func TestSimulationEngine_BaselineExactMath_AndBreakEven(t *testing.T) {
	base := sampleBaseline()
	th := defaultSandboxThresholds()

	// Zero-shock baseline verification:
	// GrossRev = 100M, Returns = 2M -> NetRev = 98M
	// UnitCost = 60M, Freight = 5M, FX = 0 -> CM = 98M - 65M = 33M
	// Fixed = 15M -> NetProfit = 18M
	// NetMargin = 18M / 98M = 1837 bps (18.37%)
	// BreakEvenRev = round(15M * 98M / 33M) = 44,545,455 cents
	// BreakEvenVol = ceil(15M * 1000 / 33M) = 455 units
	res := SimulateScenario(base, "基准现状", ShockParams{}, th)
	if res.ProjectedRevenueCents != 98000000 {
		t.Fatalf("NetRev = %d, want 98000000", res.ProjectedRevenueCents)
	}
	if res.ContributionMarginCents != 33000000 {
		t.Fatalf("CM = %d, want 33000000", res.ContributionMarginCents)
	}
	if res.ProjectedNetProfitCents != 18000000 {
		t.Fatalf("NetProfit = %d, want 18000000", res.ProjectedNetProfitCents)
	}
	if res.ProjectedNetMarginBps != 1837 {
		t.Fatalf("NetMarginBps = %d, want 1837", res.ProjectedNetMarginBps)
	}
	if !res.BreakEven.Reachable || res.BreakEven.RevenueCents != 44545455 || res.BreakEven.VolumeUnits != 455 {
		t.Fatalf("unexpected BreakEven: %+v", res.BreakEven)
	}
	if res.Verdict.Label != VerdictLabelSteady || res.Verdict.Color != "green" {
		t.Fatalf("expected steady green verdict, got %+v", res.Verdict)
	}
	if len(res.Cashflow12W.Weeks) != 12 {
		t.Fatalf("expected 12 weeks, got %d", len(res.Cashflow12W.Weeks))
	}
	if res.Sensitivity.MostSensitiveDriver == "" || len(res.Sensitivity.Factors) < 5 {
		t.Fatalf("expected sensitivity factors, got %+v", res.Sensitivity)
	}
}

func TestSimulationEngine_ZeroAndNegativeVolume_AndNegativeMarginEdgeCases(t *testing.T) {
	base := sampleBaseline()
	th := defaultSandboxThresholds()

	// 1. Volume shock -120% clamps cleanly to -100% (zero volume, zero variable revenue/cost, full fixed overhead loss)
	shockIn := ShockParamsInput{VolumeChangeBps: -12000}
	shock, err := shockIn.Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	resZero := SimulateScenario(base, "停产零单", shock, th)
	if resZero.ProjectedVolumeUnits != 0 || resZero.ProjectedRevenueCents != 0 {
		t.Fatalf("expected 0 volume & 0 revenue, got vol=%d rev=%d", resZero.ProjectedVolumeUnits, resZero.ProjectedRevenueCents)
	}
	if resZero.ProjectedNetProfitCents != -15000000 {
		t.Fatalf("expected -15000000 fixed overhead loss, got %d", resZero.ProjectedNetProfitCents)
	}
	if resZero.BreakEven.Reachable {
		t.Fatalf("expected unreachable break-even at zero volume, got %+v", resZero.BreakEven)
	}
	if resZero.Verdict.Label != VerdictLabelDanger || resZero.Verdict.Color != "red" {
		t.Fatalf("expected red danger verdict, got %+v", resZero.Verdict)
	}

	// 2. Massive discount making unit contribution margin negative -> break-even unreachable
	resNegCM := SimulateScenario(base, "亏本甩卖", ShockParams{PriceChangeBps: -4500}, th)
	if resNegCM.ContributionMarginCents >= 0 {
		t.Fatalf("expected negative contribution margin, got %d", resNegCM.ContributionMarginCents)
	}
	if resNegCM.BreakEven.Reachable {
		t.Fatalf("expected unreachable break-even when CM <= 0, got %+v", resNegCM.BreakEven)
	}
	if resNegCM.Verdict.Label != VerdictLabelDanger {
		t.Fatalf("expected %q, got %q", VerdictLabelDanger, resNegCM.Verdict.Label)
	}
}

func TestCashflow12W_PaymentTermsCrunch_InventoryBurst_AndCashOutDetection(t *testing.T) {
	base := sampleBaseline()
	base.StartingCashCents = 25000000 // ¥250,000
	base.CreditLimitCents = 10000000  // ¥100,000
	th := defaultSandboxThresholds()

	// Shift AR +45 days (from 30 -> 75 days) + ¥200,000 inventory burst in week 1 -> guaranteed cash-out & credit breach!
	shock := ShockParams{
		PaymentTermsShiftDays: 45,
		InventoryBurstCents:   20000000,
		InventoryBurstWeek:    1,
	}
	res := SimulateScenario(base, "账期拉长叠加集中备货", shock, th)
	if res.Cashflow12W.CashOutWeek == 0 {
		t.Fatalf("expected cash-out week > 0, got %+v", res.Cashflow12W)
	}
	if res.Cashflow12W.CreditBreachWeek == 0 {
		t.Fatalf("expected credit breach week > 0, got %+v", res.Cashflow12W)
	}
	if res.Cashflow12W.MinCashCents >= 0 {
		t.Fatalf("expected negative MinCashCents, got %d", res.Cashflow12W.MinCashCents)
	}
	if res.Verdict.Color != "red" || res.Verdict.Label != VerdictLabelDanger {
		t.Fatalf("expected red danger verdict on cash-out, got %+v", res.Verdict)
	}

	// Verify CashflowStress includes 3 built-in stress checks
	stress := AnalyzeCashflowStress(base, "现金压测", ShockParams{}, th)
	if len(stress.StressTests) != 3 {
		t.Fatalf("expected 3 built-in stress tests, got %d", len(stress.StressTests))
	}
}

func TestCompareScenarios_Ranking_AndBriefExport(t *testing.T) {
	base := sampleBaseline()
	th := defaultSandboxThresholds()
	invBurst := int64(35000000)

	comp, err := CompareScenarios(base, "Q2 策略对比", []ScenarioCandidate{
		{
			Name: "激进降价 15% + 垫资备货",
			Shock: ShockParamsInput{
				PriceChangeBps:        -1500,
				VolumeChangeBps:       1000,
				PaymentTermsShiftDays: 35,
				InventoryBurstCents:   &invBurst,
			},
		},
		{
			Name: "小幅提价 5% + 控费",
			Shock: ShockParamsInput{
				PriceChangeBps:       500,
				VolumeChangeBps:      -200,
				MaterialCostShockBps: -200,
			},
		},
		{
			Name: "降价 6% 稳量",
			Shock: ShockParamsInput{
				PriceChangeBps:  -600,
				VolumeChangeBps: 800,
			},
		},
	}, th, fixedNow())
	if err != nil {
		t.Fatalf("CompareScenarios: %v", err)
	}
	if len(comp.Items) != 3 {
		t.Fatalf("expected 3 ranked items, got %d", len(comp.Items))
	}
	if comp.RecommendedName != "小幅提价 5% + 控费" || comp.Items[0].Rank != 1 {
		t.Fatalf("expected safe profitable plan ranked #1, got %q (items=%+v)", comp.RecommendedName, comp.Items)
	}
	if comp.Items[2].VerdictColor != "red" {
		t.Fatalf("expected aggressive cash-out plan ranked last with red verdict, got %+v", comp.Items[2])
	}

	// Verify Markdown and CSV export
	brief := BuildExecutiveBrief(base, &comp, nil, "both")
	if !strings.Contains(brief.Markdown, "小幅提价 5% + 控费") || !strings.Contains(brief.Markdown, "| 排名 |") {
		t.Fatalf("unexpected Markdown brief: %s", brief.Markdown)
	}
	if !strings.Contains(brief.CSV, "方案名称") || !strings.Contains(brief.CSV, "小幅提价 5% + 控费") {
		t.Fatalf("unexpected CSV export: %s", brief.CSV)
	}

	// Reject < 2 or > 5 scenarios
	if _, err := CompareScenarios(base, "", []ScenarioCandidate{{Name: "only-one"}}, th, fixedNow()); err == nil {
		t.Fatal("expected error for < 2 scenarios")
	}
}

func TestAllSixWireTools_HTTPRoutes_AndConcurrentRaceSafety(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()
	ctx := context.Background()

	// Verify tool.list advertises all 6 tools
	listRaw, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list rpc error: %v", rpcErr)
	}
	var tools []extsdk.ToolSpec
	if err := json.Unmarshal(listRaw, &tools); err != nil {
		t.Fatalf("unmarshal tool.list: %v", err)
	}
	if len(tools) != 6 {
		t.Fatalf("expected 6 tools, got %d", len(tools))
	}

	// 1. tool.sandbox.create_baseline
	resBase := invokeTool(t, plug, ctx, ToolCreateBaseline, map[string]any{
		"name":            "华东工厂基线",
		"company_name":    "华东工厂",
		"currency":        "CNY",
		"period_type":     "monthly",
		"volume_units":    2000,
		"revenue":         "1200000.00",
		"unit_cost":       "700000.00",
		"freight_cost":    "60000.00",
		"returns_rebates": "24000.00",
		"fixed_overhead":  "180000.00",
		"fx_exposure":     "500000.00",
		"ar_days":         30,
		"ap_days":         30,
		"starting_cash":   "400000.00",
		"credit_limit":    "150000.00",
	})
	if resBase.IsError {
		t.Fatalf("create_baseline error: %s", resBase.Content)
	}
	var basePayload struct {
		Baseline BaselineModel `json:"baseline"`
	}
	if err := json.Unmarshal(resBase.Data, &basePayload); err != nil {
		t.Fatalf("unmarshal create_baseline: %v", err)
	}
	baseID := basePayload.Baseline.ID
	if baseID == "" || basePayload.Baseline.RevenueCents != 120000000 {
		t.Fatalf("unexpected saved baseline: %+v", basePayload.Baseline)
	}

	// 2. tool.sandbox.simulate (with immutable snapshot persistence)
	resSim := invokeTool(t, plug, ctx, ToolSimulate, map[string]any{
		"baseline_id":   baseID,
		"scenario_name": "提价 4% 测算",
		"save_snapshot": true,
		"shock": map[string]any{
			"price_change_bps":        400,
			"volume_change_bps":       -200,
			"freight_surge_bps":       1000,
			"fx_swing_bps":            200,
			"payment_terms_shift_days": 5,
		},
	})
	if resSim.IsError {
		t.Fatalf("simulate error: %s", resSim.Content)
	}
	var simResp SimulateResponse
	if err := json.Unmarshal(resSim.Data, &simResp); err != nil {
		t.Fatalf("unmarshal simulate: %v", err)
	}
	if simResp.SnapshotID == "" || simResp.Result.ProjectedNetProfitCents <= 0 {
		t.Fatalf("unexpected simulate response: %+v", simResp)
	}

	// 3. tool.sandbox.compare_scenarios
	resCmp := invokeTool(t, plug, ctx, ToolCompareScenarios, map[string]any{
		"baseline_id":     baseID,
		"title":           "提价 vs 让利",
		"save_comparison": true,
		"scenarios": []map[string]any{
			{"name": "方案A-提价", "shock": map[string]any{"price_change_bps": 400}},
			{"name": "方案B-降价", "shock": map[string]any{"price_change_bps": -800, "volume_change_bps": 1000}},
		},
	})
	if resCmp.IsError {
		t.Fatalf("compare_scenarios error: %s", resCmp.Content)
	}
	var cmpRes ComparisonResult
	if err := json.Unmarshal(resCmp.Data, &cmpRes); err != nil {
		t.Fatalf("unmarshal compare: %v", err)
	}
	if cmpRes.ID == "" || cmpRes.RecommendedName != "方案A-提价" {
		t.Fatalf("unexpected comparison result: %+v", cmpRes)
	}

	// 4. tool.sandbox.cashflow_stress
	resCF := invokeTool(t, plug, ctx, ToolCashflowStress, map[string]any{
		"baseline_id": baseID,
		"shock":       map[string]any{"payment_terms_shift_days": 30, "inventory_burst": "150000.00"},
	})
	if resCF.IsError {
		t.Fatalf("cashflow_stress error: %s", resCF.Content)
	}

	// 5. tool.sandbox.sensitivity_grid
	resSens := invokeTool(t, plug, ctx, ToolSensitivityGrid, map[string]any{
		"baseline_id": baseID,
	})
	if resSens.IsError {
		t.Fatalf("sensitivity_grid error: %s", resSens.Content)
	}
	var sgRes SensitivityGridResult
	if err := json.Unmarshal(resSens.Data, &sgRes); err != nil {
		t.Fatalf("unmarshal sensitivity_grid: %v", err)
	}
	if len(sgRes.Matrix) != 5 || len(sgRes.Matrix[0]) != 5 {
		t.Fatalf("expected 5x5 sensitivity matrix, got %dx%d", len(sgRes.Matrix), len(sgRes.Matrix[0]))
	}

	// 6. tool.sandbox.export_brief (by comparison_id and snapshot_id)
	resExp := invokeTool(t, plug, ctx, ToolExportBrief, map[string]any{
		"comparison_id": cmpRes.ID,
		"format":        "both",
	})
	if resExp.IsError {
		t.Fatalf("export_brief error: %s", resExp.Content)
	}
	var expRes ExportBriefResult
	if err := json.Unmarshal(resExp.Data, &expRes); err != nil {
		t.Fatalf("unmarshal export_brief: %v", err)
	}
	if !strings.Contains(expRes.Markdown, "方案A-提价") || !strings.Contains(expRes.CSV, "方案B-降价") {
		t.Fatalf("unexpected export brief: %+v", expRes)
	}

	// Verify /demo endpoint & prefix stripping
	demoRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/api/v1/ext/routes/ext-scenario-sandbox/demo",
		Body:   json.RawMessage(`{}`),
	})
	if demoRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /demo status=%d body=%s", demoRes.StatusCode, string(demoRes.Body))
	}

	// Concurrent stress under -race across tools & HTTP endpoints
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_ = invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
				Method: http.MethodGet,
				Path:   "/api/v1/ext/routes/ext-scenario-sandbox/baselines",
			})
			_ = invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
				Method: http.MethodPost,
				Path:   "/simulate",
				Body:   json.RawMessage(`{"baseline_id":"` + baseID + `","scenario_name":"并发方案","save_snapshot":true,"shock":{"price_change_bps":200}}`),
			})
			_ = invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
				Method: http.MethodGet,
				Path:   "/snapshots",
				Query:  "baseline_id=" + baseID,
			})
		}(i)
	}
	wg.Wait()

	// Verify /config update & validation (requires admin)
	cfgBad := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: testSandboxAdmin(),
		Method:    http.MethodPut,
		Path:      "/config",
		Body:      json.RawMessage(`{"healthy_margin_bps":500,"caution_margin_bps":900}`),
	})
	if cfgBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when caution > healthy, got %d", cfgBad.StatusCode)
	}
	cfgOK := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: testSandboxAdmin(),
		Method:    http.MethodPut,
		Path:      "/api/v1/ext/routes/ext-scenario-sandbox/config",
		Body:      json.RawMessage(`{"healthy_margin_bps":1500,"caution_margin_bps":600,"min_cash_buffer_weeks":6}`),
	})
	if cfgOK.StatusCode != http.StatusOK {
		t.Fatalf("PUT /config status=%d body=%s", cfgOK.StatusCode, string(cfgOK.Body))
	}
}
