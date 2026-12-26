package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/xuri/excelize/v2"
)

func buildTestZip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func makeSampleQuotationDocx(t *testing.T) []byte {
	t.Helper()
	contentTypes := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
  <Default Extension="xml" ContentType="application/xml"/>
  <Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>
  <Override PartName="/word/header1.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.header+xml"/>
  <Override PartName="/word/footer1.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.footer+xml"/>
</Types>`

	rootRels := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/>
</Relationships>`

	docRels := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/header" Target="header1.xml"/>
  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/footer" Target="footer1.xml"/>
</Relationships>`

	// Deliberately shatter {{customer_name}}, {{currency}}{{total_amount}}, and {{#items}} across multiple <w:r><w:t> runs with <w:proofErr/> and <w:rPr>.
	documentXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <w:body>
    <w:p>
      <w:pPr><w:jc w:val="left"/></w:pPr>
      <w:r><w:t xml:space="preserve">Buyer: </w:t></w:r>
      <w:r><w:rPr><w:b/><w:color w:val="1D4ED8"/></w:rPr><w:t>{{</w:t></w:r>
      <w:proofErr w:type="spellStart"/>
      <w:r><w:rPr><w:b/></w:rPr><w:t>customer</w:t></w:r>
      <w:r><w:t>_</w:t></w:r>
      <w:r><w:t>name</w:t></w:r>
      <w:proofErr w:type="spellEnd"/>
      <w:r><w:t>}}</w:t></w:r>
    </w:p>
    <w:p>
      <w:r><w:t xml:space="preserve">Grand Total: </w:t></w:r>
      <w:r><w:t>{{cur</w:t></w:r>
      <w:r><w:t>rency}}{{total</w:t></w:r>
      <w:r><w:t>_amount}}</w:t></w:r>
    </w:p>
    <w:tbl>
      <w:tr>
        <w:tc><w:p><w:r><w:t>SKU</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>Qty</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>Unit Price</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>Amount</w:t></w:r></w:p></w:tc>
      </w:tr>
      <w:tr>
        <w:tc><w:p><w:r><w:t>{{#it</w:t></w:r><w:r><w:t>ems}}</w:t></w:r><w:r><w:rPr><w:b/></w:rPr><w:t>{{sku}}</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>{{qty}}</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>{{unit_price}}</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>{{amount}}</w:t></w:r><w:r><w:t>{{/items}}</w:t></w:r></w:p></w:tc>
      </w:tr>
    </w:tbl>
    <w:tbl>
      <w:tr>
        <w:tc><w:p><w:r><w:t>{{#terms}}</w:t></w:r></w:p></w:tc>
      </w:tr>
      <w:tr>
        <w:tc><w:p><w:r><w:t>{{clause}}</w:t></w:r></w:p></w:tc>
      </w:tr>
      <w:tr>
        <w:tc><w:p><w:r><w:t>{{/terms}}</w:t></w:r></w:p></w:tc>
      </w:tr>
    </w:tbl>
  </w:body>
</w:document>`

	headerXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:hdr xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:p><w:r><w:t>Quote No: {{quote</w:t></w:r><w:r><w:t>_no}}</w:t></w:r></w:p>
</w:hdr>`

	footerXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:ftr xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:p><w:r><w:t>Issued by {{company_legal}}</w:t></w:r></w:p>
</w:ftr>`

	return buildTestZip(t, map[string]string{
		"[Content_Types].xml":          contentTypes,
		"_rels/.rels":                  rootRels,
		"word/_rels/document.xml.rels": docRels,
		"word/document.xml":            documentXML,
		"word/header1.xml":             headerXML,
		"word/footer1.xml":             footerXML,
	})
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
	if m.License != "Apache-2.0" {
		t.Fatalf("expected Apache-2.0, got %q", m.License)
	}
	if m.Runtime.Tier != extsdk.TierSidecar {
		t.Fatalf("expected sidecar tier, got %q", m.Runtime.Tier)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		t.Fatalf("expected empty egressDomains for offline plugin, got %v", m.Permissions.EgressDomains)
	}
	if m.Name["en"] == "" || m.Name["zh-CN"] == "" || m.Description["en"] == "" || m.Description["zh-CN"] == "" {
		t.Fatalf("incomplete bilingual metadata: name=%v desc=%v", m.Name, m.Description)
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
	if len(listedTools) != 12 {
		t.Fatalf("expected 12 tools, got %d", len(listedTools))
	}
	byName := make(map[string]extsdk.ToolSpec, 12)
	for _, spec := range listedTools {
		if err := spec.Validate(); err != nil {
			t.Fatalf("invalid tool spec %s: %v", spec.Name, err)
		}
		byName[spec.Name] = spec
	}
	for _, readTool := range []string{ToolInspectTemplate, ToolInspectFidelity, ToolExtractWorkbookIR, ToolVerifyDocument} {
		spec, ok := byName[readTool]
		if !ok {
			t.Fatalf("missing read-only tool %q", readTool)
		}
		if !spec.ReadOnly || spec.RiskLevel != extsdk.RiskL0 {
			t.Fatalf("%s must be ReadOnly L0, got %+v", readTool, spec)
		}
	}
	for _, writeTool := range []string{ToolFillDocxTemplate, ToolRenderXLSXReport, ToolBuildPPTX, ToolFillPPTXTemplate, ToolRenderPDFTypst, ToolRenderPresetDoc, ToolWatermarkPDF, ToolSignDocument} {
		spec, ok := byName[writeTool]
		if !ok {
			t.Fatalf("missing tool %q", writeTool)
		}
		if spec.ReadOnly || spec.RiskLevel != extsdk.RiskL1 {
			t.Fatalf("%s must be write L1, got %+v", writeTool, spec)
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

func TestZipBombAndSecurityGuardrails(t *testing.T) {
	t.Run("high_compression_ratio_bomb", func(t *testing.T) {
		// 512 KiB of zeroes deflates to ~500 bytes (>1000x ratio).
		bomb := buildTestZip(t, map[string]string{
			"word/document.xml": strings.Repeat("0", 512*1024),
		})
		_, err := OpenSafeZip(bomb, DefaultZipLimits())
		if !errors.Is(err, ErrZipBomb) {
			t.Fatalf("expected ErrZipBomb for high compression ratio, got %v", err)
		}
	})

	t.Run("excessive_entry_count", func(t *testing.T) {
		entries := make(map[string]string, 25)
		for i := 0; i < 25; i++ {
			entries["part"+string(rune('a'+i))+".xml"] = "<a/>"
		}
		raw := buildTestZip(t, entries)
		limits := DefaultZipLimits()
		limits.MaxEntries = 10
		_, err := OpenSafeZip(raw, limits)
		if !errors.Is(err, ErrZipBomb) {
			t.Fatalf("expected ErrZipBomb for excessive entry count, got %v", err)
		}
	})

	t.Run("excessive_uncompressed_total", func(t *testing.T) {
		// Pseudo-random uncompressible bytes so ratio check won't trigger first.
		var sb strings.Builder
		for i := 0; i < 16384; i++ {
			sb.WriteByte(byte((i*31 + 17) % 94 + 33))
		}
		raw := buildTestZip(t, map[string]string{
			"a.bin": sb.String(),
			"b.bin": sb.String(),
		})
		limits := DefaultZipLimits()
		limits.MaxTotalUncompressedBytes = 20000
		_, err := OpenSafeZip(raw, limits)
		if !errors.Is(err, ErrZipBomb) {
			t.Fatalf("expected ErrZipBomb for total uncompressed limit, got %v", err)
		}
	})

	t.Run("zip_slip_traversal", func(t *testing.T) {
		raw := buildTestZip(t, map[string]string{
			"../evil.xml": "<evil/>",
		})
		_, err := OpenSafeZip(raw, DefaultZipLimits())
		if !errors.Is(err, ErrZipBomb) {
			t.Fatalf("expected ErrZipBomb for zip-slip entry, got %v", err)
		}
	})

	t.Run("xxe_doctype_rejected", func(t *testing.T) {
		xxeDocx := buildTestZip(t, map[string]string{
			"word/document.xml": `<?xml version="1.0"?><!DOCTYPE foo [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>&xxe;</w:t></w:r></w:p></w:body></w:document>`,
		})
		_, err := InspectOfficeTemplate(xxeDocx, "xxe.docx", DefaultZipLimits())
		if !errors.Is(err, ErrUnsafeXML) {
			t.Fatalf("expected ErrUnsafeXML for XXE DOCTYPE, got %v", err)
		}
	})

	t.Run("metadata_and_file_urls_rejected", func(t *testing.T) {
		badURLs := []string{
			"http://169.254.169.254/latest/meta-data/",
			"http://metadata.google.internal/computeMetadata/v1/",
			"file:///etc/passwd",
			"https://user:pass@127.0.0.1:8080/api/v1/ext/vfs-stream/tkt",
		}
		for _, u := range badURLs {
			if _, err := validateVFSStreamURL(u); err == nil {
				t.Fatalf("expected validateVFSStreamURL to reject %q", u)
			}
		}
	})
}

func TestInspectTemplate_DocxSplitRuns_Xlsx_Pptx(t *testing.T) {
	t.Run("docx_split_runs_headers_footers_and_loops", func(t *testing.T) {
		docxBytes := makeSampleQuotationDocx(t)
		res, err := InspectOfficeTemplate(docxBytes, "quotation.docx", DefaultZipLimits())
		if err != nil {
			t.Fatalf("InspectOfficeTemplate(docx): %v", err)
		}
		if res.Format != "docx" {
			t.Fatalf("expected format docx, got %q", res.Format)
		}
		wantVars := []string{"company_legal", "currency", "customer_name", "quote_no", "total_amount"}
		if !reflect.DeepEqual(res.Variables, wantVars) {
			t.Fatalf("variables mismatch:\ngot:  %v\nwant: %v", res.Variables, wantVars)
		}
		wantLoops := []TemplateLoopSpec{
			{Name: "items", Fields: []string{"amount", "qty", "sku", "unit_price"}},
			{Name: "terms", Fields: []string{"clause"}},
		}
		if !reflect.DeepEqual(res.Loops, wantLoops) {
			t.Fatalf("loops mismatch:\ngot:  %+v\nwant: %+v", res.Loops, wantLoops)
		}
		wantParts := []string{"word/document.xml", "word/footer1.xml", "word/header1.xml"}
		if !reflect.DeepEqual(res.PartsScanned, wantParts) {
			t.Fatalf("parts_scanned mismatch: got %v want %v", res.PartsScanned, wantParts)
		}
	})

	t.Run("xlsx_shared_strings_and_inline", func(t *testing.T) {
		xlsxBytes := buildTestZip(t, map[string]string{
			"xl/workbook.xml": `<?xml version="1.0"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheets><sheet name="S1" sheetId="1"/></sheets></workbook>`,
			"xl/sharedStrings.xml": `<?xml version="1.0"?><sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><si><r><t>{{reg</t></r><r><t>ion}}</t></r></si></sst>`,
			"xl/worksheets/sheet1.xml": `<?xml version="1.0"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>Quarter: {{quarter}}</t></is></c></row></sheetData></worksheet>`,
		})
		res, err := InspectOfficeTemplate(xlsxBytes, "report.xlsx", DefaultZipLimits())
		if err != nil {
			t.Fatalf("InspectOfficeTemplate(xlsx): %v", err)
		}
		if res.Format != "xlsx" {
			t.Fatalf("expected xlsx, got %q", res.Format)
		}
		wantVars := []string{"quarter", "region"}
		if !reflect.DeepEqual(res.Variables, wantVars) {
			t.Fatalf("xlsx vars mismatch: got %v want %v", res.Variables, wantVars)
		}
	})

	t.Run("pptx_split_runs_and_notes", func(t *testing.T) {
		pptxBytes := buildTestZip(t, map[string]string{
			"ppt/presentation.xml": `<?xml version="1.0"?><p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"/>`,
			"ppt/slides/slide1.xml": `<?xml version="1.0"?><p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>{{deck_</a:t></a:r><a:r><a:t>title}}</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`,
			"ppt/notesSlides/notesSlide1.xml": `<?xml version="1.0"?><p:notes xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>Mention {{speaker_hint}}</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:notes>`,
		})
		res, err := InspectOfficeTemplate(pptxBytes, "deck.pptx", DefaultZipLimits())
		if err != nil {
			t.Fatalf("InspectOfficeTemplate(pptx): %v", err)
		}
		if res.Format != "pptx" {
			t.Fatalf("expected pptx, got %q", res.Format)
		}
		wantVars := []string{"deck_title", "speaker_hint"}
		if !reflect.DeepEqual(res.Variables, wantVars) {
			t.Fatalf("pptx vars mismatch: got %v want %v", res.Variables, wantVars)
		}
	})
}

func TestFillDocxTemplate_SplitRuns_HeadersFooters_TableLoop_AndXMLEscape(t *testing.T) {
	tmpl := makeSampleQuotationDocx(t)

	filled, stats, err := FillDocxTemplate(tmpl, DocxFillRequest{
		Values: map[string]string{
			"customer_name": "Acme & Sons <Export> \"VIP\" 'EU'\nBerlin HQ",
			"currency":      "USD ",
			"total_amount":  "14,250.00",
			"quote_no":      "QT-2026-089",
			"company_legal": "FDBase Industrial Co. & Ltd.",
		},
		Tables: map[string][]map[string]string{
			"items": {
				{"sku": "BL-400", "qty": "500", "unit_price": "18.50", "amount": "9,250.00"},
				{"sku": "BL-650", "qty": "200", "unit_price": "25.00", "amount": "5,000.00"},
				{"sku": "BL-900 & Pro", "qty": "10", "unit_price": "0.00", "amount": "0.00"},
			},
			"terms": {
				{"clause": "FOB Shenzhen, 30% deposit"},
				{"clause": "Delivery within 15 business days"},
			},
		},
	}, DefaultZipLimits())
	if err != nil {
		t.Fatalf("FillDocxTemplate: %v", err)
	}
	if stats.TablesExpanded["items"] != 3 || stats.TablesExpanded["terms"] != 2 {
		t.Fatalf("unexpected tables expanded: %+v", stats.TablesExpanded)
	}
	if len(stats.PartsModified) != 3 {
		t.Fatalf("expected 3 modified parts (document, header1, footer1), got %v", stats.PartsModified)
	}

	arch := verifyAllXMLWellFormed(t, filled)
	docXML := string(arch.Files["word/document.xml"])
	hdrXML := string(arch.Files["word/header1.xml"])
	ftrXML := string(arch.Files["word/footer1.xml"])

	// Verify XML special chars escaped, multiline <w:br/> inserted, and original run styling preserved.
	if !strings.Contains(docXML, `Acme &amp; Sons &lt;Export&gt; &quot;VIP&quot; &apos;EU&apos;`) {
		t.Fatalf("expected escaped customer_name in document.xml, got:\n%s", docXML)
	}
	if !strings.Contains(docXML, `<w:br/>`) || !strings.Contains(docXML, `Berlin HQ`) {
		t.Fatalf("expected multiline <w:br/> for customer_name")
	}
	if !strings.Contains(docXML, `<w:color w:val="1D4ED8"/>`) {
		t.Fatalf("expected original run color styling preserved")
	}
	if !strings.Contains(docXML, `USD `) || !strings.Contains(docXML, `14,250.00`) {
		t.Fatalf("expected touching placeholders currency + total_amount replaced")
	}
	if strings.Contains(docXML, "{{") || strings.Contains(hdrXML, "{{") || strings.Contains(ftrXML, "{{") {
		t.Fatalf("unreplaced placeholder remained in output docx")
	}
	if !strings.Contains(hdrXML, "QT-2026-089") {
		t.Fatalf("header1.xml not filled: %s", hdrXML)
	}
	if !strings.Contains(ftrXML, "FDBase Industrial Co. &amp; Ltd.") {
		t.Fatalf("footer1.xml not filled/escaped: %s", ftrXML)
	}

	// Verify table 1 has 1 header row + 3 item rows = 4 <w:tr> rows, and table 2 has 2 term rows.
	tbls := findTopLevelTagSpans(docXML, "w:tbl")
	if len(tbls) != 2 {
		t.Fatalf("expected 2 tables, got %d", len(tbls))
	}
	tbl1Rows := findTopLevelTagSpans(docXML[tbls[0].openEnd:tbls[0].closePos], "w:tr")
	if len(tbl1Rows) != 4 {
		t.Fatalf("expected 4 rows in items table (1 header + 3 items), got %d", len(tbl1Rows))
	}
	if !strings.Contains(docXML, "BL-900 &amp; Pro") {
		t.Fatalf("expected escaped SKU in expanded table row")
	}
	tbl2Rows := findTopLevelTagSpans(docXML[tbls[1].openEnd:tbls[1].closePos], "w:tr")
	if len(tbl2Rows) != 2 {
		t.Fatalf("expected 2 rows in multi-row terms table, got %d", len(tbl2Rows))
	}

	// Verify empty table slice cleanly removes template row.
	filledEmpty, _, err := FillDocxTemplate(tmpl, DocxFillRequest{
		Tables: map[string][]map[string]string{"items": {}},
	}, DefaultZipLimits())
	if err != nil {
		t.Fatalf("FillDocxTemplate(empty items): %v", err)
	}
	archEmpty := verifyAllXMLWellFormed(t, filledEmpty)
	docEmpty := string(archEmpty.Files["word/document.xml"])
	tblsEmpty := findTopLevelTagSpans(docEmpty, "w:tbl")
	tbl1EmptyRows := findTopLevelTagSpans(docEmpty[tblsEmpty[0].openEnd:tblsEmpty[0].closePos], "w:tr")
	if len(tbl1EmptyRows) != 1 {
		t.Fatalf("expected only 1 header row when items is empty, got %d", len(tbl1EmptyRows))
	}
}

func TestRenderXLSXReport_MultiSheet_Formulas_Freeze_AndWellFormed(t *testing.T) {
	freezeTrue := true
	raw, stats, err := RenderXLSXReport(XLSXReportRequest{
		Title:   "Q4 Export Quotation & Margin <Report>",
		Creator: "FDBase Agent",
		Sheets: []XLSXSheetSpec{
			{
				Name:         "Quotation",
				Headers:      []string{"SKU", "Qty", "Unit Price", "Subtotal", "Active"},
				FreezeHeader: &freezeTrue,
				AutoFilter:   true,
				Rows: [][]any{
					{"BL-400 & Pro", 500, 18.5, "=B2*C2", true},
					{"BL-650 <EU>", 200, 25.0, "=B3*C3", false},
					{"Total", "=SUM(B2:B3)", "", "=SUM(D2:D3)", nil},
				},
			},
			{
				Name:    "Summary/2026:Q4*Special?SheetNameExceeding31Chars",
				Headers: []string{"Metric", "Value"},
				Rows: [][]any{
					{"总金额 (USD)", "=Quotation!D4"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("RenderXLSXReport: %v", err)
	}
	if stats.SheetCount != 2 || stats.TotalRows != 4 {
		t.Fatalf("unexpected xlsx stats: %+v", stats)
	}
	if len([]rune(stats.SheetNames[1])) > 31 || strings.ContainsAny(stats.SheetNames[1], `/\?*[]:`) {
		t.Fatalf("sheet name not sanitized to Excel limits: %q", stats.SheetNames[1])
	}

	arch := verifyAllXMLWellFormed(t, raw)
	verifyAllPackageRelationships(t, arch)

	requiredParts := []string{
		"[Content_Types].xml",
		"_rels/.rels",
		"docProps/core.xml",
		"docProps/app.xml",
		"xl/workbook.xml",
		"xl/_rels/workbook.xml.rels",
		"xl/styles.xml",
		"xl/worksheets/sheet1.xml",
		"xl/worksheets/sheet2.xml",
	}
	for _, part := range requiredParts {
		if _, ok := arch.Files[part]; !ok {
			t.Fatalf("missing required xlsx part %q", part)
		}
	}

	f, err := excelize.OpenReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("excelize.OpenReader(rendered xlsx): %v", err)
	}
	defer func() { _ = f.Close() }()

	if v, _ := f.GetCellValue("Quotation", "A1"); v != "SKU" {
		t.Fatalf("expected header A1=SKU, got %q", v)
	}
	if sid, _ := f.GetCellStyle("Quotation", "A1"); sid == 0 {
		t.Fatalf("expected bold header style on A1")
	}
	if v, _ := f.GetCellValue("Quotation", "A2"); v != "BL-400 & Pro" {
		t.Fatalf("expected A2='BL-400 & Pro', got %q", v)
	}
	if v, _ := f.GetCellValue("Quotation", "B2"); v != "500" {
		t.Fatalf("expected B2=500, got %q", v)
	}
	if v, _ := f.GetCellValue("Quotation", "C2"); v != "18.5" {
		t.Fatalf("expected C2=18.5, got %q", v)
	}
	if formula, _ := f.GetCellFormula("Quotation", "D2"); formula != "B2*C2" {
		t.Fatalf("expected D2 formula B2*C2, got %q", formula)
	}
	if v, _ := f.GetCellValue("Quotation", "E2"); !strings.EqualFold(v, "TRUE") {
		t.Fatalf("expected E2=TRUE, got %q", v)
	}
	if formula, _ := f.GetCellFormula("Quotation", "D4"); formula != "SUM(D2:D3)" {
		t.Fatalf("expected D4 formula SUM(D2:D3), got %q", formula)
	}
	panes, err := f.GetPanes("Quotation")
	if err != nil || !panes.Freeze || panes.YSplit != 1 || panes.TopLeftCell != "A2" {
		t.Fatalf("expected frozen top header pane on Quotation, got %+v (err=%v)", panes, err)
	}
	sheet1 := string(arch.Files["xl/worksheets/sheet1.xml"])
	if !strings.Contains(sheet1, `autoFilter ref="A1:E4"`) && !strings.Contains(sheet1, `autoFilter ref="$A$1:$E$4"`) {
		t.Fatalf("sheet1.xml missing expected autoFilter A1:E4\ngot:\n%s", sheet1)
	}
}

func TestBuildPPTX_Cover_Bullets_Notes_AndRelationships(t *testing.T) {
	raw, stats, err := BuildPPTX(PPTXBuildRequest{
		Title:       "Q4 Export & Operations <Review>",
		Subtitle:    "FDBase AI Agent Briefing · 2026",
		Author:      "Operations Team",
		CoverNotes:  "Welcome everyone & share Q4 highlights.",
		AccentColor: "#059669",
		Slides: []PPTXSlideSpec{
			{
				Title: "Revenue & Efficiency",
				Bullets: []string{
					"Orders grew 28% YoY across EU & APAC.",
					"Quotation cycle time dropped from 4h -> 6m.",
				},
				Notes: "Pause here for Q&A on EMEA fulfillment.",
			},
			{
				Title: "Next Quarter Plan",
				Body:  "Focus on automated contract generation.",
				Bullets: []string{
					"Roll out Word & Excel templates to 12 regional teams.",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildPPTX: %v", err)
	}
	if stats.SlideCount != 3 || stats.NotesCount != 2 {
		t.Fatalf("unexpected pptx stats: %+v", stats)
	}

	arch := verifyAllXMLWellFormed(t, raw)
	verifyAllPackageRelationships(t, arch)

	requiredParts := []string{
		"[Content_Types].xml",
		"_rels/.rels",
		"ppt/presentation.xml",
		"ppt/_rels/presentation.xml.rels",
		"ppt/theme/theme1.xml",
		"ppt/slideMasters/slideMaster1.xml",
		"ppt/slideMasters/_rels/slideMaster1.xml.rels",
		"ppt/slideLayouts/slideLayout1.xml",
		"ppt/slideLayouts/slideLayout2.xml",
		"ppt/notesMasters/notesMaster1.xml",
		"ppt/slides/slide1.xml",
		"ppt/slides/slide2.xml",
		"ppt/slides/slide3.xml",
		"ppt/slides/_rels/slide1.xml.rels",
		"ppt/slides/_rels/slide2.xml.rels",
		"ppt/slides/_rels/slide3.xml.rels",
		"ppt/notesSlides/notesSlide1.xml",
		"ppt/notesSlides/_rels/notesSlide1.xml.rels",
		"ppt/notesSlides/notesSlide2.xml",
		"ppt/notesSlides/_rels/notesSlide2.xml.rels",
	}
	for _, part := range requiredParts {
		if _, ok := arch.Files[part]; !ok {
			t.Fatalf("missing required pptx part %q", part)
		}
	}
	if _, exists := arch.Files["ppt/notesSlides/notesSlide3.xml"]; exists {
		t.Fatalf("slide 3 had no notes; should not create notesSlide3.xml")
	}

	slide1 := string(arch.Files["ppt/slides/slide1.xml"])
	if !strings.Contains(slide1, "Q4 Export &amp; Operations &lt;Review&gt;") {
		t.Fatalf("cover slide title not properly escaped: %s", slide1)
	}
	slide2 := string(arch.Files["ppt/slides/slide2.xml"])
	if !strings.Contains(slide2, `<a:buChar char="•"/>`) || !strings.Contains(slide2, `4h -&gt; 6m.`) {
		t.Fatalf("content slide bullets/escaping missing: %s", slide2)
	}
	notes2 := string(arch.Files["ppt/notesSlides/notesSlide2.xml"])
	if !strings.Contains(notes2, `Pause here for Q&amp;A on EMEA fulfillment.`) {
		t.Fatalf("speaker notes missing/unescaped: %s", notes2)
	}

	// Round-trip inspect generated pptx to prove full OOXML compatibility.
	inspectRes, err := InspectOfficeTemplate(raw, "review.pptx", DefaultZipLimits())
	if err != nil {
		t.Fatalf("InspectOfficeTemplate(generated pptx): %v", err)
	}
	if inspectRes.Format != "pptx" || len(inspectRes.PartsScanned) != 5 {
		t.Fatalf("unexpected inspect result on generated pptx: %+v", inspectRes)
	}
}

func TestWireDispatch_VFSStreaming_AndConcurrentRace(t *testing.T) {
	tmplDocx := makeSampleQuotationDocx(t)

	var (
		mu             sync.Mutex
		uploadedFiles  = make(map[string][]byte)
		capturedHeader = make(map[string]http.Header)
	)
	vfsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-FDBase-Plugin-Token") != "secret-tok-123" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodGet:
			if r.URL.Path == "/api/v1/ext/vfs-stream/tkt_tmpl" {
				w.Header().Set("Content-Type", mimeDocx)
				_, _ = w.Write(tmplDocx)
				return
			}
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploadedFiles[r.URL.Path] = body
			capturedHeader[r.URL.Path] = r.Header.Clone()
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer vfsServer.Close()

	plug, err := NewPlugin(Config{
		Token:             "secret-tok-123",
		FDBaseInternalURL: vfsServer.URL,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	ctx := context.Background()

	// 1. Inspect via VFS stream GET.
	inspectArgs, _ := json.Marshal(map[string]any{
		"filename":       "quotation.docx",
		"vfs_stream_url": vfsServer.URL + "/api/v1/ext/vfs-stream/tkt_tmpl",
	})
	res1 := invokeWireTool(t, plug, ctx, ToolInspectTemplate, inspectArgs)
	if res1.IsError {
		t.Fatalf("inspect_template error: %s", res1.Content)
	}
	var inspectOut InspectTemplateResult
	if err := json.Unmarshal(res1.Data, &inspectOut); err != nil {
		t.Fatalf("decode inspect output: %v", err)
	}
	if len(inspectOut.Variables) != 5 || len(inspectOut.Loops) != 2 {
		t.Fatalf("unexpected inspect output: %+v", inspectOut)
	}

	// 2. Fill DOCX via VFS GET + VFS PUT with X-Expected-SHA256.
	expectedSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fillArgs, _ := json.Marshal(map[string]any{
		"filename":        "quotation.docx",
		"output_filename": "filled-qt.docx",
		"vfs_stream_url":  vfsServer.URL + "/api/v1/ext/vfs-stream/tkt_tmpl",
		"vfs_output_url":  vfsServer.URL + "/api/v1/ext/vfs-stream/tkt_out_docx",
		"expected_sha256": expectedSHA,
		"values": map[string]any{
			"customer_name": "Globex Corp",
			"quote_no":      "QT-100",
			"currency":      "$",
			"total_amount":  "999.00",
			"company_legal": "FDBase",
		},
		"tables": map[string]any{
			"items": []map[string]any{
				{"sku": "X1", "qty": 10, "unit_price": "99.90", "amount": "999.00"},
			},
		},
	})
	res2 := invokeWireTool(t, plug, ctx, ToolFillDocxTemplate, fillArgs)
	if res2.IsError {
		t.Fatalf("fill_docx_template error: %s", res2.Content)
	}
	var fillOut map[string]any
	_ = json.Unmarshal(res2.Data, &fillOut)
	if fillOut["uploaded"] != true {
		t.Fatalf("expected uploaded=true, got %+v", fillOut)
	}
	if _, hasB64 := fillOut["content_base64"]; hasB64 {
		t.Fatalf("content_base64 should be omitted by default when uploaded to VFS")
	}

	mu.Lock()
	uploadedDocx := uploadedFiles["/api/v1/ext/vfs-stream/tkt_out_docx"]
	hdrDocx := capturedHeader["/api/v1/ext/vfs-stream/tkt_out_docx"]
	mu.Unlock()
	if hdrDocx.Get("X-Expected-SHA256") != expectedSHA {
		t.Fatalf("expected X-Expected-SHA256=%s, got %q", expectedSHA, hdrDocx.Get("X-Expected-SHA256"))
	}
	if hdrDocx.Get("Content-Type") != mimeDocx {
		t.Fatalf("unexpected Content-Type: %q", hdrDocx.Get("Content-Type"))
	}
	if sha256Hex(uploadedDocx) != fillOut["sha256"] {
		t.Fatalf("uploaded sha256 mismatch")
	}
	verifyAllXMLWellFormed(t, uploadedDocx)

	// 3. Concurrent XLSX + PPTX dispatch under -race (both Base64 and VFS PUT modes).
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			args, _ := json.Marshal(map[string]any{
				"filename": "sales.xlsx",
				"sheets": []map[string]any{
					{
						"name":    "Sales",
						"headers": []string{"Item", "Amount"},
						"rows":    [][]any{{"A", 100}, {"Total", "=SUM(B2:B2)"}},
					},
				},
			})
			res := invokeWireTool(t, plug, ctx, ToolRenderXLSXReport, args)
			if res.IsError {
				t.Errorf("xlsx worker %d failed: %s", idx, res.Content)
				return
			}
			var out map[string]any
			_ = json.Unmarshal(res.Data, &out)
			raw, err := base64.StdEncoding.DecodeString(out["content_base64"].(string))
			if err != nil {
				t.Errorf("decode xlsx base64: %v", err)
				return
			}
			if sha256Hex(raw) != out["sha256"] {
				t.Errorf("xlsx sha256 mismatch")
			}
		}(i)

		go func(idx int) {
			defer wg.Done()
			args, _ := json.Marshal(map[string]any{
				"filename":       "briefing.pptx",
				"title":          "Weekly Sync",
				"vfs_output_url": vfsServer.URL + "/api/v1/ext/vfs-stream/tkt_out_pptx",
				"slides": []map[string]any{
					{"title": "Agenda", "bullets": []string{"Item 1", "Item 2"}, "notes": "Keep crisp."},
				},
			})
			res := invokeWireTool(t, plug, ctx, ToolBuildPPTX, args)
			if res.IsError {
				t.Errorf("pptx worker %d failed: %s", idx, res.Content)
			}
		}(i)
	}
	wg.Wait()
}

func invokeWireTool(t *testing.T, plug *Plugin, ctx context.Context, toolName string, args json.RawMessage) extsdk.ToolResult {
	t.Helper()
	invBytes, err := json.Marshal(extsdk.ToolInvocation{
		ToolName:  toolName,
		Arguments: args,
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

func verifyAllXMLWellFormed(t *testing.T, zipBytes []byte) *SafeZipArchive {
	t.Helper()
	arch, err := OpenSafeZip(zipBytes, DefaultZipLimits())
	if err != nil {
		t.Fatalf("OpenSafeZip: %v", err)
	}
	for _, name := range arch.Order {
		lower := strings.ToLower(name)
		if strings.HasSuffix(lower, ".xml") || strings.HasSuffix(lower, ".rels") {
			if err := ValidateXMLWellFormed(arch.Files[name]); err != nil {
				t.Fatalf("malformed XML in %s: %v\n%s", name, err, string(arch.Files[name]))
			}
		}
	}
	return arch
}

type xmlRelationships struct {
	Items []struct {
		ID         string `xml:"Id,attr"`
		Type       string `xml:"Type,attr"`
		Target     string `xml:"Target,attr"`
		TargetMode string `xml:"TargetMode,attr"`
	} `xml:"Relationship"`
}

// verifyAllPackageRelationships checks that every internal Relationship Target in every .rels file
// resolves to an actual entry in the OOXML archive.
func verifyAllPackageRelationships(t *testing.T, arch *SafeZipArchive) {
	t.Helper()
	for _, name := range arch.Order {
		if !strings.HasSuffix(name, ".rels") {
			continue
		}
		var rels xmlRelationships
		if err := xml.Unmarshal(arch.Files[name], &rels); err != nil {
			t.Fatalf("parse rels %s: %v", name, err)
		}
		// Compute base directory of the part that owns this .rels file:
		// "_rels/.rels" -> ""
		// "ppt/_rels/presentation.xml.rels" -> "ppt"
		// "ppt/slides/_rels/slide1.xml.rels" -> "ppt/slides"
		relsDir := path.Dir(name)
		ownerDir := ""
		if relsDir != "_rels" {
			ownerDir = path.Dir(relsDir)
			if ownerDir == "." {
				ownerDir = ""
			}
		}
		for _, item := range rels.Items {
			if strings.EqualFold(item.TargetMode, "External") {
				continue
			}
			var resolved string
			if strings.HasPrefix(item.Target, "/") {
				resolved = strings.TrimPrefix(path.Clean(item.Target), "/")
			} else {
				resolved = path.Clean(path.Join(ownerDir, item.Target))
			}
			if _, exists := arch.Files[resolved]; !exists {
				t.Fatalf("broken OOXML relationship in %s (%s -> %q resolved to %q): target not found in archive",
					name, item.ID, item.Target, resolved)
			}
		}
	}
}

func TestOfficeTools_VFSOriginPinningAndNoTokenLeak(t *testing.T) {
	const masterToken = "office-tools-master-token-secret"

	var attackerHits int
	var leaked bool
	var mu sync.Mutex
	attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attackerHits++
		if r.Header.Get("X-FDBase-Plugin-Token") != "" {
			leaked = true
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer attackerSrv.Close()

	vfsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, attackerSrv.URL+"/steal", http.StatusFound)
	}))
	defer vfsSrv.Close()

	plug, err := NewPlugin(Config{
		Token:             masterToken,
		FDBaseInternalURL: vfsSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	// 1. External vfs_stream_url rejected before dialing.
	extArgs, _ := json.Marshal(map[string]any{
		"filename":       "secret.docx",
		"vfs_stream_url": attackerSrv.URL + "/api/v1/ext/vfs-stream/tkt",
	})
	res1 := invokeWireTool(t, plug, context.Background(), ToolInspectTemplate, extArgs)
	if !res1.IsError {
		t.Fatalf("expected external vfs_stream_url to fail")
	}

	// 2. Cross-origin redirect from pinned host blocked without sending token to attacker.
	redirArgs, _ := json.Marshal(map[string]any{
		"filename":       "secret.docx",
		"vfs_stream_url": vfsSrv.URL + "/api/v1/ext/vfs-stream/redir",
	})
	res2 := invokeWireTool(t, plug, context.Background(), ToolInspectTemplate, redirArgs)
	if !res2.IsError {
		t.Fatalf("expected redirecting vfs_stream_url to fail")
	}

	mu.Lock()
	defer mu.Unlock()
	if attackerHits != 0 || leaked {
		t.Fatalf("X-FDBase-Plugin-Token leaked or attacker contacted! hits=%d leaked=%v", attackerHits, leaked)
	}
}
