package main

import (
	"fmt"
	"strings"
	"time"
)

const (
	defaultMatrixSlug        = "ext-matrix-extractor"
	defaultMaxWorkers        = 4
	defaultMaxDocuments      = 200
	defaultMaxTasks          = 128
	defaultOutlierZThreshold = 1.5
	defaultSnippetRadius     = 36

	ToolMatrixCreateAndExtract = "matrix.create_and_extract"
	ToolMatrixGet              = "matrix.get_matrix"
	ToolMatrixCompareAndAudit  = "matrix.compare_and_audit"
	ToolMatrixUpdateCell       = "matrix.update_cell"
	ToolMatrixExport           = "matrix.export"

	RiskNone   = "none"
	RiskLow    = "low"
	RiskMedium = "medium"
	RiskHigh   = "high"
)

// PageInput represents one page of text or paragraphs in a source document.
type PageInput struct {
	PageNumber int      `json:"page_number"`
	Text       string   `json:"text,omitempty"`
	Paragraphs []string `json:"paragraphs,omitempty"`
}

// NormalizedText returns the canonical text for a page, joining paragraphs if Text is empty.
func (p PageInput) NormalizedText() string {
	if p.Text != "" {
		return p.Text
	}
	if len(p.Paragraphs) == 0 {
		return ""
	}
	return strings.Join(p.Paragraphs, "\n")
}

// DocumentInput represents a single contract, quotation, customs form, or invoice.
type DocumentInput struct {
	DocID    string            `json:"doc_id"`
	Filename string            `json:"filename,omitempty"`
	Title    string            `json:"title,omitempty"`
	Content  string            `json:"content,omitempty"`
	Pages    []PageInput       `json:"pages,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// NormalizedPages returns 1-based pages with canonical text.
func (d DocumentInput) NormalizedPages() []PageInput {
	if len(d.Pages) == 0 {
		if strings.TrimSpace(d.Content) == "" {
			return nil
		}
		return []PageInput{{PageNumber: 1, Text: d.Content}}
	}
	out := make([]PageInput, len(d.Pages))
	for i, pg := range d.Pages {
		num := pg.PageNumber
		if num <= 0 {
			num = i + 1
		}
		out[i] = PageInput{
			PageNumber: num,
			Text:       pg.NormalizedText(),
			Paragraphs: append([]string(nil), pg.Paragraphs...),
		}
	}
	return out
}

// ColumnSpec defines a single structured field to extract into the matrix.
type ColumnSpec struct {
	Key              string   `json:"key"`
	Title            string   `json:"title,omitempty"`
	Type             string   `json:"type"` // amount|money|percent|tax_rate|date|payment_term|days|clause|penalty|boolean|party_a|buyer|party_b|seller|regex|keyword|text
	Keywords         []string `json:"keywords,omitempty"`
	NegativeKeywords []string `json:"negative_keywords,omitempty"`
	Pattern          string   `json:"pattern,omitempty"`
	CaptureGroup     int      `json:"capture_group,omitempty"`
	Unit             string   `json:"unit,omitempty"`
	Required         bool     `json:"required,omitempty"`
}

// CanonicalType normalizes aliases of supported column types.
func (c ColumnSpec) CanonicalType() string {
	t := strings.ToLower(strings.TrimSpace(c.Type))
	switch t {
	case "", "text", "keyword":
		return "keyword"
	case "amount", "money", "currency", "price":
		return "amount"
	case "percent", "percentage", "tax_rate", "rate":
		return "tax_rate"
	case "date", "effective_date", "delivery_date":
		return "date"
	case "payment_term", "payment_days", "days", "credit_term":
		return "payment_term"
	case "clause", "penalty", "boolean", "liability_cap":
		return "penalty"
	case "party_a", "buyer", "client", "customer":
		return "party_a"
	case "party_b", "seller", "supplier", "vendor":
		return "party_b"
	case "regex", "regexp":
		return "regex"
	default:
		return t
	}
}

// DisplayTitle returns Title or falls back to Key.
func (c ColumnSpec) DisplayTitle() string {
	if s := strings.TrimSpace(c.Title); s != "" {
		return s
	}
	return c.Key
}

// CellValue holds the extracted value and exact source provenance for one (doc, column) cell.
type CellValue struct {
	ColumnKey        string     `json:"column_key"`
	Value            string     `json:"value"`
	NormalizedNumber *float64   `json:"normalized_number,omitempty"`
	Currency         string     `json:"currency,omitempty"`
	ClausePresent    *bool      `json:"clause_present,omitempty"`
	Found            bool       `json:"found"`
	Confidence       float64    `json:"confidence"`
	PageNumber       int        `json:"page_number"`
	CharStart        int        `json:"char_start"`
	CharEnd          int        `json:"char_end"`
	SourceSnippet    string     `json:"source_snippet"`
	ManuallyEdited   bool       `json:"manually_edited,omitempty"`
	EditNote         string     `json:"edit_note,omitempty"`
	EditedBy         string     `json:"edited_by,omitempty"`
	EditedAt         *time.Time `json:"edited_at,omitempty"`
}

// Clone creates an independent deep copy of CellValue.
func (c *CellValue) Clone() *CellValue {
	if c == nil {
		return nil
	}
	cp := *c
	if c.NormalizedNumber != nil {
		v := *c.NormalizedNumber
		cp.NormalizedNumber = &v
	}
	if c.ClausePresent != nil {
		b := *c.ClausePresent
		cp.ClausePresent = &b
	}
	if c.EditedAt != nil {
		t := *c.EditedAt
		cp.EditedAt = &t
	}
	return &cp
}

// MatrixRow represents one document row in the extracted 2D matrix.
type MatrixRow struct {
	DocID     string                `json:"doc_id"`
	Filename  string                `json:"filename"`
	Title     string                `json:"title,omitempty"`
	PageCount int                   `json:"page_count"`
	Cells     map[string]*CellValue `json:"cells"`
	RiskLevel string                `json:"risk_level"`
	Metadata  map[string]string     `json:"metadata,omitempty"`
}

// Clone creates an independent deep copy of MatrixRow.
func (r *MatrixRow) Clone() *MatrixRow {
	if r == nil {
		return nil
	}
	cp := &MatrixRow{
		DocID:     r.DocID,
		Filename:  r.Filename,
		Title:     r.Title,
		PageCount: r.PageCount,
		RiskLevel: r.RiskLevel,
		Cells:     make(map[string]*CellValue, len(r.Cells)),
	}
	for k, cell := range r.Cells {
		cp.Cells[k] = cell.Clone()
	}
	if len(r.Metadata) > 0 {
		cp.Metadata = make(map[string]string, len(r.Metadata))
		for k, v := range r.Metadata {
			cp.Metadata[k] = v
		}
	}
	return cp
}

// ExtractionStats summarizes batch extraction execution metrics.
type ExtractionStats struct {
	DocumentCount  int   `json:"document_count"`
	ColumnCount    int   `json:"column_count"`
	TotalCells     int   `json:"total_cells"`
	ExtractedCells int   `json:"extracted_cells"`
	MissingCells   int   `json:"missing_cells"`
	WorkerCount    int   `json:"worker_count"`
	DurationMS     int64 `json:"duration_ms"`
}

// MatrixTask is the canonical stored matrix task state.
type MatrixTask struct {
	MatrixID    string          `json:"matrix_id"`
	OrgID       string          `json:"org_id,omitempty"`
	SpaceID     string          `json:"space_id,omitempty"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Status      string          `json:"status"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
	Columns     []ColumnSpec    `json:"columns"`
	Rows        []*MatrixRow    `json:"rows"`
	Stats       ExtractionStats `json:"stats"`
	LastAudit   *AuditReport    `json:"last_audit,omitempty"`
}

// Clone returns an isolated deep copy of MatrixTask.
func (m *MatrixTask) Clone() *MatrixTask {
	if m == nil {
		return nil
	}
	cp := &MatrixTask{
		MatrixID:    m.MatrixID,
		OrgID:       m.OrgID,
		SpaceID:     m.SpaceID,
		Name:        m.Name,
		Description: m.Description,
		Status:      m.Status,
		CreatedAt:   m.CreatedAt,
		UpdatedAt:   m.UpdatedAt,
		Stats:       m.Stats,
		Columns:     make([]ColumnSpec, len(m.Columns)),
		Rows:        make([]*MatrixRow, len(m.Rows)),
	}
	for i, col := range m.Columns {
		c := col
		c.Keywords = append([]string(nil), col.Keywords...)
		c.NegativeKeywords = append([]string(nil), col.NegativeKeywords...)
		cp.Columns[i] = c
	}
	for i, row := range m.Rows {
		cp.Rows[i] = row.Clone()
	}
	if m.LastAudit != nil {
		cp.LastAudit = m.LastAudit.Clone()
	}
	return cp
}

// MatrixSummary is a lightweight listing entry for GET /matrices.
type MatrixSummary struct {
	MatrixID      string    `json:"matrix_id"`
	Name          string    `json:"name"`
	Status        string    `json:"status"`
	DocumentCount int       `json:"document_count"`
	ColumnCount   int       `json:"column_count"`
	HighRiskRows  int       `json:"high_risk_rows"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// CreateAndExtractInput is the request payload for matrix.create_and_extract.
type CreateAndExtractInput struct {
	MatrixID    string          `json:"matrix_id,omitempty"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Columns     []ColumnSpec    `json:"columns"`
	Documents   []DocumentInput `json:"documents"`
	Workers     int             `json:"workers,omitempty"`
	AutoAudit   bool            `json:"auto_audit,omitempty"`
	Rules       []RedLineRule   `json:"rules,omitempty"`
}

// RedLineRule defines a custom or built-in risk check over a matrix column.
type RedLineRule struct {
	RuleID      string   `json:"rule_id,omitempty"`
	Name        string   `json:"name,omitempty"`
	ColumnKey   string   `json:"column_key"`
	Operator    string   `json:"operator"` // gt|gte|lt|lte|eq|neq|contains|not_contains|missing|clause_absent|clause_present|exceeds_baseline_pct
	Threshold   *float64 `json:"threshold,omitempty"`
	Baseline    *float64 `json:"baseline,omitempty"`
	TargetValue string   `json:"target_value,omitempty"`
	Severity    string   `json:"severity,omitempty"` // high|medium|low
	Message     string   `json:"message,omitempty"`
}

// CompareAndAuditInput is the request payload for matrix.compare_and_audit.
type CompareAndAuditInput struct {
	MatrixID            string        `json:"matrix_id"`
	Rules               []RedLineRule `json:"rules,omitempty"`
	IncludeDefaultRules *bool         `json:"include_default_rules,omitempty"`
	OutlierZThreshold   *float64      `json:"outlier_z_threshold,omitempty"`
}

// DocMetricRef points to a document's numeric value for min/max comparison.
type DocMetricRef struct {
	DocID            string  `json:"doc_id"`
	Filename         string  `json:"filename"`
	Value            string  `json:"value"`
	NormalizedNumber float64 `json:"normalized_number"`
	PageNumber       int     `json:"page_number"`
}

// OutlierFinding records a numeric cell significantly deviating from peers.
type OutlierFinding struct {
	DocID            string  `json:"doc_id"`
	Filename         string  `json:"filename"`
	Value            string  `json:"value"`
	NormalizedNumber float64 `json:"normalized_number"`
	Mean             float64 `json:"mean"`
	PeerMean         float64 `json:"peer_mean"`
	DeviationPct     float64 `json:"deviation_pct"`
	ZScore           float64 `json:"z_score"`
	Direction        string  `json:"direction"` // above|below
	PageNumber       int     `json:"page_number"`
	SourceSnippet    string  `json:"source_snippet"`
}

// ColumnComparison summarizes cross-document comparison statistics for one column.
type ColumnComparison struct {
	ColumnKey            string              `json:"column_key"`
	ColumnTitle          string              `json:"column_title"`
	ColumnType           string              `json:"column_type"`
	NumericCount         int                 `json:"numeric_count"`
	Min                  *DocMetricRef       `json:"min,omitempty"`
	Max                  *DocMetricRef       `json:"max,omitempty"`
	Mean                 *float64            `json:"mean,omitempty"`
	StdDev               *float64            `json:"std_dev,omitempty"`
	Spread               *float64            `json:"spread,omitempty"`
	SpreadPercent        *float64            `json:"spread_percent,omitempty"`
	Outliers             []OutlierFinding    `json:"outliers,omitempty"`
	DistinctValues       map[string][]string `json:"distinct_values,omitempty"`
	Inconsistent         bool                `json:"inconsistent"`
	InconsistencySummary string              `json:"inconsistency_summary,omitempty"`
}

// RiskFinding represents a triggered red-line rule with exact source provenance.
type RiskFinding struct {
	RuleID           string   `json:"rule_id"`
	RuleName         string   `json:"rule_name"`
	DocID            string   `json:"doc_id"`
	Filename         string   `json:"filename"`
	ColumnKey        string   `json:"column_key"`
	Severity         string   `json:"severity"` // high|medium|low
	Message          string   `json:"message"`
	ActualValue      string   `json:"actual_value"`
	NormalizedNumber *float64 `json:"normalized_number,omitempty"`
	PageNumber       int      `json:"page_number"`
	CharStart        int      `json:"char_start"`
	CharEnd          int      `json:"char_end"`
	SourceSnippet    string   `json:"source_snippet"`
}

// AuditSummary aggregates counts across all findings and comparisons.
type AuditSummary struct {
	TotalFindings       int `json:"total_findings"`
	HighRiskCount       int `json:"high_risk_count"`
	MediumRiskCount     int `json:"medium_risk_count"`
	LowRiskCount        int `json:"low_risk_count"`
	OutlierCount        int `json:"outlier_count"`
	InconsistentColumns int `json:"inconsistent_columns"`
}

// AuditReport is the full output of matrix.compare_and_audit.
type AuditReport struct {
	MatrixID          string             `json:"matrix_id"`
	GeneratedAt       time.Time          `json:"generated_at"`
	DocumentCount     int                `json:"document_count"`
	ColumnComparisons []ColumnComparison `json:"column_comparisons"`
	RiskFindings      []RiskFinding      `json:"risk_findings"`
	RowRiskSummary    map[string]string  `json:"row_risk_summary"`
	Summary           AuditSummary       `json:"summary"`
}

// Clone returns an isolated deep copy of AuditReport.
func (a *AuditReport) Clone() *AuditReport {
	if a == nil {
		return nil
	}
	cp := &AuditReport{
		MatrixID:          a.MatrixID,
		GeneratedAt:       a.GeneratedAt,
		DocumentCount:     a.DocumentCount,
		Summary:           a.Summary,
		ColumnComparisons: make([]ColumnComparison, len(a.ColumnComparisons)),
		RiskFindings:      make([]RiskFinding, len(a.RiskFindings)),
		RowRiskSummary:    make(map[string]string, len(a.RowRiskSummary)),
	}
	for i, cc := range a.ColumnComparisons {
		c := cc
		if cc.Min != nil {
			v := *cc.Min
			c.Min = &v
		}
		if cc.Max != nil {
			v := *cc.Max
			c.Max = &v
		}
		if cc.Mean != nil {
			v := *cc.Mean
			c.Mean = &v
		}
		if cc.StdDev != nil {
			v := *cc.StdDev
			c.StdDev = &v
		}
		if cc.Spread != nil {
			v := *cc.Spread
			c.Spread = &v
		}
		if cc.SpreadPercent != nil {
			v := *cc.SpreadPercent
			c.SpreadPercent = &v
		}
		if len(cc.Outliers) > 0 {
			c.Outliers = append([]OutlierFinding(nil), cc.Outliers...)
		}
		if len(cc.DistinctValues) > 0 {
			c.DistinctValues = make(map[string][]string, len(cc.DistinctValues))
			for k, docs := range cc.DistinctValues {
				c.DistinctValues[k] = append([]string(nil), docs...)
			}
		}
		cp.ColumnComparisons[i] = c
	}
	for i, rf := range a.RiskFindings {
		r := rf
		if rf.NormalizedNumber != nil {
			v := *rf.NormalizedNumber
			r.NormalizedNumber = &v
		}
		cp.RiskFindings[i] = r
	}
	for k, v := range a.RowRiskSummary {
		cp.RowRiskSummary[k] = v
	}
	return cp
}

// UpdateCellInput is the request payload for matrix.update_cell.
type UpdateCellInput struct {
	MatrixID         string   `json:"matrix_id"`
	DocID            string   `json:"doc_id"`
	ColumnKey        string   `json:"column_key"`
	Value            string   `json:"value"`
	NormalizedNumber *float64 `json:"normalized_number,omitempty"`
	Currency         *string  `json:"currency,omitempty"`
	ClausePresent    *bool    `json:"clause_present,omitempty"`
	Confidence       *float64 `json:"confidence,omitempty"`
	PageNumber       *int     `json:"page_number,omitempty"`
	CharStart        *int     `json:"char_start,omitempty"`
	CharEnd          *int     `json:"char_end,omitempty"`
	SourceSnippet    *string  `json:"source_snippet,omitempty"`
	EditNote         string   `json:"edit_note,omitempty"`
	EditedBy         string   `json:"edited_by,omitempty"`
}

// ExportInput is the request payload for matrix.export.
type ExportInput struct {
	MatrixID          string `json:"matrix_id"`
	Format            string `json:"format"` // csv|json|markdown|md
	Filename          string `json:"filename,omitempty"`
	IncludeProvenance *bool  `json:"include_provenance,omitempty"`
	IncludeAudit      *bool  `json:"include_audit,omitempty"`
}

// ExportResult is returned by matrix.export and GET /matrices/{id}/export.
type ExportResult struct {
	MatrixID      string `json:"matrix_id"`
	Format        string `json:"format"`
	Filename      string `json:"filename"`
	MimeType      string `json:"mime_type"`
	HasUTF8BOM    bool   `json:"has_utf8_bom"`
	SizeBytes     int    `json:"size_bytes"`
	SHA256        string `json:"sha256"`
	Content       string `json:"content"`
	ContentBase64 string `json:"content_base64"`
}

func riskRank(level string) int {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case RiskHigh:
		return 3
	case RiskMedium:
		return 2
	case RiskLow:
		return 1
	default:
		return 0
	}
}

func normalizeSeverity(sev string) string {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case RiskHigh, "critical", "error", "red":
		return RiskHigh
	case RiskMedium, "warn", "warning", "amber":
		return RiskMedium
	case RiskLow, "info":
		return RiskLow
	default:
		return RiskHigh
	}
}

func floatPtr(v float64) *float64 { return &v }
func boolPtr(v bool) *bool        { return &v }

func validateMatrixID(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("matrix_id is required")
	}
	if strings.Contains(id, "..") || strings.ContainsAny(id, "/\\\x00\r\n") {
		return fmt.Errorf("matrix_id contains forbidden characters")
	}
	return nil
}
