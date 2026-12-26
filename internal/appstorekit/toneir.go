package appstorekit

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

// ToneIRDocument is the canonical `tone.blocks/v1` or `tone.blocks/v2` mobile summary document emitted by L2 apps.
type ToneIRDocument struct {
	SchemaVersion string       `json:"schema_version"`
	Title         string       `json:"title,omitempty"`
	Description   string       `json:"description,omitempty"`
	Root          *ToneIRBlock `json:"root,omitempty"`
}

// ToneIRBlock represents a single sanitized Tone IR UI block rendered natively on Web, iOS, and Android.
// Under `tone.blocks/v2`, blocks may additionally carry declarative `data_query` and `action_submit` bindings.
type ToneIRBlock struct {
	ID           string                   `json:"id"`
	Type         string                   `json:"type"`
	Title        string                   `json:"title,omitempty"`
	Description  string                   `json:"description,omitempty"`
	Binding      map[string]any           `json:"binding,omitempty"`
	DataQuery    *extsdk.ToneDataQuery    `json:"data_query,omitempty"`
	ActionSubmit *extsdk.ToneActionSubmit `json:"action_submit,omitempty"`
	Items        []map[string]any         `json:"items,omitempty"`
	Columns      []ToneIRColumn           `json:"columns,omitempty"`
	Rows         [][]any                  `json:"rows,omitempty"`
	Chart        *ToneIRChart             `json:"chart,omitempty"`
	Action       map[string]any           `json:"action,omitempty"`
	Props        map[string]any           `json:"props,omitempty"`
	Children     []*ToneIRBlock           `json:"children,omitempty"`
}

// ToneIRColumn defines a DataGridBlock column.
type ToneIRColumn struct {
	FieldKey string `json:"field_key"`
	Label    string `json:"label"`
}

// ToneIRChart defines a ChartBlock series payload.
type ToneIRChart struct {
	ChartType string             `json:"chart_type"`
	Data      []ToneIRChartPoint `json:"data"`
}

// ToneIRChartPoint defines a single chart data point.
type ToneIRChartPoint struct {
	Label string  `json:"label"`
	Value float64 `json:"value"`
}

var (
	reToneUnsafeScheme = regexp.MustCompile(`(?i)\b(javascript|vbscript)\s*:`)
	reToneUnsafeData   = regexp.MustCompile(`(?i)\bdata\s*:\s*(text/html|image/svg\+xml|application/xhtml\+xml)`)
	reToneUnsafeEvent  = regexp.MustCompile(`(?i)(^|[\s"'` + "`" + `</;])on([a-z]{2,24})\s*=`)
	reToneUnsafeAttr   = regexp.MustCompile(`(?i)\b(srcdoc\s*=|expression\s*\()`)
)

// SanitizeToneIRText strips control characters, HTML angle brackets, unsafe schemes/event attributes,
// enforces extsdk.HasUnsafeToneIRPayload, and truncates safely on rune boundaries.
func SanitizeToneIRText(raw string, maxRunes int) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' || r == ' ' {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		if unicode.IsControl(r) || r == '<' || r == '>' {
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	clean := strings.TrimSpace(b.String())
	clean = reToneUnsafeScheme.ReplaceAllString(clean, "[blocked]:")
	clean = reToneUnsafeData.ReplaceAllString(clean, "[blocked]")
	clean = reToneUnsafeEvent.ReplaceAllString(clean, "${1}on_${2}:")
	clean = reToneUnsafeAttr.ReplaceAllString(clean, "[blocked]")
	if extsdk.HasUnsafeToneIRPayload(clean) {
		clean = "[sanitized]"
	}
	if maxRunes > 0 {
		runes := []rune(clean)
		if len(runes) > maxRunes {
			if maxRunes <= 1 {
				return string(runes[:maxRunes])
			}
			return string(runes[:maxRunes-1]) + "…"
		}
	}
	return clean
}

// MetricItem creates a sanitized MetricStrip or PropertyDrawer item.
func MetricItem(fieldKey, label, value string) map[string]any {
	return map[string]any{
		"field_key": fieldKey,
		"label":     SanitizeToneIRText(label, 48),
		"value":     SanitizeToneIRText(value, 120),
	}
}

// RequestedToneIRSchema parses a URL query string (e.g. "schema=v2" or "schema=tone.blocks/v2")
// and returns extsdk.ToneBlocksSchemaVersionV2 when v2 is explicitly requested, or
// extsdk.ToneBlocksSchemaVersionV1 by default for full backwards compatibility.
func RequestedToneIRSchema(rawQuery string) string {
	if strings.TrimSpace(rawQuery) == "" {
		return extsdk.ToneBlocksSchemaVersionV1
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return extsdk.ToneBlocksSchemaVersionV1
	}
	switch strings.ToLower(strings.TrimSpace(q.Get("schema"))) {
	case "v2", "2", extsdk.ToneBlocksSchemaVersionV2:
		return extsdk.ToneBlocksSchemaVersionV2
	default:
		return extsdk.ToneBlocksSchemaVersionV1
	}
}

// IsToneIRV2 reports whether rawQuery requests `tone.blocks/v2`.
func IsToneIRV2(rawQuery string) bool {
	return RequestedToneIRSchema(rawQuery) == extsdk.ToneBlocksSchemaVersionV2
}

// NewMobileSummaryDocument builds a standard `tone.blocks/v1` AppPage mobile summary document.
func NewMobileSummaryDocument(rootID, title, description string, children []*ToneIRBlock) ToneIRDocument {
	return NewMobileSummaryDocumentForSchema(extsdk.ToneBlocksSchemaVersionV1, rootID, title, description, children)
}

// NewMobileSummaryDocumentV2 builds a `tone.blocks/v2` AppPage mobile summary document supporting
// declarative `data_query` and `action_submit` block bindings.
func NewMobileSummaryDocumentV2(rootID, title, description string, children []*ToneIRBlock) ToneIRDocument {
	return NewMobileSummaryDocumentForSchema(extsdk.ToneBlocksSchemaVersionV2, rootID, title, description, children)
}

// NewMobileSummaryDocumentForSchema builds an AppPage mobile summary document using the requested schema version
// (defaulting to `tone.blocks/v1` unless `tone.blocks/v2` is specified).
func NewMobileSummaryDocumentForSchema(schemaVersion, rootID, title, description string, children []*ToneIRBlock) ToneIRDocument {
	sv := extsdk.ToneBlocksSchemaVersionV1
	if strings.EqualFold(strings.TrimSpace(schemaVersion), extsdk.ToneBlocksSchemaVersionV2) ||
		strings.EqualFold(strings.TrimSpace(schemaVersion), "v2") {
		sv = extsdk.ToneBlocksSchemaVersionV2
	}
	cleanTitle := SanitizeToneIRText(title, 64)
	cleanDesc := SanitizeToneIRText(description, 160)
	return ToneIRDocument{
		SchemaVersion: sv,
		Title:         cleanTitle,
		Description:   cleanDesc,
		Root: &ToneIRBlock{
			ID:          rootID,
			Type:        "AppPage",
			Title:       cleanTitle,
			Description: cleanDesc,
			Children:    children,
		},
	}
}

// ValidateToneIRDocument serializes doc and validates it against extsdk.ValidateToneIRDocument
// (covering both `tone.blocks/v1` and `tone.blocks/v2` including declarative data_query/action_submit rules).
func ValidateToneIRDocument(doc ToneIRDocument) (int, error) {
	raw, err := json.Marshal(doc)
	if err != nil {
		return 0, err
	}
	return extsdk.ValidateToneIRDocument(raw)
}

// UpgradeMobileSummaryToV2 upgrades an existing ToneIRDocument to `tone.blocks/v2`, attaches
// a declarative DataQuery to the first matching data block (or root) and appends/attaches a
// declarative ActionSubmit block when provided, validating the resulting document via extsdk.ValidateToneIRDocument.
func UpgradeMobileSummaryToV2(
	doc ToneIRDocument,
	dataQuery *extsdk.ToneDataQuery,
	actionBlockID, actionTitle string,
	actionSubmit *extsdk.ToneActionSubmit,
) (ToneIRDocument, error) {
	doc.SchemaVersion = extsdk.ToneBlocksSchemaVersionV2
	if doc.Root == nil {
		doc.Root = &ToneIRBlock{
			ID:          "mobile_root",
			Type:        "AppPage",
			Title:       doc.Title,
			Description: doc.Description,
		}
	}
	if dataQuery != nil {
		attached := false
		for _, ch := range doc.Root.Children {
			if ch == nil {
				continue
			}
			if ch.Type == "DataGridBlock" || ch.Type == "MetricStrip" || ch.Type == "ChartBlock" {
				if ch.DataQuery == nil {
					dqCopy := *dataQuery
					ch.DataQuery = &dqCopy
					attached = true
					break
				}
			}
		}
		if !attached {
			dqCopy := *dataQuery
			doc.Root.DataQuery = &dqCopy
		}
	}
	if actionSubmit != nil {
		asCopy := *actionSubmit
		if strings.TrimSpace(actionBlockID) == "" {
			actionBlockID = "mobile_v2_action"
		}
		title := SanitizeToneIRText(actionTitle, 48)
		if title == "" {
			title = "Quick Action"
		}
		doc.Root.Children = append(doc.Root.Children, &ToneIRBlock{
			ID:           actionBlockID,
			Type:         "FormBlock",
			Title:        title,
			ActionSubmit: &asCopy,
		})
	}
	if _, err := ValidateToneIRDocument(doc); err != nil {
		return ToneIRDocument{}, err
	}
	return doc, nil
}
