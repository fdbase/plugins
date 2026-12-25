package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	// DocIRSchemaV2 is the canonical FDBase Document IR v2 schema identifier.
	DocIRSchemaV2 = "fdb.docir/v2"
	// DocIRModalityWorkbook is the canonical workbook modality identifier in fdb.docir/v2.
	DocIRModalityWorkbook = "workbook"
	// UniverAppVersion marks compatibility with Univer Core (Apache-2.0) IWorkbookData.
	UniverAppVersion = "0.6.0-fdbase"

	// Univer Core CellValueType enum (Apache-2.0 @univerjs/core CellValueType).
	CellTypeString      = 1
	CellTypeNumber      = 2
	CellTypeBoolean     = 3
	CellTypeForceString = 4

	// Guardrails.
	MaxSheetCount           = 64
	MaxSheetRows            = 100000
	MaxSheetCols            = 256
	MaxWorkbookPayloadBytes = 10 << 20 // 10 MiB
	DefaultRowCount         = 50
	DefaultColumnCount      = 26
	DefaultColumnWidthPx    = 96.0
	DefaultRowHeightPx      = 24.0
)

// ColorStyle mirrors Univer Core IColorStyle.
type ColorStyle struct {
	RGB string `json:"rgb,omitempty"`
}

// TextDecoration mirrors Univer Core ITextDecoration.
type TextDecoration struct {
	S int `json:"s,omitempty"` // 0=none, 1=enabled
}

// NumFmtStyle mirrors Univer Core INumfmtStyle.
type NumFmtStyle struct {
	Pattern string `json:"pattern,omitempty"`
}

// BorderStyleData mirrors Univer Core IBorderStyleData.
type BorderStyleData struct {
	S  int         `json:"s,omitempty"` // 1=thin, 2=hair, 8=medium, 13=thick, etc.
	CL *ColorStyle `json:"cl,omitempty"`
}

// BorderData mirrors Univer Core IBorderData.
type BorderData struct {
	T *BorderStyleData `json:"t,omitempty"`
	B *BorderStyleData `json:"b,omitempty"`
	L *BorderStyleData `json:"l,omitempty"`
	R *BorderStyleData `json:"r,omitempty"`
}

// StyleData mirrors Univer Core (Apache-2.0) IStyleData.
type StyleData struct {
	FF string          `json:"ff,omitempty"` // font family
	FS float64         `json:"fs,omitempty"` // font size (pt)
	BL int             `json:"bl,omitempty"` // bold (0/1)
	IT int             `json:"it,omitempty"` // italic (0/1)
	UL *TextDecoration `json:"ul,omitempty"` // underline
	ST *TextDecoration `json:"st,omitempty"` // strikethrough
	CL *ColorStyle     `json:"cl,omitempty"` // font color
	BG *ColorStyle     `json:"bg,omitempty"` // background fill
	BD *BorderData     `json:"bd,omitempty"` // borders
	HT int             `json:"ht,omitempty"` // horizontal align: 1=left, 2=center, 3=right
	VT int             `json:"vt,omitempty"` // vertical align: 1=top, 2=middle, 3=bottom
	TB int             `json:"tb,omitempty"` // text wrap: 1=overflow, 2=clip, 3=wrap
	N  *NumFmtStyle    `json:"n,omitempty"`  // number format pattern
}

// CellData mirrors Univer Core (Apache-2.0) ICellData.
type CellData struct {
	V      any            `json:"v,omitempty"`      // scalar value or cached formula value
	F      string         `json:"f,omitempty"`      // formula starting with "="
	T      int            `json:"t,omitempty"`      // 1=string, 2=number, 3=boolean, 4=force_string
	S      any            `json:"s,omitempty"`      // style ID string or inline *StyleData/map
	Custom map[string]any `json:"custom,omitempty"` // extension metadata (e.g. fdb_table_cached_at)
}

// MergeRange mirrors Univer Core (Apache-2.0) IRange used in mergeData.
type MergeRange struct {
	StartRow    int `json:"startRow"`
	StartColumn int `json:"startColumn"`
	EndRow      int `json:"endRow"`
	EndColumn   int `json:"endColumn"`
}

// RowData mirrors Univer Core (Apache-2.0) IRowData.
type RowData struct {
	H  float64 `json:"h,omitempty"`  // height in px
	HD int     `json:"hd,omitempty"` // hidden (0/1)
}

// ColumnData mirrors Univer Core (Apache-2.0) IColumnData.
type ColumnData struct {
	W  float64 `json:"w,omitempty"`  // width in px
	HD int     `json:"hd,omitempty"` // hidden (0/1)
}

// FreezeData mirrors Univer Core (Apache-2.0) IFreeze.
type FreezeData struct {
	XSplit      int `json:"xSplit"`
	YSplit      int `json:"ySplit"`
	StartRow    int `json:"startRow"`
	StartColumn int `json:"startColumn"`
}

// WorksheetData mirrors Univer Core (Apache-2.0) IWorksheetData.
type WorksheetData struct {
	ID                 string                           `json:"id"`
	Name               string                           `json:"name"`
	TabColor           string                           `json:"tabColor,omitempty"`
	Hidden             int                              `json:"hidden,omitempty"`
	RowCount           int                              `json:"rowCount"`
	ColumnCount        int                              `json:"columnCount"`
	DefaultColumnWidth float64                          `json:"defaultColumnWidth,omitempty"`
	DefaultRowHeight   float64                          `json:"defaultRowHeight,omitempty"`
	Freeze             *FreezeData                      `json:"freeze,omitempty"`
	MergeData          []MergeRange                     `json:"mergeData"`
	CellData           map[string]map[string]*CellData  `json:"cellData"`
	RowData            map[string]*RowData              `json:"rowData,omitempty"`
	ColumnData         map[string]*ColumnData           `json:"columnData,omitempty"`
}

// WorkbookMeta captures FDBase provenance and optimistic concurrency fields.
type WorkbookMeta struct {
	SpaceSlug string `json:"spaceSlug,omitempty"`
	RelPath   string `json:"relPath,omitempty"`
	Creator   string `json:"creator,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
	ETag      string `json:"etag,omitempty"`
	Date1904  bool   `json:"date1904,omitempty"`
}

// WorkbookData mirrors Univer Core (Apache-2.0) IWorkbookData open envelope (.fdbsheet.json).
type WorkbookData struct {
	ID         string                    `json:"id"`
	Name       string                    `json:"name"`
	AppVersion string                    `json:"appVersion,omitempty"`
	Locale     string                    `json:"locale,omitempty"`
	Styles     map[string]*StyleData     `json:"styles"`
	SheetOrder []string                  `json:"sheetOrder"`
	Sheets     map[string]*WorksheetData `json:"sheets"`
	Meta       *WorkbookMeta             `json:"meta,omitempty"`
}

// --- fdb.docir/v2 Workbook Envelope (100% aligned with ext-office-tools/xlsx_render.go) ---

type WorkbookOriginIR struct {
	RelPath      string `json:"rel_path,omitempty"`
	Filename     string `json:"filename,omitempty"`
	MimeType     string `json:"mime_type"`
	SHA256       string `json:"sha256"`
	SourceSystem string `json:"source_system"`
	Tier         string `json:"tier"`
	Engine       string `json:"engine"`
}

type WorkbookDocMetaIR struct {
	Title   string           `json:"title,omitempty"`
	Creator string           `json:"creator,omitempty"`
	Origin  WorkbookOriginIR `json:"origin"`
}

type WorkbookFreezeIR struct {
	Row int `json:"row"`
	Col int `json:"col"`
}

type WorkbookMergeIR struct {
	R1  int    `json:"r1"`
	C1  int    `json:"c1"`
	R2  int    `json:"r2"`
	C2  int    `json:"c2"`
	Ref string `json:"ref,omitempty"`
}

type WorkbookColumnIR struct {
	Index    int     `json:"index"`
	Width    float64 `json:"width"`
	TypeHint string  `json:"type_hint,omitempty"`
}

type WorkbookCellIR struct {
	Col         int    `json:"col"`
	Ref         string `json:"ref,omitempty"`
	Type        string `json:"type"` // "string" | "number" | "boolean" | "formula" | "empty"
	Value       any    `json:"value,omitempty"`
	Formula     string `json:"formula,omitempty"`
	CachedValue any    `json:"cached_value,omitempty"`
	NumFmt      string `json:"num_fmt,omitempty"`
}

type WorkbookRowIR struct {
	Index int              `json:"index"`
	Cells []WorkbookCellIR `json:"cells"`
}

type WorkbookSheetIR struct {
	Name    string             `json:"name"`
	Freeze  *WorkbookFreezeIR  `json:"freeze,omitempty"`
	Merges  []WorkbookMergeIR  `json:"merges"`
	Columns []WorkbookColumnIR `json:"columns"`
	Rows    []WorkbookRowIR    `json:"rows"`
}

type WorkbookPayloadIR struct {
	Sheets []WorkbookSheetIR `json:"sheets"`
}

type WorkbookExtractStats struct {
	SheetCount   int  `json:"sheet_count"`
	TotalRows    int  `json:"total_rows"`
	TotalCells   int  `json:"total_cells"`
	FormulaCount int  `json:"formula_count"`
	MergeCount   int  `json:"merge_count"`
	Truncated    bool `json:"truncated,omitempty"`
}

type WorkbookIREnvelope struct {
	Schema   string               `json:"schema"`
	Modality string               `json:"modality"`
	DocMeta  WorkbookDocMetaIR    `json:"doc_meta"`
	Workbook WorkbookPayloadIR    `json:"workbook"`
	Stats    WorkbookExtractStats `json:"stats"`
}

// DocIROptions customizes WorkbookData.ToDocIREnvelope().
type DocIROptions struct {
	RelPath         string
	Filename        string
	MaxRowsPerSheet int
}

// Clone returns a deep copy of the WorkbookData.
func (wb *WorkbookData) Clone() (*WorkbookData, error) {
	if wb == nil {
		return nil, errors.New("workbook is nil")
	}
	raw, err := json.Marshal(wb)
	if err != nil {
		return nil, fmt.Errorf("clone workbook marshal: %w", err)
	}
	var out WorkbookData
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("clone workbook unmarshal: %w", err)
	}
	return &out, nil
}

// Normalize populates missing defaults, ensures consistent sheetOrder, and initializes maps.
func (wb *WorkbookData) Normalize() {
	if wb == nil {
		return
	}
	wb.ID = strings.TrimSpace(wb.ID)
	if wb.ID == "" {
		wb.ID = "wb_default"
	}
	wb.Name = strings.TrimSpace(wb.Name)
	if wb.Name == "" {
		wb.Name = "Untitled Workbook"
	}
	if strings.TrimSpace(wb.AppVersion) == "" {
		wb.AppVersion = UniverAppVersion
	}
	if strings.TrimSpace(wb.Locale) == "" {
		wb.Locale = "zh-CN"
	}
	if wb.Styles == nil {
		wb.Styles = map[string]*StyleData{}
	}
	if wb.Sheets == nil {
		wb.Sheets = map[string]*WorksheetData{}
	}
	if len(wb.Sheets) == 0 {
		wb.Sheets["sheet_1"] = newEmptyWorksheet("sheet_1", "Sheet1")
		wb.SheetOrder = []string{"sheet_1"}
	}

	// Deduplicate and sync sheetOrder with sheets map.
	seen := make(map[string]bool, len(wb.Sheets))
	order := make([]string, 0, len(wb.Sheets))
	for _, sid := range wb.SheetOrder {
		sid = strings.TrimSpace(sid)
		if sid == "" || seen[sid] {
			continue
		}
		if _, ok := wb.Sheets[sid]; ok {
			seen[sid] = true
			order = append(order, sid)
		}
	}
	extra := make([]string, 0)
	for sid := range wb.Sheets {
		if !seen[sid] {
			extra = append(extra, sid)
		}
	}
	sort.Strings(extra)
	order = append(order, extra...)
	wb.SheetOrder = order

	for idx, sid := range wb.SheetOrder {
		sh := wb.Sheets[sid]
		if sh == nil {
			sh = newEmptyWorksheet(sid, fmt.Sprintf("Sheet%d", idx+1))
			wb.Sheets[sid] = sh
		}
		sh.ID = sid
		sh.Name = strings.TrimSpace(sh.Name)
		if sh.Name == "" {
			sh.Name = fmt.Sprintf("Sheet%d", idx+1)
		}
		if sh.RowCount <= 0 {
			sh.RowCount = DefaultRowCount
		}
		if sh.ColumnCount <= 0 {
			sh.ColumnCount = DefaultColumnCount
		}
		if sh.DefaultColumnWidth <= 0 {
			sh.DefaultColumnWidth = DefaultColumnWidthPx
		}
		if sh.DefaultRowHeight <= 0 {
			sh.DefaultRowHeight = DefaultRowHeightPx
		}
		if sh.MergeData == nil {
			sh.MergeData = []MergeRange{}
		}
		if sh.CellData == nil {
			sh.CellData = map[string]map[string]*CellData{}
		}
		maxR, maxC := sh.Dimensions()
		if maxR+1 > sh.RowCount {
			sh.RowCount = maxR + 1
		}
		if maxC+1 > sh.ColumnCount {
			sh.ColumnCount = maxC + 1
		}
		for _, rMap := range sh.CellData {
			for _, cell := range rMap {
				if cell == nil {
					continue
				}
				if cell.F != "" && !strings.HasPrefix(cell.F, "=") {
					cell.F = "=" + cell.F
				}
				if cell.T == 0 && cell.V != nil {
					cell.T = inferCellValueType(cell.V)
				}
			}
		}
	}

	if wb.Meta == nil {
		wb.Meta = &WorkbookMeta{}
	}
	if wb.Meta.UpdatedAt == "" {
		wb.Meta.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	wb.Meta.ETag = wb.ComputeETag()
}

// ComputeETag returns a deterministic short SHA-256 ETag over workbook content (excluding ETag/UpdatedAt).
func (wb *WorkbookData) ComputeETag() string {
	type hashView struct {
		ID         string                    `json:"id"`
		Name       string                    `json:"name"`
		Styles     map[string]*StyleData     `json:"styles"`
		SheetOrder []string                  `json:"sheetOrder"`
		Sheets     map[string]*WorksheetData `json:"sheets"`
	}
	raw, _ := json.Marshal(hashView{
		ID:         wb.ID,
		Name:       wb.Name,
		Styles:     wb.Styles,
		SheetOrder: wb.SheetOrder,
		Sheets:     wb.Sheets,
	})
	sum := sha256.Sum256(raw)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

// Validate enforces structural and size guardrails on a WorkbookData envelope.
func (wb *WorkbookData) Validate() error {
	if wb == nil {
		return errors.New("workbook is nil")
	}
	if strings.TrimSpace(wb.Name) == "" {
		return errors.New("workbook name is required")
	}
	if len(wb.SheetOrder) == 0 || len(wb.Sheets) == 0 {
		return errors.New("workbook must contain at least one sheet")
	}
	if len(wb.SheetOrder) > MaxSheetCount {
		return fmt.Errorf("sheet count %d exceeds limit %d", len(wb.SheetOrder), MaxSheetCount)
	}
	seenNames := make(map[string]bool, len(wb.SheetOrder))
	for _, sid := range wb.SheetOrder {
		sh, ok := wb.Sheets[sid]
		if !ok || sh == nil {
			return fmt.Errorf("sheetOrder references missing sheet %q", sid)
		}
		if strings.TrimSpace(sh.Name) == "" {
			return fmt.Errorf("sheet %q has empty name", sid)
		}
		lower := strings.ToLower(strings.TrimSpace(sh.Name))
		if seenNames[lower] {
			return fmt.Errorf("duplicate sheet name %q", sh.Name)
		}
		seenNames[lower] = true
		if sh.RowCount > MaxSheetRows {
			return fmt.Errorf("sheet %q rowCount %d exceeds limit %d", sh.Name, sh.RowCount, MaxSheetRows)
		}
		if sh.ColumnCount > MaxSheetCols {
			return fmt.Errorf("sheet %q columnCount %d exceeds limit %d", sh.Name, sh.ColumnCount, MaxSheetCols)
		}
		for rKey, rowMap := range sh.CellData {
			rIdx, err := strconv.Atoi(rKey)
			if err != nil || rIdx < 0 || rIdx >= MaxSheetRows {
				return fmt.Errorf("sheet %q invalid row index %q", sh.Name, rKey)
			}
			for cKey := range rowMap {
				cIdx, err := strconv.Atoi(cKey)
				if err != nil || cIdx < 0 || cIdx >= MaxSheetCols {
					return fmt.Errorf("sheet %q invalid column index %q", sh.Name, cKey)
				}
			}
		}
		for _, m := range sh.MergeData {
			if m.StartRow < 0 || m.StartColumn < 0 || m.EndRow < m.StartRow || m.EndColumn < m.StartColumn {
				return fmt.Errorf("sheet %q invalid merge range %+v", sh.Name, m)
			}
		}
	}
	return nil
}

// OrderedSheets returns worksheets in SheetOrder.
func (wb *WorkbookData) OrderedSheets() []*WorksheetData {
	if wb == nil {
		return nil
	}
	out := make([]*WorksheetData, 0, len(wb.SheetOrder))
	for _, sid := range wb.SheetOrder {
		if sh, ok := wb.Sheets[sid]; ok && sh != nil {
			out = append(out, sh)
		}
	}
	return out
}

// FindSheet resolves a worksheet by exact ID, exact name, or case-insensitive name.
func (wb *WorkbookData) FindSheet(nameOrID string) (*WorksheetData, bool) {
	if wb == nil {
		return nil, false
	}
	key := strings.TrimSpace(nameOrID)
	if key == "" {
		if len(wb.SheetOrder) > 0 {
			if sh, ok := wb.Sheets[wb.SheetOrder[0]]; ok {
				return sh, true
			}
		}
		return nil, false
	}
	if sh, ok := wb.Sheets[key]; ok && sh != nil {
		return sh, true
	}
	for _, sid := range wb.SheetOrder {
		if sh := wb.Sheets[sid]; sh != nil && sh.Name == key {
			return sh, true
		}
	}
	for _, sid := range wb.SheetOrder {
		if sh := wb.Sheets[sid]; sh != nil && strings.EqualFold(sh.Name, key) {
			return sh, true
		}
	}
	return nil, false
}

// ResolveCellStyle returns the effective StyleData for a cell (resolving workbook styles map or inline style).
func (wb *WorkbookData) ResolveCellStyle(cell *CellData) *StyleData {
	if cell == nil || cell.S == nil {
		return nil
	}
	switch s := cell.S.(type) {
	case string:
		if wb != nil && wb.Styles != nil {
			return wb.Styles[s]
		}
		return nil
	case *StyleData:
		return s
	case StyleData:
		cp := s
		return &cp
	case map[string]any:
		raw, err := json.Marshal(s)
		if err != nil {
			return nil
		}
		var out StyleData
		if json.Unmarshal(raw, &out) == nil {
			return &out
		}
	}
	return nil
}

// GetCell returns the cell at 0-based (row, col), or nil if unset.
func (sh *WorksheetData) GetCell(row, col int) *CellData {
	if sh == nil || sh.CellData == nil || row < 0 || col < 0 {
		return nil
	}
	rowMap, ok := sh.CellData[strconv.Itoa(row)]
	if !ok || rowMap == nil {
		return nil
	}
	return rowMap[strconv.Itoa(col)]
}

// SetCell writes a cell at 0-based (row, col). Passing nil clears the cell.
func (sh *WorksheetData) SetCell(row, col int, cell *CellData) {
	if sh == nil || row < 0 || col < 0 {
		return
	}
	if sh.CellData == nil {
		sh.CellData = map[string]map[string]*CellData{}
	}
	rKey := strconv.Itoa(row)
	cKey := strconv.Itoa(col)
	if cell == nil {
		if rowMap, ok := sh.CellData[rKey]; ok {
			delete(rowMap, cKey)
			if len(rowMap) == 0 {
				delete(sh.CellData, rKey)
			}
		}
		return
	}
	if sh.CellData[rKey] == nil {
		sh.CellData[rKey] = map[string]*CellData{}
	}
	sh.CellData[rKey][cKey] = cell
	if row+1 > sh.RowCount {
		sh.RowCount = row + 1
	}
	if col+1 > sh.ColumnCount {
		sh.ColumnCount = col + 1
	}
}

// Dimensions returns the highest 0-based (row, col) containing any cell or merge.
func (sh *WorksheetData) Dimensions() (int, int) {
	if sh == nil {
		return -1, -1
	}
	maxR, maxC := -1, -1
	for rKey, rowMap := range sh.CellData {
		r, err := strconv.Atoi(rKey)
		if err != nil {
			continue
		}
		for cKey, cell := range rowMap {
			if cell == nil {
				continue
			}
			c, err := strconv.Atoi(cKey)
			if err != nil {
				continue
			}
			if r > maxR {
				maxR = r
			}
			if c > maxC {
				maxC = c
			}
		}
	}
	for _, m := range sh.MergeData {
		if m.EndRow > maxR {
			maxR = m.EndRow
		}
		if m.EndColumn > maxC {
			maxC = m.EndColumn
		}
	}
	return maxR, maxC
}

func newEmptyWorksheet(id, name string) *WorksheetData {
	return &WorksheetData{
		ID:                 id,
		Name:               name,
		RowCount:           DefaultRowCount,
		ColumnCount:        DefaultColumnCount,
		DefaultColumnWidth: DefaultColumnWidthPx,
		DefaultRowHeight:   DefaultRowHeightPx,
		MergeData:          []MergeRange{},
		CellData:           map[string]map[string]*CellData{},
	}
}

func inferCellValueType(v any) int {
	switch v.(type) {
	case bool:
		return CellTypeBoolean
	case int, int64, float64, json.Number:
		return CellTypeNumber
	default:
		return CellTypeString
	}
}

// --- Canonical A1 Coordinate & fdb:// Anchor Helpers ---

// ColIndexToName converts 0-based column index (0 -> "A", 25 -> "Z", 26 -> "AA").
func ColIndexToName(col int) string {
	if col < 0 {
		return ""
	}
	n := col + 1
	var buf [8]byte
	pos := len(buf)
	for n > 0 {
		n--
		pos--
		buf[pos] = byte('A' + (n % 26))
		n /= 26
	}
	return string(buf[pos:])
}

// ColNameToIndex converts Excel column letters ("A" -> 0, "AA" -> 26).
func ColNameToIndex(name string) (int, error) {
	s := strings.ToUpper(strings.TrimSpace(name))
	if s == "" || len(s) > 4 {
		return -1, fmt.Errorf("invalid column name %q", name)
	}
	val := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch < 'A' || ch > 'Z' {
			return -1, fmt.Errorf("invalid column name %q", name)
		}
		val = val*26 + int(ch-'A'+1)
	}
	return val - 1, nil
}

// FormatA1Ref formats 0-based (row, col) into A1 notation (e.g. (0, 0) -> "A1").
func FormatA1Ref(row, col int) string {
	if row < 0 || col < 0 {
		return ""
	}
	return fmt.Sprintf("%s%d", ColIndexToName(col), row+1)
}

// FormatA1Range formats 0-based inclusive bounds into "A1:C5" (or "A1" if single cell).
func FormatA1Range(r1, c1, r2, c2 int) string {
	start := FormatA1Ref(r1, c1)
	end := FormatA1Ref(r2, c2)
	if start == "" || end == "" {
		return ""
	}
	if r1 == r2 && c1 == c2 {
		return start
	}
	return start + ":" + end
}

// ParseA1Ref parses an A1 cell coordinate (optionally with $ absolute markers) into 0-based (row, col).
func ParseA1Ref(ref string) (row int, col int, err error) {
	s := strings.ToUpper(strings.TrimSpace(ref))
	s = strings.ReplaceAll(s, "$", "")
	if s == "" {
		return -1, -1, errors.New("empty cell reference")
	}
	i := 0
	for i < len(s) && s[i] >= 'A' && s[i] <= 'Z' {
		i++
	}
	if i == 0 || i == len(s) {
		return -1, -1, fmt.Errorf("invalid A1 reference %q", ref)
	}
	colIdx, err := ColNameToIndex(s[:i])
	if err != nil {
		return -1, -1, err
	}
	rowNum, err := strconv.Atoi(s[i:])
	if err != nil || rowNum <= 0 || rowNum > MaxSheetRows {
		return -1, -1, fmt.Errorf("invalid A1 row in %q", ref)
	}
	if colIdx >= MaxSheetCols {
		return -1, -1, fmt.Errorf("column out of range in %q", ref)
	}
	return rowNum - 1, colIdx, nil
}

// ParseA1Range parses "A1:D10" or single cell "B2" into normalized 0-based (r1, c1, r2, c2).
func ParseA1Range(rng string) (r1, c1, r2, c2 int, err error) {
	s := strings.TrimSpace(rng)
	if s == "" {
		return 0, 0, 0, 0, errors.New("empty A1 range")
	}
	parts := strings.Split(s, ":")
	if len(parts) == 1 {
		r, c, err := ParseA1Ref(parts[0])
		if err != nil {
			return 0, 0, 0, 0, err
		}
		return r, c, r, c, nil
	}
	if len(parts) != 2 {
		return 0, 0, 0, 0, fmt.Errorf("invalid A1 range %q", rng)
	}
	sr, sc, err := ParseA1Ref(parts[0])
	if err != nil {
		return 0, 0, 0, 0, err
	}
	er, ec, err := ParseA1Ref(parts[1])
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if sr > er {
		sr, er = er, sr
	}
	if sc > ec {
		sc, ec = ec, sc
	}
	return sr, sc, er, ec, nil
}

// SheetAnchorURI constructs the canonical FDBase VFS sheet anchor URI:
// fdb://<space>/vfs/file/<relPath>#sheet:<name>!<range>
func SheetAnchorURI(space, relPath, sheetName, cellRange string) string {
	cleanSpace := sanitizeURISegment(space, "default")
	cleanRel := cleanAnchorRelPath(relPath)
	base := fmt.Sprintf("fdb://%s/vfs/file/%s", cleanSpace, cleanRel)

	sName := strings.TrimSpace(sheetName)
	cRange := strings.ToUpper(strings.TrimSpace(cellRange))
	if sName == "" && cRange == "" {
		return base
	}
	if sName == "" {
		sName = "Sheet1"
	}
	// Preserve readable UTF-8 sheet names while escaping URI-breaking characters (#, ?, !, %, spaces).
	escapedSheet := escapeAnchorSheetName(sName)
	if cRange == "" {
		return fmt.Sprintf("%s#sheet:%s", base, escapedSheet)
	}
	return fmt.Sprintf("%s#sheet:%s!%s", base, escapedSheet, cRange)
}

func sanitizeURISegment(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		return fallback
	}
	return out
}

func cleanAnchorRelPath(relPath string) string {
	s := strings.ReplaceAll(strings.TrimSpace(relPath), "\\", "/")
	s = strings.TrimLeft(s, "/")
	if s == "" {
		return "workbook.fdbsheet.json"
	}
	cleaned := path.Clean("/" + s)
	cleaned = strings.TrimLeft(cleaned, "/")
	if cleaned == "" || cleaned == "." || strings.HasPrefix(cleaned, "..") {
		return "workbook.fdbsheet.json"
	}
	segs := strings.Split(cleaned, "/")
	safeSegs := make([]string, 0, len(segs))
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		safeSegs = append(safeSegs, seg)
	}
	if len(safeSegs) == 0 {
		return "workbook.fdbsheet.json"
	}
	return strings.Join(safeSegs, "/")
}

func escapeAnchorSheetName(name string) string {
	// Keep alphanumeric/CJK/underscore/hyphen readable, percent-encode unsafe fragment characters.
	var b strings.Builder
	for _, r := range name {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.':
			b.WriteRune(r)
		default:
			b.WriteString(url.PathEscape(string(r)))
		}
	}
	if b.Len() == 0 {
		return "Sheet1"
	}
	return b.String()
}

// ToDocIREnvelope converts WorkbookData into a 100% fdb.docir/v2 compliant WorkbookIREnvelope.
func (wb *WorkbookData) ToDocIREnvelope(opts DocIROptions) (*WorkbookIREnvelope, error) {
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

	maxRows := opts.MaxRowsPerSheet
	if maxRows <= 0 {
		maxRows = 10000
	}
	rawJSON, _ := json.Marshal(cp)
	sum := sha256.Sum256(rawJSON)

	relPath := strings.TrimSpace(opts.RelPath)
	if relPath == "" && cp.Meta != nil {
		relPath = strings.TrimSpace(cp.Meta.RelPath)
	}
	filename := strings.TrimSpace(opts.Filename)
	if filename == "" {
		if relPath != "" {
			filename = path.Base(relPath)
		} else {
			filename = sanitizeFilenameBase(cp.Name, "workbook") + ".fdbsheet.json"
		}
	}
	creator := "FDBase ext-sheet"
	if cp.Meta != nil && strings.TrimSpace(cp.Meta.Creator) != "" {
		creator = cp.Meta.Creator
	}

	var stats WorkbookExtractStats
	sheetsIR := make([]WorkbookSheetIR, 0, len(cp.SheetOrder))
	stats.SheetCount = len(cp.SheetOrder)

	for _, sh := range cp.OrderedSheets() {
		shIR := WorkbookSheetIR{
			Name:    sh.Name,
			Merges:  make([]WorkbookMergeIR, 0, len(sh.MergeData)),
			Columns: []WorkbookColumnIR{},
			Rows:    []WorkbookRowIR{},
		}

		if sh.Freeze != nil && (sh.Freeze.YSplit > 0 || sh.Freeze.XSplit > 0) {
			shIR.Freeze = &WorkbookFreezeIR{
				Row: sh.Freeze.YSplit,
				Col: sh.Freeze.XSplit,
			}
		}

		for _, m := range sh.MergeData {
			shIR.Merges = append(shIR.Merges, WorkbookMergeIR{
				R1:  m.StartRow,
				C1:  m.StartColumn,
				R2:  m.EndRow,
				C2:  m.EndColumn,
				Ref: FormatA1Range(m.StartRow, m.StartColumn, m.EndRow, m.EndColumn),
			})
			stats.MergeCount++
		}

		// Sort row indices ascending.
		rowIndices := make([]int, 0, len(sh.CellData))
		for rKey := range sh.CellData {
			if rIdx, err := strconv.Atoi(rKey); err == nil {
				rowIndices = append(rowIndices, rIdx)
			}
		}
		sort.Ints(rowIndices)

		colTypeCounts := make(map[int]map[string]int)
		maxColSeen := 0

		for _, rIdx := range rowIndices {
			if rIdx >= maxRows {
				stats.Truncated = true
				break
			}
			rowMap := sh.CellData[strconv.Itoa(rIdx)]
			colIndices := make([]int, 0, len(rowMap))
			for cKey := range rowMap {
				if cIdx, err := strconv.Atoi(cKey); err == nil {
					colIndices = append(colIndices, cIdx)
				}
			}
			sort.Ints(colIndices)

			rowIR := WorkbookRowIR{
				Index: rIdx,
				Cells: make([]WorkbookCellIR, 0, len(colIndices)),
			}

			for _, cIdx := range colIndices {
				cell := rowMap[strconv.Itoa(cIdx)]
				if cell == nil || (cell.V == nil && strings.TrimSpace(cell.F) == "") {
					continue
				}
				if cIdx+1 > maxColSeen {
					maxColSeen = cIdx + 1
				}
				cellIR := WorkbookCellIR{
					Col: cIdx,
					Ref: FormatA1Ref(rIdx, cIdx),
				}
				if st := cp.ResolveCellStyle(cell); st != nil && st.N != nil && strings.TrimSpace(st.N.Pattern) != "" {
					cellIR.NumFmt = st.N.Pattern
				}
				if strings.TrimSpace(cell.F) != "" {
					cellIR.Type = "formula"
					cellIR.Formula = strings.TrimPrefix(strings.TrimSpace(cell.F), "=")
					cellIR.CachedValue = cell.V
					stats.FormulaCount++
				} else {
					tStr := cellIRTypeString(cell)
					cellIR.Type = tStr
					cellIR.Value = cell.V
					if colTypeCounts[cIdx] == nil {
						colTypeCounts[cIdx] = map[string]int{}
					}
					colTypeCounts[cIdx][tStr]++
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
			widthPx := sh.DefaultColumnWidth
			if sh.ColumnData != nil {
				if cd, ok := sh.ColumnData[strconv.Itoa(cIdx)]; ok && cd != nil && cd.W > 0 {
					widthPx = cd.W
				}
			}
			shIR.Columns = append(shIR.Columns, WorkbookColumnIR{
				Index:    cIdx,
				Width:    math.Round(pxToExcelColWidth(widthPx)*100) / 100,
				TypeHint: inferDocIRColumnTypeHint(colTypeCounts[cIdx]),
			})
		}

		sheetsIR = append(sheetsIR, shIR)
	}

	return &WorkbookIREnvelope{
		Schema:   DocIRSchemaV2,
		Modality: DocIRModalityWorkbook,
		DocMeta: WorkbookDocMetaIR{
			Title:   cp.Name,
			Creator: creator,
			Origin: WorkbookOriginIR{
				RelPath:      relPath,
				Filename:     filename,
				MimeType:     "application/vnd.fdbase.sheet+json",
				SHA256:       hex.EncodeToString(sum[:]),
				SourceSystem: "univer_core",
				Tier:         "sidecar",
				Engine:       "ext-sheet/univer-iworkbook-v1",
			},
		},
		Workbook: WorkbookPayloadIR{
			Sheets: sheetsIR,
		},
		Stats: stats,
	}, nil
}

func cellIRTypeString(cell *CellData) string {
	switch cell.T {
	case CellTypeBoolean:
		return "boolean"
	case CellTypeNumber:
		return "number"
	case CellTypeString, CellTypeForceString:
		return "string"
	}
	switch cell.V.(type) {
	case bool:
		return "boolean"
	case int, int64, float64, json.Number:
		return "number"
	case nil:
		return "empty"
	default:
		return "string"
	}
}

func inferDocIRColumnTypeHint(counts map[string]int) string {
	if len(counts) == 0 {
		return "empty"
	}
	total := 0
	bestType := "string"
	bestCount := -1
	distinct := 0
	for k, c := range counts {
		if c > 0 {
			distinct++
			total += c
			if c > bestCount {
				bestCount = c
				bestType = k
			}
		}
	}
	if distinct > 1 && bestCount*4 < total*3 {
		return "mixed"
	}
	return bestType
}

func sanitizeFilenameBase(name, fallback string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(name) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if r == ' ' {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return fallback
	}
	return out
}

// DefaultSampleWorkbook builds a rich multi-sheet financial model showcasing
// Univer IWorkbookData, formulas, styles, merges, freeze panes, and =FDB_TABLE().
func DefaultSampleWorkbook() *WorkbookData {
	wb := &WorkbookData{
		ID:         "wb_q4_model",
		Name:       "Q4 营收与利润测算模型",
		AppVersion: UniverAppVersion,
		Locale:     "zh-CN",
		Styles: map[string]*StyleData{
			"s_title": {
				FF: "Inter",
				FS: 13,
				BL: 1,
				CL: &ColorStyle{RGB: "#18181B"},
				BG: &ColorStyle{RGB: "#F4F4F5"},
				HT: 1,
				VT: 2,
			},
			"s_header": {
				FF: "Inter",
				FS: 11,
				BL: 1,
				CL: &ColorStyle{RGB: "#18181B"},
				BG: &ColorStyle{RGB: "#E4E4E7"},
				HT: 2,
				VT: 2,
				BD: &BorderData{
					B: &BorderStyleData{S: 1, CL: &ColorStyle{RGB: "#A1A1AA"}},
				},
			},
			"s_currency": {
				FF: "Inter",
				FS: 11,
				HT: 3,
				N:  &NumFmtStyle{Pattern: "¥#,##0.00"},
			},
			"s_currency_bold": {
				FF: "Inter",
				FS: 11,
				BL: 1,
				HT: 3,
				BG: &ColorStyle{RGB: "#F4F4F5"},
				N:  &NumFmtStyle{Pattern: "¥#,##0.00"},
			},
			"s_percent": {
				FF: "Inter",
				FS: 11,
				HT: 3,
				N:  &NumFmtStyle{Pattern: "0.0%"},
			},
			"s_date": {
				FF: "Inter",
				FS: 11,
				HT: 2,
				N:  &NumFmtStyle{Pattern: "yyyy-mm-dd"},
			},
		},
		SheetOrder: []string{"sheet_rev", "sheet_assumptions"},
		Sheets: map[string]*WorksheetData{
			"sheet_rev": {
				ID:                 "sheet_rev",
				Name:               "营收测算",
				RowCount:           50,
				ColumnCount:        26,
				DefaultColumnWidth: 110,
				DefaultRowHeight:   26,
				Freeze:             &FreezeData{XSplit: 0, YSplit: 2, StartRow: 2, StartColumn: 0},
				MergeData: []MergeRange{
					{StartRow: 0, StartColumn: 0, EndRow: 0, EndColumn: 6},
				},
				ColumnData: map[string]*ColumnData{
					"0": {W: 140},
					"1": {W: 100},
					"2": {W: 120},
					"3": {W: 110},
					"4": {W: 110},
					"5": {W: 110},
					"6": {W: 90},
				},
				RowData: map[string]*RowData{
					"0": {H: 32},
					"1": {H: 28},
				},
				CellData: map[string]map[string]*CellData{
					"0": {
						"0": {V: "2026 Q4 业务线营收与毛利测算表", T: CellTypeString, S: "s_title"},
					},
					"1": {
						"0": {V: "业务线", T: CellTypeString, S: "s_header"},
						"1": {V: "区域", T: CellTypeString, S: "s_header"},
						"2": {V: "预计营收", T: CellTypeString, S: "s_header"},
						"3": {V: "毛利率", T: CellTypeString, S: "s_header"},
						"4": {V: "预计毛利", T: CellTypeString, S: "s_header"},
						"5": {V: "上线日期", T: CellTypeString, S: "s_header"},
						"6": {V: "已审批", T: CellTypeString, S: "s_header"},
					},
					"2": {
						"0": {V: "企业知识引擎", T: CellTypeString},
						"1": {V: "华东", T: CellTypeString},
						"2": {V: 420000.0, T: CellTypeNumber, S: "s_currency"},
						"3": {V: 0.72, T: CellTypeNumber, S: "s_percent"},
						"4": {F: "=ROUND(C3*D3, 2)", V: 302400.0, T: CellTypeNumber, S: "s_currency"},
						"5": {V: "2026-10-15", T: CellTypeString, S: "s_date"},
						"6": {V: true, T: CellTypeBoolean},
					},
					"3": {
						"0": {V: "AI 合同审查套件", T: CellTypeString},
						"1": {V: "华北", T: CellTypeString},
						"2": {V: 310000.0, T: CellTypeNumber, S: "s_currency"},
						"3": {V: 0.68, T: CellTypeNumber, S: "s_percent"},
						"4": {F: "=ROUND(C4*D4, 2)", V: 210800.0, T: CellTypeNumber, S: "s_currency"},
						"5": {V: "2026-11-01", T: CellTypeString, S: "s_date"},
						"6": {V: true, T: CellTypeBoolean},
					},
					"4": {
						"0": {V: "多维表行业模板", T: CellTypeString},
						"1": {V: "华东", T: CellTypeString},
						"2": {V: 185000.0, T: CellTypeNumber, S: "s_currency"},
						"3": {V: 0.78, T: CellTypeNumber, S: "s_percent"},
						"4": {F: "=ROUND(C5*D5, 2)", V: 144300.0, T: CellTypeNumber, S: "s_currency"},
						"5": {V: "2026-11-20", T: CellTypeString, S: "s_date"},
						"6": {V: false, T: CellTypeBoolean},
					},
					"5": {
						"0": {V: "合计 / 均值", T: CellTypeString, S: "s_currency_bold"},
						"1": {V: "全区", T: CellTypeString, S: "s_currency_bold"},
						"2": {F: "=SUM(C3:C5)", V: 915000.0, T: CellTypeNumber, S: "s_currency_bold"},
						"3": {F: "=AVERAGE(D3:D5)", V: 0.7267, T: CellTypeNumber, S: "s_percent"},
						"4": {F: "=SUM(E3:E5)", V: 657500.0, T: CellTypeNumber, S: "s_currency_bold"},
						"5": {F: `=IF(E6>=600000,"达标","待优化")`, V: "达标", T: CellTypeString},
						"6": {F: "=COUNT(C3:C5)", V: 3.0, T: CellTypeNumber},
					},
					"7": {
						"0": {V: "多维表已付款实收（活引用）", T: CellTypeString, S: "s_header"},
						"2": {F: `=FDB_TABLE("orders", "SUM", "amount", "status=paid")`, V: 528000.0, T: CellTypeNumber, S: "s_currency_bold"},
						"3": {F: "=ROUND(C8/C6, 4)", V: 0.577, T: CellTypeNumber, S: "s_percent"},
					},
				},
			},
			"sheet_assumptions": {
				ID:                 "sheet_assumptions",
				Name:               "假设参数",
				RowCount:           50,
				ColumnCount:        26,
				DefaultColumnWidth: 120,
				DefaultRowHeight:   26,
				Freeze:             &FreezeData{XSplit: 0, YSplit: 1, StartRow: 1, StartColumn: 0},
				MergeData:          []MergeRange{},
				CellData: map[string]map[string]*CellData{
					"0": {
						"0": {V: "参数项", T: CellTypeString, S: "s_header"},
						"1": {V: "数值", T: CellTypeString, S: "s_header"},
						"2": {V: "说明", T: CellTypeString, S: "s_header"},
					},
					"1": {
						"0": {V: "目标毛利线", T: CellTypeString},
						"1": {V: 600000.0, T: CellTypeNumber, S: "s_currency"},
						"2": {V: "Q4 经营目标底线", T: CellTypeString},
					},
					"2": {
						"0": {V: "税率", T: CellTypeString},
						"1": {V: 0.06, T: CellTypeNumber, S: "s_percent"},
						"2": {V: "现代服务业增值税率", T: CellTypeString},
					},
				},
			},
		},
		Meta: &WorkbookMeta{
			SpaceSlug: "finance",
			RelPath:   "models/q4-revenue.fdbsheet.json",
			Creator:   "FDBase ext-sheet",
		},
	}
	wb.Normalize()
	return wb
}
