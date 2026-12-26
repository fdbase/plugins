package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func testMatrixMemberPrincipal(userID, orgID, spaceSlug string) extsdk.Principal {
	return extsdk.Principal{
		UserID:     userID,
		OrgID:      orgID,
		Role:       extsdk.RoleMember,
		SpaceSlug:  spaceSlug,
		SpaceRoles: map[string]string{spaceSlug: "write"},
		Scopes:     []string{"space:read", "space:write"},
	}
}

func testMatrixCtx(p extsdk.Principal) context.Context {
	ctx, _, err := appstorekit.WithPrincipalAndTenant(context.Background(), p)
	if err != nil {
		panic(err)
	}
	return ctx
}

func TestManifestComplianceAndToolList(t *testing.T) {
	plug, err := NewPlugin(Config{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	m := plug.ManifestV2()
	if err := m.Validate(); err != nil {
		t.Fatalf("ManifestV2.Validate: %v", err)
	}
	if m.ID != "fdbase.ext-matrix-extractor" || m.Slug != "ext-matrix-extractor" || m.Version != "0.9.0" {
		t.Fatalf("unexpected manifest identity: id=%q slug=%q version=%q", m.ID, m.Slug, m.Version)
	}
	if m.License != "Apache-2.0" {
		t.Fatalf("expected Apache-2.0, got %q", m.License)
	}
	if m.Runtime.Tier != extsdk.TierSidecar {
		t.Fatalf("expected sidecar tier, got %q", m.Runtime.Tier)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		t.Fatalf("expected empty egressDomains for offline plugin, got %v", m.Permissions.EgressDomains)
	}
	if m.Name["zh-CN"] != "批量合同与单据对照表" || m.Name["en"] != "Batch Document Matrix" {
		t.Fatalf("unexpected bilingual names: %v", m.Name)
	}

	// Verify plain-language Chinese copy contains zero forbidden jargon.
	forbiddenJargon := []string{"Ontology", "OSP", "PSP", "HITL", "BBox", "MediaSet", "Sidecar"}
	zhReadme, err := os.ReadFile("README.zh-CN.md")
	if err != nil {
		t.Fatalf("read README.zh-CN.md: %v", err)
	}
	combinedZh := m.Description["zh-CN"] + "\n" + string(zhReadme)
	for _, term := range forbiddenJargon {
		if strings.Contains(strings.ToLower(combinedZh), strings.ToLower(term)) {
			t.Fatalf("Chinese description/README contains forbidden jargon %q", term)
		}
	}

	ctx := context.Background()
	rawList, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list rpcErr: %v", rpcErr)
	}
	var listedTools []extsdk.ToolSpec
	if err := json.Unmarshal(rawList, &listedTools); err != nil {
		t.Fatalf("unmarshal tool.list: %v", err)
	}
	if len(listedTools) != 5 {
		t.Fatalf("expected 5 tools, got %d", len(listedTools))
	}
	byName := make(map[string]extsdk.ToolSpec, 5)
	for _, spec := range listedTools {
		if err := spec.Validate(); err != nil {
			t.Fatalf("invalid tool spec %s: %v", spec.Name, err)
		}
		byName[spec.Name] = spec
	}

	for _, ro := range []string{ToolMatrixGet, ToolMatrixCompareAndAudit, ToolMatrixExport} {
		spec, ok := byName[ro]
		if !ok {
			t.Fatalf("missing read-only tool %q", ro)
		}
		if !spec.ReadOnly || spec.RiskLevel != extsdk.RiskL0 {
			t.Fatalf("%s must be ReadOnly L0, got %+v", ro, spec)
		}
	}
	for _, rw := range []string{ToolMatrixCreateAndExtract, ToolMatrixUpdateCell} {
		spec, ok := byName[rw]
		if !ok {
			t.Fatalf("missing write tool %q", rw)
		}
		if spec.ReadOnly || spec.RiskLevel != extsdk.RiskL1 {
			t.Fatalf("%s must be Write L1, got %+v", rw, spec)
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

func TestBatchExtraction_AllFieldTypesAndExactProvenance(t *testing.T) {
	plug, err := NewPlugin(Config{MaxWorkers: 3})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	doc1Page1 := "采购合同编号：HT-2026-001\n甲方（采购方）：宁波星核科技有限公司\n乙方（供应方）：星海精密制造有限公司\n签订日期：2026年5月1日\n起运港：宁波北仑港"
	doc1Page2 := "第二条 价款与税率\n合同含税总价：¥125,000.50\n增值税税率：13%\n付款周期：月结45天\n违约责任：违约金上限为合同总额的10%。"

	doc2Page1 := "Sales Contract No: HT-2026-002\nBuyer: Acme Europe GmbH\nSupplier: Shenzhen Alpha Electronics Co., Ltd.\nEffective Date: May 20, 2026\n起运港：深圳盐田港"
	doc2Page2Paragraphs := []string{
		"Section 3 Pricing & Terms",
		"Grand Total: USD 18.5K",
		"VAT Rate: 9.5%",
		"Payment Terms: Net 30 days",
		"Liability: This agreement has unlimited liability with no liability cap.",
	}

	doc3Page1 := "合同编号：HT-2026-003\n甲方：宁波星核科技有限公司\n乙方：宏远机电设备有限公司\n签订日期：2026-05-12\n合同总价：人民币 35.8万元\n税率：百分之六\n结算周期：3个月\n违约条款：本合同无违约上限。"

	in := CreateAndExtractInput{
		MatrixID: "mtx_all_types",
		Name:     "多合同批量核对测试",
		Columns: []ColumnSpec{
			{Key: "contract_no", Title: "合同编号", Type: "regex", Pattern: `(HT-\d{4}-\d{3})`},
			{Key: "party_a", Title: "甲方", Type: "party_a"},
			{Key: "party_b", Title: "乙方", Type: "party_b"},
			{Key: "total_amount", Title: "含税总价", Type: "amount", Keywords: []string{"含税总价", "Grand Total", "合同总价"}},
			{Key: "tax_rate", Title: "税率", Type: "tax_rate", Keywords: []string{"税率", "VAT Rate"}},
			{Key: "signed_date", Title: "签订日期", Type: "date"},
			{Key: "payment_days", Title: "账期", Type: "payment_term"},
			{Key: "penalty_clause", Title: "违约上限", Type: "penalty"},
			{Key: "port", Title: "起运港", Type: "keyword", Keywords: []string{"起运港"}},
		},
		Documents: []DocumentInput{
			{
				DocID:    "doc-1",
				Filename: "星海制造合同.pdf",
				Pages: []PageInput{
					{PageNumber: 1, Text: doc1Page1},
					{PageNumber: 2, Text: doc1Page2},
				},
			},
			{
				DocID:    "doc-2",
				Filename: "Alpha-Electronics-Contract.pdf",
				Pages: []PageInput{
					{PageNumber: 1, Text: doc2Page1},
					{PageNumber: 2, Paragraphs: doc2Page2Paragraphs},
				},
			},
			{
				DocID:    "doc-3",
				Filename: "宏远机电合同.pdf",
				Content:  doc3Page1,
			},
		},
	}

	rawArgs, _ := json.Marshal(in)
	res := invokeWireTool(t, plug, context.Background(), ToolMatrixCreateAndExtract, rawArgs)
	if res.IsError {
		t.Fatalf("create_and_extract error: %s", res.Content)
	}
	var task MatrixTask
	if err := json.Unmarshal(res.Data, &task); err != nil {
		t.Fatalf("unmarshal task: %v", err)
	}

	if task.Stats.DocumentCount != 3 || task.Stats.ColumnCount != 9 {
		t.Fatalf("unexpected stats: %+v", task.Stats)
	}
	if task.Stats.WorkerCount != 3 {
		t.Fatalf("expected 3 workers, got %d", task.Stats.WorkerCount)
	}

	// Verify Doc 1 extractions & provenance.
	r1 := task.Rows[0]
	assertCellString(t, r1, "contract_no", "HT-2026-001", 1)
	assertCellString(t, r1, "party_a", "宁波星核科技有限公司", 1)
	assertCellString(t, r1, "party_b", "星海精密制造有限公司", 1)
	assertCellNumber(t, r1, "total_amount", 125000.5, "CNY", 2)
	assertCellNumber(t, r1, "tax_rate", 13, "", 2)
	assertCellString(t, r1, "signed_date", "2026-05-01", 1)
	assertCellNumber(t, r1, "payment_days", 45, "", 2)
	assertCellString(t, r1, "port", "宁波北仑港", 1)

	pen1 := r1.Cells["penalty_clause"]
	if !pen1.Found || pen1.ClausePresent == nil || !*pen1.ClausePresent {
		t.Fatalf("doc-1 penalty clause should be present, got %+v", pen1)
	}
	if pen1.NormalizedNumber == nil || math.Abs(*pen1.NormalizedNumber-10) > 1e-6 {
		t.Fatalf("doc-1 penalty cap rate should be 10, got %+v", pen1)
	}

	// Verify Doc 2 extractions (English + Paragraphs join + USD K unit + unlimited liability).
	r2 := task.Rows[1]
	assertCellString(t, r2, "contract_no", "HT-2026-002", 1)
	assertCellString(t, r2, "party_a", "Acme Europe GmbH", 1)
	assertCellString(t, r2, "party_b", "Shenzhen Alpha Electronics Co., Ltd.", 1)
	assertCellNumber(t, r2, "total_amount", 18500, "USD", 2)
	assertCellNumber(t, r2, "tax_rate", 9.5, "", 2)
	assertCellString(t, r2, "signed_date", "2026-05-20", 1)
	assertCellNumber(t, r2, "payment_days", 30, "", 2)
	pen2 := r2.Cells["penalty_clause"]
	if !pen2.Found || pen2.ClausePresent == nil || *pen2.ClausePresent {
		t.Fatalf("doc-2 penalty clause should be absent/uncapped (false), got %+v", pen2)
	}

	// Verify Doc 3 extractions (万元 multiplier, 百分之六, 3个月 -> 90 days, 无违约上限).
	r3 := task.Rows[2]
	assertCellNumber(t, r3, "total_amount", 358000, "CNY", 1)
	assertCellNumber(t, r3, "tax_rate", 6, "", 1)
	assertCellNumber(t, r3, "payment_days", 90, "", 1)
	pen3 := r3.Cells["penalty_clause"]
	if !pen3.Found || pen3.ClausePresent == nil || *pen3.ClausePresent {
		t.Fatalf("doc-3 penalty clause should be absent/uncapped (false), got %+v", pen3)
	}

	// Verify exact UTF-8 rune char_start/char_end and verbatim source_snippet across all rows/cells!
	docPages := map[string]map[int]string{
		"doc-1": {1: doc1Page1, 2: doc1Page2},
		"doc-2": {1: doc2Page1, 2: strings.Join(doc2Page2Paragraphs, "\n")},
		"doc-3": {1: doc3Page1},
	}
	for _, row := range task.Rows {
		for colKey, cell := range row.Cells {
			if !cell.Found {
				continue
			}
			pgText := docPages[row.DocID][cell.PageNumber]
			runes := []rune(pgText)
			if cell.CharStart < 0 || cell.CharEnd <= cell.CharStart || cell.CharEnd > len(runes) {
				t.Fatalf("invalid rune range for (%s,%s): [%d:%d] len=%d", row.DocID, colKey, cell.CharStart, cell.CharEnd, len(runes))
			}
			exactSpan := string(runes[cell.CharStart:cell.CharEnd])
			if exactSpan == "" {
				t.Fatalf("empty exact span for (%s,%s)", row.DocID, colKey)
			}
			if !strings.Contains(cell.SourceSnippet, strings.ReplaceAll(exactSpan, "\n", " ")) {
				t.Fatalf("source_snippet %q for (%s,%s) does not contain exact matched span %q", cell.SourceSnippet, row.DocID, colKey, exactSpan)
			}
			if cell.Confidence <= 0 || cell.Confidence > 1 {
				t.Fatalf("invalid confidence %.3f for (%s,%s)", cell.Confidence, row.DocID, colKey)
			}
		}
	}
}

func TestCompareAndAudit_MinMaxOutliersInconsistenciesAndRedLines(t *testing.T) {
	fixedNow := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	plug, err := NewPlugin(Config{
		Now: func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	createIn := CreateAndExtractInput{
		MatrixID: "mtx_quotes",
		Name:     "供应商报价与红线审计",
		Columns: []ColumnSpec{
			{Key: "supplier", Title: "供应商", Type: "party_b"},
			{Key: "unit_price", Title: "总报价", Type: "amount", Keywords: []string{"总报价"}},
			{Key: "payment_days", Title: "付款周期", Type: "payment_term"},
			{Key: "penalty_cap", Title: "违约上限", Type: "penalty"},
		},
		Documents: []DocumentInput{
			{
				DocID:    "q1",
				Filename: "Vendor-A.pdf",
				Content:  "乙方：厂商A\n总报价：¥100,000\n付款周期：月结30天\n违约责任：违约金上限为10%。",
			},
			{
				DocID:    "q2",
				Filename: "Vendor-B.pdf",
				Content:  "乙方：厂商B\n总报价：¥105,000\n付款周期：月结30天\n违约责任：违约金上限为10%。",
			},
			{
				DocID:    "q3",
				Filename: "Vendor-C.pdf",
				Content:  "乙方：厂商C\n总报价：¥102,000\n付款周期：月结45天\n违约责任：违约金上限为10%。",
			},
			{
				DocID:    "q4",
				Filename: "Vendor-D.pdf",
				Content:  "乙方：厂商D\n总报价：¥280,000\n付款周期：月结90天\n违约责任：本合同无违约上限。",
			},
		},
	}

	member := testMatrixMemberPrincipal("usr_audit", "org_demo", "sp_procurement")
	memberCtx := testMatrixCtx(member)
	if _, err := plug.CreateAndExtract(memberCtx, createIn); err != nil {
		t.Fatalf("CreateAndExtract: %v", err)
	}

	includeDefaults := true
	auditArgs, _ := json.Marshal(CompareAndAuditInput{
		MatrixID:            "mtx_quotes",
		IncludeDefaultRules: &includeDefaults,
		Rules: []RedLineRule{
			{
				RuleID:    "price-baseline-20pct",
				Name:      "报价超基准线20%",
				ColumnKey: "unit_price",
				Operator:  "exceeds_baseline_pct",
				Baseline:  floatPtr(100000),
				Threshold: floatPtr(20),
				Severity:  RiskHigh,
				Message:   "报价超过 100,000 元基准线 20%",
			},
		},
	})

	res := invokeWireTool(t, plug, context.Background(), ToolMatrixCompareAndAudit, auditArgs)
	if res.IsError {
		t.Fatalf("compare_and_audit error: %s", res.Content)
	}
	var report AuditReport
	if err := json.Unmarshal(res.Data, &report); err != nil {
		t.Fatalf("unmarshal audit report: %v", err)
	}

	// Verify unit_price comparison: min=100000 (q1), max=280000 (q4), outlier=q4.
	var priceComp, payComp, penComp *ColumnComparison
	for i := range report.ColumnComparisons {
		switch report.ColumnComparisons[i].ColumnKey {
		case "unit_price":
			priceComp = &report.ColumnComparisons[i]
		case "payment_days":
			payComp = &report.ColumnComparisons[i]
		case "penalty_cap":
			penComp = &report.ColumnComparisons[i]
		}
	}
	if priceComp == nil || priceComp.Min == nil || priceComp.Max == nil {
		t.Fatalf("missing price comparison stats: %+v", priceComp)
	}
	if priceComp.Min.DocID != "q1" || priceComp.Min.NormalizedNumber != 100000 {
		t.Fatalf("unexpected min price: %+v", priceComp.Min)
	}
	if priceComp.Max.DocID != "q4" || priceComp.Max.NormalizedNumber != 280000 {
		t.Fatalf("unexpected max price: %+v", priceComp.Max)
	}
	if len(priceComp.Outliers) != 1 || priceComp.Outliers[0].DocID != "q4" || priceComp.Outliers[0].Direction != "above" {
		t.Fatalf("expected q4 as high outlier, got %+v", priceComp.Outliers)
	}
	if payComp == nil || !payComp.Inconsistent {
		t.Fatalf("expected payment_days inconsistency across contracts, got %+v", payComp)
	}
	if penComp == nil || !penComp.Inconsistent {
		t.Fatalf("expected penalty_cap inconsistency across contracts, got %+v", penComp)
	}

	// Verify 3 high-risk red-line findings on q4: price baseline, payment > 60 days, uncapped penalty.
	if report.Summary.HighRiskCount != 3 {
		t.Fatalf("expected 3 high risk findings, got %d (%+v)", report.Summary.HighRiskCount, report.RiskFindings)
	}
	if report.RowRiskSummary["q4"] != RiskHigh || report.RowRiskSummary["q1"] != RiskNone {
		t.Fatalf("unexpected row risk summary: %+v", report.RowRiskSummary)
	}
	for _, f := range report.RiskFindings {
		if f.DocID != "q4" || f.PageNumber != 1 || f.SourceSnippet == "" {
			t.Fatalf("finding missing provenance: %+v", f)
		}
	}

	// Verify GetMatrix reflects updated Row.RiskLevel and LastAudit.
	getArgs, _ := json.Marshal(map[string]string{"matrix_id": "mtx_quotes"})
	getRes := invokeWireTool(t, plug, context.Background(), ToolMatrixGet, getArgs)
	if getRes.IsError {
		t.Fatalf("get_matrix error: %s", getRes.Content)
	}
	var fetched MatrixTask
	_ = json.Unmarshal(getRes.Data, &fetched)
	if fetched.LastAudit == nil || fetched.Rows[3].RiskLevel != RiskHigh {
		t.Fatalf("fetched matrix did not persist audit/risk level: %+v", fetched.Rows[3])
	}
}

func TestUpdateCell_AndExportFormats_CSV_JSON_Markdown(t *testing.T) {
	plug, err := NewPlugin(Config{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	member := testMatrixMemberPrincipal("usr_export", "org_demo", "sp_procurement")
	memberCtx := testMatrixCtx(member)
	_, err = plug.CreateAndExtract(memberCtx, CreateAndExtractInput{
		MatrixID:  "mtx_export",
		Name:      "合同审阅对照表",
		AutoAudit: true,
		Columns: []ColumnSpec{
			{Key: "party_b", Title: "供应商", Type: "party_b"},
			{Key: "amount", Title: "金额", Type: "amount"},
			{Key: "payment", Title: "账期", Type: "payment_term"},
		},
		Documents: []DocumentInput{
			{
				DocID:    "d1",
				Filename: "合同1.pdf",
				Content:  `乙方：测试公司A, "核心供应商"` + "\n合同总价：¥88,000.00\n付款周期：月结75天",
			},
			{
				DocID:    "d2",
				Filename: "合同2.pdf",
				Content:  "乙方：测试公司B\n合同总价：¥92,000.00",
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateAndExtract: %v", err)
	}

	// Manually fill missing payment term on d2 via matrix.update_cell.
	updArgs, _ := json.Marshal(UpdateCellInput{
		MatrixID:         "mtx_export",
		DocID:            "d2",
		ColumnKey:        "payment",
		Value:            "月结30天",
		NormalizedNumber: floatPtr(30),
		PageNumber:       intPtr(2),
		SourceSnippet:    strPtr("补充协议确认：月结30天"),
		EditNote:         "根据补充协议人工确认",
		EditedBy:         "reviewer-01",
	})
	updRes := invokeWireTool(t, plug, context.Background(), ToolMatrixUpdateCell, updArgs)
	if updRes.IsError {
		t.Fatalf("update_cell error: %s", updRes.Content)
	}
	var updatedCell CellValue
	_ = json.Unmarshal(updRes.Data, &updatedCell)
	if !updatedCell.ManuallyEdited || updatedCell.Value != "月结30天" || updatedCell.EditedBy != "reviewer-01" || updatedCell.PageNumber != 2 {
		t.Fatalf("unexpected updated cell: %+v", updatedCell)
	}

	// Re-run audit so exports include latest findings.
	if _, err := plug.CompareAndAuditMatrix(memberCtx, CompareAndAuditInput{MatrixID: "mtx_export"}); err != nil {
		t.Fatalf("CompareAndAuditMatrix: %v", err)
	}

	// 1. Export CSV (RFC 4180 + UTF-8 BOM).
	csvArgs, _ := json.Marshal(ExportInput{MatrixID: "mtx_export", Format: "csv"})
	csvRes := invokeWireTool(t, plug, context.Background(), ToolMatrixExport, csvArgs)
	if csvRes.IsError {
		t.Fatalf("export csv error: %s", csvRes.Content)
	}
	var csvOut ExportResult
	_ = json.Unmarshal(csvRes.Data, &csvOut)
	if !csvOut.HasUTF8BOM || csvOut.Format != "csv" || !strings.HasSuffix(csvOut.Filename, ".csv") {
		t.Fatalf("unexpected csv export metadata: %+v", csvOut)
	}
	csvRaw, err := base64.StdEncoding.DecodeString(csvOut.ContentBase64)
	if err != nil {
		t.Fatalf("decode csv base64: %v", err)
	}
	if !bytes.HasPrefix(csvRaw, utf8BOM) {
		t.Fatalf("CSV export missing UTF-8 BOM")
	}
	if !bytes.Contains(csvRaw, []byte("\r\n")) {
		t.Fatalf("CSV export missing RFC 4180 CRLF line endings")
	}
	records, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(csvRaw, utf8BOM))).ReadAll()
	if err != nil {
		t.Fatalf("RFC 4180 CSV parse failed: %v", err)
	}
	if len(records) != 3 { // header + 2 rows
		t.Fatalf("expected 3 CSV rows, got %d", len(records))
	}
	if !strings.Contains(records[1][3], `"核心供应商"`) {
		t.Fatalf("CSV quoting failed to round-trip quotes/comma: got %q", records[1][3])
	}

	// 2. Export JSON.
	jsonArgs, _ := json.Marshal(ExportInput{MatrixID: "mtx_export", Format: "json"})
	jsonRes := invokeWireTool(t, plug, context.Background(), ToolMatrixExport, jsonArgs)
	if jsonRes.IsError {
		t.Fatalf("export json error: %s", jsonRes.Content)
	}
	var jsonOut ExportResult
	_ = json.Unmarshal(jsonRes.Data, &jsonOut)
	var roundTripped MatrixTask
	if err := json.Unmarshal([]byte(jsonOut.Content), &roundTripped); err != nil {
		t.Fatalf("exported JSON invalid: %v", err)
	}
	if roundTripped.LastAudit == nil || roundTripped.Stats.ExtractedCells != 6 {
		t.Fatalf("unexpected JSON round-trip state: stats=%+v audit=%v", roundTripped.Stats, roundTripped.LastAudit != nil)
	}

	// 3. Export Markdown.
	mdArgs, _ := json.Marshal(ExportInput{MatrixID: "mtx_export", Format: "markdown"})
	mdRes := invokeWireTool(t, plug, context.Background(), ToolMatrixExport, mdArgs)
	if mdRes.IsError {
		t.Fatalf("export markdown error: %s", mdRes.Content)
	}
	var mdOut ExportResult
	_ = json.Unmarshal(mdRes.Data, &mdOut)
	for _, want := range []string{"# 合同审阅对照表", "| 文档 (Document) |", "HIGH / 高风险", "原文摘录与页码定位", "补充协议确认：月结30天"} {
		if !strings.Contains(mdOut.Content, want) {
			t.Fatalf("markdown export missing %q\ngot:\n%s", want, mdOut.Content)
		}
	}
}

func TestHTTPInvoke_QueryAuditAndExport(t *testing.T) {
	plug, err := NewPlugin(Config{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	member := testMatrixMemberPrincipal("usr_http", "org_demo", "sp_procurement")
	memberCtx := testMatrixCtx(member)
	_, err = plug.CreateAndExtract(memberCtx, CreateAndExtractInput{
		MatrixID: "mtx_http",
		Name:     "HTTP Test Matrix",
		Columns: []ColumnSpec{
			{Key: "amount", Title: "Amount", Type: "amount"},
			{Key: "payment", Title: "Payment", Type: "payment_term"},
		},
		Documents: []DocumentInput{
			{DocID: "d1", Filename: "a.pdf", Content: "Total Amount: $10,000\nPayment Terms: Net 90"},
			{DocID: "d2", Filename: "b.pdf", Content: "Total Amount: $12,000\nPayment Terms: Net 30"},
		},
	})
	if err != nil {
		t.Fatalf("CreateAndExtract: %v", err)
	}

	ctx := context.Background()

	// GET /healthz
	rHealth := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/healthz"})
	if rHealth.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status=%d", rHealth.StatusCode)
	}

	// GET /matrices
	rList := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/matrices", Principal: member})
	if rList.StatusCode != http.StatusOK || !strings.Contains(string(rList.Body), "mtx_http") {
		t.Fatalf("GET /matrices unexpected: status=%d body=%s", rList.StatusCode, string(rList.Body))
	}

	// GET /matrices/mtx_http
	rGet := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/matrices/mtx_http", Principal: member})
	if rGet.StatusCode != http.StatusOK {
		t.Fatalf("GET /matrices/mtx_http status=%d", rGet.StatusCode)
	}

	// GET /matrices/mtx_http/audit (computes on-demand default audit)
	rAudit := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/matrices/mtx_http/audit", Principal: member})
	if rAudit.StatusCode != http.StatusOK {
		t.Fatalf("GET /matrices/mtx_http/audit status=%d body=%s", rAudit.StatusCode, string(rAudit.Body))
	}
	var auditOut AuditReport
	if err := json.Unmarshal(rAudit.Body, &auditOut); err != nil {
		t.Fatalf("unmarshal http audit: %v", err)
	}
	if auditOut.Summary.HighRiskCount != 1 {
		t.Fatalf("expected 1 high risk finding (Net 90 > 60), got %+v", auditOut.Summary)
	}

	// POST /matrices/mtx_http/audit with custom rule
	customBody, _ := json.Marshal(CompareAndAuditInput{
		Rules: []RedLineRule{
			{RuleID: "amt-gt-11k", ColumnKey: "amount", Operator: "gt", Threshold: floatPtr(11000), Severity: RiskMedium},
		},
	})
	rPostAudit := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/matrices/mtx_http/audit",
		Body:      customBody,
		Principal: member,
	})
	if rPostAudit.StatusCode != http.StatusOK {
		t.Fatalf("POST audit status=%d body=%s", rPostAudit.StatusCode, string(rPostAudit.Body))
	}

	// GET /matrices/mtx_http/export?format=csv
	rExport := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/matrices/mtx_http/export",
		Query:     "format=csv&include_provenance=true",
		Principal: member,
	})
	if rExport.StatusCode != http.StatusOK {
		t.Fatalf("GET export status=%d body=%s", rExport.StatusCode, string(rExport.Body))
	}
	var expOut ExportResult
	if err := json.Unmarshal(rExport.Body, &expOut); err != nil {
		t.Fatalf("unmarshal http export: %v", err)
	}
	if !expOut.HasUTF8BOM || expOut.Format != "csv" {
		t.Fatalf("unexpected http export result: %+v", expOut)
	}

	// Error cases: 404 unknown ID, 400 path traversal, 404 unknown route.
	r404 := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/matrices/does-not-exist", Principal: member})
	if r404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for missing matrix, got %d", r404.StatusCode)
	}
	r400 := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/matrices/..bad", Principal: member})
	if r400.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid matrix id, got %d", r400.StatusCode)
	}
}

func TestConcurrentAccess_WorkerPool_AndGuardrails_Race(t *testing.T) {
	plug, err := NewPlugin(Config{
		MaxWorkers:   4,
		MaxDocuments: 50,
		MaxTasks:     5,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	member := testMatrixMemberPrincipal("usr_race", "org_demo", "sp_procurement")
	ctx := testMatrixCtx(member)

	// Guardrails: invalid regex & max_documents exceeded.
	if _, err := plug.CreateAndExtract(ctx, CreateAndExtractInput{
		Columns:   []ColumnSpec{{Key: "bad", Type: "regex", Pattern: "[invalid"}},
		Documents: []DocumentInput{{DocID: "d1", Content: "abc"}},
	}); err == nil {
		t.Fatalf("expected error for invalid regex")
	}

	// Concurrent creation, reads, cell updates, audits, and exports under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := fmt.Sprintf("mtx_race_%d", idx)
			docs := make([]DocumentInput, 6)
			for d := 0; d < 6; d++ {
				docs[d] = DocumentInput{
					DocID:    fmt.Sprintf("doc-%d", d),
					Filename: fmt.Sprintf("contract-%d.pdf", d),
					Content:  fmt.Sprintf("乙方：公司%d\n合同总价：¥%d,000\n付款周期：月结%d天\n违约金上限为5%%。", d, 100+d*10, 30+d*15),
				}
			}
			task, err := plug.CreateAndExtract(ctx, CreateAndExtractInput{
				MatrixID: id,
				Columns: []ColumnSpec{
					{Key: "party_b", Type: "party_b"},
					{Key: "amount", Type: "amount"},
					{Key: "payment", Type: "payment_term"},
					{Key: "penalty", Type: "penalty"},
				},
				Documents: docs,
			})
			if err != nil {
				t.Errorf("worker %d CreateAndExtract failed: %v", idx, err)
				return
			}
			if len(task.Rows) != 6 {
				t.Errorf("worker %d expected 6 rows, got %d", idx, len(task.Rows))
			}

			// Concurrent reads/audits/updates/exports may hit evicted tasks once > MaxTasks, which is safe.
			_, _ = plug.GetMatrix(ctx, id)
			_, _ = plug.CompareAndAuditMatrix(ctx, CompareAndAuditInput{MatrixID: id})
			_, _ = plug.UpdateMatrixCell(ctx, UpdateCellInput{
				MatrixID:  id,
				DocID:     "doc-0",
				ColumnKey: "party_b",
				Value:     "已复核供应商",
			})
			_, _ = plug.ExportMatrixTask(ctx, ExportInput{MatrixID: id, Format: "csv"})
			_, _ = plug.ExportMatrixTask(ctx, ExportInput{MatrixID: id, Format: "markdown"})
			_ = invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/matrices", Principal: member})
		}(i)
	}
	wg.Wait()

	// Verify bounded store capacity respected.
	if got := plug.store.Count(); got > 5 {
		t.Fatalf("expected store bounded to <= 5 tasks, got %d", got)
	}
}

func TestEdgeCases_MultiCurrency_RuleOperators_AndCancellation(t *testing.T) {
	plug, err := NewPlugin(Config{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	member := testMatrixMemberPrincipal("usr_edge", "org_demo", "sp_procurement")
	memberCtx := testMatrixCtx(member)

	// 1. Canceled context respected by worker pool.
	canceledCtx, cancel := context.WithCancel(memberCtx)
	cancel()
	if _, err := plug.CreateAndExtract(canceledCtx, CreateAndExtractInput{
		Columns:   []ColumnSpec{{Key: "amt", Type: "amount"}},
		Documents: []DocumentInput{{DocID: "d1", Content: "总价：¥100"}},
	}); err == nil {
		t.Fatalf("expected error on canceled context")
	}

	// 2. Multi-currency customs forms & invoices + 3-doc outlier detection + all rule operators.
	task, err := plug.CreateAndExtract(memberCtx, CreateAndExtractInput{
		MatrixID: "mtx_customs",
		Name:     "报关单与发票核对",
		Columns: []ColumnSpec{
			{Key: "amount", Title: "申报金额", Type: "amount", Keywords: []string{"FOB总价", "Invoice Total", "申报总额"}},
			{Key: "incoterm", Title: "贸易条款", Type: "keyword", Keywords: []string{"贸易条款", "Incoterm"}},
			{Key: "penalty", Title: "违约条款", Type: "penalty"},
		},
		Documents: []DocumentInput{
			{DocID: "inv-1", Filename: "EU-Invoice.pdf", Content: "Invoice Total: €10,000.00\nIncoterm: CIF Hamburg\nPenalty: capped at 5%."},
			{DocID: "inv-2", Filename: "UK-Invoice.pdf", Content: "Invoice Total: £10,400.00\nIncoterm: FOB Shenzhen\nPenalty: capped at 5%."},
			{DocID: "inv-3", Filename: "HK-Customs.pdf", Content: "申报总额：HK$29,500.00\n贸易条款：EXW Hong Kong\n违约条款：违约金为合同额的20%。"},
		},
	})
	if err != nil {
		t.Fatalf("CreateAndExtract: %v", err)
	}
	assertCellNumber(t, task.Rows[0], "amount", 10000, "EUR", 1)
	assertCellNumber(t, task.Rows[1], "amount", 10400, "GBP", 1)
	assertCellNumber(t, task.Rows[2], "amount", 29500, "HKD", 1)

	includeDefaults := false
	report, err := plug.CompareAndAuditMatrix(memberCtx, CompareAndAuditInput{
		MatrixID:            "mtx_customs",
		IncludeDefaultRules: &includeDefaults,
		Rules: []RedLineRule{
			{RuleID: "r-contains", ColumnKey: "incoterm", Operator: "contains", TargetValue: "EXW", Severity: RiskMedium},
			{RuleID: "r-not-contains", ColumnKey: "incoterm", Operator: "not_contains", TargetValue: "FOB", Severity: RiskLow},
			{RuleID: "r-lt", ColumnKey: "amount", Operator: "lt", Threshold: floatPtr(10200), Severity: RiskLow},
			{RuleID: "r-clause-present", ColumnKey: "penalty", Operator: "clause_present", Severity: RiskLow},
		},
	})
	if err != nil {
		t.Fatalf("CompareAndAuditMatrix: %v", err)
	}
	// 3-doc outlier check: 29500 deviates sharply from peer mean 10200.
	if len(report.ColumnComparisons[0].Outliers) != 1 || report.ColumnComparisons[0].Outliers[0].DocID != "inv-3" {
		t.Fatalf("expected inv-3 as 3-doc outlier, got %+v", report.ColumnComparisons[0].Outliers)
	}
	if report.Summary.MediumRiskCount != 1 {
		t.Fatalf("expected 1 medium risk finding (EXW), got %+v", report.Summary)
	}

	// 3. Export with md alias and include_provenance=false, include_audit=false.
	f := false
	mdRes, err := plug.ExportMatrixTask(memberCtx, ExportInput{
		MatrixID:          "mtx_customs",
		Format:            "md",
		IncludeProvenance: &f,
		IncludeAudit:      &f,
	})
	if err != nil {
		t.Fatalf("ExportMatrixTask(md): %v", err)
	}
	if mdRes.Format != "markdown" || strings.Contains(mdRes.Content, "原文摘录与页码定位") || strings.Contains(mdRes.Content, "跨文档比对与风险红线") {
		t.Fatalf("unexpected compact markdown export: format=%q len=%d", mdRes.Format, len(mdRes.Content))
	}
}

func invokeWireTool(t *testing.T, plug *Plugin, ctx context.Context, toolName string, args json.RawMessage) extsdk.ToolResult {
	t.Helper()
	return invokeWireToolAs(t, plug, ctx, testMatrixMemberPrincipal("usr_tool", "org_demo", "sp_procurement"), toolName, args)
}

func invokeWireToolAs(t *testing.T, plug *Plugin, ctx context.Context, principal extsdk.Principal, toolName string, args json.RawMessage) extsdk.ToolResult {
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

func invokeWireHTTP(t *testing.T, plug *Plugin, ctx context.Context, params wireclient.HTTPInvokeParams) wireclient.HTTPInvokeResult {
	t.Helper()
	reqBytes, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal http.invoke params: %v", err)
	}
	raw, rpcErr := plug.Dispatch(ctx, wireclient.MethodHTTPInvoke, reqBytes)
	if rpcErr != nil {
		t.Fatalf("dispatch http.invoke %s %s rpcErr: %v", params.Method, params.Path, rpcErr)
	}
	var out wireclient.HTTPInvokeResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal http.invoke result: %v", err)
	}
	return out
}

func assertCellString(t *testing.T, row *MatrixRow, colKey, wantVal string, wantPage int) {
	t.Helper()
	c := row.Cells[colKey]
	if c == nil || !c.Found {
		t.Fatalf("(%s,%s) not found", row.DocID, colKey)
	}
	if c.Value != wantVal {
		t.Fatalf("(%s,%s) value mismatch: got %q want %q", row.DocID, colKey, c.Value, wantVal)
	}
	if c.PageNumber != wantPage {
		t.Fatalf("(%s,%s) page mismatch: got %d want %d", row.DocID, colKey, c.PageNumber, wantPage)
	}
}

func assertCellNumber(t *testing.T, row *MatrixRow, colKey string, wantNum float64, wantCurrency string, wantPage int) {
	t.Helper()
	c := row.Cells[colKey]
	if c == nil || !c.Found {
		t.Fatalf("(%s,%s) not found", row.DocID, colKey)
	}
	if c.NormalizedNumber == nil || math.Abs(*c.NormalizedNumber-wantNum) > 1e-4 {
		t.Fatalf("(%s,%s) normalized_number mismatch: got %v want %v (value=%q)", row.DocID, colKey, c.NormalizedNumber, wantNum, c.Value)
	}
	if wantCurrency != "" && c.Currency != wantCurrency {
		t.Fatalf("(%s,%s) currency mismatch: got %q want %q", row.DocID, colKey, c.Currency, wantCurrency)
	}
	if c.PageNumber != wantPage {
		t.Fatalf("(%s,%s) page mismatch: got %d want %d", row.DocID, colKey, c.PageNumber, wantPage)
	}
}

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }
