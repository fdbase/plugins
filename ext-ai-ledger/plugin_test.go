package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func fixedNow() time.Time {
	return time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
}

func testAdminPrincipal() extsdk.Principal {
	return extsdk.Principal{
		UserID:    "usr-admin-1",
		OrgID:     "org-ledger-a",
		SpaceSlug: "space-finance",
		Role:      extsdk.RoleAdmin,
	}
}

func invokeWireHTTP(t *testing.T, p *Plugin, ctx context.Context, req wireclient.HTTPInvokeParams) wireclient.HTTPInvokeResult {
	t.Helper()
	if req.Principal.UserID == "" && req.Principal.OrgID == "" && req.Principal.SpaceSlug == "" && req.Principal.Role == "" {
		req.Principal = testAdminPrincipal()
	}
	rawParams, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal http params: %v", err)
	}
	resRaw, rpcErr := p.Dispatch(ctx, wireclient.MethodHTTPInvoke, rawParams)
	if rpcErr != nil {
		t.Fatalf("http.invoke %s %s rpcErr: %v", req.Method, req.Path, rpcErr)
	}
	var out wireclient.HTTPInvokeResult
	if err := json.Unmarshal(resRaw, &out); err != nil {
		t.Fatalf("unmarshal http result: %v", err)
	}
	return out
}

func invokeTool(t *testing.T, p *Plugin, ctx context.Context, toolName string, args any) extsdk.ToolResult {
	t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal tool args: %v", err)
	}
	rawParams, err := json.Marshal(extsdk.ToolInvocation{
		ToolName:  toolName,
		Arguments: rawArgs,
		Principal: testAdminPrincipal(),
	})
	if err != nil {
		t.Fatalf("marshal tool invocation: %v", err)
	}
	resRaw, rpcErr := p.Dispatch(ctx, wireclient.MethodToolInvoke, rawParams)
	if rpcErr != nil {
		t.Fatalf("tool.invoke %s rpcErr: %v", toolName, rpcErr)
	}
	var out extsdk.ToolResult
	if err := json.Unmarshal(resRaw, &out); err != nil {
		t.Fatalf("unmarshal tool result: %v", err)
	}
	return out
}

func TestIntegerMicroUnitArithmeticPrecision(t *testing.T) {
	// 1. Sub-cent token math: deepseek-chat (input 200c/1M, output 800c/1M, cached 50c/1M)
	// 1,000 input + 500 output + 200 cached = (200000 + 400000 + 10000) / 100 = 6100 micro-units (¥0.0061)
	rule := PricingRule{
		Model:                 "deepseek-chat",
		Currency:              "CNY",
		InputCentsPer1M:       200,
		OutputCentsPer1M:      800,
		CachedInputCentsPer1M: 50,
	}
	micro, err := CalculateTokenCostMicro(1000, 500, 200, rule)
	if err != nil {
		t.Fatalf("CalculateTokenCostMicro: %v", err)
	}
	if micro != 6100 {
		t.Fatalf("expected 6100 micro-units, got %d", micro)
	}
	if got := MicroToCents(micro); got != 1 {
		t.Fatalf("expected MicroToCents(6100) = 1 (half-away-from-zero), got %d", got)
	}
	if got := FormatMoneyMicro(micro, "CNY"); got != "¥0.0061" {
		t.Fatalf("expected ¥0.0061, got %q", got)
	}

	// 2. Large volume overflow safety: 500,000,000 input tokens at 2200c/1M = ¥11,000.00 = 11,000,000,000 micro-units
	bigRule := PricingRule{Model: "claude-sonnet-4", Currency: "CNY", InputCentsPer1M: 2200, OutputCentsPer1M: 11000}
	bigMicro, err := CalculateTokenCostMicro(500_000_000, 100_000_000, 0, bigRule)
	if err != nil {
		t.Fatalf("big CalculateTokenCostMicro: %v", err)
	}
	// 500M * 2200 / 100 = 11,000,000,000; 100M * 11000 / 100 = 11,000,000,000 -> total 22,000,000,000 (¥22,000.00)
	if bigMicro != 22_000_000_000 {
		t.Fatalf("expected 22000000000 micro-units, got %d", bigMicro)
	}
	if got := FormatMoneyMicro(bigMicro, "CNY"); got != "¥22,000.00" {
		t.Fatalf("expected ¥22,000.00, got %q", got)
	}

	// 3. Exact decimal parsing without float64 drift (e.g. "0.1" + "0.2" == "0.3" exact)
	a, err := ParseDecimalToMicro("0.1")
	if err != nil {
		t.Fatalf("parse 0.1: %v", err)
	}
	b, err := ParseDecimalToMicro("0.2")
	if err != nil {
		t.Fatalf("parse 0.2: %v", err)
	}
	c, err := ParseDecimalToMicro("0.3")
	if err != nil {
		t.Fatalf("parse 0.3: %v", err)
	}
	if a+b != c || c != 300_000 {
		t.Fatalf("decimal precision drift: %d + %d != %d", a, b, c)
	}

	// 4. Rounding beyond 6 decimal digits (half-away-from-zero)
	rUp, err := ParseDecimalToMicro("0.0000015")
	if err != nil || rUp != 2 {
		t.Fatalf("expected 2 micro-units for 0.0000015, got %d err=%v", rUp, err)
	}

	// 5. ROI calculation: 120 min saved at ¥150/hr = ¥300.00 labor saved; AI cost = ¥15.00 -> 20.00x (200000 bps)
	roi := ComputeROI(120, 15_000_000, 15000, "CNY")
	if roi.EstimatedLaborSavedCents != 30000 {
		t.Fatalf("expected 30000 labor saved cents, got %d", roi.EstimatedLaborSavedCents)
	}
	if roi.NetSavingsCents != 28500 {
		t.Fatalf("expected 28500 net savings cents, got %d", roi.NetSavingsCents)
	}
	if roi.ROIBps != 200000 || roi.ROIMultipleDisplay != "20.00x" {
		t.Fatalf("unexpected ROI: bps=%d display=%q", roi.ROIBps, roi.ROIMultipleDisplay)
	}
	if roi.SavedHoursDisplay != "2.00" {
		t.Fatalf("expected 2.00 hours, got %q", roi.SavedHoursDisplay)
	}
}

func TestLedgerTools_EndToEnd_Idempotency_Alerts_AndExports(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()
	ctx := context.Background()

	// 1. tool.list returns all 6 tools
	listRaw, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list: %v", rpcErr)
	}
	var tools []extsdk.ToolSpec
	if err := json.Unmarshal(listRaw, &tools); err != nil {
		t.Fatalf("unmarshal tool.list: %v", err)
	}
	if len(tools) != 6 {
		t.Fatalf("expected 6 tools, got %d", len(tools))
	}

	// 2. Record usage with idempotency_key & verify duplicate submission deduplicates
	first := invokeTool(t, plug, ctx, ToolRecordUsage, map[string]any{
		"idempotency_key": "req-dedup-001",
		"occurred_at":     "2026-12-02T09:00:00Z",
		"department":      "研发部",
		"employee":        "张三",
		"project":         "核心平台",
		"plugin_slug":     "ext-pm",
		"model":           "gpt-4o",
		"task_type":       "code_review",
		"input_tokens":    500000, // 500k * 1800 / 100 = 9,000,000 micro = ¥9.00
		"output_tokens":   250000, // 250k * 7200 / 100 = 18,000,000 micro = ¥18.00
		"cached_tokens":   0,
		"saved_minutes":   120,
	})
	if first.IsError {
		t.Fatalf("first record_usage failed: %s", first.Content)
	}
	var firstRes RecordUsageResult
	_ = json.Unmarshal(first.Data, &firstRes)
	if firstRes.Deduplicated || firstRes.Event.CostMicroUnits != 27_000_000 || firstRes.Event.CostCents != 2700 {
		t.Fatalf("unexpected first usage event: %+v", firstRes)
	}

	dup := invokeTool(t, plug, ctx, ToolRecordUsage, map[string]any{
		"idempotency_key": "req-dedup-001",
		"department":      "研发部",
		"model":           "gpt-4o",
		"cost_cents":      999999,
	})
	if dup.IsError {
		t.Fatalf("dup record_usage failed: %s", dup.Content)
	}
	var dupRes RecordUsageResult
	_ = json.Unmarshal(dup.Data, &dupRes)
	if !dupRes.Deduplicated || dupRes.Event.ID != firstRes.Event.ID || dupRes.Event.CostCents != 2700 {
		t.Fatalf("expected deduplicated original event, got %+v", dupRes)
	}

	// 3. Record additional events across days/depts/projects, including a failed task and a day spike
	for _, ev := range []map[string]any{
		{
			"occurred_at":   "2026-12-03T10:00:00Z",
			"department":    "销售部",
			"employee":      "李四",
			"project":       "大客户报价",
			"plugin_slug":   "ext-ambient-capture",
			"model":         "deepseek-chat",
			"cost":          "20.00",
			"saved_minutes": 90,
		},
		{
			"occurred_at":   "2026-12-04T10:00:00Z",
			"department":    "=FORMULA_DEPT", // test CSV formula sanitization
			"employee":      "王五",
			"project":       "大客户报价",
			"model":         "qwen-plus",
			"status":        "failed",
			"cost":          "10.00",
			"saved_minutes": 60, // failed task must zero out saved_minutes
		},
		{
			"occurred_at":   "2026-12-10T18:00:00Z",
			"department":    "研发部",
			"employee":      "张三",
			"project":       "核心平台",
			"model":         "claude-sonnet-4",
			"cost":          "150.00", // huge spike vs other days (¥27, ¥20, ¥10 -> avg ¥19 -> 7.89x!)
			"saved_minutes": 180,
		},
	} {
		r := invokeTool(t, plug, ctx, ToolRecordUsage, ev)
		if r.IsError {
			t.Fatalf("record_usage failed: %s", r.Content)
		}
	}

	// 4. Configure monthly budgets: global warning (cap ¥250, warn 80%, spent ¥207 = 82.80%), R&D exceeded (cap ¥100, spent ¥177)
	for _, b := range []map[string]any{
		{"scope_type": "global", "period_month": "*", "hard_cap": "250.00", "warn_bps": 8000},
		{"scope_type": "department", "scope_value": "研发部", "period_month": "2026-12", "hard_cap": "100.00", "warn_bps": 8000},
	} {
		br := invokeTool(t, plug, ctx, ToolSetBudget, b)
		if br.IsError {
			t.Fatalf("set_budget failed: %s", br.Content)
		}
	}

	// 5. Summary check: total cost = 27 + 20 + 10 + 150 = ¥207.00 (20700 cents), saved_minutes = 120 + 90 + 0 + 180 = 390 min
	sumTool := invokeTool(t, plug, ctx, ToolSummary, map[string]any{"period_month": "2026-12"})
	if sumTool.IsError {
		t.Fatalf("summary failed: %s", sumTool.Content)
	}
	var sum SummaryResult
	_ = json.Unmarshal(sumTool.Data, &sum)
	if sum.TotalTasks != 4 || sum.CompletedTasks != 3 || sum.FailedTasks != 1 {
		t.Fatalf("unexpected task counts: %+v", sum)
	}
	if sum.TotalCostCents != 20700 || sum.FailedCostCents != 1000 {
		t.Fatalf("unexpected cost totals: total=%d failed=%d", sum.TotalCostCents, sum.FailedCostCents)
	}
	if sum.ROI.SavedMinutes != 390 || sum.ROI.SavedHoursDisplay != "6.50" {
		t.Fatalf("unexpected saved minutes (failed event must not credit savings): %+v", sum.ROI)
	}
	if !sum.SuggestThrottle || sum.HealthSignal != "red" {
		t.Fatalf("expected red signal and suggest_throttle=true, got signal=%q throttle=%v", sum.HealthSignal, sum.SuggestThrottle)
	}

	// 6. Alerts check: must contain exceeded (研发部), warning (global), AND spike_anomaly (2026-12-10)
	alertTool := invokeTool(t, plug, ctx, ToolCheckAlerts, map[string]any{"period_month": "2026-12"})
	if alertTool.IsError {
		t.Fatalf("check_alerts failed: %s", alertTool.Content)
	}
	var al AlertsResult
	_ = json.Unmarshal(alertTool.Data, &al)
	if al.ExceededCount != 1 || al.WarningCount != 1 || al.SpikeCount != 1 {
		t.Fatalf("expected 1 exceeded, 1 warning, 1 spike; got %+v", al)
	}
	if !al.SuggestThrottle {
		t.Fatal("expected suggest_throttle=true")
	}

	// 7. Breakdown by department check
	bdTool := invokeTool(t, plug, ctx, ToolBreakdown, map[string]any{"period_month": "2026-12", "group_by": "department"})
	if bdTool.IsError {
		t.Fatalf("breakdown failed: %s", bdTool.Content)
	}
	var bd BreakdownResult
	_ = json.Unmarshal(bdTool.Data, &bd)
	if bd.RowCount != 3 || bd.Rows[0].Key != "研发部" || bd.Rows[0].BudgetStatus != "exceeded" {
		t.Fatalf("unexpected breakdown: %+v", bd)
	}

	// 8. Export statement check: BOM CSV + CSV injection hygiene + Markdown digest
	expTool := invokeTool(t, plug, ctx, ToolExportStatement, map[string]any{
		"period_month": "2026-12",
		"group_by":     "department",
		"format":       "both",
	})
	if expTool.IsError {
		t.Fatalf("export_statement failed: %s", expTool.Content)
	}
	var exp ExportStatementResult
	_ = json.Unmarshal(expTool.Data, &exp)
	if !strings.HasPrefix(exp.CSVContent, utf8BOM) {
		t.Fatal("CSV export missing UTF-8 BOM prefix")
	}
	if !strings.Contains(exp.CSVContent, "'=FORMULA_DEPT") {
		t.Fatalf("CSV export did not sanitize formula-leading department cell: %s", exp.CSVContent)
	}
	// Verify CSV parses cleanly after stripping BOM
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(exp.CSVContent, utf8BOM))).ReadAll()
	if err != nil {
		t.Fatalf("CSV parse error: %v", err)
	}
	if len(rows) != 5 { // header + 3 departments + total row
		t.Fatalf("expected 5 CSV rows, got %d", len(rows))
	}
	if rows[len(rows)-1][2] != "合计" || rows[len(rows)-1][9] != "207.00" {
		t.Fatalf("unexpected CSV total row: %+v", rows[len(rows)-1])
	}
	if !strings.Contains(exp.MarkdownContent, "# AI 工作量与花费分摊月报（2026-12 · 按部门）") {
		t.Fatalf("unexpected markdown header: %s", exp.MarkdownContent)
	}
	if !strings.Contains(exp.MarkdownContent, "建议立即限流") {
		t.Fatalf("markdown digest missing throttle guidance: %s", exp.MarkdownContent)
	}
}

func TestConcurrentIngestionAndDedupUnderRace(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()
	ctx := context.Background()

	const workers = 24
	const uniqueKeys = 8
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := fmt.Sprintf("race-key-%d", idx%uniqueKeys)
			res := invokeTool(t, plug, ctx, ToolRecordUsage, map[string]any{
				"idempotency_key": key,
				"occurred_at":     "2026-12-15T12:00:00Z",
				"department":      fmt.Sprintf("部门-%d", idx%3),
				"employee":        fmt.Sprintf("员工-%d", idx%4),
				"project":         "并发压测",
				"model":           "deepseek-chat",
				"input_tokens":    100000,
				"output_tokens":   50000,
				"saved_minutes":   30,
			})
			if res.IsError {
				t.Errorf("concurrent record_usage failed: %s", res.Content)
			}
			// Interleave concurrent reads to catch any map/slice data race
			_ = invokeTool(t, plug, ctx, ToolSummary, map[string]any{"period_month": "2026-12"})
			_ = invokeTool(t, plug, ctx, ToolCheckAlerts, map[string]any{"period_month": "2026-12"})
		}(i)
	}
	wg.Wait()

	sumTool := invokeTool(t, plug, ctx, ToolSummary, map[string]any{"period_month": "2026-12"})
	var sum SummaryResult
	_ = json.Unmarshal(sumTool.Data, &sum)
	if sum.TotalTasks != uniqueKeys {
		t.Fatalf("expected exactly %d deduplicated events under race, got %d", uniqueKeys, sum.TotalTasks)
	}
}

func TestHTTPEndpoints_DemoSeed_Settings_Pricing_AndCSVDownload(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = plug.Close() }()
	ctx := context.Background()

	// 1. Healthz via full host-prefixed route
	rHealth := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/api/v1/ext/routes/ext-ai-ledger/healthz",
	})
	if rHealth.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status=%d", rHealth.StatusCode)
	}
	var hMap map[string]any
	_ = json.Unmarshal(rHealth.Body, &hMap)
	if hMap["schema"] != AppLedgerSchemaName || hMap["storage_mode"] != "memory" {
		t.Fatalf("unexpected healthz payload: %+v", hMap)
	}

	// 2. Demo seed is idempotent
	rSeed1 := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/demo-seed",
		Query:  "period_month=2026-12",
	})
	if rSeed1.StatusCode != http.StatusOK {
		t.Fatalf("POST /demo-seed status=%d body=%s", rSeed1.StatusCode, string(rSeed1.Body))
	}
	rSeed2 := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/demo-seed",
		Query:  "period_month=2026-12",
	})
	var seed2 map[string]any
	_ = json.Unmarshal(rSeed2.Body, &seed2)
	if int(seed2["inserted"].(float64)) != 0 {
		t.Fatalf("expected 0 inserted on second demo-seed, got %+v", seed2)
	}

	// 3. Update hourly rate via POST /settings and custom pricing via POST /pricing
	rSet := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/settings",
		Body:   json.RawMessage(`{"hourly_rate":"200.00"}`),
	})
	if rSet.StatusCode != http.StatusOK {
		t.Fatalf("POST /settings status=%d body=%s", rSet.StatusCode, string(rSet.Body))
	}
	rPrice := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/pricing",
		Body:   json.RawMessage(`{"model":"custom-corp-llm","currency":"CNY","input_cents_per_1m":100,"output_cents_per_1m":300,"cached_input_cents_per_1m":25}`),
	})
	if rPrice.StatusCode != http.StatusOK {
		t.Fatalf("POST /pricing status=%d body=%s", rPrice.StatusCode, string(rPrice.Body))
	}

	// 4. Download raw BOM CSV via /export?download=1&format=csv
	rCSV := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/api/v1/ext/routes/ext-ai-ledger/export",
		Query:  "period_month=2026-12&group_by=department&format=csv&download=1",
	})
	if rCSV.StatusCode != http.StatusOK {
		t.Fatalf("GET /export?download=1 status=%d", rCSV.StatusCode)
	}
	if !strings.HasPrefix(rCSV.Headers["Content-Type"], "text/csv") || rCSV.Headers[internalTransparentHeader] != "text" {
		t.Fatalf("unexpected CSV download headers: %+v", rCSV.Headers)
	}
	var csvText string
	_ = json.Unmarshal(rCSV.Body, &csvText)
	if !strings.HasPrefix(csvText, utf8BOM) {
		t.Fatal("downloaded CSV missing UTF-8 BOM")
	}

	// 5. Delete budget cleanly
	rDel := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodDelete,
		Path:   "/budgets/global:*:2026-12",
	})
	if rDel.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /budgets/global:*:2026-12 status=%d body=%s", rDel.StatusCode, string(rDel.Body))
	}
}
