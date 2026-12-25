package main

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// FDBase ext-tables canonical field types (100% aligned with server/internal/modules/tables/types.go).
const (
	TablesFieldText         = "text"
	TablesFieldNumber       = "number"
	TablesFieldCurrency     = "currency"
	TablesFieldPercent      = "percent"
	TablesFieldDate         = "date"
	TablesFieldCheckbox     = "checkbox"
	TablesFieldSingleSelect = "single_select" // alias "select" in tables.NormalizeFieldType

	maxTableCellBytes = 32 * 1024 // tables.MaxCellValueBytes
)

var (
	reTableSlug    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	reTableFldKey  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,62}$`)
	reISODate      = regexp.MustCompile(`^\d{4}[-/]\d{1,2}[-/]\d{1,2}$`)
	reCurrencyStr  = regexp.MustCompile(`^(?:[¥￥$€£]|CNY|USD|EUR)\s*-?\d[\d,]*(?:\.\d+)?$`)
	rePercentStr   = regexp.MustCompile(`^-?\d[\d,]*(?:\.\d+)?\s*%$`)
	reSQLInjection = regexp.MustCompile(`(?i)(;|--|/\*|\*/|\b(?:union|select|insert|update|delete|drop|alter|exec|execute|xp_)\b)`)
	reFDBTableExpr = regexp.MustCompile(`(?i)\bFDB_TABLE\s*\(`)
)

// --- 1. PromoteSelectionToTable (ext-sheet -> ext-tables) ---

// PromoteSelectionRequest configures promoting a worksheet cell range into an ext-tables schema + records payload.
type PromoteSelectionRequest struct {
	SheetName       string `json:"sheet_name"`
	Range           string `json:"range"` // e.g. "A1:G20"
	TableName       string `json:"table_name,omitempty"`
	TableSlug       string `json:"table_slug,omitempty"`
	SpaceSlug       string `json:"space_slug,omitempty"`
	RelPath         string `json:"rel_path,omitempty"`
	DefaultCurrency string `json:"default_currency,omitempty"`
	HeaderRow       *int   `json:"header_row,omitempty"` // optional 1-based row index inside sheet; nil = auto-detect
}

// PromotedFieldSpec matches FDBase tables.AddFieldInput JSON contract.
type PromotedFieldSpec struct {
	FieldKey           string         `json:"field_key"`
	Name               string         `json:"name"`
	Type               string         `json:"type"`                 // canonical ext-tables type: text|number|currency|percent|date|checkbox|single_select
	Alias              string         `json:"alias,omitempty"`      // e.g. "select" for single_select
	Options            map[string]any `json:"options,omitempty"`
	Position           int            `json:"position"`
	SourceColumn       string         `json:"source_column"`        // e.g. "A"
	InferredConfidence float64        `json:"inferred_confidence"`
}

// PromotedCreateTablePayload matches FDBase tables.CreateTableInput JSON contract.
type PromotedCreateTablePayload struct {
	SpaceSlug       string              `json:"space_slug,omitempty"`
	Slug            string              `json:"slug"`
	Name            string              `json:"name"`
	Description     string              `json:"description,omitempty"`
	DefaultViewName string              `json:"default_view_name,omitempty"`
	Fields          []PromotedFieldSpec `json:"fields"`
}

// PromotedCellSource mirrors tables.CellSource for audit provenance back to the source sheet.
type PromotedCellSource struct {
	URI        string  `json:"uri"`
	Anchor     string  `json:"anchor"`
	Confidence float64 `json:"confidence"`
}

// PromotedRecordInput matches tables.UpsertRecordInput JSON contract.
type PromotedRecordInput struct {
	Data        map[string]any                `json:"data"`
	CellSources map[string]PromotedCellSource `json:"cell_sources,omitempty"`
}

// PromotedTablePayload is the complete output of PromoteSelectionToTable.
type PromotedTablePayload struct {
	SourceURI       string                     `json:"source_uri"`
	SheetName       string                     `json:"sheet_name"`
	Range           string                     `json:"range"`
	HeaderRowIndex  int                        `json:"header_row_index"` // 1-based sheet row
	CreateTable     PromotedCreateTablePayload `json:"create_table"`
	Records         []PromotedRecordInput      `json:"records"`
	RowCount        int                        `json:"row_count"`
	ColumnCount     int                        `json:"column_count"`
	Warnings        []string                   `json:"warnings,omitempty"`
}

// PromoteSelectionToTable inspects a worksheet selection, auto-detects the header row,
// infers FDBase strongly typed fields, and returns a ready-to-submit ext-tables payload.
func PromoteSelectionToTable(wb *WorkbookData, req PromoteSelectionRequest) (*PromotedTablePayload, error) {
	if wb == nil {
		return nil, errors.New("workbook is nil")
	}
	sh, ok := wb.FindSheet(req.SheetName)
	if !ok {
		return nil, fmt.Errorf("sheet %q not found", req.SheetName)
	}
	r1, c1, r2, c2, err := ParseA1Range(req.Range)
	if err != nil {
		return nil, fmt.Errorf("invalid range %q: %w", req.Range, err)
	}
	if r2-r1 < 1 {
		return nil, errors.New("selection must span at least 2 rows (header + data)")
	}
	if (r2-r1+1)*(c2-c1+1) > 100000 {
		return nil, errors.New("selection exceeds 100,000 cells limit")
	}

	spaceSlug := strings.TrimSpace(req.SpaceSlug)
	if spaceSlug == "" && wb.Meta != nil {
		spaceSlug = wb.Meta.SpaceSlug
	}
	relPath := strings.TrimSpace(req.RelPath)
	if relPath == "" && wb.Meta != nil {
		relPath = wb.Meta.RelPath
	}
	defaultCurrency := strings.ToUpper(strings.TrimSpace(req.DefaultCurrency))
	if defaultCurrency == "" {
		defaultCurrency = "CNY"
	}

	var warnings []string

	// 1. Auto-detect header row (skip leading blank or full-width merged title banner rows).
	headerRow := r1
	if req.HeaderRow != nil {
		hr := *req.HeaderRow - 1
		if hr < r1 || hr >= r2 {
			return nil, fmt.Errorf("explicit header_row %d outside selection rows %d..%d", *req.HeaderRow, r1+1, r2+1)
		}
		headerRow = hr
	} else {
		headerRow = detectHeaderRow(sh, r1, c1, r2, c2)
		if headerRow > r1 {
			warnings = append(warnings, fmt.Sprintf("Skipped banner/blank row(s) above detected header at row %d.", headerRow+1))
		}
	}

	dataStartRow := headerRow + 1
	if dataStartRow > r2 {
		return nil, errors.New("no data rows found below header row")
	}

	// 2. Build header labels & unique fld_* keys.
	colCount := c2 - c1 + 1
	usedKeys := make(map[string]bool, colCount)
	colHeaders := make([]string, colCount)
	colKeys := make([]string, colCount)
	for i := 0; i < colCount; i++ {
		colIdx := c1 + i
		label := cellDisplayRaw(sh.GetCell(headerRow, colIdx))
		if label == "" {
			label = "Column " + ColIndexToName(colIdx)
		}
		colHeaders[i] = label
		colKeys[i] = makeUniqueTableFieldKey(label, i+1, usedKeys)
	}

	// 3. Collect non-empty data rows & infer per-column FDBase types.
	type colSample struct {
		cell   *CellData
		style  *StyleData
		rowIdx int
	}
	colSamples := make([][]colSample, colCount)
	activeRows := make([]int, 0, r2-dataStartRow+1)

	for r := dataStartRow; r <= r2; r++ {
		nonEmpty := false
		for i := 0; i < colCount; i++ {
			cell := sh.GetCell(r, c1+i)
			if cell != nil && (cell.V != nil && strings.TrimSpace(fmt.Sprint(cell.V)) != "") {
				nonEmpty = true
				break
			}
		}
		if !nonEmpty {
			continue
		}
		activeRows = append(activeRows, r)
		for i := 0; i < colCount; i++ {
			cell := sh.GetCell(r, c1+i)
			if cell == nil || cell.V == nil || strings.TrimSpace(fmt.Sprint(cell.V)) == "" {
				continue
			}
			colSamples[i] = append(colSamples[i], colSample{
				cell:   cell,
				style:  wb.ResolveCellStyle(cell),
				rowIdx: r,
			})
		}
	}

	if len(activeRows) == 0 {
		return nil, errors.New("selection contains no non-empty data rows")
	}

	fields := make([]PromotedFieldSpec, 0, colCount)
	for i := 0; i < colCount; i++ {
		inferred := inferPromotedColumnType(colSamples[i], defaultCurrency, wb.Meta != nil && wb.Meta.Date1904)
		spec := PromotedFieldSpec{
			FieldKey:           colKeys[i],
			Name:               colHeaders[i],
			Type:               inferred.fieldType,
			Alias:              inferred.alias,
			Options:            inferred.options,
			Position:           i,
			SourceColumn:       ColIndexToName(c1 + i),
			InferredConfidence: math.Round(inferred.confidence*100) / 100,
		}
		fields = append(fields, spec)
	}

	// 4. Clean and strongly type every record row with cell provenance anchors.
	records := make([]PromotedRecordInput, 0, len(activeRows))
	date1904 := wb.Meta != nil && wb.Meta.Date1904
	for _, r := range activeRows {
		rowData := make(map[string]any, colCount)
		sources := make(map[string]PromotedCellSource, colCount)
		for i, fSpec := range fields {
			colIdx := c1 + i
			cell := sh.GetCell(r, colIdx)
			if cell == nil || cell.V == nil {
				continue
			}
			st := wb.ResolveCellStyle(cell)
			cleaned, warn := coercePromotedCellValue(cell, st, fSpec.Type, date1904)
			if warn != "" {
				warnings = append(warnings, fmt.Sprintf("%s!%s: %s", sh.Name, FormatA1Ref(r, colIdx), warn))
			}
			if cleaned == nil {
				continue
			}
			rowData[fSpec.FieldKey] = cleaned
			cellRef := FormatA1Ref(r, colIdx)
			sources[fSpec.FieldKey] = PromotedCellSource{
				URI:        SheetAnchorURI(spaceSlug, relPath, sh.Name, cellRef),
				Anchor:     cellRef,
				Confidence: fSpec.InferredConfidence,
			}
		}
		if len(rowData) > 0 {
			records = append(records, PromotedRecordInput{
				Data:        rowData,
				CellSources: sources,
			})
		}
	}

	tableName := strings.TrimSpace(req.TableName)
	if tableName == "" {
		tableName = fmt.Sprintf("%s - %s", wb.Name, sh.Name)
	}
	tableSlug := strings.TrimSpace(req.TableSlug)
	if tableSlug == "" {
		tableSlug = generateSafeTableSlug(tableName)
	} else if !reTableSlug.MatchString(tableSlug) {
		tableSlug = generateSafeTableSlug(tableSlug)
	}

	canonRange := FormatA1Range(r1, c1, r2, c2)
	sourceURI := SheetAnchorURI(spaceSlug, relPath, sh.Name, canonRange)

	return &PromotedTablePayload{
		SourceURI:      sourceURI,
		SheetName:      sh.Name,
		Range:          canonRange,
		HeaderRowIndex: headerRow + 1,
		CreateTable: PromotedCreateTablePayload{
			SpaceSlug:       spaceSlug,
			Slug:            tableSlug,
			Name:            tableName,
			Description:     fmt.Sprintf("Promoted from %s (%s!%s)", wb.Name, sh.Name, canonRange),
			DefaultViewName: "Default Grid",
			Fields:          fields,
		},
		Records:     records,
		RowCount:    len(records),
		ColumnCount: len(fields),
		Warnings:    warnings,
	}, nil
}

func detectHeaderRow(sh *WorksheetData, r1, c1, r2, c2 int) int {
	width := c2 - c1 + 1
	for r := r1; r < r2; r++ {
		// Check if row is a single wide merged title banner (spanning >= 2 cols and covering most of the selection).
		isBanner := false
		for _, m := range sh.MergeData {
			if m.StartRow == r && m.EndRow == r && m.StartColumn <= c1 && m.EndColumn >= c1+1 && (m.EndColumn-m.StartColumn+1) >= width-1 && width > 1 {
				isBanner = true
				break
			}
		}
		if isBanner {
			continue
		}
		nonEmpty := 0
		stringCells := 0
		for c := c1; c <= c2; c++ {
			cell := sh.GetCell(r, c)
			if cell == nil || cell.V == nil {
				continue
			}
			s := strings.TrimSpace(fmt.Sprint(cell.V))
			if s == "" {
				continue
			}
			nonEmpty++
			if cell.T == CellTypeString || cell.T == CellTypeForceString {
				stringCells++
			}
		}
		if nonEmpty == 0 {
			continue
		}
		if stringCells == nonEmpty && (nonEmpty >= 2 || width == 1) {
			return r
		}
		return r
	}
	return r1
}

type inferredColType struct {
	fieldType  string
	alias      string
	options    map[string]any
	confidence float64
}

func inferPromotedColumnType[T interface{ ~struct{ cell *CellData; style *StyleData; rowIdx int } }](samples []T, defaultCurrency string, date1904 bool) inferredColType {
	_ = date1904
	if len(samples) == 0 {
		return inferredColType{fieldType: TablesFieldText, confidence: 0.5}
	}

	var (
		total           = len(samples)
		boolHits        = 0
		currencyHits    = 0
		percentHits     = 0
		dateHits        = 0
		numberHits      = 0
		detectedCurr    = ""
		distinctStrings = map[string]int{}
	)

	for _, rawSample := range samples {
		s := struct {
			cell   *CellData
			style  *StyleData
			rowIdx int
		}(rawSample)
		numFmt := ""
		if s.style != nil && s.style.N != nil {
			numFmt = s.style.N.Pattern
		}

		if isBoolCell(s.cell) {
			boolHits++
			continue
		}
		if isDateFormat(numFmt) && (isNumericCell(s.cell) || isISODateString(cellDisplayRaw(s.cell))) {
			dateHits++
			continue
		}
		if isCurrencyFormat(numFmt) && isNumericCell(s.cell) {
			currencyHits++
			if detectedCurr == "" {
				detectedCurr = detectCurrencyCode(numFmt, defaultCurrency)
			}
			continue
		}
		if isPercentFormat(numFmt) && isNumericCell(s.cell) {
			percentHits++
			continue
		}
		if isNumericCell(s.cell) {
			numberHits++
			continue
		}

		str := cellDisplayRaw(s.cell)
		if isISODateString(str) {
			dateHits++
			continue
		}
		if reCurrencyStr.MatchString(str) {
			currencyHits++
			if detectedCurr == "" {
				detectedCurr = detectCurrencyCode(str, defaultCurrency)
			}
			continue
		}
		if rePercentStr.MatchString(str) {
			percentHits++
			continue
		}
		if _, err := strconv.ParseFloat(strings.ReplaceAll(str, ",", ""), 64); err == nil {
			numberHits++
			continue
		}
		distinctStrings[str]++
	}

	ratio := func(hits int) float64 { return float64(hits) / float64(total) }

	if ratio(boolHits) >= 0.8 {
		return inferredColType{fieldType: TablesFieldCheckbox, confidence: ratio(boolHits)}
	}
	if ratio(dateHits) >= 0.8 {
		return inferredColType{fieldType: TablesFieldDate, options: map[string]any{"format": "YYYY-MM-DD"}, confidence: ratio(dateHits)}
	}
	if ratio(currencyHits) >= 0.8 {
		if detectedCurr == "" {
			detectedCurr = defaultCurrency
		}
		return inferredColType{
			fieldType:  TablesFieldCurrency,
			options:    map[string]any{"currency_code": detectedCurr, "precision": 2},
			confidence: ratio(currencyHits),
		}
	}
	if ratio(percentHits) >= 0.8 {
		return inferredColType{
			fieldType:  TablesFieldPercent,
			options:    map[string]any{"precision": 2},
			confidence: ratio(percentHits),
		}
	}
	if ratio(numberHits+currencyHits+percentHits) >= 0.8 {
		return inferredColType{
			fieldType:  TablesFieldNumber,
			options:    map[string]any{"precision": 2},
			confidence: ratio(numberHits + currencyHits + percentHits),
		}
	}

	// Detect categorical single_select when strings repeat across >= 3 rows with low cardinality.
	if total >= 3 && len(distinctStrings) >= 1 && len(distinctStrings) <= 12 && len(distinctStrings) < total {
		maxLen := 0
		choices := make([]string, 0, len(distinctStrings))
		for k := range distinctStrings {
			if len([]rune(k)) > maxLen {
				maxLen = len([]rune(k))
			}
			choices = append(choices, k)
		}
		if maxLen <= 32 {
			sort.Strings(choices)
			return inferredColType{
				fieldType:  TablesFieldSingleSelect,
				alias:      "select",
				options:    map[string]any{"choices": choices},
				confidence: 0.85,
			}
		}
	}

	return inferredColType{fieldType: TablesFieldText, confidence: 0.9}
}

func coercePromotedCellValue(cell *CellData, st *StyleData, fieldType string, date1904 bool) (any, string) {
	if cell == nil || cell.V == nil {
		return nil, ""
	}
	switch fieldType {
	case TablesFieldCheckbox:
		switch v := cell.V.(type) {
		case bool:
			return v, ""
		case float64:
			return v != 0, ""
		default:
			s := strings.ToLower(strings.TrimSpace(fmt.Sprint(v)))
			switch s {
			case "true", "yes", "1", "是", "✓", "√":
				return true, ""
			case "false", "no", "0", "否", "✗", "×":
				return false, ""
			default:
				return false, fmt.Sprintf("coerced %q to checkbox false", s)
			}
		}

	case TablesFieldNumber, TablesFieldCurrency, TablesFieldPercent:
		if f, ok := extractFloat(cell.V); ok {
			return f, ""
		}
		s := strings.TrimSpace(fmt.Sprint(cell.V))
		isPct := strings.HasSuffix(s, "%")
		cleaned := strings.NewReplacer("¥", "", "￥", "", "$", "", "€", "", "£", "", "CNY", "", "USD", "", "EUR", "", ",", "", "%", "", " ", "").Replace(s)
		if f, err := strconv.ParseFloat(cleaned, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			if isPct && fieldType == TablesFieldPercent {
				return f / 100.0, ""
			}
			return f, ""
		}
		return nil, fmt.Sprintf("could not parse %q as %s", s, fieldType)

	case TablesFieldDate:
		if f, ok := extractFloat(cell.V); ok && f > 0 {
			if tm, err := excelSerialToTime(f, date1904); err == nil {
				return tm.Format("2006-01-02"), ""
			}
		}
		s := strings.TrimSpace(fmt.Sprint(cell.V))
		if iso, ok := normalizeISODate(s); ok {
			return iso, ""
		}
		return s, fmt.Sprintf("non-ISO date string %q preserved", s)

	default:
		s := strings.TrimSpace(fmt.Sprint(cell.V))
		if len(s) > maxTableCellBytes {
			return s[:maxTableCellBytes], "truncated to 32KB JSONB cell limit"
		}
		return s, ""
	}
}

func isBoolCell(cell *CellData) bool {
	if cell == nil || cell.V == nil {
		return false
	}
	if _, ok := cell.V.(bool); ok || cell.T == CellTypeBoolean {
		return true
	}
	s := strings.ToLower(strings.TrimSpace(fmt.Sprint(cell.V)))
	return s == "true" || s == "false" || s == "是" || s == "否" || s == "✓" || s == "✗"
}

func isNumericCell(cell *CellData) bool {
	if cell == nil || cell.V == nil {
		return false
	}
	_, ok := extractFloat(cell.V)
	return ok
}

func extractFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

func cellDisplayRaw(cell *CellData) string {
	if cell == nil || cell.V == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(cell.V))
}

func isISODateString(s string) bool {
	_, ok := normalizeISODate(s)
	return ok
}

func normalizeISODate(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if !reISODate.MatchString(s) {
		return "", false
	}
	norm := strings.ReplaceAll(s, "/", "-")
	parts := strings.Split(norm, "-")
	if len(parts) != 3 {
		return "", false
	}
	y, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	d, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || y < 1900 || y > 2200 || m < 1 || m > 12 || d < 1 || d > 31 {
		return "", false
	}
	tm := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if int(tm.Month()) != m || tm.Day() != d {
		return "", false
	}
	return tm.Format("2006-01-02"), true
}

func isCurrencyFormat(pattern string) bool {
	p := strings.TrimSpace(pattern)
	return strings.ContainsAny(p, "¥￥$€£") || strings.Contains(p, "CNY") || strings.Contains(p, "USD") || strings.Contains(p, "EUR")
}

func detectCurrencyCode(s, fallback string) string {
	switch {
	case strings.Contains(s, "$") || strings.Contains(s, "USD"):
		return "USD"
	case strings.Contains(s, "€") || strings.Contains(s, "EUR"):
		return "EUR"
	case strings.Contains(s, "£") || strings.Contains(s, "GBP"):
		return "GBP"
	case strings.Contains(s, "¥") || strings.Contains(s, "￥") || strings.Contains(s, "CNY"):
		return "CNY"
	default:
		return fallback
	}
}

func isPercentFormat(pattern string) bool {
	return strings.Contains(pattern, "%")
}

func isDateFormat(pattern string) bool {
	p := strings.ToLower(strings.TrimSpace(pattern))
	if p == "" || isCurrencyFormat(pattern) || isPercentFormat(pattern) {
		return false
	}
	// Strip quoted literals inside Excel format strings.
	var stripped strings.Builder
	inQuote := false
	for i := 0; i < len(p); i++ {
		if p[i] == '"' {
			inQuote = !inQuote
			continue
		}
		if !inQuote {
			stripped.WriteByte(p[i])
		}
	}
	clean := stripped.String()
	hasY := strings.Contains(clean, "yy")
	hasD := strings.Contains(clean, "dd") || strings.Contains(clean, "/d") || strings.Contains(clean, "-d")
	hasM := strings.Contains(clean, "mm") || strings.Contains(clean, "m/") || strings.Contains(clean, "/m")
	return (hasY && hasM) || (hasM && hasD)
}

func makeUniqueTableFieldKey(label string, colNum int, used map[string]bool) string {
	var b strings.Builder
	b.WriteString("fld_")
	prevUnderscore := true
	for _, r := range strings.ToLower(strings.TrimSpace(label)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevUnderscore = false
		} else if !prevUnderscore {
			b.WriteByte('_')
			prevUnderscore = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	base := strings.TrimRight(b.String(), "_")
	if base == "fld" || !reTableFldKey.MatchString(base) {
		base = fmt.Sprintf("fld_col_%d", colNum)
	}
	candidate := base
	for suffix := 2; used[candidate]; suffix++ {
		candidate = fmt.Sprintf("%s_%d", base, suffix)
	}
	used[candidate] = true
	return candidate
}

func generateSafeTableSlug(name string) string {
	var b strings.Builder
	prevDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && (r == ' ' || r == '-' || r == '_' || unicode.IsPunct(r)) {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-_")
	if slug == "" || !reTableSlug.MatchString(slug) {
		return fmt.Sprintf("sheet-table-%d", time.Now().UTC().Unix()%100000)
	}
	return slug
}

// --- 2. Live =FDB_TABLE(table, agg, field, filter) Reference Bridge ---

// TableFilterPredicate represents one validated filter condition.
type TableFilterPredicate struct {
	Field string `json:"field"`
	Op    string `json:"op"` // "=" | "!=" | ">" | ">=" | "<" | "<="
	Value string `json:"value"`
}

// FDBTableCall represents a validated =FDB_TABLE(table, agg, field, filter) query.
type FDBTableCall struct {
	Table      string                 `json:"table"`
	Agg        string                 `json:"agg"` // SUM | AVG | COUNT | MIN | MAX | GET
	Field      string                 `json:"field"`
	FilterRaw  string                 `json:"filter,omitempty"`
	Predicates []TableFilterPredicate `json:"predicates,omitempty"`
}

// TableRefResult holds the resolved aggregate value and freshness metadata.
type TableRefResult struct {
	Value       any    `json:"value"`
	CachedAt    string `json:"cached_at"`
	SourceURI   string `json:"source_uri"`
	MatchedRows int    `json:"matched_rows"`
}

// TableRefResolver evaluates =FDB_TABLE(...) calls via host callback or local snapshot.
type TableRefResolver interface {
	ResolveTableRef(spaceSlug string, call FDBTableCall) (*TableRefResult, error)
}

// HostTableQueryFunc adapts a read-only host callback function into TableRefResolver.
type HostTableQueryFunc func(spaceSlug string, call FDBTableCall) (*TableRefResult, error)

func (fn HostTableQueryFunc) ResolveTableRef(spaceSlug string, call FDBTableCall) (*TableRefResult, error) {
	if fn == nil {
		return nil, errors.New("host table query callback is nil")
	}
	return fn(spaceSlug, call)
}

// ParseFDBTableCall validates table slug, aggregation operator, field identifier, and safe filter predicates
// with zero-injection guardrails.
func ParseFDBTableCall(tableSlug, agg, field, filter string) (FDBTableCall, error) {
	t := strings.ToLower(strings.TrimSpace(tableSlug))
	if !reTableSlug.MatchString(t) {
		return FDBTableCall{}, fmt.Errorf("invalid table slug %q", tableSlug)
	}
	a := strings.ToUpper(strings.TrimSpace(agg))
	switch a {
	case "SUM", "AVG", "COUNT", "MIN", "MAX", "GET":
	default:
		return FDBTableCall{}, fmt.Errorf("unsupported aggregation %q (expected SUM|AVG|COUNT|MIN|MAX|GET)", agg)
	}
	f := strings.TrimSpace(field)
	if f != "*" && !reTableFldKey.MatchString(f) {
		return FDBTableCall{}, fmt.Errorf("invalid field identifier %q", field)
	}
	if f == "*" && a != "COUNT" {
		return FDBTableCall{}, errors.New("wildcard field '*' is only permitted with COUNT")
	}

	preds, err := ParseSafeFilterExpr(filter)
	if err != nil {
		return FDBTableCall{}, err
	}
	return FDBTableCall{
		Table:      t,
		Agg:        a,
		Field:      f,
		FilterRaw:  strings.TrimSpace(filter),
		Predicates: preds,
	}, nil
}

// ParseSafeFilterExpr parses zero-injection filter predicates such as "status=paid AND amount>=1000"
// or "status=paid,region=east". Rejects SQL injection syntax and unsafe identifiers.
func ParseSafeFilterExpr(expr string) ([]TableFilterPredicate, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, nil
	}
	if len(trimmed) > 512 {
		return nil, errors.New("filter expression exceeds 512 chars")
	}
	if reSQLInjection.MatchString(trimmed) || strings.ContainsAny(trimmed, "\"'`\\\x00\n\r") {
		return nil, fmt.Errorf("unsafe characters or SQL keyword in filter %q", expr)
	}

	// Split by "," or case-insensitive " AND ".
	var clauses []string
	for _, part := range strings.Split(trimmed, ",") {
		for _, sub := range splitCaseInsensitiveAND(part) {
			s := strings.TrimSpace(sub)
			if s != "" {
				clauses = append(clauses, s)
			}
		}
	}
	if len(clauses) > 16 {
		return nil, errors.New("too many filter predicates (max 16)")
	}

	preds := make([]TableFilterPredicate, 0, len(clauses))
	ops := []string{"!=", "<>", ">=", "<=", "=", ">", "<"}
	for _, cl := range clauses {
		matchedOp := ""
		opIdx := -1
		for _, op := range ops {
			if idx := strings.Index(cl, op); idx > 0 {
				matchedOp = op
				opIdx = idx
				break
			}
		}
		if matchedOp == "" {
			return nil, fmt.Errorf("invalid filter predicate %q", cl)
		}
		lhs := strings.TrimSpace(cl[:opIdx])
		rhs := strings.TrimSpace(cl[opIdx+len(matchedOp):])
		if !reTableFldKey.MatchString(lhs) {
			return nil, fmt.Errorf("invalid filter field %q", lhs)
		}
		if rhs == "" || len(rhs) > 128 {
			return nil, fmt.Errorf("invalid filter value in %q", cl)
		}
		if matchedOp == "<>" {
			matchedOp = "!="
		}
		preds = append(preds, TableFilterPredicate{
			Field: lhs,
			Op:    matchedOp,
			Value: rhs,
		})
	}
	return preds, nil
}

func splitCaseInsensitiveAND(s string) []string {
	re := regexp.MustCompile(`(?i)\s+AND\s+`)
	return re.Split(s, -1)
}

// SnapshotTableStore is a thread-safe local snapshot resolver for =FDB_TABLE() queries,
// with optional host read-only callback precedence.
type SnapshotTableStore struct {
	mu       sync.RWMutex
	hostCB   HostTableQueryFunc
	tables   map[string][]map[string]any
	cachedAt map[string]string
}

// NewSnapshotTableStore creates a store pre-seeded with realistic demo tables for offline preview.
func NewSnapshotTableStore() *SnapshotTableStore {
	now := time.Now().UTC().Format(time.RFC3339)
	st := &SnapshotTableStore{
		tables:   map[string][]map[string]any{},
		cachedAt: map[string]string{},
	}
	st.tables["orders"] = []map[string]any{
		{"id": "ord_101", "customer": "星核科技", "amount": 218000.0, "status": "paid", "region": "华东"},
		{"id": "ord_102", "customer": "境舟制造", "amount": 165000.0, "status": "paid", "region": "华北"},
		{"id": "ord_103", "customer": "云起生物", "amount": 145000.0, "status": "paid", "region": "华东"},
		{"id": "ord_104", "customer": "远景能源", "amount": 92000.0, "status": "pending", "region": "华南"},
	}
	st.cachedAt["orders"] = now
	st.tables["expenses"] = []map[string]any{
		{"id": "exp_01", "category": "cloud", "amount": 48000.0, "approved": true},
		{"id": "exp_02", "category": "ai_tokens", "amount": 31500.0, "approved": true},
		{"id": "exp_03", "category": "marketing", "amount": 22000.0, "approved": false},
	}
	st.cachedAt["expenses"] = now
	return st
}

// SetHostCallback attaches an optional read-only host table query callback.
func (s *SnapshotTableStore) SetHostCallback(fn HostTableQueryFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hostCB = fn
}

// PutSnapshot stores or replaces a local snapshot table for offline/test =FDB_TABLE() evaluation.
func (s *SnapshotTableStore) PutSnapshot(tableSlug string, rows []map[string]any) error {
	slug := strings.ToLower(strings.TrimSpace(tableSlug))
	if !reTableSlug.MatchString(slug) {
		return fmt.Errorf("invalid table slug %q", tableSlug)
	}
	cp := make([]map[string]any, len(rows))
	for i, r := range rows {
		m := make(map[string]any, len(r))
		for k, v := range r {
			m[k] = v
		}
		cp[i] = m
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tables[slug] = cp
	s.cachedAt[slug] = time.Now().UTC().Format(time.RFC3339)
	return nil
}

// ResolveTableRef evaluates an FDBTableCall via host callback (if set) or local snapshot.
func (s *SnapshotTableStore) ResolveTableRef(spaceSlug string, call FDBTableCall) (*TableRefResult, error) {
	s.mu.RLock()
	cb := s.hostCB
	rows, ok := s.tables[call.Table]
	cachedAt := s.cachedAt[call.Table]
	s.mu.RUnlock()

	if cb != nil {
		return cb(spaceSlug, call)
	}
	if !ok {
		return nil, fmt.Errorf("table snapshot %q not found", call.Table)
	}
	if cachedAt == "" {
		cachedAt = time.Now().UTC().Format(time.RFC3339)
	}

	matched := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if matchesTablePredicates(row, call.Predicates) {
			matched = append(matched, row)
		}
	}

	val, err := aggregateTableRows(matched, call.Agg, call.Field)
	if err != nil {
		return nil, err
	}
	cleanSpace := sanitizeURISegment(spaceSlug, "default")
	return &TableRefResult{
		Value:       val,
		CachedAt:    cachedAt,
		SourceURI:   fmt.Sprintf("fdb://%s/tables/%s", cleanSpace, call.Table),
		MatchedRows: len(matched),
	}, nil
}

func matchesTablePredicates(row map[string]any, preds []TableFilterPredicate) bool {
	for _, pr := range preds {
		raw, exists := row[pr.Field]
		if !exists || raw == nil {
			return false
		}
		rowEv := anyToEvalValue(raw)
		var rhsEv EvalValue
		if f, err := strconv.ParseFloat(pr.Value, 64); err == nil && rowEv.Kind == "number" {
			rhsEv = numVal(f)
		} else if strings.EqualFold(pr.Value, "true") && rowEv.Kind == "bool" {
			rhsEv = boolVal(true)
		} else if strings.EqualFold(pr.Value, "false") && rowEv.Kind == "bool" {
			rhsEv = boolVal(false)
		} else {
			rhsEv = strVal(pr.Value)
		}
		cmp := evalCompare(pr.Op, rowEv, rhsEv)
		if cmp.Kind != "bool" || !cmp.Bool {
			return false
		}
	}
	return true
}

func aggregateTableRows(rows []map[string]any, agg, field string) (any, error) {
	switch agg {
	case "COUNT":
		if field == "*" {
			return float64(len(rows)), nil
		}
		cnt := 0
		for _, r := range rows {
			if v, ok := r[field]; ok && v != nil && strings.TrimSpace(fmt.Sprint(v)) != "" {
				cnt++
			}
		}
		return float64(cnt), nil

	case "GET":
		if len(rows) == 0 {
			return "", nil
		}
		v, ok := rows[0][field]
		if !ok || v == nil {
			return "", nil
		}
		return v, nil

	case "SUM", "AVG", "MIN", "MAX":
		var (
			sum   float64
			minV  float64
			maxV  float64
			count int
		)
		for _, r := range rows {
			v, ok := r[field]
			if !ok || v == nil {
				continue
			}
			f, ok := extractFloat(v)
			if !ok {
				if parsed, err := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(v)), 64); err == nil {
					f = parsed
					ok = true
				}
			}
			if !ok {
				continue
			}
			if count == 0 || f < minV {
				minV = f
			}
			if count == 0 || f > maxV {
				maxV = f
			}
			sum += f
			count++
		}
		switch agg {
		case "SUM":
			return sum, nil
		case "AVG":
			if count == 0 {
				return 0.0, nil
			}
			return sum / float64(count), nil
		case "MIN":
			if count == 0 {
				return 0.0, nil
			}
			return minV, nil
		case "MAX":
			if count == 0 {
				return 0.0, nil
			}
			return maxV, nil
		}
	}
	return nil, fmt.Errorf("unsupported aggregation %q", agg)
}

// HasFDBTableFormula reports whether a formula string contains an =FDB_TABLE(...) live reference.
func HasFDBTableFormula(formula string) bool {
	return reFDBTableExpr.MatchString(formula)
}
