package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	xlsxMaxSheets   = 64
	xlsxMaxRows     = 100000
	xlsxMaxCols     = 256
	xlsxDefaultFont = "Calibri"
)

// XLSXSheetSpec defines a single worksheet to render in office.render_xlsx_report.
type XLSXSheetSpec struct {
	Name         string  `json:"name"`
	Headers      []string `json:"headers,omitempty"`
	Rows         [][]any `json:"rows,omitempty"`
	FreezeHeader *bool   `json:"freeze_header,omitempty"`
	AutoFilter   bool    `json:"auto_filter,omitempty"`
}

// XLSXReportRequest defines inputs for generating a multi-sheet OOXML .xlsx workbook.
type XLSXReportRequest struct {
	Title   string          `json:"title,omitempty"`
	Creator string          `json:"creator,omitempty"`
	Sheets  []XLSXSheetSpec `json:"sheets"`
}

// XLSXRenderStats summarizes the generated workbook.
type XLSXRenderStats struct {
	SheetCount int      `json:"sheet_count"`
	SheetNames []string `json:"sheet_names"`
	TotalRows  int      `json:"total_rows"`
}

// RenderXLSXReport generates a standards-compliant OOXML .xlsx workbook using only the Go stdlib.
// Supports multiple sheets, bold styled headers, frozen top rows, auto-sized columns,
// automatic numeric/boolean/text/formula ('=') detection, and strict XML escaping.
func RenderXLSXReport(req XLSXReportRequest) ([]byte, *XLSXRenderStats, error) {
	if len(req.Sheets) == 0 {
		return nil, nil, errors.New("at least one sheet is required")
	}
	if len(req.Sheets) > xlsxMaxSheets {
		return nil, nil, fmt.Errorf("too many sheets: %d exceeds limit %d", len(req.Sheets), xlsxMaxSheets)
	}

	usedNames := make(map[string]struct{}, len(req.Sheets))
	sheetNames := make([]string, len(req.Sheets))
	totalRows := 0

	for i, sh := range req.Sheets {
		if len(sh.Headers) > xlsxMaxCols {
			return nil, nil, fmt.Errorf("sheet[%d] header count %d exceeds max %d columns", i, len(sh.Headers), xlsxMaxCols)
		}
		if len(sh.Rows) > xlsxMaxRows {
			return nil, nil, fmt.Errorf("sheet[%d] row count %d exceeds max %d rows", i, len(sh.Rows), xlsxMaxRows)
		}
		for rIdx, row := range sh.Rows {
			if len(row) > xlsxMaxCols {
				return nil, nil, fmt.Errorf("sheet[%d] row %d has %d columns, exceeding max %d", i, rIdx+1, len(row), xlsxMaxCols)
			}
		}
		sheetNames[i] = uniqueExcelSheetName(sh.Name, i+1, usedNames)
		totalRows += len(sh.Rows)
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	writeXML := func(name, content string) error {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return fmt.Errorf("create xlsx entry %s: %w", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			return fmt.Errorf("write xlsx entry %s: %w", name, err)
		}
		return nil
	}

	if err := writeXML("[Content_Types].xml", buildXLSXContentTypes(len(req.Sheets))); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("_rels/.rels", buildXLSXRootRels()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("docProps/core.xml", buildOOXMLCoreProps(req.Title, req.Creator)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("docProps/app.xml", buildXLSXAppProps(sheetNames)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("xl/workbook.xml", buildXLSXWorkbookXML(sheetNames)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("xl/_rels/workbook.xml.rels", buildXLSXWorkbookRels(len(req.Sheets))); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("xl/styles.xml", buildXLSXStylesXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}

	for i, sh := range req.Sheets {
		sheetXML := buildXLSXWorksheetXML(sh, i == 0)
		entryName := fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1)
		if err := writeXML(entryName, sheetXML); err != nil {
			_ = zw.Close()
			return nil, nil, err
		}
	}

	if err := zw.Close(); err != nil {
		return nil, nil, fmt.Errorf("finalize xlsx archive: %w", err)
	}

	return buf.Bytes(), &XLSXRenderStats{
		SheetCount: len(sheetNames),
		SheetNames: sheetNames,
		TotalRows:  totalRows,
	}, nil
}

func uniqueExcelSheetName(raw string, index int, used map[string]struct{}) string {
	// Excel forbids \ / ? * [ ] : and leading/trailing single quotes, max 31 UTF-16/rune chars.
	var cleaned strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch r {
		case '\\', '/', '?', '*', '[', ']', ':':
			cleaned.WriteByte('_')
		default:
			if isValidXML10Rune(r) && r >= 0x20 {
				cleaned.WriteRune(r)
			}
		}
	}
	name := strings.Trim(cleaned.String(), "'")
	if name == "" {
		name = fmt.Sprintf("Sheet%d", index)
	}
	name = truncateRunes(name, 31)

	candidate := name
	for suffix := 2; ; suffix++ {
		key := strings.ToLower(candidate)
		if _, exists := used[key]; !exists {
			used[key] = struct{}{}
			return candidate
		}
		tag := fmt.Sprintf("_%d", suffix)
		candidate = truncateRunes(name, 31-len(tag)) + tag
	}
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func colIndexToName(col int) string {
	// 0 -> A, 25 -> Z, 26 -> AA
	var chars [8]byte
	pos := len(chars)
	n := col + 1
	for n > 0 {
		n--
		pos--
		chars[pos] = byte('A' + (n % 26))
		n /= 26
	}
	return string(chars[pos:])
}

func buildXLSXContentTypes(sheetCount int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">`)
	b.WriteString(`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>`)
	b.WriteString(`<Default Extension="xml" ContentType="application/xml"/>`)
	b.WriteString(`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>`)
	b.WriteString(`<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>`)
	for i := 1; i <= sheetCount; i++ {
		fmt.Fprintf(&b, `<Override PartName="/xl/worksheets/sheet%d.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`, i)
	}
	b.WriteString(`<Override PartName="/docProps/core.xml" ContentType="application/vnd.openxmlformats-package.core-properties+xml"/>`)
	b.WriteString(`<Override PartName="/docProps/app.xml" ContentType="application/vnd.openxmlformats-officedocument.extended-properties+xml"/>`)
	b.WriteString(`</Types>`)
	return b.String()
}

func buildXLSXRootRels() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>` +
		`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/package/2006/relationships/metadata/core-properties" Target="docProps/core.xml"/>` +
		`<Relationship Id="rId3" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/extended-properties" Target="docProps/app.xml"/>` +
		`</Relationships>`
}

func buildOOXMLCoreProps(title, creator string) string {
	if strings.TrimSpace(creator) == "" {
		creator = "FDBase Office Tools"
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<cp:coreProperties xmlns:cp="http://schemas.openxmlformats.org/package/2006/metadata/core-properties" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:dcterms="http://purl.org/dc/terms/" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">`)
	if strings.TrimSpace(title) != "" {
		b.WriteString(`<dc:title>`)
		b.WriteString(EscapeXMLText(title))
		b.WriteString(`</dc:title>`)
	}
	b.WriteString(`<dc:creator>`)
	b.WriteString(EscapeXMLText(creator))
	b.WriteString(`</dc:creator>`)
	b.WriteString(`</cp:coreProperties>`)
	return b.String()
}

func buildXLSXAppProps(sheetNames []string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Properties xmlns="http://schemas.openxmlformats.org/officeDocument/2006/extended-properties" xmlns:vt="http://schemas.openxmlformats.org/officeDocument/2006/docPropsVTypes">`)
	b.WriteString(`<Application>FDBase Office Tools</Application>`)
	b.WriteString(`<HeadingPairs><vt:vector size="2" baseType="variant"><vt:variant><vt:lpstr>Worksheets</vt:lpstr></vt:variant><vt:variant><vt:i4>`)
	b.WriteString(strconv.Itoa(len(sheetNames)))
	b.WriteString(`</vt:i4></vt:variant></vt:vector></HeadingPairs>`)
	fmt.Fprintf(&b, `<TitlesOfParts><vt:vector size="%d" baseType="lpstr">`, len(sheetNames))
	for _, name := range sheetNames {
		b.WriteString(`<vt:lpstr>`)
		b.WriteString(EscapeXMLText(name))
		b.WriteString(`</vt:lpstr>`)
	}
	b.WriteString(`</vt:vector></TitlesOfParts>`)
	b.WriteString(`</Properties>`)
	return b.String()
}

func buildXLSXWorkbookXML(sheetNames []string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">`)
	b.WriteString(`<bookViews><workbookView xWindow="0" yWindow="0" windowWidth="24000" windowHeight="14000"/></bookViews>`)
	b.WriteString(`<sheets>`)
	for i, name := range sheetNames {
		fmt.Fprintf(&b, `<sheet name="%s" sheetId="%d" r:id="rId%d"/>`, EscapeXMLAttr(name), i+1, i+1)
	}
	b.WriteString(`</sheets>`)
	b.WriteString(`</workbook>`)
	return b.String()
}

func buildXLSXWorkbookRels(sheetCount int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	for i := 1; i <= sheetCount; i++ {
		fmt.Fprintf(&b, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`, i, i)
	}
	fmt.Fprintf(&b, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>`, sheetCount+1)
	b.WriteString(`</Relationships>`)
	return b.String()
}

// buildXLSXStylesXML builds a valid OOXML stylesheet:
// Style 0: default body text/general
// Style 1: bold header with subtle slate fill and thin border
// Style 2: body cell with thin light border
func buildXLSXStylesXML() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` +
		`<fonts count="2">` +
		`<font><sz val="11"/><color rgb="FF1F2937"/><name val="` + xlsxDefaultFont + `"/></font>` +
		`<font><b/><sz val="11"/><color rgb="FF111827"/><name val="` + xlsxDefaultFont + `"/></font>` +
		`</fonts>` +
		`<fills count="3">` +
		`<fill><patternFill patternType="none"/></fill>` +
		`<fill><patternFill patternType="gray125"/></fill>` +
		`<fill><patternFill patternType="solid"><fgColor rgb="FFEDF2F7"/><bgColor indexed="64"/></patternFill></fill>` +
		`</fills>` +
		`<borders count="2">` +
		`<border><left/><right/><top/><bottom/><diagonal/></border>` +
		`<border>` +
		`<left style="thin"><color rgb="FFD1D5DB"/></left>` +
		`<right style="thin"><color rgb="FFD1D5DB"/></right>` +
		`<top style="thin"><color rgb="FFD1D5DB"/></top>` +
		`<bottom style="thin"><color rgb="FF9CA3AF"/></bottom>` +
		`<diagonal/>` +
		`</border>` +
		`</borders>` +
		`<cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs>` +
		`<cellXfs count="3">` +
		`<xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/>` +
		`<xf numFmtId="0" fontId="1" fillId="2" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1" applyAlignment="1"><alignment vertical="center"/></xf>` +
		`<xf numFmtId="0" fontId="0" fillId="0" borderId="1" xfId="0" applyBorder="1" applyAlignment="1"><alignment vertical="center"/></xf>` +
		`</cellXfs>` +
		`<cellStyles count="1"><cellStyle name="Normal" xfId="0" builtinId="0"/></cellStyles>` +
		`</styleSheet>`
}

func buildXLSXWorksheetXML(sh XLSXSheetSpec, isFirstSheet bool) string {
	hasHeaders := len(sh.Headers) > 0
	freezeTop := hasHeaders
	if sh.FreezeHeader != nil {
		freezeTop = *sh.FreezeHeader
	}

	maxCols := len(sh.Headers)
	for _, row := range sh.Rows {
		if len(row) > maxCols {
			maxCols = len(row)
		}
	}
	totalRowCount := len(sh.Rows)
	if hasHeaders {
		totalRowCount++
	}

	colWidths := make([]float64, maxCols)
	for i := range colWidths {
		colWidths[i] = 10
	}
	updateColWidth := func(col int, display string) {
		if col >= len(colWidths) {
			return
		}
		w := estimateDisplayWidth(display) + 4
		if w > 52 {
			w = 52
		}
		if w > colWidths[col] {
			colWidths[col] = w
		}
	}
	for c, h := range sh.Headers {
		updateColWidth(c, h)
	}
	for _, row := range sh.Rows {
		for c, val := range row {
			updateColWidth(c, cellDisplaySample(val))
		}
	}

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`)

	if maxCols > 0 && totalRowCount > 0 {
		fmt.Fprintf(&b, `<dimension ref="A1:%s%d"/>`, colIndexToName(maxCols-1), totalRowCount)
	}

	b.WriteString(`<sheetViews><sheetView`)
	if isFirstSheet {
		b.WriteString(` tabSelected="1"`)
	}
	b.WriteString(` workbookViewId="0">`)
	if freezeTop {
		b.WriteString(`<pane ySplit="1" topLeftCell="A2" activePane="bottomLeft" state="frozen"/>`)
	}
	b.WriteString(`</sheetView></sheetViews>`)
	b.WriteString(`<sheetFormatPr defaultRowHeight="20"/>`)

	if maxCols > 0 {
		b.WriteString(`<cols>`)
		for c, w := range colWidths {
			fmt.Fprintf(&b, `<col min="%d" max="%d" width="%.2f" customWidth="1"/>`, c+1, c+1, w)
		}
		b.WriteString(`</cols>`)
	}

	b.WriteString(`<sheetData>`)
	rowNum := 1
	if hasHeaders {
		fmt.Fprintf(&b, `<row r="%d" ht="24" customHeight="1">`, rowNum)
		for c, h := range sh.Headers {
			ref := fmt.Sprintf("%s%d", colIndexToName(c), rowNum)
			writeXLSXInlineStringCell(&b, ref, 1, h)
		}
		b.WriteString(`</row>`)
		rowNum++
	}

	for _, row := range sh.Rows {
		fmt.Fprintf(&b, `<row r="%d">`, rowNum)
		for c, cellVal := range row {
			ref := fmt.Sprintf("%s%d", colIndexToName(c), rowNum)
			writeXLSXCell(&b, ref, cellVal)
		}
		b.WriteString(`</row>`)
		rowNum++
	}
	b.WriteString(`</sheetData>`)

	if sh.AutoFilter && hasHeaders && maxCols > 0 {
		endRow := totalRowCount
		if endRow < 1 {
			endRow = 1
		}
		fmt.Fprintf(&b, `<autoFilter ref="A1:%s%d"/>`, colIndexToName(maxCols-1), endRow)
	}

	b.WriteString(`</worksheet>`)
	return b.String()
}

func writeXLSXCell(b *strings.Builder, ref string, val any) {
	if val == nil {
		return
	}
	switch v := val.(type) {
	case bool:
		num := "0"
		if v {
			num = "1"
		}
		fmt.Fprintf(b, `<c r="%s" t="b"><v>%s</v></c>`, ref, num)
	case int:
		fmt.Fprintf(b, `<c r="%s"><v>%d</v></c>`, ref, v)
	case int64:
		fmt.Fprintf(b, `<c r="%s"><v>%d</v></c>`, ref, v)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			writeXLSXInlineStringCell(b, ref, 0, strconv.FormatFloat(v, 'f', -1, 64))
			return
		}
		fmt.Fprintf(b, `<c r="%s"><v>%s</v></c>`, ref, strconv.FormatFloat(v, 'f', -1, 64))
	case json.Number:
		s := strings.TrimSpace(v.String())
		if _, err := strconv.ParseFloat(s, 64); err == nil {
			fmt.Fprintf(b, `<c r="%s"><v>%s</v></c>`, ref, s)
			return
		}
		writeXLSXInlineStringCell(b, ref, 0, s)
	case string:
		if len(v) > 1 && v[0] == '=' {
			// Excel OOXML formula cell: strip leading '=' and emit <f>...</f>.
			formula := strings.TrimSpace(v[1:])
			if formula != "" {
				fmt.Fprintf(b, `<c r="%s"><f>%s</f></c>`, ref, EscapeXMLText(formula))
				return
			}
		}
		writeXLSXInlineStringCell(b, ref, 0, v)
	default:
		writeXLSXInlineStringCell(b, ref, 0, fmt.Sprint(v))
	}
}

func writeXLSXInlineStringCell(b *strings.Builder, ref string, styleIdx int, text string) {
	if styleIdx > 0 {
		fmt.Fprintf(b, `<c r="%s" s="%d" t="inlineStr"><is><t`, ref, styleIdx)
	} else {
		fmt.Fprintf(b, `<c r="%s" t="inlineStr"><is><t`, ref)
	}
	if len(text) > 0 && (text[0] == ' ' || text[0] == '\t' || text[0] == '\n' || text[len(text)-1] == ' ' || text[len(text)-1] == '\t' || text[len(text)-1] == '\n') {
		b.WriteString(` xml:space="preserve"`)
	}
	b.WriteByte('>')
	b.WriteString(EscapeXMLText(text))
	b.WriteString(`</t></is></c>`)
}

func estimateDisplayWidth(s string) float64 {
	var w float64
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		s = s[size:]
		if r == '\n' || r == '\r' {
			continue
		}
		if r >= 0x1100 {
			w += 2.0
		} else {
			w += 1.05
		}
	}
	return w
}

func cellDisplaySample(val any) string {
	if val == nil {
		return ""
	}
	switch v := val.(type) {
	case string:
		if strings.HasPrefix(v, "=") {
			return "123456.78"
		}
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case json.Number:
		return v.String()
	default:
		return fmt.Sprint(v)
	}
}
