package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/xuri/excelize/v2"
)

// --- 1. 90/10 Inbound Fidelity Triage Probe (office.inspect_fidelity + HTTP route) ---

func TestInspectFidelity_90_10_TriageMatrix(t *testing.T) {
	t.Run("clean_docx_routes_wash_and_live", func(t *testing.T) {
		docx := makeSampleQuotationDocx(t)
		rep, err := InspectOfficeFidelity(docx, "quotation.docx", DefaultZipLimits())
		if err != nil {
			t.Fatalf("InspectOfficeFidelity: %v", err)
		}
		if rep.Format != "docx" || rep.RecommendedRoute != RouteWashAndLive || rep.Score < 90 {
			t.Fatalf("expected clean docx to route wash_and_live with score>=90, got %+v", rep)
		}
		if len(rep.Warnings) != 0 || len(rep.DetectedFeatures) != 0 {
			t.Fatalf("expected zero warnings/features on clean docx, got %+v", rep)
		}
	})

	t.Run("docx_with_vba_macro_routes_wopi_fallback", func(t *testing.T) {
		raw := buildTestZip(t, map[string]string{
			"word/document.xml":   `<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Macro Doc</w:t></w:r></w:p></w:body></w:document>`,
			"word/vbaProject.bin": "FAKE_VBA_BINARY",
		})
		rep, err := InspectOfficeFidelity(raw, "macro.docm", DefaultZipLimits())
		if err != nil {
			t.Fatalf("InspectOfficeFidelity: %v", err)
		}
		if rep.RecommendedRoute != RouteWOPIFallback {
			t.Fatalf("expected wopi_fallback for VBA macro, got %+v", rep)
		}
		if !slices.Contains(rep.DetectedFeatures, "vba_macro") {
			t.Fatalf("expected vba_macro feature, got %v", rep.DetectedFeatures)
		}
	})

	t.Run("docx_with_digital_signature_routes_wopi_fallback", func(t *testing.T) {
		raw := buildTestZip(t, map[string]string{
			"word/document.xml":        `<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Signed</w:t></w:r></w:p></w:body></w:document>`,
			"_xmlsignatures/sig1.xml":  `<?xml version="1.0"?><Signature/>`,
			"_xmlsignatures/origin.sigs": "",
		})
		rep, err := InspectOfficeFidelity(raw, "signed.docx", DefaultZipLimits())
		if err != nil {
			t.Fatalf("InspectOfficeFidelity: %v", err)
		}
		if rep.RecommendedRoute != RouteWOPIFallback || !slices.Contains(rep.DetectedFeatures, "digital_signature") {
			t.Fatalf("expected wopi_fallback + digital_signature, got %+v", rep)
		}
	})

	t.Run("docx_with_activex_and_ole_routes_wopi_fallback", func(t *testing.T) {
		raw := buildTestZip(t, map[string]string{
			"word/document.xml":            `<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Embedded</w:t></w:r></w:p></w:body></w:document>`,
			"word/activeX/activeX1.xml":    `<?xml version="1.0"?><ax/>`,
			"word/embeddings/oleObj1.bin":  "OLE_PAYLOAD",
		})
		rep, err := InspectOfficeFidelity(raw, "ole.docx", DefaultZipLimits())
		if err != nil {
			t.Fatalf("InspectOfficeFidelity: %v", err)
		}
		if rep.RecommendedRoute != RouteWOPIFallback {
			t.Fatalf("expected wopi_fallback, got %+v", rep)
		}
		if !slices.Contains(rep.DetectedFeatures, "activex_control") || !slices.Contains(rep.DetectedFeatures, "ole_embedding") {
			t.Fatalf("expected activex_control and ole_embedding features, got %v", rep.DetectedFeatures)
		}
	})

	t.Run("docx_single_smartart_warns_but_washes_while_many_smartart_fallbacks", func(t *testing.T) {
		one := buildTestZip(t, map[string]string{
			"word/document.xml":      `<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Org</w:t></w:r></w:p></w:body></w:document>`,
			"word/diagrams/data1.xml": `<?xml version="1.0"?><dgm/>`,
		})
		rep1, err := InspectOfficeFidelity(one, "one.docx", DefaultZipLimits())
		if err != nil {
			t.Fatalf("InspectOfficeFidelity(one): %v", err)
		}
		if rep1.RecommendedRoute != RouteWashAndLive || !slices.Contains(rep1.DetectedFeatures, "smartart") {
			t.Fatalf("expected 1 SmartArt to stay wash_and_live with warning, got %+v", rep1)
		}

		three := buildTestZip(t, map[string]string{
			"word/document.xml":      `<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Org</w:t></w:r></w:p></w:body></w:document>`,
			"word/diagrams/data1.xml": `<?xml version="1.0"?><dgm/>`,
			"word/diagrams/data2.xml": `<?xml version="1.0"?><dgm/>`,
			"word/diagrams/data3.xml": `<?xml version="1.0"?><dgm/>`,
		})
		rep3, err := InspectOfficeFidelity(three, "three.docx", DefaultZipLimits())
		if err != nil {
			t.Fatalf("InspectOfficeFidelity(three): %v", err)
		}
		if rep3.RecommendedRoute != RouteWOPIFallback || !slices.Contains(rep3.DetectedFeatures, "complex_drawingml") {
			t.Fatalf("expected 3 SmartArts to route wopi_fallback, got %+v", rep3)
		}
	})

	t.Run("xlsx_high_merge_and_formula_density_routes_wopi_fallback", func(t *testing.T) {
		// 12 cells total, 8 merged cells (>60% merge ratio) -> wopi_fallback.
		mergedSheet := `<?xml version="1.0"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
			<sheetData>
				<row r="1"><c r="A1"><v>1</v></c><c r="B1"><v>2</v></c><c r="C1"><v>3</v></c><c r="D1"><v>4</v></c></row>
				<row r="2"><c r="A2"><v>5</v></c><c r="B2"><v>6</v></c><c r="C2"><v>7</v></c><c r="D2"><v>8</v></c></row>
				<row r="3"><c r="A3"><v>9</v></c><c r="B3"><v>10</v></c><c r="C3"><v>11</v></c><c r="D3"><v>12</v></c></row>
			</sheetData>
			<mergeCells count="2"><mergeCell ref="A1:D1"/><mergeCell ref="A2:D2"/></mergeCells>
		</worksheet>`
		rawMerged := buildTestZip(t, map[string]string{
			"xl/workbook.xml":          `<?xml version="1.0"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`,
			"xl/worksheets/sheet1.xml": mergedSheet,
		})
		repM, err := InspectOfficeFidelity(rawMerged, "financial.xlsx", DefaultZipLimits())
		if err != nil {
			t.Fatalf("InspectOfficeFidelity(merged xlsx): %v", err)
		}
		if repM.RecommendedRoute != RouteWOPIFallback || !slices.Contains(repM.DetectedFeatures, "high_merge_density") {
			t.Fatalf("expected high_merge_density -> wopi_fallback, got %+v", repM)
		}
		if repM.Metrics.MergedCellCount != 8 || repM.Metrics.MergedCellRatio <= 0.30 {
			t.Fatalf("unexpected merge metrics: %+v", repM.Metrics)
		}

		// High formula density (24 formula cells out of 25 -> 96%).
		var rowsXML strings.Builder
		for r := 1; r <= 25; r++ {
			if r == 1 {
				fmt.Fprintf(&rowsXML, `<row r="%d"><c r="A%d"><v>10</v></c></row>`, r, r)
			} else {
				fmt.Fprintf(&rowsXML, `<row r="%d"><c r="A%d"><f>Sheet2!A%d*2</f></c></row>`, r, r, r)
			}
		}
		formulaSheet := `<?xml version="1.0"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>` + rowsXML.String() + `</sheetData></worksheet>`
		rawFormulas := buildTestZip(t, map[string]string{
			"xl/workbook.xml":          `<?xml version="1.0"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`,
			"xl/worksheets/sheet1.xml": formulaSheet,
		})
		repF, err := InspectOfficeFidelity(rawFormulas, "model.xlsx", DefaultZipLimits())
		if err != nil {
			t.Fatalf("InspectOfficeFidelity(formula xlsx): %v", err)
		}
		if repF.RecommendedRoute != RouteWOPIFallback || !slices.Contains(repF.DetectedFeatures, "high_formula_density") {
			t.Fatalf("expected high_formula_density -> wopi_fallback, got %+v", repF)
		}
		if repF.Metrics.FormulaCount != 24 || repF.Metrics.CrossSheetFormulaCount != 24 {
			t.Fatalf("unexpected formula metrics: %+v", repF.Metrics)
		}
	})

	t.Run("pptx_heavy_animations_routes_wopi_fallback", func(t *testing.T) {
		animSlide := `<?xml version="1.0"?><p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"><p:cSld><p:spTree/></p:cSld><p:timing><p:tnLst><p:par><p:anim/></p:par></p:tnLst></p:timing></p:sld>`
		raw := buildTestZip(t, map[string]string{
			"ppt/presentation.xml":  `<?xml version="1.0"?><p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"/>`,
			"ppt/slides/slide1.xml": animSlide,
			"ppt/slides/slide2.xml": animSlide,
			"ppt/slides/slide3.xml": animSlide,
		})
		rep, err := InspectOfficeFidelity(raw, "launch.pptx", DefaultZipLimits())
		if err != nil {
			t.Fatalf("InspectOfficeFidelity(pptx): %v", err)
		}
		if rep.RecommendedRoute != RouteWOPIFallback || !slices.Contains(rep.DetectedFeatures, "pptx_animations") {
			t.Fatalf("expected pptx_animations -> wopi_fallback, got %+v", rep)
		}
	})

	t.Run("wire_tool_and_http_route_dispatch", func(t *testing.T) {
		plug, err := NewPlugin(Config{})
		if err != nil {
			t.Fatalf("NewPlugin: %v", err)
		}
		defer plug.Close()

		ctx := context.Background()
		macroDocx := buildTestZip(t, map[string]string{
			"word/document.xml":   `<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Hello</w:t></w:r></w:p></w:body></w:document>`,
			"word/vbaProject.bin": "VBA",
		})
		bodyBytes, _ := json.Marshal(map[string]any{
			"filename":       "macro.docm",
			"content_base64": base64.StdEncoding.EncodeToString(macroDocx),
		})

		// Tool dispatch
		toolRes := invokeWireTool(t, plug, ctx, ToolInspectFidelity, bodyBytes)
		if toolRes.IsError {
			t.Fatalf("office.inspect_fidelity tool error: %s", toolRes.Content)
		}
		var repTool FidelityReport
		if err := json.Unmarshal(toolRes.Data, &repTool); err != nil {
			t.Fatalf("unmarshal tool report: %v", err)
		}
		if repTool.RecommendedRoute != RouteWOPIFallback {
			t.Fatalf("expected wopi_fallback from tool, got %+v", repTool)
		}

		// Wire HTTP dispatch: POST /api/v1/ext/routes/ext-office-tools/inspect-fidelity
		httpParams, _ := json.Marshal(wireclient.HTTPInvokeParams{
			Method: http.MethodPost,
			Path:   "/api/v1/ext/routes/ext-office-tools/inspect-fidelity",
			Body:   bodyBytes,
		})
		rawHTTP, rpcErr := plug.Dispatch(ctx, wireclient.MethodHTTPInvoke, httpParams)
		if rpcErr != nil {
			t.Fatalf("http.invoke rpcErr: %v", rpcErr)
		}
		var httpRes wireclient.HTTPInvokeResult
		if err := json.Unmarshal(rawHTTP, &httpRes); err != nil {
			t.Fatalf("unmarshal httpRes: %v", err)
		}
		if httpRes.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 OK from HTTP /inspect-fidelity, got %d: %s", httpRes.StatusCode, string(httpRes.Body))
		}
		var repHTTP FidelityReport
		if err := json.Unmarshal(httpRes.Body, &repHTTP); err != nil {
			t.Fatalf("unmarshal http report: %v", err)
		}
		if repHTTP.RecommendedRoute != RouteWOPIFallback || repHTTP.Score != repTool.Score {
			t.Fatalf("HTTP report mismatch: got %+v want %+v", repHTTP, repTool)
		}

		// GET /healthz
		healthParams, _ := json.Marshal(wireclient.HTTPInvokeParams{
			Method: http.MethodGet,
			Path:   "/healthz",
		})
		rawHealth, rpcErr := plug.Dispatch(ctx, wireclient.MethodHTTPInvoke, healthParams)
		if rpcErr != nil {
			t.Fatalf("healthz rpcErr: %v", rpcErr)
		}
		var healthRes wireclient.HTTPInvokeResult
		_ = json.Unmarshal(rawHealth, &healthRes)
		if healthRes.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 on /healthz, got %d", healthRes.StatusCode)
		}
	})
}

// --- 2. Excelize Template Fill, Typed Formats, Merges & Workbook IR (fdb.docir/v2) ---

func TestXLSX_TemplateFill_Formats_Merges_And_ExtractWorkbookIR(t *testing.T) {
	// Build a styled master .xlsx template with custom width, title banner, and {{placeholders}}.
	tmplFile := excelize.NewFile()
	defer func() { _ = tmplFile.Close() }()
	_ = tmplFile.SetSheetName("Sheet1", "Quote")
	_ = tmplFile.SetColWidth("Quote", "A", "A", 28.5)
	_ = tmplFile.SetCellStr("Quote", "A1", "Corporate Quote: {{client_name}}")
	_ = tmplFile.SetCellStr("Quote", "A2", "Discount Rate")
	_ = tmplFile.SetCellStr("Quote", "B2", "{{discount_rate}}")
	_ = tmplFile.MergeCell("Quote", "A1", "D1")
	tmplBuf, err := tmplFile.WriteToBuffer()
	if err != nil {
		t.Fatalf("write xlsx template: %v", err)
	}

	freezeTrue := true
	filledBytes, stats, err := RenderXLSXReport(XLSXReportRequest{
		Title:         "Q4 Enterprise Quote",
		Creator:       "FDBase Sales Agent",
		TemplateBytes: tmplBuf.Bytes(),
		ZipLimits:     DefaultZipLimits(),
		Sheets: []XLSXSheetSpec{
			{
				Name:         "Quote",
				StartRow:     4,
				Headers:      []string{"SKU", "Qty", "Unit Price", "Subtotal"},
				FreezeHeader: &freezeTrue,
				Placeholders: map[string]any{
					"client_name":   "Acme GmbH",
					"discount_rate": 0.125,
				},
				ColumnFormats: map[string]string{
					"C": "$#,##0.00",
					"D": "$#,##0.00",
				},
				Rows: [][]any{
					{"BL-400", 500, 18.5, "=B5*C5"},
					{"BL-650", 200, 25.0, "=B6*C6"},
					{"Total", "=SUM(B5:B6)", nil, "=SUM(D5:D6)"},
				},
				Cells: []XLSXCellSpec{
					{Ref: "A9", Value: "Approved", Type: "string", Bold: true, FillColor: "ECFDF5", FontColor: "059669"},
					{Ref: "B9", Value: true, Type: "boolean"},
				},
				Merges: []string{"C9:D9"},
			},
			{
				Name:    "Summary",
				Headers: []string{"Metric", "Amount"},
				ColumnFormats: map[string]string{
					"B": "$#,##0.00",
				},
				Rows: [][]any{
					{"Grand Total", "=Quote!D7"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("RenderXLSXReport(template): %v", err)
	}
	if !stats.TemplateUsed || stats.SheetCount != 2 || stats.PlaceholdersReplaced != 2 || stats.MergesApplied != 1 {
		t.Fatalf("unexpected template fill stats: %+v", stats)
	}

	arch := verifyAllXMLWellFormed(t, filledBytes)
	verifyAllPackageRelationships(t, arch)

	// Verify master column width preserved!
	outFile, err := excelize.OpenReader(bytes.NewReader(filledBytes))
	if err != nil {
		t.Fatalf("open filled xlsx: %v", err)
	}
	defer func() { _ = outFile.Close() }()
	wA, _ := outFile.GetColWidth("Quote", "A")
	if wA < 28.0 || wA > 29.0 {
		t.Fatalf("expected master column A width ~28.5 preserved, got %.2f", wA)
	}
	if v, _ := outFile.GetCellValue("Quote", "A1"); v != "Corporate Quote: Acme GmbH" {
		t.Fatalf("expected interpolated A1, got %q", v)
	}

	// Extract Workbook IR via office.extract_workbook_ir tool and verify fdb.docir/v2 structure!
	plug, err := NewPlugin(Config{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	args, _ := json.Marshal(map[string]any{
		"filename":          "quote-filled.xlsx",
		"content_base64":    base64.StdEncoding.EncodeToString(filledBytes),
		"evaluate_formulas": true,
	})
	toolRes := invokeWireTool(t, plug, context.Background(), ToolExtractWorkbookIR, args)
	if toolRes.IsError {
		t.Fatalf("office.extract_workbook_ir error: %s", toolRes.Content)
	}
	var env WorkbookIREnvelope
	if err := json.Unmarshal(toolRes.Data, &env); err != nil {
		t.Fatalf("unmarshal WorkbookIREnvelope: %v", err)
	}
	if env.Schema != "fdb.docir/v2" || env.Modality != "workbook" {
		t.Fatalf("unexpected docir envelope header: schema=%q modality=%q", env.Schema, env.Modality)
	}
	if env.DocMeta.Title != "Q4 Enterprise Quote" || env.DocMeta.Origin.Engine != workbookExtractEngineLabel {
		t.Fatalf("unexpected doc_meta: %+v", env.DocMeta)
	}
	if len(env.Workbook.Sheets) != 2 {
		t.Fatalf("expected 2 extracted sheets, got %d", len(env.Workbook.Sheets))
	}

	quoteSheet := env.Workbook.Sheets[0]
	if quoteSheet.Name != "Quote" || quoteSheet.Freeze == nil || quoteSheet.Freeze.Row != 4 {
		t.Fatalf("unexpected Quote sheet header/freeze: %+v", quoteSheet)
	}
	if len(quoteSheet.Merges) != 2 {
		t.Fatalf("expected 2 merged ranges (A1:D1 + C9:D9), got %+v", quoteSheet.Merges)
	}

	// Verify typed formula cell D5 (B5*C5 = 500*18.5 = 9250) with num_fmt "$#,##0.00".
	foundD5 := false
	foundB2 := false
	foundB9 := false
	for _, row := range quoteSheet.Rows {
		for _, cell := range row.Cells {
			switch cell.Ref {
			case "D5":
				foundD5 = true
				if cell.Type != "formula" || cell.Formula != "B5*C5" || cell.NumFmt != "$#,##0.00" {
					t.Fatalf("unexpected D5 formula cell: %+v", cell)
				}
				if fmt.Sprint(cell.CachedValue) != "9250" {
					t.Fatalf("expected D5 cached_value=9250, got %#v", cell.CachedValue)
				}
			case "B2":
				foundB2 = true
				if cell.Type != "number" || fmt.Sprint(cell.Value) != "0.125" {
					t.Fatalf("expected B2 typed number 0.125, got %+v", cell)
				}
			case "B9":
				foundB9 = true
				if cell.Type != "boolean" || cell.Value != true {
					t.Fatalf("expected B9 typed boolean true, got %+v", cell)
				}
			}
		}
	}
	if !foundD5 || !foundB2 || !foundB9 {
		t.Fatalf("missing expected extracted cells: foundD5=%v foundB2=%v foundB9=%v", foundD5, foundB2, foundB9)
	}
}

// --- 3A. DOCX Conditionals ({{#if flag}}...{{/if}}) & Master styles.xml Structured Block Injection ---

func makeCorporateMasterDocx(t *testing.T) []byte {
	t.Helper()
	stylesXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:styles xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:style w:type="paragraph" w:styleId="CorpNormal"><w:name w:val="Normal"/></w:style>
  <w:style w:type="paragraph" w:styleId="CorpH1"><w:name w:val="heading 1"/></w:style>
  <w:style w:type="paragraph" w:styleId="CorpH2"><w:name w:val="heading 2"/></w:style>
  <w:style w:type="paragraph" w:styleId="CorpList"><w:name w:val="List Paragraph"/></w:style>
  <w:style w:type="paragraph" w:styleId="CorpQuote"><w:name w:val="IntenseQuote"/></w:style>
</w:styles>`

	docXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p><w:r><w:t>Customer: {{customer}}</w:t></w:r></w:p>
    <w:p><w:r><w:t>Status: {{#if is_</w:t></w:r><w:r><w:t>vip}}VIP Priority{{/if}}Standard</w:t></w:r></w:p>
    <w:p><w:r><w:t>{{#if show_warranty}}</w:t></w:r></w:p>
    <w:p><w:r><w:t>Extended 24-month warranty applies.</w:t></w:r></w:p>
    <w:p><w:r><w:t>{{/if}}</w:t></w:r></w:p>
    <w:p><w:r><w:t>{{#if hide_penalty}}</w:t></w:r></w:p>
    <w:p><w:r><w:t>SECRET PENALTY CLAUSE SHOULD DISAPPEAR</w:t></w:r></w:p>
    <w:p><w:r><w:t>{{/if}}</w:t></w:r></w:p>
    <w:tbl>
      <w:tr><w:tc><w:p><w:r><w:t>Item</w:t></w:r></w:p></w:tc></w:tr>
      <w:tr><w:tc><w:p><w:r><w:t>{{#if include_fee}}</w:t></w:r></w:p></w:tc></w:tr>
      <w:tr><w:tc><w:p><w:r><w:t>Handling Fee: $50</w:t></w:r></w:p></w:tc></w:tr>
      <w:tr><w:tc><w:p><w:r><w:t>{{/if}}</w:t></w:r></w:p></w:tc></w:tr>
    </w:tbl>
    <w:p><w:r><w:t>{{{terms_blocks}}}</w:t></w:r></w:p>
    <w:sectPr><w:pgSz w:w="11906" w:h="16838"/></w:sectPr>
  </w:body>
</w:document>`

	return buildTestZip(t, map[string]string{
		"[Content_Types].xml": `<?xml version="1.0"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/></Types>`,
		"word/styles.xml":     stylesXML,
		"word/document.xml":   docXML,
	})
}

func TestDocx_Conditionals_And_MasterStyleBlockInjection(t *testing.T) {
	master := makeCorporateMasterDocx(t)

	// Inspect should detect variables, conditions, and block_slots cleanly.
	insp, err := InspectOfficeTemplate(master, "master.docx", DefaultZipLimits())
	if err != nil {
		t.Fatalf("InspectOfficeTemplate: %v", err)
	}
	if !slices.Contains(insp.Conditions, "is_vip") || !slices.Contains(insp.Conditions, "show_warranty") || !slices.Contains(insp.Conditions, "include_fee") {
		t.Fatalf("expected conditions detected, got %+v", insp.Conditions)
	}
	if !slices.Contains(insp.BlockSlots, "terms_blocks") {
		t.Fatalf("expected block_slots=[terms_blocks], got %+v", insp.BlockSlots)
	}

	outBytes, stats, err := FillDocxTemplate(master, DocxFillRequest{
		Values: map[string]string{
			"customer": "Globex & Co.",
		},
		Conditions: map[string]bool{
			"is_vip":        true,
			"show_warranty": true,
			"hide_penalty":  false,
			"include_fee":   false,
		},
		BlockSlots: map[string][]DocxBlockSpec{
			"terms_blocks": {
				{Type: "heading", Level: 1, Text: "Commercial Terms"},
				{Type: "paragraph", Text: "Net 30 days upon invoice."},
				{Type: "bullet_list", Items: []string{"FOB Shenzhen", "ISO-9001 Certified"}},
				{Type: "ordered_list", Items: []string{"Sign PO", "Pay 30% deposit"}},
				{Type: "callout", Variant: "WARNING", Title: "Notice", Text: "Lead time <15 days> requires confirmation."},
			},
		},
		AppendBlocks: []DocxBlockSpec{
			{Type: "heading", Level: 2, Text: "Appendix"},
			{Type: "paragraph", Text: "Appended cleanly before sectPr."},
		},
	}, DefaultZipLimits())
	if err != nil {
		t.Fatalf("FillDocxTemplate: %v", err)
	}
	if stats.ConditionsEvaluated < 4 || stats.BlocksInjected != 7 {
		t.Fatalf("unexpected docx stats: %+v", stats)
	}

	arch := verifyAllXMLWellFormed(t, outBytes)
	docXML := string(arch.Files["word/document.xml"])

	if !strings.Contains(docXML, "VIP Priority") {
		t.Fatalf("expected inline true conditional preserved")
	}
	if !strings.Contains(docXML, "Extended 24-month warranty applies.") {
		t.Fatalf("expected multi-paragraph true conditional preserved")
	}
	if strings.Contains(docXML, "SECRET PENALTY CLAUSE") {
		t.Fatalf("expected false conditional block removed")
	}
	if strings.Contains(docXML, "Handling Fee: $50") {
		t.Fatalf("expected false table-row conditional removed")
	}
	if strings.Contains(docXML, "{{") {
		t.Fatalf("expected no remaining template markers in output xml:\n%s", docXML)
	}
	// Verify inherited corporate master styles.xml style IDs!
	for _, wantStyle := range []string{`w:val="CorpH1"`, `w:val="CorpH2"`, `w:val="CorpNormal"`, `w:val="CorpList"`, `w:val="CorpQuote"`} {
		if !strings.Contains(docXML, wantStyle) {
			t.Fatalf("expected inherited master style %s in document.xml:\n%s", wantStyle, docXML)
		}
	}
	// Verify AppendBlocks was inserted BEFORE <w:sectPr>
	idxAppendix := strings.Index(docXML, "Appended cleanly before sectPr.")
	idxSectPr := strings.Index(docXML, "<w:sectPr>")
	if idxAppendix < 0 || idxSectPr < 0 || idxAppendix > idxSectPr {
		t.Fatalf("expected appended blocks before <w:sectPr> (appendix=%d, sectPr=%d)", idxAppendix, idxSectPr)
	}
}

// --- 3B. PPTX Corporate Master Injection (office.fill_pptx_template) ---

func TestPPTX_CorporateMasterTemplateFill_And_AppendSemanticCards(t *testing.T) {
	// Generate a clean base corporate master deck with {{placeholders}} in slide 1 & notes.
	masterBytes, _, err := BuildPPTX(PPTXBuildRequest{
		Title:       "Proposal for {{client_name}}",
		Subtitle:    "Quarter: {{quarter}}",
		Author:      "{{owner}}",
		CoverNotes:  "Greet {{client_name}} executive sponsor.",
		AccentColor: "#7C3AED",
		Slides: []PPTXSlideSpec{
			{
				Title:   "Executive Summary — {{quarter}}",
				Bullets: []string{"Prepared exclusively for {{client_name}}."},
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildPPTX(master): %v", err)
	}

	filledBytes, stats, err := FillPPTXTemplate(masterBytes, PPTXTemplateFillRequest{
		Values: map[string]string{
			"client_name": "Nordic & Alpine <Logistics>",
			"quarter":     "2026 Q4",
			"owner":       "FDBase Solutions Team",
		},
		AppendSlides: []PPTXCardSlideSpec{
			{
				LayoutHint: "section",
				Title:      "Operational Impact",
				Subtitle:   "Measured across 12 regional hubs",
			},
			{
				LayoutHint:   "two_col",
				Title:        "Before vs After FDBase",
				LeftTitle:    "Legacy Workflow",
				LeftBullets:  []string{"4 hours per quotation", "Manual copy/paste errors"},
				RightTitle:   "FDBase Living Suite",
				RightBullets: []string{"6 minutes end-to-end", "Zero-tamper formula audit"},
				Notes:        "Highlight 40x speed improvement.",
			},
			{
				LayoutHint: "metric_strip",
				Title:      "Q4 Key Metrics",
				Metrics: []PPTXMetricItem{
					{Label: "Revenue", Value: "$4.2M", Delta: "+28% YoY"},
					{Label: "Cycle Time", Value: "6 min", Delta: "-97%"},
					{Label: "Accuracy", Value: "99.9%", Delta: "Zero defects"},
				},
				Body: "All metrics reconciled automatically from ERP.",
			},
			{
				LayoutHint:  "quote",
				Quote:       "Switching to living docs & corporate masters cut our bid prep in half.",
				Attribution: "VP of Operations, Nordic & Alpine",
			},
		},
	}, DefaultZipLimits())
	if err != nil {
		t.Fatalf("FillPPTXTemplate: %v", err)
	}
	if stats.ReplacedCount < 5 || stats.SlidesAppended != 4 || stats.TotalSlides != 6 {
		t.Fatalf("unexpected pptx template fill stats: %+v", stats)
	}
	if len(stats.LayoutsUsed) == 0 {
		t.Fatalf("expected master slideLayouts reused, got %+v", stats)
	}

	arch := verifyAllXMLWellFormed(t, filledBytes)
	verifyAllPackageRelationships(t, arch)

	slide1 := string(arch.Files["ppt/slides/slide1.xml"])
	if !strings.Contains(slide1, "Nordic &amp; Alpine &lt;Logistics&gt;") || strings.Contains(slide1, "{{") {
		t.Fatalf("slide1 placeholders not properly replaced/escaped:\n%s", slide1)
	}
	notes1 := string(arch.Files["ppt/notesSlides/notesSlide1.xml"])
	if !strings.Contains(notes1, "Nordic &amp; Alpine &lt;Logistics&gt;") {
		t.Fatalf("notesSlide1 placeholder not replaced:\n%s", notes1)
	}
	// Verify appended slide4 inherited corporate theme accent (#7C3AED).
	slide4 := string(arch.Files["ppt/slides/slide4.xml"])
	if !strings.Contains(slide4, "7C3AED") || !strings.Contains(slide4, "FDBase Living Suite") {
		t.Fatalf("expected appended two_col slide to inherit theme accent 7C3AED and content:\n%s", slide4)
	}

	// Verify Wire v2 tool dispatch for office.fill_pptx_template with VFS PUT + X-Expected-SHA256.
	var uploaded []byte
	var gotExpectedSHA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			gotExpectedSHA = r.Header.Get("X-Expected-SHA256")
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(r.Body)
			uploaded = buf.Bytes()
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	plug, err := NewPlugin(Config{FDBaseInternalURL: srv.URL})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	args, _ := json.Marshal(map[string]any{
		"output_filename": "client-deck.pptx",
		"content_base64":  base64.StdEncoding.EncodeToString(masterBytes),
		"vfs_output_url":  srv.URL + "/upload/deck",
		"expected_sha256": "deadbeef",
		"values":          map[string]any{"client_name": "Acme", "quarter": "Q4", "owner": "Team"},
		"append_slides":   []map[string]any{{"layout_hint": "content", "title": "Next Steps", "bullets": []string{"Kickoff Monday"}}},
	})
	res := invokeWireTool(t, plug, context.Background(), ToolFillPPTXTemplate, args)
	if res.IsError {
		t.Fatalf("office.fill_pptx_template wire error: %s", res.Content)
	}
	if gotExpectedSHA != "deadbeef" || len(uploaded) == 0 {
		t.Fatalf("expected VFS PUT upload with X-Expected-SHA256=deadbeef, got sha=%q len=%d", gotExpectedSHA, len(uploaded))
	}
	verifyAllPackageRelationships(t, verifyAllXMLWellFormed(t, uploaded))
}

// --- 4. Safe Typst PDF Rendering Bridge (office.render_pdf_typst) ---

func TestPDFTypst_Transpile_Security_GracefulFallback_And_SandboxedExec(t *testing.T) {
	t.Run("markdown_and_injection_defense", func(t *testing.T) {
		maliciousMD := strings.Join([]string{
			"# Security & Quotation Policy",
			"",
			"Attempting injection: #read(\"/etc/passwd\") and #image(\"../../secret.png\") and #import \"@preview/evil:0.1.0\": * and #(read(\"/etc/shadow\"))",
			"",
			"> [!WARNING] Discount > **15%** requires approval. Try [bad](javascript:alert(1)) or [file](file:///etc/passwd) or [ok](https://fdbase.io).",
			"",
			"| Tier | Limit |",
			"| --- | --- |",
			"| Sales | 10% |",
			"| Director | 20% |",
			"",
			"```go",
			"fmt.Println(\"hello\")",
			"```",
			"",
			"```typst",
			"#read(\"/etc/passwd\")",
			"```",
		}, "\n")

		typSrc, err := TranspileToTypst(RenderPDFTypstRequest{
			Title:      "Policy #read(\"/etc/passwd\")",
			HeaderText: "Corp Header #image(\"a.png\")",
			FooterText: "Confidential",
			Markdown:   maliciousMD,
		})
		if err != nil {
			t.Fatalf("TranspileToTypst: %v", err)
		}
		if err := ValidateSafeTypstSource(typSrc); err != nil {
			t.Fatalf("transpiled typst failed safety audit: %v\nsource:\n%s", err, typSrc)
		}
		// Ensure all dangerous directives in Markdown body were escaped or string-quoted!
		if strings.Contains(typSrc, "javascript:alert") || strings.Contains(typSrc, "file:///etc/passwd") {
			t.Fatalf("unsafe link URL leaked into typst source:\n%s", typSrc)
		}
		if !strings.Contains(typSrc, `https://fdbase.io`) {
			t.Fatalf("expected safe https link preserved in typst source")
		}
		if !strings.Contains(typSrc, `#table(`) || !strings.Contains(typSrc, `#raw(`) {
			t.Fatalf("expected table and raw code block in typst source")
		}
	})

	t.Run("static_audit_rejects_raw_dangerous_typst", func(t *testing.T) {
		badSnippets := []string{
			`#read("/etc/passwd")`,
			`#image("../../etc/hosts")`,
			`#include "secret.typ"`,
			`#import "@preview/cetz:0.2.0": *`,
			`#plugin("evil.wasm")`,
			`#eval("1+1")`,
			`#sys.inputs`,
			`#(read("/etc/passwd"))`,
			"hello\x00world",
		}
		for _, bad := range badSnippets {
			if err := ValidateSafeTypstSource(bad); !errors.Is(err, ErrUnsafeTypstSource) {
				t.Fatalf("expected ErrUnsafeTypstSource for %q, got %v", bad, err)
			}
		}
	})

	t.Run("document_ir_transpilation", func(t *testing.T) {
		ir := &TypstDocumentIR{
			Schema:   "fdb.docir/v2",
			Modality: "document",
			DocMeta:  &TypstDocMetaIR{Title: "IR Handbook", Author: "Ops"},
			Furniture: &TypstFurnitureIR{
				Headers: []TypstFurnitureItem{{Text: "Internal Doc"}},
				Footers: []TypstFurnitureItem{{Text: "Page Footer"}},
			},
			Body: &TypstDocBodyIR{
				Blocks: []TypstDocBlockIR{
					{Type: "heading", Props: map[string]any{"level": 1}, Inlines: []TypstInlineRunIR{{Text: "Overview"}}},
					{Type: "paragraph", Inlines: []TypstInlineRunIR{
						{Text: "See "},
						{Text: "docs", Marks: []TypstInlineMarkIR{{Type: "bold"}, {Type: "link", Href: "https://fdbase.io"}}},
						{Text: " and "},
						{Text: "go test", Marks: []TypstInlineMarkIR{{Type: "code"}}},
					}},
					{Type: "callout", Props: map[string]any{"variant": "TIP", "title": "Pro Tip"}, Text: "Use Worktrees."},
					{Type: "list", Props: map[string]any{"ordered": true}, Items: []string{"Step A", "Step B"}},
					{Type: "table", Rows: []TypstTableRowIR{
						{Cells: []TypstTableCellIR{{Text: "Col1"}, {Text: "Col2"}}},
						{Cells: []TypstTableCellIR{{Text: "V1"}, {Text: "V2"}}},
					}},
				},
			},
		}
		typSrc, err := TranspileToTypst(RenderPDFTypstRequest{DocumentIR: ir})
		if err != nil {
			t.Fatalf("TranspileToTypst(IR): %v", err)
		}
		if err := ValidateSafeTypstSource(typSrc); err != nil {
			t.Fatalf("ValidateSafeTypstSource(IR): %v", err)
		}
		if !strings.Contains(typSrc, "IR Handbook") || !strings.Contains(typSrc, "Internal Doc") || !strings.Contains(typSrc, "#heading(level: 1)[Overview]") {
			t.Fatalf("missing expected IR elements in typst source:\n%s", typSrc)
		}
	})

	t.Run("graceful_fallback_when_typst_unavailable", func(t *testing.T) {
		plug, err := NewPlugin(Config{
			TypstBin: "definitely-nonexistent-typst-cli-binary-999",
		})
		if err != nil {
			t.Fatalf("NewPlugin: %v", err)
		}
		defer plug.Close()

		args, _ := json.Marshal(map[string]any{
			"filename": "handbook.pdf",
			"title":    "Living Handbook",
			"markdown": "# Section 1\n\nHello FDBase!",
		})
		res := invokeWireTool(t, plug, context.Background(), ToolRenderPDFTypst, args)
		if res.IsError {
			t.Fatalf("expected graceful fallback (IsError=false), got error: %s", res.Content)
		}
		var out map[string]any
		if err := json.Unmarshal(res.Data, &out); err != nil {
			t.Fatalf("unmarshal fallback output: %v", err)
		}
		if out["typst_available"] != false || out["compiled"] != false {
			t.Fatalf("expected typst_available=false compiled=false, got %+v", out)
		}
		if src, _ := out["typst_source"].(string); !strings.Contains(src, "Living Handbook") {
			t.Fatalf("expected safe typst_source returned in fallback, got %+v", out)
		}
		if hint, _ := out["install_hint"].(string); !strings.Contains(hint, "typst") {
			t.Fatalf("expected install_hint in fallback, got %+v", out)
		}
	})

	t.Run("rejects_shell_metacharacters_in_typst_bin", func(t *testing.T) {
		for _, badBin := range []string{"typst; whoami", "$(id)", "../../bin/sh", "typst | cat"} {
			if _, _, err := resolveTypstBinary(badBin); err == nil {
				t.Fatalf("expected resolveTypstBinary to reject %q", badBin)
			}
		}
	})

	t.Run("sandboxed_typst_execution_and_timeout", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX mock script test")
		}
		binDir := t.TempDir()
		argCapturePath := filepath.Join(binDir, "captured-args.txt")
		envCapturePath := filepath.Join(binDir, "captured-env.txt")

		// Mock typst binary that records args + env and writes a minimal valid %PDF-1.7 output.
		mockScript := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %q
env > %q
# Last arg is output pdf path
for last; do :; done
printf '%%s\n%%s\n' '%%PDF-1.7' '%%%%EOF' > "$last"
`, argCapturePath, envCapturePath)
		mockBin := filepath.Join(binDir, "mock-typst")
		if err := os.WriteFile(mockBin, []byte(mockScript), 0o755); err != nil {
			t.Fatalf("write mock typst: %v", err)
		}

		t.Setenv("FDBASE_PLUGIN_TOKEN", "super-secret-host-token")
		plug, err := NewPlugin(Config{
			Token:        "super-secret-host-token",
			TypstBin:     mockBin,
			TypstTimeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewPlugin: %v", err)
		}
		defer plug.Close()

		args, _ := json.Marshal(map[string]any{
			"filename": "report.pdf",
			"title":    "Board Pack",
			"markdown": "# Summary\n\nAll green.",
		})
		res := invokeWireTool(t, plug, context.Background(), ToolRenderPDFTypst, args)
		if res.IsError {
			t.Fatalf("mock typst render failed: %s", res.Content)
		}
		var out map[string]any
		if err := json.Unmarshal(res.Data, &out); err != nil {
			t.Fatalf("unmarshal typst pdf output: %v", err)
		}
		if out["typst_available"] != true || out["compiled"] != true || out["mime_type"] != mimePDF {
			t.Fatalf("unexpected compiled output: %+v", out)
		}
		pdfRaw, err := base64.StdEncoding.DecodeString(out["content_base64"].(string))
		if err != nil || !bytes.HasPrefix(pdfRaw, []byte("%PDF-1.7")) {
			t.Fatalf("expected valid PDF bytes, got err=%v len=%d", err, len(pdfRaw))
		}

		// Verify --root isolated tmpdir was passed and tmpdir was cleaned up afterwards!
		capturedArgsBytes, err := os.ReadFile(argCapturePath)
		if err != nil {
			t.Fatalf("read captured args: %v", err)
		}
		capturedArgs := strings.Split(strings.TrimSpace(string(capturedArgsBytes)), "\n")
		if len(capturedArgs) < 5 || capturedArgs[0] != "compile" || capturedArgs[1] != "--root" {
			t.Fatalf("unexpected typst CLI args: %v", capturedArgs)
		}
		sandboxRoot := capturedArgs[2]
		if _, err := os.Stat(sandboxRoot); !os.IsNotExist(err) {
			t.Fatalf("expected isolated tmpdir %q to be removed after compile", sandboxRoot)
		}

		// Verify host plugin token was NOT leaked into subprocess env!
		capturedEnv, err := os.ReadFile(envCapturePath)
		if err != nil {
			t.Fatalf("read captured env: %v", err)
		}
		if strings.Contains(string(capturedEnv), "super-secret-host-token") {
			t.Fatalf("secret FDBASE_PLUGIN_TOKEN leaked into typst subprocess environment!")
		}

		// Timeout enforcement test.
		slowBin := filepath.Join(binDir, "slow-typst")
		if err := os.WriteFile(slowBin, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
			t.Fatalf("write slow typst: %v", err)
		}
		_, err = RenderPDFWithTypst(context.Background(), RenderPDFTypstRequest{
			Markdown: "# Slow",
		}, TypstExecOptions{
			TypstBin: slowBin,
			Timeout:  120 * time.Millisecond,
		})
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected timeout error from slow typst, got %v", err)
		}
	})
}


// --- 5. Cross-Repo Interop Regression Tests (open-office-kit fdb.docir/v2 + ext-slides layout aliases) ---

func TestInterop_OpenOfficeKitDocIR_And_SlidesHyphenLayoutHint(t *testing.T) {
	t.Run("typst_consumes_docir_v2_tone_summary_and_columns_tree", func(t *testing.T) {
		ir := &TypstDocumentIR{
			Schema:   "fdb.docir/v2",
			Modality: "document",
			DocMeta:  &TypstDocMetaIR{Title: "Q4 Architecture Handbook"},
			Body: &TypstDocBodyIR{
				Blocks: []TypstDocBlockIR{
					{
						ID:    "blk_call1",
						Type:  "callout",
						Props: map[string]any{"tone": "warning", "icon": "alert-triangle"},
						Children: []TypstDocBlockIR{
							{
								ID:      "blk_call1_p1",
								Type:    "paragraph",
								Inlines: []TypstInlineRunIR{{Kind: "text", Text: "Discounts above 15% require director approval."}},
							},
						},
					},
					{
						ID:    "blk_cols1",
						Type:  "columns",
						Props: map[string]any{"ratios": []any{0.6, 0.4}},
						Children: []TypstDocBlockIR{
							{
								ID:   "blk_col_left",
								Type: "column",
								Children: []TypstDocBlockIR{
									{
										ID:    "blk_list1",
										Type:  "list",
										Props: map[string]any{"ordered": false, "task": true},
										Children: []TypstDocBlockIR{
											{
												ID:      "blk_li1",
												Type:    "list_item",
												Props:   map[string]any{"checked": true},
												Inlines: []TypstInlineRunIR{{Kind: "text", Text: "Freeze fdb.docir/v2 golden vectors"}},
											},
										},
									},
								},
							},
							{
								ID:   "blk_col_right",
								Type: "column",
								Children: []TypstDocBlockIR{
									{
										ID:    "blk_tog1",
										Type:  "toggle",
										Props: map[string]any{"summary": "Performance SLA", "open": false},
										Children: []TypstDocBlockIR{
											{
												ID:    "blk_tbl1",
												Type:  "table",
												Props: map[string]any{"header_rows": 1},
												Rows: []TypstTableRowIR{
													{Cells: []TypstTableCellIR{{Inlines: []TypstInlineRunIR{{Text: "Metric"}}}, {Inlines: []TypstInlineRunIR{{Text: "Target"}}}}},
													{Cells: []TypstTableCellIR{{Inlines: []TypstInlineRunIR{{Text: "First Paint"}}}, {Inlines: []TypstInlineRunIR{{Text: "< 120ms"}}}}},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		typSrc, err := TranspileToTypst(RenderPDFTypstRequest{DocumentIR: ir})
		if err != nil {
			t.Fatalf("TranspileToTypst(open-office-kit IR): %v", err)
		}
		if err := ValidateSafeTypstSource(typSrc); err != nil {
			t.Fatalf("ValidateSafeTypstSource failed: %v\n%s", err, typSrc)
		}
		for _, want := range []string{
			`"WARNING"`,
			`rgb("#D97706")`,
			`Discounts above 15% require director approval.`,
			`#grid(`,
			`columns: (0.60fr, 0.40fr)`,
			`Freeze fdb.docir\/v2 golden vectors`,
			`#strong[Performance SLA]`,
			`#table(`,
			`First Paint`,
		} {
			if !strings.Contains(typSrc, want) {
				t.Fatalf("expected %q in transpiled Typst source:\n%s", want, typSrc)
			}
		}
	})

	t.Run("pptx_fill_accepts_hyphenated_metric_strip_layout_hint", func(t *testing.T) {
		master, _, err := BuildPPTX(PPTXBuildRequest{Title: "Corp Master"})
		if err != nil {
			t.Fatalf("BuildPPTX: %v", err)
		}
		out, stats, err := FillPPTXTemplate(master, PPTXTemplateFillRequest{
			AppendSlides: []PPTXCardSlideSpec{
				{
					LayoutHint: "metric-strip",
					Title:      "Hyphenated KPI Slide",
					Metrics: []PPTXMetricItem{
						{Label: "ARR", Value: "$1.8M", Delta: "+42%"},
						{Label: "NRR", Value: "126%", Delta: "+6pp"},
					},
				},
			},
		}, DefaultZipLimits())
		if err != nil {
			t.Fatalf("FillPPTXTemplate(metric-strip): %v", err)
		}
		if stats.SlidesAppended != 1 || stats.TotalSlides != 2 {
			t.Fatalf("unexpected stats: %+v", stats)
		}
		arch := verifyAllXMLWellFormed(t, out)
		verifyAllPackageRelationships(t, arch)
		slide2 := string(arch.Files["ppt/slides/slide2.xml"])
		if !strings.Contains(slide2, "Metric Card 1") || !strings.Contains(slide2, "$1.8M") || !strings.Contains(slide2, "126%") {
			t.Fatalf("expected metric-strip layout rendered with KPI cards, got:\n%s", slide2)
		}
	})
}
