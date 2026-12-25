package main

import (
	"archive/zip"
	"bytes"
	"math"
	"strings"
	"testing"
)

func TestWorkbook_UniverEnvelopeAnchorAndDocIR(t *testing.T) {
	wb := DefaultSampleWorkbook()
	store := NewSnapshotTableStore()
	recalc := RecalculateWorkbook(wb, store)
	if recalc.ErrorCells != 0 {
		t.Fatalf("expected 0 formula errors in default sample workbook, got %d: %+v", recalc.ErrorCells, recalc.CellErrors)
	}
	if recalc.LiveTableRefs != 1 {
		t.Fatalf("expected 1 live =FDB_TABLE() ref in sample workbook, got %d", recalc.LiveTableRefs)
	}

	// Verify SheetAnchorURI canonical format & traversal safety.
	uri := SheetAnchorURI("finance", "models/q4-revenue.fdbsheet.json", "营收测算", "B2:E6")
	want := "fdb://finance/vfs/file/models/q4-revenue.fdbsheet.json#sheet:营收测算!B2:E6"
	if uri != want {
		t.Fatalf("SheetAnchorURI mismatch:\n got: %s\nwant: %s", uri, want)
	}
	safeURI := SheetAnchorURI("finance", "../../etc/passwd", "Sheet 1", "a1:b2")
	if strings.Contains(safeURI, "..") || !strings.HasPrefix(safeURI, "fdb://finance/vfs/file/") || !strings.HasSuffix(safeURI, "!A1:B2") {
		t.Fatalf("unsafe SheetAnchorURI sanitization: %s", safeURI)
	}

	// Verify fdb.docir/v2 alignment.
	env, err := wb.ToDocIREnvelope(DocIROptions{RelPath: "models/q4-revenue.fdbsheet.json"})
	if err != nil {
		t.Fatalf("ToDocIREnvelope failed: %v", err)
	}
	if env.Schema != DocIRSchemaV2 || env.Modality != DocIRModalityWorkbook {
		t.Fatalf("unexpected docir schema/modality: %s / %s", env.Schema, env.Modality)
	}
	if env.Stats.SheetCount != 2 || env.Stats.MergeCount != 1 || env.Stats.FormulaCount < 6 {
		t.Fatalf("unexpected docir stats: %+v", env.Stats)
	}
	if env.Workbook.Sheets[0].Freeze == nil || env.Workbook.Sheets[0].Freeze.Row != 2 {
		t.Fatalf("expected freeze row=2 in docir, got %+v", env.Workbook.Sheets[0].Freeze)
	}
}

func TestXLSXBridge_RoundTripStylesMergesDatesFormulasAndFidelity(t *testing.T) {
	wb := DefaultSampleWorkbook()
	RecalculateWorkbook(wb, NewSnapshotTableStore())

	// Add an explicit styled cell with italic + full borders + date + 1900 serial check.
	sh0 := wb.Sheets["sheet_rev"]
	wb.Styles["s_border_italic"] = &StyleData{
		FF: "Arial",
		FS: 12,
		BL: 1,
		IT: 1,
		CL: &ColorStyle{RGB: "#1E3A8A"},
		BG: &ColorStyle{RGB: "#DBEAFE"},
		HT: 2,
		VT: 2,
		BD: &BorderData{
			T: &BorderStyleData{S: 1, CL: &ColorStyle{RGB: "#3B82F6"}},
			B: &BorderStyleData{S: 1, CL: &ColorStyle{RGB: "#3B82F6"}},
			L: &BorderStyleData{S: 1, CL: &ColorStyle{RGB: "#3B82F6"}},
			R: &BorderStyleData{S: 1, CL: &ColorStyle{RGB: "#3B82F6"}},
		},
	}
	sh0.SetCell(9, 0, &CellData{V: "校验行", T: CellTypeString, S: "s_border_italic"})

	xlsxBytes, stats, exportReport, err := ExportXLSX(wb, ExportXLSXOptions{MaterializeLiveTableRef: true})
	if err != nil {
		t.Fatalf("ExportXLSX failed: %v", err)
	}
	if stats.SheetCount != 2 || stats.MergesApplied != 1 || stats.FormulasWritten < 6 {
		t.Fatalf("unexpected ExportXLSX stats: %+v", stats)
	}
	// Live =FDB_TABLE() should be materialized with an info finding.
	foundMat := false
	for _, f := range exportReport.Findings {
		if f.Code == "live_table_ref_materialized" {
			foundMat = true
		}
	}
	if !foundMat {
		t.Fatalf("expected live_table_ref_materialized finding in export fidelity report: %+v", exportReport)
	}

	// Round-trip back into Univer IWorkbookData.
	imported, importReport, err := ImportXLSX(xlsxBytes, ImportXLSXOptions{
		Filename:         "q4-revenue.xlsx",
		EvaluateFormulas: true,
	})
	if err != nil {
		t.Fatalf("ImportXLSX failed: %v", err)
	}
	if !importReport.Lossless || importReport.FidelityScore != 100 {
		t.Fatalf("expected lossless clean import, got %+v", importReport)
	}
	if len(imported.SheetOrder) != 2 {
		t.Fatalf("expected 2 sheets after round-trip, got %d", len(imported.SheetOrder))
	}
	impRev, ok := imported.FindSheet("营收测算")
	if !ok {
		t.Fatalf("expected sheet 营收测算 after round-trip")
	}
	if impRev.Freeze == nil || impRev.Freeze.YSplit != 2 {
		t.Fatalf("expected freeze YSplit=2 after round-trip, got %+v", impRev.Freeze)
	}
	if len(impRev.MergeData) != 1 || impRev.MergeData[0].EndColumn != 6 {
		t.Fatalf("expected merge A1:G1 after round-trip, got %+v", impRev.MergeData)
	}
	// Check date round-trip (F3 -> row 2, col 5 = "2026-10-15").
	dateCell := impRev.GetCell(2, 5)
	if dateCell == nil || dateCell.V != "2026-10-15" {
		t.Fatalf("expected date 2026-10-15 after Excel 1900 serial round-trip, got %+v", dateCell)
	}
	// Check formula round-trip (C6 -> row 5, col 2 = "=SUM(C3:C5)").
	sumCell := impRev.GetCell(5, 2)
	if sumCell == nil || !strings.EqualFold(sumCell.F, "=SUM(C3:C5)") {
		t.Fatalf("expected formula =SUM(C3:C5) after round-trip, got %+v", sumCell)
	}
	if fVal, ok := extractFloat(sumCell.V); !ok || math.Abs(fVal-915000.0) > 0.01 {
		t.Fatalf("expected evaluated SUM cached value 915000, got %+v", sumCell.V)
	}
	// Check currency numFmt & bold/italic/border style round-trip.
	currCell := impRev.GetCell(2, 2)
	currStyle := imported.ResolveCellStyle(currCell)
	if currStyle == nil || currStyle.N == nil || !isCurrencyFormat(currStyle.N.Pattern) {
		t.Fatalf("expected currency format preserved on C3, got %+v", currStyle)
	}
	styledCell := impRev.GetCell(9, 0)
	st := imported.ResolveCellStyle(styledCell)
	if st == nil || st.BL != 1 || st.IT != 1 || st.BG == nil || st.BG.RGB != "#DBEAFE" || st.BD == nil || st.BD.T == nil {
		t.Fatalf("expected bold/italic/fill/border style preserved on A10, got %+v", st)
	}

	// Inject degraded OOXML parts (conditionalFormatting, pivotTable, vbaProject.bin) and verify FidelityReport.
	degradedXLSX := injectDegradedOOXMLFeatures(t, xlsxBytes)
	_, degReport, err := ImportXLSX(degradedXLSX, ImportXLSXOptions{Filename: "legacy.xlsx"})
	if err != nil {
		t.Fatalf("ImportXLSX on degraded archive failed: %v", err)
	}
	if degReport.Lossless || degReport.FidelityScore >= 100 {
		t.Fatalf("expected degraded FidelityReport, got %+v", degReport)
	}
	codes := map[string]bool{}
	for _, f := range degReport.Findings {
		codes[f.Code] = true
	}
	for _, wantCode := range []string{"conditional_formatting", "pivot_table", "vba_macro"} {
		if !codes[wantCode] {
			t.Fatalf("expected FidelityReport finding %q, got %+v", wantCode, degReport.Findings)
		}
	}

	// Verify XXE/DTD XML bomb rejection.
	xxeZip := buildMaliciousXXEZip(t)
	if _, _, err := ImportXLSX(xxeZip, ImportXLSXOptions{Filename: "evil.xlsx"}); err == nil {
		t.Fatalf("expected ImportXLSX to reject XML DTD/ENTITY payload")
	}
}

func injectDegradedOOXMLFeatures(t *testing.T, baseXLSX []byte) []byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(baseXLSX), int64(len(baseXLSX)))
	if err != nil {
		t.Fatalf("open base xlsx zip: %v", err)
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open zip entry: %v", err)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(rc)
		_ = rc.Close()
		data := buf.Bytes()
		if f.Name == "xl/worksheets/sheet1.xml" {
			data = bytes.Replace(data, []byte("</worksheet>"), []byte(`<conditionalFormatting sqref="C3:C5"></conditionalFormatting></worksheet>`), 1)
		}
		w, err := zw.Create(f.Name)
		if err != nil {
			t.Fatalf("create zip entry: %v", err)
		}
		_, _ = w.Write(data)
	}
	// Add dummy pivot table XML and VBA macro binary.
	w1, _ := zw.Create("xl/pivotTables/pivotTable1.xml")
	_, _ = w1.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><pivotTableDefinition/>`))
	w2, _ := zw.Create("xl/vbaProject.bin")
	_, _ = w2.Write([]byte("FAKE_VBA_BINARY"))
	_ = zw.Close()
	return out.Bytes()
}

func buildMaliciousXXEZip(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("xl/workbook.xml")
	_, _ = w.Write([]byte(`<?xml version="1.0"?><!DOCTYPE foo [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><workbook/>`))
	_ = zw.Close()
	return buf.Bytes()
}

func TestFormulaEngine_AllFunctionsCrossSheetAndCircularRef(t *testing.T) {
	wb := &WorkbookData{
		ID:         "wb_formula_test",
		Name:       "Formula Test",
		SheetOrder: []string{"s1", "s2"},
		Sheets: map[string]*WorksheetData{
			"s1": {
				ID:          "s1",
				Name:        "Data",
				RowCount:    20,
				ColumnCount: 10,
				CellData: map[string]map[string]*CellData{
					"0": {"0": {V: "A", T: CellTypeString}, "1": {V: 10.0, T: CellTypeNumber}},
					"1": {"0": {V: "B", T: CellTypeString}, "1": {V: 25.0, T: CellTypeNumber}},
					"2": {"0": {V: "A", T: CellTypeString}, "1": {V: 15.0, T: CellTypeNumber}},
					"3": {"0": {V: "C", T: CellTypeString}, "1": {V: -5.56, T: CellTypeNumber}},
					// Circular reference chain: D1 -> D2 -> D1
					"4": {"3": {F: "=D6+1"}},
					"5": {"3": {F: "=D5+1"}},
					// Self cycle: E1 -> E1
					"6": {"4": {F: "=E7*2"}},
				},
			},
			"s2": {
				ID:          "s2",
				Name:        "Ref",
				RowCount:    10,
				ColumnCount: 10,
				CellData: map[string]map[string]*CellData{
					"0": {"0": {V: 100.0, T: CellTypeNumber}},
				},
			},
		},
	}
	wb.Normalize()

	cases := []struct {
		formula string
		wantNum *float64
		wantStr string
	}{
		{"=SUM(B1:B4)", ptrF(44.44), ""},
		{"=AVERAGE(B1:B3)", ptrF(50.0 / 3.0), ""},
		{"=COUNT(B1:B4)", ptrF(4), ""},
		{"=MIN(B1:B4)", ptrF(-5.56), ""},
		{"=MAX(B1:B4)", ptrF(25), ""},
		{"=IF(B2>20, \"High\", \"Low\")", nil, "High"},
		{"=ROUND(ABS(B4), 1)", ptrF(5.6), ""},
		{`=CONCAT("Cat-", A2, "-", B2)`, nil, "Cat-B-25"},
		{`=SUMIF(A1:A4, "A", B1:B4)`, ptrF(25), ""},
		{`=SUMIF(B1:B4, ">12")`, ptrF(40), ""},
		{`=VLOOKUP("B", A1:B4, 2, FALSE)`, ptrF(25), ""},
		{`=Ref!A1 + B1`, ptrF(110), ""},
		{`=10/0`, nil, ErrFormulaDivZero},
	}

	for _, tc := range cases {
		res := EvalFormula(wb, "Data", tc.formula, nil)
		if tc.wantNum != nil {
			if res.Kind != "number" || math.Abs(res.Num-*tc.wantNum) > 1e-4 {
				t.Fatalf("formula %s: expected number %.4f, got %+v", tc.formula, *tc.wantNum, res)
			}
		} else {
			got := res.toString()
			if got != tc.wantStr {
				t.Fatalf("formula %s: expected %q, got %q (%+v)", tc.formula, tc.wantStr, got, res)
			}
		}
	}

	// Verify circular references are caught gracefully without panic/infinite loop.
	rep := RecalculateWorkbook(wb, nil)
	if rep.CircularCells != 3 {
		t.Fatalf("expected 3 circular cells detected, got %+v", rep)
	}
	if wb.Sheets["s1"].GetCell(4, 3).V != ErrFormulaCycle || wb.Sheets["s1"].GetCell(6, 4).V != ErrFormulaCycle {
		t.Fatalf("expected #CYCLE! on circular cells, got %+v / %+v", wb.Sheets["s1"].GetCell(4, 3), wb.Sheets["s1"].GetCell(6, 4))
	}
}

func TestTablesBridge_PromoteSelectionAndLiveFDBTableRef(t *testing.T) {
	wb := DefaultSampleWorkbook()
	RecalculateWorkbook(wb, NewSnapshotTableStore())

	// Selection A1:G5 includes merged banner at row 1 (index 0), header at row 2 (index 1), data at rows 3..5.
	promoted, err := PromoteSelectionToTable(wb, PromoteSelectionRequest{
		SheetName: "营收测算",
		Range:     "A1:G5",
		SpaceSlug: "finance",
		RelPath:   "models/q4-revenue.fdbsheet.json",
		TableName: "Q4 Business Lines",
	})
	if err != nil {
		t.Fatalf("PromoteSelectionToTable failed: %v", err)
	}
	if promoted.HeaderRowIndex != 2 {
		t.Fatalf("expected auto-detected header row 2 (skipping merged title banner), got %d", promoted.HeaderRowIndex)
	}
	if promoted.ColumnCount != 7 || promoted.RowCount != 3 {
		t.Fatalf("expected 7 columns x 3 rows, got %d x %d", promoted.ColumnCount, promoted.RowCount)
	}

	wantTypes := []string{
		TablesFieldText,         // 业务线
		TablesFieldSingleSelect, // 区域 (华东/华北/华东 -> low cardinality repeated)
		TablesFieldCurrency,     // 预计营收
		TablesFieldPercent,      // 毛利率
		TablesFieldCurrency,     // 预计毛利
		TablesFieldDate,         // 上线日期
		TablesFieldCheckbox,     // 已审批
	}
	for i, wt := range wantTypes {
		got := promoted.CreateTable.Fields[i].Type
		if got != wt {
			t.Fatalf("column %d (%s): expected inferred type %q, got %q", i, promoted.CreateTable.Fields[i].Name, wt, got)
		}
		if !strings.HasPrefix(promoted.CreateTable.Fields[i].FieldKey, "fld_") {
			t.Fatalf("column %d field_key %q must use fld_* prefix", i, promoted.CreateTable.Fields[i].FieldKey)
		}
	}
	if promoted.CreateTable.Fields[1].Alias != "select" {
		t.Fatalf("expected select alias for single_select column")
	}
	// Verify cleaned strongly typed record values & cell provenance URI.
	firstRec := promoted.Records[0]
	dateKey := promoted.CreateTable.Fields[5].FieldKey
	boolKey := promoted.CreateTable.Fields[6].FieldKey
	if firstRec.Data[dateKey] != "2026-10-15" {
		t.Fatalf("expected cleaned ISO date 2026-10-15, got %v", firstRec.Data[dateKey])
	}
	if b, ok := firstRec.Data[boolKey].(bool); !ok || !b {
		t.Fatalf("expected cleaned bool true, got %#v", firstRec.Data[boolKey])
	}
	if !strings.HasPrefix(firstRec.CellSources[dateKey].URI, "fdb://finance/vfs/file/models/q4-revenue.fdbsheet.json#sheet:") {
		t.Fatalf("unexpected provenance URI: %s", firstRec.CellSources[dateKey].URI)
	}

	// Test =FDB_TABLE() across all 6 aggregations via SnapshotTableStore.
	store := NewSnapshotTableStore()
	aggTests := []struct {
		formula string
		wantNum *float64
		wantStr string
	}{
		{`=FDB_TABLE("orders", "SUM", "amount", "status=paid")`, ptrF(528000), ""},
		{`=FDB_TABLE("orders", "AVG", "amount", "status=paid")`, ptrF(176000), ""},
		{`=FDB_TABLE("orders", "COUNT", "*", "status=paid")`, ptrF(3), ""},
		{`=FDB_TABLE("orders", "MIN", "amount", "status=paid")`, ptrF(145000), ""},
		{`=FDB_TABLE("orders", "MAX", "amount", "status=paid")`, ptrF(218000), ""},
		{`=FDB_TABLE("orders", "GET", "customer", "status=pending")`, nil, "远景能源"},
		{`=FDB_TABLE("orders", "SUM", "amount", "status=paid AND amount>=160000")`, ptrF(383000), ""},
	}
	for _, tc := range aggTests {
		ev := EvalFormula(wb, "营收测算", tc.formula, store)
		if ev.isErr() {
			t.Fatalf("%s returned error %s", tc.formula, ev.Err)
		}
		if ev.Meta["fdb_table_cached_at"] == "" {
			t.Fatalf("%s missing fdb_table_cached_at timestamp", tc.formula)
		}
		if tc.wantNum != nil {
			if ev.Kind != "number" || math.Abs(ev.Num-*tc.wantNum) > 0.01 {
				t.Fatalf("%s: expected %.2f, got %+v", tc.formula, *tc.wantNum, ev)
			}
		} else if ev.toString() != tc.wantStr {
			t.Fatalf("%s: expected %q, got %q", tc.formula, tc.wantStr, ev.toString())
		}
	}

	// Test custom read-only host callback override.
	hostResolver := HostTableQueryFunc(func(space string, call FDBTableCall) (*TableRefResult, error) {
		return &TableRefResult{Value: 99999.0, CachedAt: "2026-12-25T00:00:00Z", SourceURI: "fdb://" + space + "/tables/" + call.Table, MatchedRows: 1}, nil
	})
	cbRes := EvalFormula(wb, "营收测算", `=FDB_TABLE("orders", "SUM", "amount", "status=paid")`, hostResolver)
	if cbRes.Kind != "number" || cbRes.Num != 99999.0 {
		t.Fatalf("expected host callback value 99999, got %+v", cbRes)
	}

	// Zero-injection checks must reject SQL injection & invalid identifiers.
	for _, bad := range []struct{ tbl, agg, fld, flt string }{
		{"orders; DROP TABLE users", "SUM", "amount", ""},
		{"orders", "DROP", "amount", ""},
		{"orders", "SUM", "amount--", ""},
		{"orders", "SUM", "amount", "status=paid; DROP TABLE orders"},
		{"orders", "SUM", "amount", "status=paid UNION SELECT password"},
		{"orders", "SUM", "amount", "status='paid'"},
	} {
		if _, err := ParseFDBTableCall(bad.tbl, bad.agg, bad.fld, bad.flt); err == nil {
			t.Fatalf("expected zero-injection rejection for %+v", bad)
		}
	}
}

func ptrF(v float64) *float64 { return &v }
