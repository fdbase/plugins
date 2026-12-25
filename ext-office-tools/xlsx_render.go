package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/xuri/excelize/v2"
)

const (
	xlsxMaxSheets              = 64
	xlsxMaxRows                = 100000
	xlsxMaxCols                = 256
	xlsxDefaultFont            = "Calibri"
	xlsxDefaultExtractMaxRows  = 10000
	docIRSchemaV2              = "fdb.docir/v2"
	workbookExtractEngineLabel = "ext-office-tools/excelize-v2"
)

// XLSXCellSpec defines an explicit typed cell update for excelize-backed rendering/template filling.
type XLSXCellSpec struct {
	Ref       string `json:"ref"`
	Value     any    `json:"value,omitempty"`
	Type      string `json:"type,omitempty"` // "auto" | "string" | "number" | "boolean" | "formula"
	Formula   string `json:"formula,omitempty"`
	NumFmt    string `json:"num_fmt,omitempty"`
	Bold      bool   `json:"bold,omitempty"`
	FillColor string `json:"fill_color,omitempty"`
	FontColor string `json:"font_color,omitempty"`
	Align     string `json:"align,omitempty"` // "left" | "center" | "right"
}

// XLSXSheetSpec defines a single worksheet to render or fill in office.render_xlsx_report.
type XLSXSheetSpec struct {
	Name          string             `json:"name"`
	Headers       []string           `json:"headers,omitempty"`
	Rows          [][]any            `json:"rows,omitempty"`
	FreezeHeader  *bool              `json:"freeze_header,omitempty"`
	AutoFilter    bool               `json:"auto_filter,omitempty"`
	StartRow      int                `json:"start_row,omitempty"`
	StartCol      int                `json:"start_col,omitempty"`
	ColumnWidths  map[string]float64 `json:"column_widths,omitempty"`
	ColumnFormats map[string]string  `json:"column_formats,omitempty"`
	Merges        []string           `json:"merges,omitempty"`
	Cells         []XLSXCellSpec     `json:"cells,omitempty"`
	Placeholders  map[string]any     `json:"placeholders,omitempty"`
}

// XLSXReportRequest defines inputs for generating or template-filling a multi-sheet .xlsx workbook.
type XLSXReportRequest struct {
	Title         string          `json:"title,omitempty"`
	Creator       string          `json:"creator,omitempty"`
	Sheets        []XLSXSheetSpec `json:"sheets"`
	TemplateBytes []byte          `json:"-"`
	ZipLimits     ZipLimits       `json:"-"`
}

// XLSXRenderStats summarizes the generated or filled workbook.
type XLSXRenderStats struct {
	SheetCount           int      `json:"sheet_count"`
	SheetNames           []string `json:"sheet_names"`
	TotalRows            int      `json:"total_rows"`
	TemplateUsed         bool     `json:"template_used,omitempty"`
	MergesApplied        int      `json:"merges_applied,omitempty"`
	FormulasWritten      int      `json:"formulas_written,omitempty"`
	PlaceholdersReplaced int      `json:"placeholders_replaced,omitempty"`
}

// --- fdb.docir/v2 Workbook IR structures ---

// WorkbookOriginIR captures source provenance for extracted workbooks.
type WorkbookOriginIR struct {
	RelPath      string `json:"rel_path,omitempty"`
	Filename     string `json:"filename,omitempty"`
	MimeType     string `json:"mime_type"`
	SHA256       string `json:"sha256"`
	SourceSystem string `json:"source_system"`
	Tier         string `json:"tier"`
	Engine       string `json:"engine"`
}

// WorkbookDocMetaIR mirrors fdb.docir/v2 doc_meta for workbook envelopes.
type WorkbookDocMetaIR struct {
	Title   string           `json:"title,omitempty"`
	Creator string           `json:"creator,omitempty"`
	Origin  WorkbookOriginIR `json:"origin"`
}

// WorkbookFreezeIR represents frozen header rows/columns on a worksheet.
type WorkbookFreezeIR struct {
	Row int `json:"row"`
	Col int `json:"col"`
}

// WorkbookMergeIR represents a 0-based merged cell range (and canonical A1 ref).
type WorkbookMergeIR struct {
	R1  int    `json:"r1"`
	C1  int    `json:"c1"`
	R2  int    `json:"r2"`
	C2  int    `json:"c2"`
	Ref string `json:"ref,omitempty"`
}

// WorkbookColumnIR captures column width and inferred dominant type hint.
type WorkbookColumnIR struct {
	Index    int     `json:"index"`
	Width    float64 `json:"width"`
	TypeHint string  `json:"type_hint,omitempty"`
}

// WorkbookCellIR represents a typed cell aligned with fdb.docir/v2.
type WorkbookCellIR struct {
	Col         int    `json:"col"`
	Ref         string `json:"ref,omitempty"`
	Type        string `json:"type"` // "string" | "number" | "boolean" | "formula" | "empty"
	Value       any    `json:"value,omitempty"`
	Formula     string `json:"formula,omitempty"`
	CachedValue any    `json:"cached_value,omitempty"`
	NumFmt      string `json:"num_fmt,omitempty"`
}

// WorkbookRowIR represents a single 0-based row with sparse/ordered cells.
type WorkbookRowIR struct {
	Index int              `json:"index"`
	Cells []WorkbookCellIR `json:"cells"`
}

// WorkbookSheetIR represents a single sheet in fdb.docir/v2 workbook modality.
type WorkbookSheetIR struct {
	Name    string             `json:"name"`
	Freeze  *WorkbookFreezeIR  `json:"freeze,omitempty"`
	Merges  []WorkbookMergeIR  `json:"merges"`
	Columns []WorkbookColumnIR `json:"columns"`
	Rows    []WorkbookRowIR    `json:"rows"`
}

// WorkbookPayloadIR is the workbook modality payload in fdb.docir/v2.
type WorkbookPayloadIR struct {
	Sheets []WorkbookSheetIR `json:"sheets"`
}

// WorkbookExtractStats summarizes workbook IR extraction counts.
type WorkbookExtractStats struct {
	SheetCount   int  `json:"sheet_count"`
	TotalRows    int  `json:"total_rows"`
	TotalCells   int  `json:"total_cells"`
	FormulaCount int  `json:"formula_count"`
	MergeCount   int  `json:"merge_count"`
	Truncated    bool `json:"truncated,omitempty"`
}

// WorkbookIREnvelope is the fdb.docir/v2 envelope returned by office.extract_workbook_ir.
type WorkbookIREnvelope struct {
	Schema   string               `json:"schema"`
	Modality string               `json:"modality"`
	DocMeta  WorkbookDocMetaIR    `json:"doc_meta"`
	Workbook WorkbookPayloadIR    `json:"workbook"`
	Stats    WorkbookExtractStats `json:"stats"`
}

// ExtractWorkbookOptions controls optional extraction parameters.
type ExtractWorkbookOptions struct {
	Filename         string
	MaxRowsPerSheet  int
	EvaluateFormulas bool
}

// RenderXLSXReport generates or template-fills a standards-compliant OOXML .xlsx workbook
// backed by github.com/xuri/excelize/v2 (BSD-3-Clause).
// Supports template filling (preserving master styles/widths/headers), typed values, custom number
// formats, native formulas, merged cells, auto-filters, frozen headers, and multi-sheet layouts.
func RenderXLSXReport(req XLSXReportRequest) ([]byte, *XLSXRenderStats, error) {
	if len(req.Sheets) == 0 {
		return nil, nil, errors.New("at least one sheet is required")
	}
	if len(req.Sheets) > xlsxMaxSheets {
		return nil, nil, fmt.Errorf("too many sheets: %d exceeds limit %d", len(req.Sheets), xlsxMaxSheets)
	}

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
	}

	var (
		f            *excelize.File
		templateUsed bool
		err          error
	)

	if len(req.TemplateBytes) > 0 {
		if err := validateXLSXArchiveSafe(req.TemplateBytes, req.ZipLimits); err != nil {
			return nil, nil, err
		}
		f, err = excelize.OpenReader(bytes.NewReader(req.TemplateBytes))
		if err != nil {
			return nil, nil, fmt.Errorf("open xlsx template: %w", err)
		}
		templateUsed = true
	} else {
		f = excelize.NewFile()
	}
	defer func() { _ = f.Close() }()

	if err := applyWorkbookProps(f, req.Title, req.Creator, templateUsed); err != nil {
		return nil, nil, err
	}

	headerStyleID, err := f.NewStyle(&excelize.Style{
		Font: &excelize.Font{
			Bold:   true,
			Size:   11,
			Family: xlsxDefaultFont,
			Color:  "111827",
		},
		Fill: excelize.Fill{
			Type:    "pattern",
			Color:   []string{"EDF2F7"},
			Pattern: 1,
		},
		Border: []excelize.Border{
			{Type: "left", Color: "D1D5DB", Style: 1},
			{Type: "right", Color: "D1D5DB", Style: 1},
			{Type: "top", Color: "D1D5DB", Style: 1},
			{Type: "bottom", Color: "9CA3AF", Style: 1},
		},
		Alignment: &excelize.Alignment{
			Vertical: "center",
		},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("create xlsx header style: %w", err)
	}

	styleCache := make(map[string]int)
	usedNames := make(map[string]struct{}, len(req.Sheets))
	if templateUsed {
		for _, existing := range f.GetSheetList() {
			usedNames[strings.ToLower(existing)] = struct{}{}
		}
	}

	stats := &XLSXRenderStats{
		TemplateUsed: templateUsed,
	}

	for i, sh := range req.Sheets {
		sheetName, isNewSheet, err := resolveOrCreateSheet(f, sh.Name, i, templateUsed, usedNames)
		if err != nil {
			return nil, nil, err
		}

		// 1. Replace {{placeholders}} inside existing template cells while preserving cell styles.
		if templateUsed && !isNewSheet && len(sh.Placeholders) > 0 {
			replaced, err := replaceSheetPlaceholders(f, sheetName, sh.Placeholders, &stats.FormulasWritten)
			if err != nil {
				return nil, nil, err
			}
			stats.PlaceholdersReplaced += replaced
		}

		startRow := sh.StartRow
		if startRow <= 0 {
			startRow = 1
		}
		startCol := sh.StartCol
		if startCol <= 0 {
			startCol = 1
		}

		hasHeaders := len(sh.Headers) > 0
		maxCols := len(sh.Headers)
		for _, row := range sh.Rows {
			if len(row) > maxCols {
				maxCols = len(row)
			}
		}

		// Prepare column-format style map.
		colFormatStyles := make(map[int]int, len(sh.ColumnFormats))
		for colKey, numFmt := range sh.ColumnFormats {
			numFmt = strings.TrimSpace(numFmt)
			if numFmt == "" {
				continue
			}
			colNum, err := parseColKeyToNumber(colKey)
			if err != nil {
				return nil, nil, fmt.Errorf("sheet %q invalid column_formats key %q: %w", sheetName, colKey, err)
			}
			sid, err := getOrCreateCellStyle(f, styleCache, XLSXCellSpec{NumFmt: numFmt})
			if err != nil {
				return nil, nil, err
			}
			colFormatStyles[colNum] = sid
		}

		colWidths := make(map[int]float64)
		trackWidth := func(colNum int, display string) {
			w := estimateDisplayWidth(display) + 4
			if w < 10 {
				w = 10
			}
			if w > 52 {
				w = 52
			}
			if w > colWidths[colNum] {
				colWidths[colNum] = w
			}
		}

		rowNum := startRow
		if hasHeaders {
			if isNewSheet {
				_ = f.SetRowHeight(sheetName, rowNum, 24)
			}
			for cIdx, h := range sh.Headers {
				colNum := startCol + cIdx
				axis, err := excelize.CoordinatesToCellName(colNum, rowNum)
				if err != nil {
					return nil, nil, err
				}
				if err := f.SetCellStr(sheetName, axis, sanitizeXMLString(h)); err != nil {
					return nil, nil, fmt.Errorf("set header %s!%s: %w", sheetName, axis, err)
				}
				if isNewSheet {
					if err := f.SetCellStyle(sheetName, axis, axis, headerStyleID); err != nil {
						return nil, nil, err
					}
				}
				trackWidth(colNum, h)
			}
			rowNum++
		}

		for _, row := range sh.Rows {
			for cIdx, cellVal := range row {
				colNum := startCol + cIdx
				axis, err := excelize.CoordinatesToCellName(colNum, rowNum)
				if err != nil {
					return nil, nil, err
				}
				wroteFormula, err := writeExcelizeAnyCell(f, sheetName, axis, cellVal, styleCache)
				if err != nil {
					return nil, nil, fmt.Errorf("write cell %s!%s: %w", sheetName, axis, err)
				}
				if wroteFormula {
					stats.FormulasWritten++
				}
				if sid, ok := colFormatStyles[colNum]; ok {
					// Apply column number format only if cell didn't already carry an explicit cell-level format map.
					if !hasInlineCellFormat(cellVal) {
						if err := f.SetCellStyle(sheetName, axis, axis, sid); err != nil {
							return nil, nil, err
						}
					}
				}
				trackWidth(colNum, cellDisplaySample(cellVal))
			}
			rowNum++
		}
		stats.TotalRows += len(sh.Rows)

		// 2. Apply explicit cell specifications (arbitrary A1 refs, typed values, formulas, num_fmt, styles).
		for _, cellSpec := range sh.Cells {
			ref := strings.ToUpper(strings.TrimSpace(cellSpec.Ref))
			if ref == "" {
				return nil, nil, fmt.Errorf("sheet %q contains cell spec with empty ref", sheetName)
			}
			colNum, _, err := excelize.CellNameToCoordinates(ref)
			if err != nil {
				return nil, nil, fmt.Errorf("sheet %q invalid cell ref %q: %w", sheetName, ref, err)
			}
			wroteFormula, err := writeExcelizeCellSpec(f, sheetName, ref, cellSpec, styleCache)
			if err != nil {
				return nil, nil, fmt.Errorf("sheet %q cell %s: %w", sheetName, ref, err)
			}
			if wroteFormula {
				stats.FormulasWritten++
			}
			if cellSpec.Value != nil {
				trackWidth(colNum, cellDisplaySample(cellSpec.Value))
			}
		}

		// 3. Apply merged cell ranges.
		for _, mergeRef := range sh.Merges {
			startRef, endRef, err := splitA1MergeRange(mergeRef)
			if err != nil {
				return nil, nil, fmt.Errorf("sheet %q invalid merge %q: %w", sheetName, mergeRef, err)
			}
			if err := f.MergeCell(sheetName, startRef, endRef); err != nil {
				return nil, nil, fmt.Errorf("sheet %q merge %s: %w", sheetName, mergeRef, err)
			}
			stats.MergesApplied++
		}

		// 4. Column widths: auto-size on new sheets; honor explicit overrides everywhere without clobbering template widths.
		if isNewSheet {
			for colNum, width := range colWidths {
				colName, err := excelize.ColumnNumberToName(colNum)
				if err != nil {
					continue
				}
				_ = f.SetColWidth(sheetName, colName, colName, width)
			}
		}
		for colKey, width := range sh.ColumnWidths {
			if width <= 0 || width > 255 {
				continue
			}
			colNum, err := parseColKeyToNumber(colKey)
			if err != nil {
				return nil, nil, fmt.Errorf("sheet %q invalid column_widths key %q: %w", sheetName, colKey, err)
			}
			colName, err := excelize.ColumnNumberToName(colNum)
			if err != nil {
				return nil, nil, err
			}
			if err := f.SetColWidth(sheetName, colName, colName, width); err != nil {
				return nil, nil, err
			}
		}

		// 5. Frozen header pane.
		freezeTop := hasHeaders && isNewSheet
		if sh.FreezeHeader != nil {
			freezeTop = *sh.FreezeHeader
		}
		if freezeTop {
			freezeRow := startRow
			topLeft, _ := excelize.CoordinatesToCellName(startCol, freezeRow+1)
			if err := f.SetPanes(sheetName, &excelize.Panes{
				Freeze:      true,
				Split:       false,
				XSplit:      0,
				YSplit:      freezeRow,
				TopLeftCell: topLeft,
				ActivePane:  "bottomLeft",
			}); err != nil {
				return nil, nil, fmt.Errorf("set freeze pane on %q: %w", sheetName, err)
			}
		}

		// 6. Auto-filter.
		if sh.AutoFilter && hasHeaders && maxCols > 0 {
			endRow := rowNum - 1
			if endRow < startRow {
				endRow = startRow
			}
			startAxis, _ := excelize.CoordinatesToCellName(startCol, startRow)
			endAxis, _ := excelize.CoordinatesToCellName(startCol+maxCols-1, endRow)
			if err := f.AutoFilter(sheetName, fmt.Sprintf("%s:%s", startAxis, endAxis), nil); err != nil {
				return nil, nil, fmt.Errorf("set auto_filter on %q: %w", sheetName, err)
			}
		}
	}

	if !templateUsed {
		f.SetActiveSheet(0)
	}

	buf, err := f.WriteToBuffer()
	if err != nil {
		return nil, nil, fmt.Errorf("finalize xlsx workbook: %w", err)
	}

	finalSheets := f.GetSheetList()
	stats.SheetCount = len(finalSheets)
	stats.SheetNames = finalSheets
	return buf.Bytes(), stats, nil
}

// ExtractWorkbookIR parses an .xlsx workbook safely via SafeZipArchive + excelize/v2 and returns
// a structured fdb.docir/v2 Workbook envelope (sheets, freeze panes, merges, column hints, typed
// cells, formulas, cached values, and number formats).
func ExtractWorkbookIR(raw []byte, opts ExtractWorkbookOptions, limits ZipLimits) (*WorkbookIREnvelope, error) {
	if err := validateXLSXArchiveSafe(raw, limits); err != nil {
		return nil, err
	}

	f, err := excelize.OpenReader(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("open xlsx workbook: %w", err)
	}
	defer func() { _ = f.Close() }()

	maxRows := opts.MaxRowsPerSheet
	if maxRows <= 0 {
		maxRows = xlsxDefaultExtractMaxRows
	}
	if maxRows > xlsxMaxRows {
		maxRows = xlsxMaxRows
	}

	props, _ := f.GetDocProps()
	docMeta := WorkbookDocMetaIR{
		Origin: WorkbookOriginIR{
			RelPath:      strings.TrimSpace(opts.Filename),
			Filename:     strings.TrimSpace(opts.Filename),
			MimeType:     mimeXlsx,
			SHA256:       sha256Hex(raw),
			SourceSystem: "ooxml",
			Tier:         "tier0_builtin",
			Engine:       workbookExtractEngineLabel,
		},
	}
	if props != nil {
		docMeta.Title = props.Title
		docMeta.Creator = props.Creator
	}

	sheetNames := f.GetSheetList()
	sheetsIR := make([]WorkbookSheetIR, 0, len(sheetNames))
	var stats WorkbookExtractStats
	stats.SheetCount = len(sheetNames)

	for _, sheetName := range sheetNames {
		shIR := WorkbookSheetIR{
			Name:    sheetName,
			Merges:  []WorkbookMergeIR{},
			Columns: []WorkbookColumnIR{},
			Rows:    []WorkbookRowIR{},
		}

		// Freeze panes.
		if panes, err := f.GetPanes(sheetName); err == nil && panes.Freeze && (panes.YSplit > 0 || panes.XSplit > 0) {
			shIR.Freeze = &WorkbookFreezeIR{
				Row: panes.YSplit,
				Col: panes.XSplit,
			}
		}

		// Merged ranges.
		if merges, err := f.GetMergeCells(sheetName); err == nil {
			for _, m := range merges {
				startRef := m.GetStartAxis()
				endRef := m.GetEndAxis()
				c1, r1, ok1 := parseA1CellRef(startRef)
				c2, r2, ok2 := parseA1CellRef(endRef)
				if !ok1 || !ok2 {
					continue
				}
				shIR.Merges = append(shIR.Merges, WorkbookMergeIR{
					R1:  r1,
					C1:  c1,
					R2:  r2,
					C2:  c2,
					Ref: fmt.Sprintf("%s:%s", startRef, endRef),
				})
				stats.MergeCount++
			}
		}

		rawRows, err := f.GetRows(sheetName, excelize.Options{RawCellValue: true})
		if err != nil {
			return nil, fmt.Errorf("read rows from sheet %q: %w", sheetName, err)
		}

		colTypeCounts := make(map[int]map[string]int)
		maxColSeen := 0

		for rIdx, rowVals := range rawRows {
			if rIdx >= maxRows {
				stats.Truncated = true
				break
			}
			rowIR := WorkbookRowIR{
				Index: rIdx,
				Cells: make([]WorkbookCellIR, 0, len(rowVals)),
			}

			for cIdx, rawVal := range rowVals {
				if cIdx+1 > maxColSeen {
					maxColSeen = cIdx + 1
				}
				axis, err := excelize.CoordinatesToCellName(cIdx+1, rIdx+1)
				if err != nil {
					continue
				}
				formula, _ := f.GetCellFormula(sheetName, axis)
				if rawVal == "" && formula == "" {
					continue
				}

				cellIR := WorkbookCellIR{
					Col: cIdx,
					Ref: axis,
				}

				// Resolve number format string if styled.
				if styleID, err := f.GetCellStyle(sheetName, axis); err == nil && styleID > 0 {
					cellIR.NumFmt = resolveExcelizeNumFmt(f, styleID)
				}

				cellType, _ := f.GetCellType(sheetName, axis)
				if formula != "" {
					cellIR.Type = "formula"
					cellIR.Formula = formula
					stats.FormulaCount++

					cachedStr := rawVal
					if cachedStr == "" && opts.EvaluateFormulas {
						if calcVal, calcErr := f.CalcCellValue(sheetName, axis, excelize.Options{RawCellValue: true}); calcErr == nil {
							cachedStr = calcVal
						}
					}
					if cachedStr != "" {
						cellIR.CachedValue = parseExtractedScalar(cachedStr, cellType)
					}
				} else {
					t, typedVal := classifyExtractedCell(rawVal, cellType)
					cellIR.Type = t
					cellIR.Value = typedVal
					if colTypeCounts[cIdx] == nil {
						colTypeCounts[cIdx] = make(map[string]int)
					}
					colTypeCounts[cIdx][t]++
				}

				rowIR.Cells = append(rowIR.Cells, cellIR)
				stats.TotalCells++
			}

			if len(rowIR.Cells) > 0 {
				shIR.Rows = append(shIR.Rows, rowIR)
				stats.TotalRows++
			}
		}

		for cIdx := 0; cIdx < maxColSeen; cIdx++ {
			colName, err := excelize.ColumnNumberToName(cIdx + 1)
			if err != nil {
				continue
			}
			width, _ := f.GetColWidth(sheetName, colName)
			shIR.Columns = append(shIR.Columns, WorkbookColumnIR{
				Index:    cIdx,
				Width:    math.Round(width*100) / 100,
				TypeHint: inferColumnTypeHint(colTypeCounts[cIdx]),
			})
		}

		sheetsIR = append(sheetsIR, shIR)
	}

	return &WorkbookIREnvelope{
		Schema:   docIRSchemaV2,
		Modality: "workbook",
		DocMeta:  docMeta,
		Workbook: WorkbookPayloadIR{
			Sheets: sheetsIR,
		},
		Stats: stats,
	}, nil
}

func validateXLSXArchiveSafe(raw []byte, limits ZipLimits) error {
	arch, err := OpenSafeZip(raw, limits)
	if err != nil {
		return err
	}
	if _, ok := arch.Files["xl/workbook.xml"]; !ok {
		return errors.New("invalid .xlsx archive: missing xl/workbook.xml")
	}
	for _, name := range arch.Order {
		lower := strings.ToLower(name)
		if strings.HasSuffix(lower, ".xml") || strings.HasSuffix(lower, ".rels") {
			if err := ValidateXMLWellFormed(arch.Files[name]); err != nil {
				return fmt.Errorf("invalid xml in %s: %w", name, err)
			}
		}
	}
	return nil
}

func applyWorkbookProps(f *excelize.File, title, creator string, templateUsed bool) error {
	title = strings.TrimSpace(title)
	creator = strings.TrimSpace(creator)
	if !templateUsed {
		if creator == "" {
			creator = "FDBase Office Tools"
		}
		if err := f.SetDocProps(&excelize.DocProperties{
			Title:   sanitizeXMLString(title),
			Creator: sanitizeXMLString(creator),
		}); err != nil {
			return fmt.Errorf("set xlsx doc props: %w", err)
		}
		if err := f.SetAppProps(&excelize.AppProperties{
			Application: "FDBase Office Tools",
		}); err != nil {
			return fmt.Errorf("set xlsx app props: %w", err)
		}
		return nil
	}
	if title != "" || creator != "" {
		existing, _ := f.GetDocProps()
		if existing == nil {
			existing = &excelize.DocProperties{}
		}
		if title != "" {
			existing.Title = sanitizeXMLString(title)
		}
		if creator != "" {
			existing.Creator = sanitizeXMLString(creator)
		}
		if err := f.SetDocProps(existing); err != nil {
			return fmt.Errorf("update xlsx doc props: %w", err)
		}
	}
	return nil
}

func resolveOrCreateSheet(f *excelize.File, rawName string, idx int, templateUsed bool, usedNames map[string]struct{}) (string, bool, error) {
	if templateUsed {
		trimmed := strings.TrimSpace(rawName)
		if trimmed != "" {
			if sIdx, err := f.GetSheetIndex(trimmed); err == nil && sIdx >= 0 {
				return trimmed, false, nil
			}
		} else if idx == 0 {
			sheets := f.GetSheetList()
			if len(sheets) > 0 {
				return sheets[0], false, nil
			}
		}
		newName := uniqueExcelSheetName(rawName, idx+1, usedNames)
		if _, err := f.NewSheet(newName); err != nil {
			return "", false, fmt.Errorf("create sheet %q: %w", newName, err)
		}
		return newName, true, nil
	}

	sheetName := uniqueExcelSheetName(rawName, idx+1, usedNames)
	if idx == 0 {
		defaultName := f.GetSheetName(0)
		if defaultName != sheetName {
			if err := f.SetSheetName(defaultName, sheetName); err != nil {
				return "", false, fmt.Errorf("rename default sheet to %q: %w", sheetName, err)
			}
		}
		return sheetName, true, nil
	}
	if _, err := f.NewSheet(sheetName); err != nil {
		return "", false, fmt.Errorf("create sheet %q: %w", sheetName, err)
	}
	return sheetName, true, nil
}

func replaceSheetPlaceholders(f *excelize.File, sheetName string, placeholders map[string]any, formulasWritten *int) (int, error) {
	rows, err := f.GetRows(sheetName, excelize.Options{RawCellValue: true})
	if err != nil {
		return 0, fmt.Errorf("scan template sheet %q: %w", sheetName, err)
	}
	replaced := 0
	for rIdx, row := range rows {
		for cIdx, val := range row {
			if !strings.Contains(val, "{{") {
				continue
			}
			axis, err := excelize.CoordinatesToCellName(cIdx+1, rIdx+1)
			if err != nil {
				continue
			}
			trimmed := strings.TrimSpace(val)
			matches := reTemplateToken.FindAllStringSubmatch(trimmed, -1)
			if len(matches) == 0 {
				continue
			}

			// Exact single-token cell: write strongly typed value while preserving existing style!
			if len(matches) == 1 && matches[0][0] == trimmed && matches[0][1] == "" {
				key := matches[0][2]
				if repl, ok := placeholders[key]; ok {
					wroteFormula, err := writeExcelizeAnyCell(f, sheetName, axis, repl, nil)
					if err != nil {
						return replaced, err
					}
					if wroteFormula {
						*formulasWritten++
					}
					replaced++
				}
				continue
			}

			// Mixed text interpolation inside cell.
			updated := val
			cellChanged := false
			for _, m := range matches {
				if m[1] != "" {
					continue
				}
				if repl, ok := placeholders[m[2]]; ok {
					updated = strings.ReplaceAll(updated, m[0], anyToString(repl))
					cellChanged = true
					replaced++
				}
			}
			if cellChanged {
				if err := f.SetCellStr(sheetName, axis, sanitizeXMLString(updated)); err != nil {
					return replaced, err
				}
			}
		}
	}
	return replaced, nil
}

func hasInlineCellFormat(val any) bool {
	m, ok := val.(map[string]any)
	if !ok {
		return false
	}
	nf, _ := m["num_fmt"].(string)
	return strings.TrimSpace(nf) != ""
}

func writeExcelizeAnyCell(f *excelize.File, sheetName, axis string, val any, styleCache map[string]int) (bool, error) {
	if val == nil {
		return false, nil
	}
	switch v := val.(type) {
	case bool:
		return false, f.SetCellBool(sheetName, axis, v)
	case int:
		return false, f.SetCellInt(sheetName, axis, int64(v))
	case int64:
		return false, f.SetCellInt(sheetName, axis, v)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false, f.SetCellStr(sheetName, axis, strconv.FormatFloat(v, 'f', -1, 64))
		}
		return false, f.SetCellValue(sheetName, axis, v)
	case json.Number:
		s := strings.TrimSpace(v.String())
		if iVal, err := strconv.ParseInt(s, 10, 64); err == nil {
			return false, f.SetCellInt(sheetName, axis, iVal)
		}
		if fVal, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(fVal) && !math.IsInf(fVal, 0) {
			return false, f.SetCellValue(sheetName, axis, fVal)
		}
		return false, f.SetCellStr(sheetName, axis, sanitizeXMLString(s))
	case string:
		if len(v) > 1 && v[0] == '=' {
			formula := strings.TrimSpace(v[1:])
			if formula != "" {
				return true, f.SetCellFormula(sheetName, axis, sanitizeXMLString(formula))
			}
		}
		return false, f.SetCellStr(sheetName, axis, sanitizeXMLString(v))
	case map[string]any:
		spec := parseCellMapSpec(axis, v)
		return writeExcelizeCellSpec(f, sheetName, axis, spec, styleCache)
	default:
		return false, f.SetCellStr(sheetName, axis, sanitizeXMLString(fmt.Sprint(v)))
	}
}

func parseCellMapSpec(ref string, m map[string]any) XLSXCellSpec {
	spec := XLSXCellSpec{
		Ref:   ref,
		Value: m["value"],
	}
	if s, ok := m["type"].(string); ok {
		spec.Type = s
	}
	if s, ok := m["formula"].(string); ok {
		spec.Formula = s
	}
	if s, ok := m["num_fmt"].(string); ok {
		spec.NumFmt = s
	}
	if b, ok := m["bold"].(bool); ok {
		spec.Bold = b
	}
	if s, ok := m["fill_color"].(string); ok {
		spec.FillColor = s
	}
	if s, ok := m["font_color"].(string); ok {
		spec.FontColor = s
	}
	if s, ok := m["align"].(string); ok {
		spec.Align = s
	}
	return spec
}

func writeExcelizeCellSpec(f *excelize.File, sheetName, axis string, spec XLSXCellSpec, styleCache map[string]int) (bool, error) {
	wroteFormula := false
	cellType := strings.ToLower(strings.TrimSpace(spec.Type))

	if formula := strings.TrimSpace(spec.Formula); formula != "" || cellType == "formula" {
		if formula == "" {
			formula = strings.TrimSpace(anyToString(spec.Value))
		}
		formula = strings.TrimPrefix(formula, "=")
		formula = strings.TrimSpace(formula)
		if formula != "" {
			if err := f.SetCellFormula(sheetName, axis, sanitizeXMLString(formula)); err != nil {
				return false, err
			}
			wroteFormula = true
		}
	} else {
		switch cellType {
		case "string":
			if err := f.SetCellStr(sheetName, axis, sanitizeXMLString(anyToString(spec.Value))); err != nil {
				return false, err
			}
		case "number":
			num, err := coerceFloat64(spec.Value)
			if err != nil {
				return false, fmt.Errorf("invalid number value: %w", err)
			}
			if err := f.SetCellValue(sheetName, axis, num); err != nil {
				return false, err
			}
		case "boolean":
			bVal := coerceBool(spec.Value)
			if err := f.SetCellBool(sheetName, axis, bVal); err != nil {
				return false, err
			}
		default:
			var err error
			wroteFormula, err = writeExcelizeAnyCell(f, sheetName, axis, spec.Value, styleCache)
			if err != nil {
				return false, err
			}
		}
	}

	if hasCustomCellStyle(spec) {
		sid, err := getOrCreateCellStyle(f, styleCache, spec)
		if err != nil {
			return wroteFormula, err
		}
		if err := f.SetCellStyle(sheetName, axis, axis, sid); err != nil {
			return wroteFormula, err
		}
	}
	return wroteFormula, nil
}

func hasCustomCellStyle(spec XLSXCellSpec) bool {
	return strings.TrimSpace(spec.NumFmt) != "" ||
		spec.Bold ||
		strings.TrimSpace(spec.FillColor) != "" ||
		strings.TrimSpace(spec.FontColor) != "" ||
		strings.TrimSpace(spec.Align) != ""
}

func getOrCreateCellStyle(f *excelize.File, cache map[string]int, spec XLSXCellSpec) (int, error) {
	numFmt := strings.TrimSpace(spec.NumFmt)
	fillHex := ""
	if strings.TrimSpace(spec.FillColor) != "" {
		fillHex = sanitizeHexColor(spec.FillColor, "")
	}
	fontHex := ""
	if strings.TrimSpace(spec.FontColor) != "" {
		fontHex = sanitizeHexColor(spec.FontColor, "")
	}
	align := strings.ToLower(strings.TrimSpace(spec.Align))
	if align != "left" && align != "center" && align != "right" {
		align = ""
	}

	cacheKey := fmt.Sprintf("nf=%s|b=%t|bg=%s|fg=%s|al=%s", numFmt, spec.Bold, fillHex, fontHex, align)
	if cache != nil {
		if id, ok := cache[cacheKey]; ok {
			return id, nil
		}
	}

	st := &excelize.Style{}
	if numFmt != "" {
		nf := numFmt
		st.CustomNumFmt = &nf
	}
	if spec.Bold || fontHex != "" {
		st.Font = &excelize.Font{
			Bold:   spec.Bold,
			Family: xlsxDefaultFont,
			Size:   11,
		}
		if fontHex != "" {
			st.Font.Color = fontHex
		}
	}
	if fillHex != "" {
		st.Fill = excelize.Fill{
			Type:    "pattern",
			Color:   []string{fillHex},
			Pattern: 1,
		}
	}
	if align != "" {
		st.Alignment = &excelize.Alignment{
			Horizontal: align,
			Vertical:   "center",
		}
	}
	id, err := f.NewStyle(st)
	if err != nil {
		return 0, fmt.Errorf("create xlsx cell style: %w", err)
	}
	if cache != nil {
		cache[cacheKey] = id
	}
	return id, nil
}

func parseColKeyToNumber(key string) (int, error) {
	k := strings.TrimSpace(key)
	if k == "" {
		return 0, errors.New("empty column key")
	}
	if n, err := strconv.Atoi(k); err == nil {
		if n < 1 || n > xlsxMaxCols {
			return 0, fmt.Errorf("column index %d out of range 1..%d", n, xlsxMaxCols)
		}
		return n, nil
	}
	n, err := excelize.ColumnNameToNumber(strings.ToUpper(k))
	if err != nil || n < 1 || n > xlsxMaxCols {
		return 0, fmt.Errorf("invalid column name %q", key)
	}
	return n, nil
}

func splitA1MergeRange(raw string) (string, string, error) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 2 {
		return "", "", errors.New("merge range must be in A1:B2 format")
	}
	startRef := strings.ToUpper(strings.TrimSpace(parts[0]))
	endRef := strings.ToUpper(strings.TrimSpace(parts[1]))
	if _, _, err := excelize.CellNameToCoordinates(startRef); err != nil {
		return "", "", err
	}
	if _, _, err := excelize.CellNameToCoordinates(endRef); err != nil {
		return "", "", err
	}
	return startRef, endRef, nil
}

func coerceFloat64(val any) (float64, error) {
	switch v := val.(type) {
	case int:
		return float64(v), nil
	case int64:
		return float64(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, errors.New("non-finite float")
		}
		return v, nil
	case json.Number:
		return strconv.ParseFloat(strings.TrimSpace(v.String()), 64)
	case string:
		return strconv.ParseFloat(strings.TrimSpace(v), 64)
	default:
		return 0, fmt.Errorf("cannot convert %T to number", val)
	}
}

func coerceBool(val any) bool {
	switch v := val.(type) {
	case bool:
		return v
	case int:
		return v != 0
	case int64:
		return v != 0
	case float64:
		return v != 0
	case json.Number:
		s := strings.TrimSpace(v.String())
		return s != "" && s != "0" && s != "0.0"
	case string:
		s := strings.ToLower(strings.TrimSpace(v))
		return s != "" && s != "false" && s != "0" && s != "no" && s != "off"
	default:
		return false
	}
}

func resolveExcelizeNumFmt(f *excelize.File, styleID int) string {
	st, err := f.GetStyle(styleID)
	if err != nil || st == nil {
		return ""
	}
	if st.CustomNumFmt != nil && strings.TrimSpace(*st.CustomNumFmt) != "" {
		return *st.CustomNumFmt
	}
	switch st.NumFmt {
	case 0:
		return ""
	case 1:
		return "0"
	case 2:
		return "0.00"
	case 3:
		return "#,##0"
	case 4:
		return "#,##0.00"
	case 9:
		return "0%"
	case 10:
		return "0.00%"
	case 14:
		return "mm-dd-yy"
	case 22:
		return "m/d/yy h:mm"
	case 44:
		return "$#,##0.00"
	default:
		return fmt.Sprintf("builtin:%d", st.NumFmt)
	}
}

func parseExtractedScalar(raw string, ct excelize.CellType) any {
	if ct == excelize.CellTypeBool {
		return raw == "1" || strings.EqualFold(raw, "true")
	}
	if ct == excelize.CellTypeNumber || ct == excelize.CellTypeUnset || ct == excelize.CellTypeFormula {
		if iVal, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return iVal
		}
		if fVal, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(fVal) && !math.IsInf(fVal, 0) {
			return fVal
		}
	}
	return raw
}

func classifyExtractedCell(raw string, ct excelize.CellType) (string, any) {
	switch ct {
	case excelize.CellTypeBool:
		return "boolean", raw == "1" || strings.EqualFold(raw, "true")
	case excelize.CellTypeNumber:
		if iVal, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return "number", iVal
		}
		if fVal, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(fVal) && !math.IsInf(fVal, 0) {
			return "number", fVal
		}
		return "string", raw
	case excelize.CellTypeUnset:
		if iVal, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return "number", iVal
		}
		if fVal, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(fVal) && !math.IsInf(fVal, 0) {
			return "number", fVal
		}
		return "string", raw
	default:
		return "string", raw
	}
}

func inferColumnTypeHint(counts map[string]int) string {
	if len(counts) == 0 {
		return "empty"
	}
	bestType := "string"
	bestCount := -1
	distinct := 0
	for k, c := range counts {
		if c > 0 {
			distinct++
			if c > bestCount {
				bestCount = c
				bestType = k
			}
		}
	}
	if distinct > 1 && bestCount < sumMapValues(counts)*3/4 {
		return "mixed"
	}
	return bestType
}

func sumMapValues(m map[string]int) int {
	total := 0
	for _, v := range m {
		total += v
	}
	return total
}

func sanitizeXMLString(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && size == 1 {
			s = s[1:]
			continue
		}
		s = s[size:]
		if isValidXML10Rune(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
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
	case map[string]any:
		if s, ok := v["formula"].(string); ok && strings.TrimSpace(s) != "" {
			return "123456.78"
		}
		return cellDisplaySample(v["value"])
	default:
		return fmt.Sprint(v)
	}
}
