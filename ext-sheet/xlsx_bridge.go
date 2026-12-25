package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xuri/excelize/v2"
)

const (
	mimeXLSX                 = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	defaultMaxZipBytes       = int64(20 << 20)
	defaultMaxUnzippedBytes  = int64(50 << 20)
	defaultMaxZipEntryBytes  = int64(10 << 20)
	defaultMaxZipEntries     = 1000
	defaultMaxZipRatio       = 100.0
	defaultMinRatioCheckSize = int64(4096)
)

// FidelityFinding reports a degraded, unsupported, or materialized feature during .xlsx conversion.
type FidelityFinding struct {
	Code     string `json:"code"`               // e.g. conditional_formatting | pivot_table | vba_macro | chart | data_validation | live_table_ref_materialized
	Severity string `json:"severity"`           // "info" | "warning"
	Sheet    string `json:"sheet,omitempty"`
	Message  string `json:"message"`
	Count    int    `json:"count,omitempty"`
}

// FidelityReport summarizes conversion fidelity between .xlsx and Univer IWorkbookData.
type FidelityReport struct {
	Direction     string            `json:"direction"` // "import_xlsx" | "export_xlsx"
	Lossless      bool              `json:"lossless"`
	FidelityScore int               `json:"fidelity_score"` // 0..100
	Findings      []FidelityFinding `json:"findings"`
	Summary       string            `json:"summary"`
}

// ImportXLSXOptions controls .xlsx -> Univer IWorkbookData conversion.
type ImportXLSXOptions struct {
	Filename         string
	SpaceSlug        string
	RelPath          string
	MaxRowsPerSheet  int
	MaxColsPerSheet  int
	EvaluateFormulas bool
}

// ExportXLSXOptions controls Univer IWorkbookData -> .xlsx conversion.
type ExportXLSXOptions struct {
	Creator                 string
	MaterializeLiveTableRef bool // when true (default in tool/HTTP), writes cached value for =FDB_TABLE() so Excel never errors #NAME?
}

// ExportXLSXStats summarizes exported OOXML .xlsx statistics.
type ExportXLSXStats struct {
	SheetCount      int      `json:"sheet_count"`
	SheetNames      []string `json:"sheet_names"`
	TotalCells      int      `json:"total_cells"`
	FormulasWritten int      `json:"formulas_written"`
	MergesApplied   int      `json:"merges_applied"`
	SizeBytes       int      `json:"size_bytes"`
}

type safeZipArchive struct {
	order []string
	files map[string][]byte
}

func validateAndReadSafeXLSX(raw []byte) (*safeZipArchive, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty .xlsx payload")
	}
	if int64(len(raw)) > defaultMaxZipBytes {
		return nil, fmt.Errorf("xlsx archive size %d exceeds max %d bytes", len(raw), defaultMaxZipBytes)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("invalid zip archive: %w", err)
	}
	if len(zr.File) == 0 || len(zr.File) > defaultMaxZipEntries {
		return nil, fmt.Errorf("xlsx zip entry count %d out of allowed bounds", len(zr.File))
	}

	arch := &safeZipArchive{
		order: make([]string, 0, len(zr.File)),
		files: make(map[string][]byte, len(zr.File)),
	}
	var totalUncompressed int64
	for _, f := range zr.File {
		name := strings.ReplaceAll(f.Name, "\\", "/")
		if strings.HasPrefix(name, "/") || strings.Contains(name, "..") || strings.ContainsRune(name, '\x00') {
			return nil, fmt.Errorf("unsafe zip entry path %q", f.Name)
		}
		clean := path.Clean(name)
		if clean == "." || strings.HasPrefix(clean, "..") {
			return nil, fmt.Errorf("unsafe zip entry path %q", f.Name)
		}
		if _, dup := arch.files[clean]; dup {
			return nil, fmt.Errorf("duplicate zip entry %q", clean)
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if f.UncompressedSize64 > uint64(defaultMaxZipEntryBytes) {
			return nil, fmt.Errorf("zip entry %q exceeds max entry size", clean)
		}
		rem := defaultMaxUnzippedBytes - totalUncompressed
		if rem <= 0 {
			return nil, errors.New("xlsx archive exceeds max total uncompressed size")
		}
		capBytes := defaultMaxZipEntryBytes
		if rem < capBytes {
			capBytes = rem
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("open zip entry %q: %w", clean, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, capBytes+1))
		_ = rc.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read zip entry %q: %w", clean, readErr)
		}
		if int64(len(data)) > capBytes {
			return nil, fmt.Errorf("zip entry %q exceeded uncompressed limit", clean)
		}
		if int64(len(data)) >= defaultMinRatioCheckSize && f.CompressedSize64 > 0 {
			ratio := float64(len(data)) / float64(f.CompressedSize64)
			if ratio > defaultMaxZipRatio {
				return nil, fmt.Errorf("zip entry %q suspicious compression ratio %.1f", clean, ratio)
			}
		}
		totalUncompressed += int64(len(data))
		arch.order = append(arch.order, clean)
		arch.files[clean] = data
	}

	if _, ok := arch.files["xl/workbook.xml"]; !ok {
		return nil, errors.New("invalid .xlsx archive: missing xl/workbook.xml")
	}
	for _, name := range arch.order {
		lower := strings.ToLower(name)
		if strings.HasSuffix(lower, ".xml") || strings.HasSuffix(lower, ".rels") {
			if err := validateXMLSafe(arch.files[name]); err != nil {
				return nil, fmt.Errorf("unsafe XML in %s: %w", name, err)
			}
		}
	}
	return arch, nil
}

func validateXMLSafe(raw []byte) error {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	dec.Strict = true
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if dir, ok := tok.(xml.Directive); ok {
			upper := strings.ToUpper(string(dir))
			if strings.Contains(upper, "DOCTYPE") || strings.Contains(upper, "ENTITY") {
				return errors.New("forbidden XML DTD/ENTITY directive")
			}
		}
	}
}

// ImportXLSX converts an OOXML .xlsx file into a Univer Core IWorkbookData (.fdbsheet.json)
// plus a structured FidelityReport flagging any degraded OOXML features.
func ImportXLSX(raw []byte, opts ImportXLSXOptions) (*WorkbookData, *FidelityReport, error) {
	arch, err := validateAndReadSafeXLSX(raw)
	if err != nil {
		return nil, nil, err
	}

	f, err := excelize.OpenReader(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, fmt.Errorf("open xlsx: %w", err)
	}
	defer func() { _ = f.Close() }()

	maxRows := opts.MaxRowsPerSheet
	if maxRows <= 0 || maxRows > MaxSheetRows {
		maxRows = 10000
	}
	maxCols := opts.MaxColsPerSheet
	if maxCols <= 0 || maxCols > MaxSheetCols {
		maxCols = MaxSheetCols
	}

	// Detect 1904 date system from workbook properties.
	date1904 := false
	if wbProps, err := f.GetWorkbookProps(); err == nil && wbProps.Date1904 != nil && *wbProps.Date1904 {
		date1904 = true
	}

	title := ""
	creator := ""
	if docProps, err := f.GetDocProps(); err == nil && docProps != nil {
		title = strings.TrimSpace(docProps.Title)
		creator = strings.TrimSpace(docProps.Creator)
	}
	if title == "" {
		base := strings.TrimSpace(opts.Filename)
		if base != "" {
			title = strings.TrimSuffix(path.Base(base), path.Ext(base))
		}
	}
	if title == "" {
		title = "Imported Workbook"
	}

	report := inspectOOXMLFidelity(arch)
	wb := &WorkbookData{
		ID:         fmt.Sprintf("wb_%s", sanitizeFilenameBase(title, "imported")),
		Name:       title,
		AppVersion: UniverAppVersion,
		Locale:     "zh-CN",
		Styles:     map[string]*StyleData{},
		SheetOrder: []string{},
		Sheets:     map[string]*WorksheetData{},
		Meta: &WorkbookMeta{
			SpaceSlug: opts.SpaceSlug,
			RelPath:   opts.RelPath,
			Creator:   creator,
			UpdatedAt: time.Now().UTC().Format(time.RFC3339),
			Date1904:  date1904,
		},
	}

	styleDedup := map[string]string{}
	styleSeq := 0
	internStyle := func(st *StyleData) string {
		if st == nil || isEmptyStyleData(st) {
			return ""
		}
		keyBytes, _ := json.Marshal(st)
		key := string(keyBytes)
		if id, ok := styleDedup[key]; ok {
			return id
		}
		styleSeq++
		id := fmt.Sprintf("s_%d", styleSeq)
		styleDedup[key] = id
		wb.Styles[id] = st
		return id
	}

	sheetNames := f.GetSheetList()
	if len(sheetNames) > MaxSheetCount {
		sheetNames = sheetNames[:MaxSheetCount]
		report.Findings = append(report.Findings, FidelityFinding{
			Code:     "sheet_limit_truncated",
			Severity: "warning",
			Message:  fmt.Sprintf("Workbook truncated to maximum %d sheets.", MaxSheetCount),
		})
	}

	for sIdx, sheetName := range sheetNames {
		sheetID := fmt.Sprintf("sheet_%d", sIdx+1)
		sh := newEmptyWorksheet(sheetID, sheetName)
		sh.ColumnData = map[string]*ColumnData{}
		sh.RowData = map[string]*RowData{}

		if vis, err := f.GetSheetVisible(sheetName); err == nil && !vis {
			sh.Hidden = 1
		}

		// Freeze panes.
		if panes, err := f.GetPanes(sheetName); err == nil && panes.Freeze && (panes.YSplit > 0 || panes.XSplit > 0) {
			sh.Freeze = &FreezeData{
				XSplit:      panes.XSplit,
				YSplit:      panes.YSplit,
				StartRow:    panes.YSplit,
				StartColumn: panes.XSplit,
			}
		}

		// Merged cells.
		if merges, err := f.GetMergeCells(sheetName); err == nil {
			for _, m := range merges {
				r1, c1, err1 := ParseA1Ref(m.GetStartAxis())
				r2, c2, err2 := ParseA1Ref(m.GetEndAxis())
				if err1 != nil || err2 != nil {
					continue
				}
				sh.MergeData = append(sh.MergeData, MergeRange{
					StartRow:    r1,
					StartColumn: c1,
					EndRow:      r2,
					EndColumn:   c2,
				})
			}
		}

		// Read rows & cells.
		rawRows, err := f.GetRows(sheetName, excelize.Options{RawCellValue: true})
		if err != nil {
			return nil, nil, fmt.Errorf("read rows from %q: %w", sheetName, err)
		}

		maxColSeen := 0
		for rIdx, rowVals := range rawRows {
			if rIdx >= maxRows {
				report.Findings = append(report.Findings, FidelityFinding{
					Code:     "rows_truncated",
					Severity: "warning",
					Sheet:    sheetName,
					Message:  fmt.Sprintf("Sheet %q truncated at %d rows.", sheetName, maxRows),
				})
				break
			}
			if rh, err := f.GetRowHeight(sheetName, rIdx+1); err == nil && rh > 0 && math.Abs(rh-15.0) > 0.5 {
				sh.RowData[strconv.Itoa(rIdx)] = &RowData{H: math.Round(excelPtToPx(rh)*10) / 10}
			}

			for cIdx, rawVal := range rowVals {
				if cIdx >= maxCols {
					break
				}
				if cIdx+1 > maxColSeen {
					maxColSeen = cIdx + 1
				}
				axis, err := excelize.CoordinatesToCellName(cIdx+1, rIdx+1)
				if err != nil {
					continue
				}
				formula, _ := f.GetCellFormula(sheetName, axis)
				styleID, _ := f.GetCellStyle(sheetName, axis)
				var uStyle *StyleData
				if styleID > 0 {
					uStyle = convertExcelizeStyle(f, styleID)
				}
				sKey := internStyle(uStyle)

				if rawVal == "" && formula == "" && sKey == "" {
					continue
				}

				cell := &CellData{}
				if sKey != "" {
					cell.S = sKey
				}

				cellType, _ := f.GetCellType(sheetName, axis)
				numFmt := ""
				if uStyle != nil && uStyle.N != nil {
					numFmt = uStyle.N.Pattern
				}

				if formula != "" {
					cell.F = "=" + strings.TrimPrefix(strings.TrimSpace(formula), "=")
					cachedStr := rawVal
					if cachedStr == "" && opts.EvaluateFormulas {
						if calc, cErr := f.CalcCellValue(sheetName, axis, excelize.Options{RawCellValue: true}); cErr == nil {
							cachedStr = calc
						}
					}
					if cachedStr != "" {
						assignTypedCellValue(cell, cachedStr, cellType, numFmt, date1904)
					}
				} else if rawVal != "" {
					assignTypedCellValue(cell, rawVal, cellType, numFmt, date1904)
				}

				sh.SetCell(rIdx, cIdx, cell)
			}
		}

		// Column widths.
		for cIdx := 0; cIdx < maxColSeen; cIdx++ {
			colName, err := excelize.ColumnNumberToName(cIdx + 1)
			if err != nil {
				continue
			}
			if cw, err := f.GetColWidth(sheetName, colName); err == nil && cw > 0 && math.Abs(cw-9.140625) > 0.25 {
				sh.ColumnData[strconv.Itoa(cIdx)] = &ColumnData{W: math.Round(excelColWidthToPx(cw)*10) / 10}
			}
		}

		if len(sh.ColumnData) == 0 {
			sh.ColumnData = nil
		}
		if len(sh.RowData) == 0 {
			sh.RowData = nil
		}

		wb.SheetOrder = append(wb.SheetOrder, sheetID)
		wb.Sheets[sheetID] = sh
	}

	finalizeFidelityReport(report)
	wb.Normalize()
	return wb, report, nil
}

// ExportXLSX converts a Univer Core IWorkbookData (.fdbsheet.json) into a standards-compliant
// OOXML .xlsx byte slice via excelize/v2, returning stats and a FidelityReport.
func ExportXLSX(wb *WorkbookData, opts ExportXLSXOptions) ([]byte, *ExportXLSXStats, *FidelityReport, error) {
	if wb == nil {
		return nil, nil, nil, errors.New("workbook is nil")
	}
	cp, err := wb.Clone()
	if err != nil {
		return nil, nil, nil, err
	}
	cp.Normalize()
	if err := cp.Validate(); err != nil {
		return nil, nil, nil, err
	}

	f := excelize.NewFile()
	defer func() { _ = f.Close() }()

	creator := strings.TrimSpace(opts.Creator)
	if creator == "" && cp.Meta != nil {
		creator = strings.TrimSpace(cp.Meta.Creator)
	}
	if creator == "" {
		creator = "FDBase ext-sheet"
	}
	_ = f.SetDocProps(&excelize.DocProperties{
		Title:   sanitizeXMLText(cp.Name),
		Creator: sanitizeXMLText(creator),
	})
	_ = f.SetAppProps(&excelize.AppProperties{
		Application: "FDBase ext-sheet",
	})

	date1904 := cp.Meta != nil && cp.Meta.Date1904
	if date1904 {
		b := true
		_ = f.SetWorkbookProps(&excelize.WorkbookPropsOptions{Date1904: &b})
	}

	report := &FidelityReport{
		Direction:     "export_xlsx",
		Lossless:      true,
		FidelityScore: 100,
		Findings:      []FidelityFinding{},
	}
	stats := &ExportXLSXStats{}

	excelStyleCache := map[string]int{}
	usedSheetNames := map[string]struct{}{}
	liveRefsMaterialized := 0

	for sIdx, sh := range cp.OrderedSheets() {
		sheetName := uniqueSafeExcelSheetName(sh.Name, sIdx+1, usedSheetNames)
		if sIdx == 0 {
			defName := f.GetSheetName(0)
			if defName != sheetName {
				if err := f.SetSheetName(defName, sheetName); err != nil {
					return nil, nil, nil, fmt.Errorf("rename default sheet: %w", err)
				}
			}
		} else {
			if _, err := f.NewSheet(sheetName); err != nil {
				return nil, nil, nil, fmt.Errorf("create sheet %q: %w", sheetName, err)
			}
		}
		if sh.Hidden == 1 && len(cp.SheetOrder) > 1 {
			_ = f.SetSheetVisible(sheetName, false)
		}

		// Column widths.
		for cKey, cd := range sh.ColumnData {
			if cd == nil || cd.W <= 0 {
				continue
			}
			cIdx, err := strconv.Atoi(cKey)
			if err != nil || cIdx < 0 || cIdx >= MaxSheetCols {
				continue
			}
			colName, err := excelize.ColumnNumberToName(cIdx + 1)
			if err != nil {
				continue
			}
			w := pxToExcelColWidth(cd.W)
			if w > 0 && w <= 255 {
				_ = f.SetColWidth(sheetName, colName, colName, w)
			}
		}

		// Row heights.
		for rKey, rd := range sh.RowData {
			if rd == nil || rd.H <= 0 {
				continue
			}
			rIdx, err := strconv.Atoi(rKey)
			if err != nil || rIdx < 0 || rIdx >= MaxSheetRows {
				continue
			}
			pt := pxToExcelPt(rd.H)
			if pt > 0 && pt <= 409 {
				_ = f.SetRowHeight(sheetName, rIdx+1, pt)
			}
		}

		// Write cells & styles.
		for rKey, rowMap := range sh.CellData {
			rIdx, err := strconv.Atoi(rKey)
			if err != nil || rIdx < 0 {
				continue
			}
			for cKey, cell := range rowMap {
				if cell == nil {
					continue
				}
				cIdx, err := strconv.Atoi(cKey)
				if err != nil || cIdx < 0 {
					continue
				}
				axis, err := excelize.CoordinatesToCellName(cIdx+1, rIdx+1)
				if err != nil {
					continue
				}

				uStyle := cp.ResolveCellStyle(cell)
				numFmt := ""
				if uStyle != nil && uStyle.N != nil {
					numFmt = uStyle.N.Pattern
				}

				formula := strings.TrimSpace(cell.F)
				if formula != "" {
					if HasFDBTableFormula(formula) && opts.MaterializeLiveTableRef {
						// Materialize cached value so desktop Excel displays clean numbers instead of #NAME?.
						if err := writeCellScalarToExcel(f, sheetName, axis, cell.V, cell.T, numFmt, date1904); err != nil {
							return nil, nil, nil, err
						}
						_ = f.AddComment(sheetName, excelize.Comment{
							Cell:   axis,
							Author: "FDBase ext-sheet",
							Text:   "Live FDBase formula snapshot: " + sanitizeXMLText(formula),
						})
						liveRefsMaterialized++
					} else {
						cleanFormula := sanitizeXMLText(strings.TrimPrefix(formula, "="))
						if err := f.SetCellFormula(sheetName, axis, cleanFormula); err != nil {
							return nil, nil, nil, fmt.Errorf("set formula %s!%s: %w", sheetName, axis, err)
						}
						stats.FormulasWritten++
					}
				} else if cell.V != nil {
					if err := writeCellScalarToExcel(f, sheetName, axis, cell.V, cell.T, numFmt, date1904); err != nil {
						return nil, nil, nil, fmt.Errorf("write cell %s!%s: %w", sheetName, axis, err)
					}
				}

				if uStyle != nil && !isEmptyStyleData(uStyle) {
					sid, err := getOrCreateExcelizeStyle(f, excelStyleCache, uStyle)
					if err != nil {
						return nil, nil, nil, err
					}
					if sid > 0 {
						_ = f.SetCellStyle(sheetName, axis, axis, sid)
					}
				}
				stats.TotalCells++
			}
		}

		// Merged ranges.
		for _, m := range sh.MergeData {
			sRef := FormatA1Ref(m.StartRow, m.StartColumn)
			eRef := FormatA1Ref(m.EndRow, m.EndColumn)
			if sRef == "" || eRef == "" || sRef == eRef {
				continue
			}
			if err := f.MergeCell(sheetName, sRef, eRef); err != nil {
				return nil, nil, nil, fmt.Errorf("merge %s!%s:%s: %w", sheetName, sRef, eRef, err)
			}
			stats.MergesApplied++
		}

		// Freeze panes.
		if sh.Freeze != nil && (sh.Freeze.YSplit > 0 || sh.Freeze.XSplit > 0) {
			topLeft, _ := excelize.CoordinatesToCellName(sh.Freeze.XSplit+1, sh.Freeze.YSplit+1)
			activePane := "bottomLeft"
			if sh.Freeze.XSplit > 0 && sh.Freeze.YSplit > 0 {
				activePane = "bottomRight"
			} else if sh.Freeze.XSplit > 0 {
				activePane = "topRight"
			}
			_ = f.SetPanes(sheetName, &excelize.Panes{
				Freeze:      true,
				Split:       false,
				XSplit:      sh.Freeze.XSplit,
				YSplit:      sh.Freeze.YSplit,
				TopLeftCell: topLeft,
				ActivePane:  activePane,
			})
		}
	}

	if liveRefsMaterialized > 0 {
		report.Findings = append(report.Findings, FidelityFinding{
			Code:     "live_table_ref_materialized",
			Severity: "info",
			Count:    liveRefsMaterialized,
			Message:  fmt.Sprintf("Materialized %d =FDB_TABLE() live reference(s) as cached values with Excel cell comments to prevent #NAME? errors.", liveRefsMaterialized),
		})
	}
	finalizeFidelityReport(report)

	f.SetActiveSheet(0)
	buf, err := f.WriteToBuffer()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("write xlsx buffer: %w", err)
	}
	out := buf.Bytes()
	stats.SheetNames = f.GetSheetList()
	stats.SheetCount = len(stats.SheetNames)
	stats.SizeBytes = len(out)
	return out, stats, report, nil
}

// --- Excel 1900 / 1904 Date Helpers ---

func excelSerialToTime(serial float64, date1904 bool) (time.Time, error) {
	return excelize.ExcelDateToTime(serial, date1904)
}

func timeToExcelSerial(tm time.Time, date1904 bool) (float64, error) {
	utc := tm.UTC()
	if date1904 {
		epoch := time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)
		return utc.Sub(epoch).Hours() / 24.0, nil
	}
	// Excel 1900 date system includes the fictitious 1900-02-29 (serial 60),
	// so dates >= 1900-03-01 align cleanly to epoch 1899-12-30 UTC.
	epoch := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
	serial := utc.Sub(epoch).Hours() / 24.0
	if serial < 61 {
		serial -= 1.0
	}
	return serial, nil
}

func assignTypedCellValue(cell *CellData, rawVal string, ct excelize.CellType, numFmt string, date1904 bool) {
	switch ct {
	case excelize.CellTypeBool:
		cell.V = rawVal == "1" || strings.EqualFold(rawVal, "true")
		cell.T = CellTypeBoolean
		return
	case excelize.CellTypeNumber, excelize.CellTypeUnset, excelize.CellTypeFormula:
		if fVal, err := strconv.ParseFloat(rawVal, 64); err == nil && !math.IsNaN(fVal) && !math.IsInf(fVal, 0) {
			if isDateFormat(numFmt) && fVal >= 1 && fVal < 2958466 {
				if tm, dErr := excelSerialToTime(fVal, date1904); dErr == nil {
					// Preserve ISO date string for human/UI/tables friendliness and stash exact serial in Custom.
					if tm.Hour() == 0 && tm.Minute() == 0 && tm.Second() == 0 {
						cell.V = tm.Format("2006-01-02")
					} else {
						cell.V = tm.Format("2006-01-02 15:04:05")
					}
					cell.T = CellTypeString
					if cell.Custom == nil {
						cell.Custom = map[string]any{}
					}
					cell.Custom["excel_date_serial"] = fVal
					return
				}
			}
			cell.V = fVal
			cell.T = CellTypeNumber
			return
		}
	}
	cell.V = rawVal
	cell.T = CellTypeString
}

func writeCellScalarToExcel(f *excelize.File, sheetName, axis string, v any, cellType int, numFmt string, date1904 bool) error {
	if v == nil {
		return nil
	}
	if cellType == CellTypeBoolean {
		if b, ok := v.(bool); ok {
			return f.SetCellBool(sheetName, axis, b)
		}
	}
	if isDateFormat(numFmt) {
		if s, ok := v.(string); ok {
			if iso, okDate := normalizeISODate(s); okDate {
				if tm, err := time.Parse("2006-01-02", iso); err == nil {
					if serial, sErr := timeToExcelSerial(tm, date1904); sErr == nil {
						return f.SetCellValue(sheetName, axis, serial)
					}
				}
			}
		}
	}
	switch x := v.(type) {
	case bool:
		return f.SetCellBool(sheetName, axis, x)
	case int:
		return f.SetCellInt(sheetName, axis, int64(x))
	case int64:
		return f.SetCellInt(sheetName, axis, x)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return f.SetCellStr(sheetName, axis, strconv.FormatFloat(x, 'f', -1, 64))
		}
		return f.SetCellValue(sheetName, axis, x)
	case json.Number:
		if fVal, err := x.Float64(); err == nil {
			return f.SetCellValue(sheetName, axis, fVal)
		}
		return f.SetCellStr(sheetName, axis, sanitizeXMLText(x.String()))
	default:
		return f.SetCellStr(sheetName, axis, sanitizeXMLText(fmt.Sprint(x)))
	}
}

// --- Style Conversion (Excelize <-> Univer StyleData) ---

func convertExcelizeStyle(f *excelize.File, styleID int) *StyleData {
	st, err := f.GetStyle(styleID)
	if err != nil || st == nil {
		return nil
	}
	u := &StyleData{}
	if st.Font != nil {
		if strings.TrimSpace(st.Font.Family) != "" {
			u.FF = st.Font.Family
		}
		if st.Font.Size > 0 {
			u.FS = st.Font.Size
		}
		if st.Font.Bold {
			u.BL = 1
		}
		if st.Font.Italic {
			u.IT = 1
		}
		if st.Font.Underline != "" && st.Font.Underline != "none" {
			u.UL = &TextDecoration{S: 1}
		}
		if st.Font.Strike {
			u.ST = &TextDecoration{S: 1}
		}
		if rgb := normalizeRGBColor(st.Font.Color); rgb != "" {
			u.CL = &ColorStyle{RGB: rgb}
		}
	}
	if st.Fill.Type == "pattern" && len(st.Fill.Color) > 0 {
		if rgb := normalizeRGBColor(st.Fill.Color[0]); rgb != "" {
			u.BG = &ColorStyle{RGB: rgb}
		}
	}
	if len(st.Border) > 0 {
		bd := &BorderData{}
		hasBorder := false
		for _, b := range st.Border {
			if b.Style <= 0 {
				continue
			}
			bs := &BorderStyleData{S: b.Style}
			if rgb := normalizeRGBColor(b.Color); rgb != "" {
				bs.CL = &ColorStyle{RGB: rgb}
			}
			switch strings.ToLower(b.Type) {
			case "top":
				bd.T = bs
				hasBorder = true
			case "bottom":
				bd.B = bs
				hasBorder = true
			case "left":
				bd.L = bs
				hasBorder = true
			case "right":
				bd.R = bs
				hasBorder = true
			}
		}
		if hasBorder {
			u.BD = bd
		}
	}
	if st.Alignment != nil {
		switch strings.ToLower(st.Alignment.Horizontal) {
		case "left":
			u.HT = 1
		case "center":
			u.HT = 2
		case "right":
			u.HT = 3
		}
		switch strings.ToLower(st.Alignment.Vertical) {
		case "top":
			u.VT = 1
		case "center", "middle":
			u.VT = 2
		case "bottom":
			u.VT = 3
		}
		if st.Alignment.WrapText {
			u.TB = 3
		}
	}
	if nf := resolveExcelizeNumberFormat(st); nf != "" {
		u.N = &NumFmtStyle{Pattern: nf}
	}
	if isEmptyStyleData(u) {
		return nil
	}
	return u
}

func resolveExcelizeNumberFormat(st *excelize.Style) string {
	if st == nil {
		return ""
	}
	if st.CustomNumFmt != nil && strings.TrimSpace(*st.CustomNumFmt) != "" {
		return strings.TrimSpace(*st.CustomNumFmt)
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
		return "yyyy-mm-dd"
	case 15:
		return "d-mmm-yy"
	case 22:
		return "yyyy-mm-dd hh:mm"
	case 44:
		return "$#,##0.00"
	default:
		return ""
	}
}

func getOrCreateExcelizeStyle(f *excelize.File, cache map[string]int, u *StyleData) (int, error) {
	if u == nil || isEmptyStyleData(u) {
		return 0, nil
	}
	keyBytes, _ := json.Marshal(u)
	key := string(keyBytes)
	if id, ok := cache[key]; ok {
		return id, nil
	}
	st := &excelize.Style{}
	if u.FF != "" || u.FS > 0 || u.BL == 1 || u.IT == 1 || (u.UL != nil && u.UL.S == 1) || (u.ST != nil && u.ST.S == 1) || (u.CL != nil && u.CL.RGB != "") {
		font := &excelize.Font{
			Family: u.FF,
			Size:   u.FS,
			Bold:   u.BL == 1,
			Italic: u.IT == 1,
			Strike: u.ST != nil && u.ST.S == 1,
		}
		if font.Family == "" {
			font.Family = "Calibri"
		}
		if font.Size <= 0 {
			font.Size = 11
		}
		if u.UL != nil && u.UL.S == 1 {
			font.Underline = "single"
		}
		if u.CL != nil {
			font.Color = stripHashColor(u.CL.RGB)
		}
		st.Font = font
	}
	if u.BG != nil && stripHashColor(u.BG.RGB) != "" {
		st.Fill = excelize.Fill{
			Type:    "pattern",
			Color:   []string{stripHashColor(u.BG.RGB)},
			Pattern: 1,
		}
	}
	if u.BD != nil {
		addBorder := func(side string, b *BorderStyleData) {
			if b == nil || b.S <= 0 {
				return
			}
			col := "A1A1AA"
			if b.CL != nil && stripHashColor(b.CL.RGB) != "" {
				col = stripHashColor(b.CL.RGB)
			}
			styleCode := b.S
			if styleCode > 13 {
				styleCode = 1
			}
			st.Border = append(st.Border, excelize.Border{
				Type:  side,
				Color: col,
				Style: styleCode,
			})
		}
		addBorder("top", u.BD.T)
		addBorder("bottom", u.BD.B)
		addBorder("left", u.BD.L)
		addBorder("right", u.BD.R)
	}
	if u.HT > 0 || u.VT > 0 || u.TB == 3 {
		al := &excelize.Alignment{WrapText: u.TB == 3}
		switch u.HT {
		case 1:
			al.Horizontal = "left"
		case 2:
			al.Horizontal = "center"
		case 3:
			al.Horizontal = "right"
		}
		switch u.VT {
		case 1:
			al.Vertical = "top"
		case 2:
			al.Vertical = "center"
		case 3:
			al.Vertical = "bottom"
		}
		st.Alignment = al
	}
	if u.N != nil && strings.TrimSpace(u.N.Pattern) != "" {
		pat := strings.TrimSpace(u.N.Pattern)
		st.CustomNumFmt = &pat
	}

	id, err := f.NewStyle(st)
	if err != nil {
		return 0, fmt.Errorf("create excelize style: %w", err)
	}
	cache[key] = id
	return id, nil
}

func isEmptyStyleData(u *StyleData) bool {
	if u == nil {
		return true
	}
	return u.FF == "" && u.FS == 0 && u.BL == 0 && u.IT == 0 &&
		(u.UL == nil || u.UL.S == 0) &&
		(u.ST == nil || u.ST.S == 0) &&
		(u.CL == nil || u.CL.RGB == "") &&
		(u.BG == nil || u.BG.RGB == "") &&
		u.BD == nil && u.HT == 0 && u.VT == 0 && u.TB == 0 &&
		(u.N == nil || strings.TrimSpace(u.N.Pattern) == "")
}

func normalizeRGBColor(raw string) string {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "#")
	if len(s) == 8 {
		s = s[2:] // ARGB -> RGB
	}
	if len(s) != 6 {
		return ""
	}
	for i := 0; i < 6; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return ""
		}
	}
	return "#" + strings.ToUpper(s)
}

func stripHashColor(raw string) string {
	norm := normalizeRGBColor(raw)
	return strings.TrimPrefix(norm, "#")
}

// --- OOXML Fidelity Inspection ---

func inspectOOXMLFidelity(arch *safeZipArchive) *FidelityReport {
	report := &FidelityReport{
		Direction:     "import_xlsx",
		Lossless:      true,
		FidelityScore: 100,
		Findings:      []FidelityFinding{},
	}
	var (
		pivotCount    int
		macroCount    int
		chartCount    int
		condFmtCount  int
		dataValCount  int
		sparklineCnt  int
		extLinkCount  int
		drawingCount  int
		protectedCnt  int
	)

	for _, name := range arch.order {
		lower := strings.ToLower(name)
		data := arch.files[name]
		switch {
		case strings.HasPrefix(lower, "xl/pivottables/") && strings.HasSuffix(lower, ".xml"):
			pivotCount++
		case strings.HasSuffix(lower, "vbaproject.bin"):
			macroCount++
		case strings.HasPrefix(lower, "xl/charts/") && strings.HasSuffix(lower, ".xml"):
			chartCount++
		case strings.HasPrefix(lower, "xl/externallinks/") && strings.HasSuffix(lower, ".xml"):
			extLinkCount++
		case strings.HasPrefix(lower, "xl/drawings/") && strings.HasSuffix(lower, ".xml"):
			drawingCount++
		case strings.HasPrefix(lower, "xl/worksheets/sheet") && strings.HasSuffix(lower, ".xml"):
			if bytes.Contains(data, []byte("<conditionalFormatting")) {
				condFmtCount++
			}
			if bytes.Contains(data, []byte("<dataValidations")) {
				dataValCount++
			}
			if bytes.Contains(data, []byte("sparklineGroups")) {
				sparklineCnt++
			}
			if bytes.Contains(data, []byte("<sheetProtection")) {
				protectedCnt++
			}
		}
	}

	addWarning := func(code string, count int, msg string) {
		if count <= 0 {
			return
		}
		report.Findings = append(report.Findings, FidelityFinding{
			Code:     code,
			Severity: "warning",
			Count:    count,
			Message:  msg,
		})
	}

	addWarning("conditional_formatting", condFmtCount, fmt.Sprintf("Conditional formatting rules detected on %d sheet(s); visual rules are degraded in MVP grid.", condFmtCount))
	addWarning("pivot_table", pivotCount, fmt.Sprintf("%d pivot table(s) detected; pivot cache is preserved as static cells only (consider promoting source data to ext-tables).", pivotCount))
	addWarning("vba_macro", macroCount, "VBA macro binary (vbaProject.bin) detected and stripped for sandbox security.")
	addWarning("chart", chartCount, fmt.Sprintf("%d embedded Excel chart(s) detected; chart objects are not imported into IWorkbookData MVP.", chartCount))
	addWarning("sparkline", sparklineCnt, fmt.Sprintf("Sparklines detected on %d sheet(s) and skipped.", sparklineCnt))
	addWarning("data_validation", dataValCount, fmt.Sprintf("Data validation rules detected on %d sheet(s); dropdown constraints are degraded.", dataValCount))
	addWarning("external_link", extLinkCount, fmt.Sprintf("%d external workbook link(s) detected; cached values are preserved offline.", extLinkCount))
	addWarning("embedded_drawing", drawingCount, fmt.Sprintf("%d drawing/image layer(s) detected; floating images are skipped.", drawingCount))
	addWarning("sheet_protection", protectedCnt, fmt.Sprintf("Worksheet protection flags detected on %d sheet(s); access is governed by FDBase Space RBAC instead.", protectedCnt))

	return report
}

func finalizeFidelityReport(report *FidelityReport) {
	if report == nil {
		return
	}
	warnCount := 0
	score := 100
	for _, f := range report.Findings {
		if f.Severity == "warning" {
			warnCount++
			score -= 10
		} else {
			score -= 2
		}
	}
	if score < 20 {
		score = 20
	}
	report.FidelityScore = score
	report.Lossless = warnCount == 0
	if warnCount == 0 {
		if len(report.Findings) == 0 {
			report.Summary = "Lossless conversion across all sheets, values, formulas, merges, styles, and freeze panes."
		} else {
			report.Summary = fmt.Sprintf("Conversion completed with %d informational note(s) and zero data loss.", len(report.Findings))
		}
	} else {
		report.Summary = fmt.Sprintf("Conversion completed with %d degraded feature warning(s); core sheet data and formulas preserved.", warnCount)
	}
}

// --- Dimension & Sheet Name Helpers ---

func excelColWidthToPx(charWidth float64) float64 {
	return charWidth*7.5 + 12.0
}

func pxToExcelColWidth(px float64) float64 {
	w := (px - 12.0) / 7.5
	if w < 4 {
		w = 4
	}
	if w > 255 {
		w = 255
	}
	return w
}

func excelPtToPx(pt float64) float64 { return pt * 96.0 / 72.0 }
func pxToExcelPt(px float64) float64 { return px * 72.0 / 96.0 }

func uniqueSafeExcelSheetName(raw string, idx int, used map[string]struct{}) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch r {
		case '\\', '/', '?', '*', '[', ']', ':':
			b.WriteByte('_')
		default:
			if isXML10Rune(r) && r >= 0x20 {
				b.WriteRune(r)
			}
		}
	}
	name := strings.Trim(b.String(), "'")
	if name == "" {
		name = fmt.Sprintf("Sheet%d", idx)
	}
	name = truncateRunesCount(name, 31)
	cand := name
	for s := 2; ; s++ {
		k := strings.ToLower(cand)
		if _, exists := used[k]; !exists {
			used[k] = struct{}{}
			return cand
		}
		tag := fmt.Sprintf("_%d", s)
		cand = truncateRunesCount(name, 31-len(tag)) + tag
	}
}

func truncateRunesCount(s string, max int) string {
	if max <= 0 {
		return ""
	}
	n := 0
	for i := range s {
		if n == max {
			return s[:i]
		}
		n++
	}
	return s
}

func sanitizeXMLText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for len(s) > 0 {
		r, sz := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && sz == 1 {
			s = s[1:]
			continue
		}
		s = s[sz:]
		if isXML10Rune(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isXML10Rune(r rune) bool {
	return r == 0x09 || r == 0x0A || r == 0x0D ||
		(r >= 0x20 && r <= 0xD7FF) ||
		(r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}
