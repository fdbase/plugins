package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	ToneIRSchemaVersionV1    = extsdk.ToneBlocksSchemaVersionV1
	defaultToneIRPreviewRows = 20
	maxToneIRPreviewCols     = 12
	maxToneIRSheets          = 8
)

var (
	reToneUnsafeTag   = regexp.MustCompile(`(?i)<\/?\s*(?:script|iframe|svg|object|embed)\b[^>]*>`)
	reToneUnsafeProto = regexp.MustCompile(`(?i)(?:java|vb)script:|data:text/html`)
	reToneInlineEvent = regexp.MustCompile(`(?i)\bon[a-z]{2,24}\s*=`)
)

// ToneIRNode matches FDBase canonical L1 Tone IR declarative block node.
type ToneIRNode struct {
	ID          string           `json:"id,omitempty"`
	Type        string           `json:"type"`
	Title       string           `json:"title,omitempty"`
	Label       string           `json:"label,omitempty"`
	Description string           `json:"description,omitempty"`
	Props       map[string]any   `json:"props,omitempty"`
	Items       []map[string]any `json:"items,omitempty"`
	Columns     []string         `json:"columns,omitempty"`
	Rows        [][]any          `json:"rows,omitempty"`
	Children    []ToneIRNode     `json:"children,omitempty"`
}

// ToneIRDocument is the zero-WebView mobile fallback payload emitted by ext-sheet.
type ToneIRDocument struct {
	SchemaVersion string       `json:"schema_version"`
	ID            string       `json:"id"`
	Title         string       `json:"title"`
	Description   string       `json:"description,omitempty"`
	BlockCount    int          `json:"block_count"`
	Root          ToneIRNode   `json:"root"`
	Blocks        []ToneIRNode `json:"blocks"`
}

// ToneIROptions configures RenderToneIR compilation.
type ToneIROptions struct {
	MaxPreviewRows int
}

// RenderToneIR compiles a WorkbookData into XSS-sanitized FDBase L1 Tone IR (tone.blocks/v1)
// and verifies the output against extsdk.ValidateToneIRDocument before returning.
func RenderToneIR(wb *WorkbookData, opts ToneIROptions) (*ToneIRDocument, error) {
	if wb == nil {
		return nil, errors.New("workbook is nil")
	}
	cp, err := wb.Clone()
	if err != nil {
		return nil, err
	}
	cp.Normalize()
	if err := cp.Validate(); err != nil {
		return nil, err
	}

	previewRows := opts.MaxPreviewRows
	if previewRows <= 0 {
		previewRows = defaultToneIRPreviewRows
	}
	if previewRows > 100 {
		previewRows = 100
	}

	var (
		totalCells   int
		formulaCells int
		liveRefItems []map[string]any
		kpiMetrics   []map[string]any
	)

	sheets := cp.OrderedSheets()
	for _, sh := range sheets {
		for rKey, rowMap := range sh.CellData {
			rIdx, err := strconv.Atoi(rKey)
			if err != nil {
				continue
			}
			for cKey, cell := range rowMap {
				if cell == nil || (cell.V == nil && strings.TrimSpace(cell.F) == "") {
					continue
				}
				cIdx, err := strconv.Atoi(cKey)
				if err != nil {
					continue
				}
				totalCells++
				if strings.TrimSpace(cell.F) != "" {
					formulaCells++
					if HasFDBTableFormula(cell.F) {
						liveRefItems = append(liveRefItems, map[string]any{
							"label": sanitizeToneText(fmt.Sprintf("%s!%s", sh.Name, FormatA1Ref(rIdx, cIdx))),
							"value": sanitizeToneText(fmt.Sprintf("%s -> %s", cell.F, formatCellForTone(cp, cell))),
						})
					}
				}
			}
		}
	}

	kpiMetrics = append(kpiMetrics,
		map[string]any{"label": "Sheets", "value": fmt.Sprintf("%d", len(sheets))},
		map[string]any{"label": "Cells", "value": fmt.Sprintf("%d", totalCells)},
		map[string]any{"label": "Formulas", "value": fmt.Sprintf("%d", formulaCells)},
		map[string]any{"label": "Live Table Refs", "value": fmt.Sprintf("%d", len(liveRefItems))},
	)

	// Extract up to 2 highlighted numeric formula KPIs from the primary sheet.
	if len(sheets) > 0 {
		for _, kpi := range extractPrimarySheetKPIs(cp, sheets[0], 2) {
			kpiMetrics = append(kpiMetrics, kpi)
		}
	}

	wbTitle := sanitizeToneText(cp.Name)
	if wbTitle == "" {
		wbTitle = "Spreadsheet Workbook"
	}
	wbID := sanitizeToneIdentifier(cp.ID)

	blocks := make([]ToneIRNode, 0, len(sheets)+3)
	blocks = append(blocks, ToneIRNode{
		ID:    "sheet_overview",
		Type:  "MetricStrip",
		Title: wbTitle,
		Items: kpiMetrics,
	})

	if len(liveRefItems) > 0 {
		blocks = append(blocks, ToneIRNode{
			ID:          "sheet_live_table_refs",
			Type:        "PropertyDrawer",
			Title:       "Live ext-tables References (=FDB_TABLE)",
			Description: "Read-only aggregated figures pulled from FDBase tables.",
			Items:       liveRefItems,
		})
	}

	sheetLimit := len(sheets)
	if sheetLimit > maxToneIRSheets {
		sheetLimit = maxToneIRSheets
	}
	for i := 0; i < sheetLimit; i++ {
		blocks = append(blocks, compileSheetToDataGridBlock(cp, sheets[i], i, previewRows))
	}

	blocks = append(blocks, ToneIRNode{
		ID:          "sheet_export_xlsx",
		Type:        "ExportDocButton",
		Title:       "Export Excel (.xlsx)",
		Label:       "Export .xlsx",
		Description: "Download a standards-compliant OOXML .xlsx workbook.",
		Props: map[string]any{
			"format":   "xlsx",
			"endpoint": "/api/v1/ext/routes/ext-sheet/export/xlsx",
		},
	})

	root := ToneIRNode{
		ID:          "sheet_app_page",
		Type:        "AppPage",
		Title:       wbTitle,
		Description: fmt.Sprintf("%d worksheet(s), %d formula(s)", len(sheets), formulaCells),
		Props: map[string]any{
			"modality": DocIRModalityWorkbook,
			"sheets":   len(sheets),
		},
		Children: blocks,
	}

	doc := &ToneIRDocument{
		SchemaVersion: ToneIRSchemaVersionV1,
		ID:            wbID,
		Title:         wbTitle,
		Description:   fmt.Sprintf("%d sheet(s) compiled for zero-WebView mobile reading", len(sheets)),
		BlockCount:    1 + len(blocks),
		Root:          root,
		Blocks:        blocks,
	}

	rawDoc, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("marshal tone ir: %w", err)
	}
	if _, err := extsdk.ValidateToneIRDocument(rawDoc); err != nil {
		return nil, fmt.Errorf("tone ir failed extsdk.ValidateToneIRDocument: %w", err)
	}
	return doc, nil
}

func compileSheetToDataGridBlock(wb *WorkbookData, sh *WorksheetData, index, maxRows int) ToneIRNode {
	maxR, maxC := sh.Dimensions()
	if maxR < 0 || maxC < 0 {
		return ToneIRNode{
			ID:          fmt.Sprintf("sheet_%d_%s", index+1, sanitizeToneIdentifier(sh.ID)),
			Type:        "DataGridBlock",
			Title:       sanitizeToneText(sh.Name),
			Description: "Empty worksheet",
			Columns:     []string{"A"},
			Rows:        [][]any{},
		}
	}
	if maxC >= maxToneIRPreviewCols {
		maxC = maxToneIRPreviewCols - 1
	}

	headerRow := detectHeaderRow(sh, 0, 0, maxR, maxC)
	cols := make([]string, 0, maxC+1)
	for c := 0; c <= maxC; c++ {
		lbl := sanitizeToneText(formatCellForTone(wb, sh.GetCell(headerRow, c)))
		if lbl == "" {
			lbl = ColIndexToName(c)
		}
		cols = append(cols, lbl)
	}

	rows := make([][]any, 0, maxRows)
	for r := headerRow + 1; r <= maxR && len(rows) < maxRows; r++ {
		rowOut := make([]any, maxC+1)
		hasValue := false
		for c := 0; c <= maxC; c++ {
			txt := sanitizeToneText(formatCellForTone(wb, sh.GetCell(r, c)))
			if txt != "" {
				hasValue = true
			}
			rowOut[c] = txt
		}
		if hasValue {
			rows = append(rows, rowOut)
		}
	}

	return ToneIRNode{
		ID:          fmt.Sprintf("sheet_%d_%s", index+1, sanitizeToneIdentifier(sh.ID)),
		Type:        "DataGridBlock",
		Title:       sanitizeToneText(sh.Name),
		Description: fmt.Sprintf("Previewing %d row(s) x %d col(s)", len(rows), len(cols)),
		Columns:     cols,
		Rows:        rows,
		Props: map[string]any{
			"sheet_name":   sanitizeToneText(sh.Name),
			"preview_rows": len(rows),
			"merge_count":  len(sh.MergeData),
		},
	}
}

func extractPrimarySheetKPIs(wb *WorkbookData, sh *WorksheetData, limit int) []map[string]any {
	var out []map[string]any
	rowIndices := make([]int, 0, len(sh.CellData))
	for rKey := range sh.CellData {
		if r, err := strconv.Atoi(rKey); err == nil {
			rowIndices = append(rowIndices, r)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(rowIndices)))
	for _, r := range rowIndices {
		if len(out) >= limit {
			break
		}
		rowMap := sh.CellData[strconv.Itoa(r)]
		rowLabel := sanitizeToneText(formatCellForTone(wb, sh.GetCell(r, 0)))
		colIndices := make([]int, 0, len(rowMap))
		for cKey := range rowMap {
			if c, err := strconv.Atoi(cKey); err == nil {
				colIndices = append(colIndices, c)
			}
		}
		sort.Ints(colIndices)
		for _, c := range colIndices {
			if len(out) >= limit {
				break
			}
			cell := rowMap[strconv.Itoa(c)]
			if cell == nil || strings.TrimSpace(cell.F) == "" || cell.V == nil {
				continue
			}
			if _, ok := extractFloat(cell.V); !ok {
				continue
			}
			label := FormatA1Ref(r, c)
			if rowLabel != "" {
				label = fmt.Sprintf("%s (%s)", rowLabel, label)
			}
			out = append(out, map[string]any{
				"label": sanitizeToneText(label),
				"value": sanitizeToneText(formatCellForTone(wb, cell)),
			})
		}
	}
	return out
}

func formatCellForTone(wb *WorkbookData, cell *CellData) string {
	if cell == nil || cell.V == nil {
		return ""
	}
	st := wb.ResolveCellStyle(cell)
	pat := ""
	if st != nil && st.N != nil {
		pat = st.N.Pattern
	}
	if f, ok := extractFloat(cell.V); ok {
		if isPercentFormat(pat) {
			return fmt.Sprintf("%.1f%%", f*100)
		}
		if isCurrencyFormat(pat) {
			sym := "¥"
			if strings.Contains(pat, "$") {
				sym = "$"
			} else if strings.Contains(pat, "€") {
				sym = "€"
			}
			return fmt.Sprintf("%s%.2f", sym, f)
		}
		if math.Trunc(f) == f && math.Abs(f) < 1e12 {
			return strconv.FormatInt(int64(f), 10)
		}
		return strconv.FormatFloat(f, 'f', 2, 64)
	}
	if b, ok := cell.V.(bool); ok {
		if b {
			return "TRUE"
		}
		return "FALSE"
	}
	return strings.TrimSpace(fmt.Sprint(cell.V))
}

func sanitizeToneText(s string) string {
	out := strings.TrimSpace(s)
	if out == "" {
		return ""
	}
	out = reToneUnsafeTag.ReplaceAllString(out, "")
	out = reToneUnsafeProto.ReplaceAllString(out, "")
	out = reToneInlineEvent.ReplaceAllString(out, "")
	out = strings.ReplaceAll(out, "<", "")
	out = strings.ReplaceAll(out, ">", "")
	return strings.TrimSpace(out)
}

func sanitizeToneIdentifier(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "sheet_tone_ir"
	}
	return b.String()
}
