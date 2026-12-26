package appstorekit

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

// ToneIRDocument is the canonical `tone.blocks/v1` L1 mobile summary document emitted by L2 apps.
type ToneIRDocument struct {
	SchemaVersion string       `json:"schema_version"`
	Title         string       `json:"title,omitempty"`
	Description   string       `json:"description,omitempty"`
	Root          *ToneIRBlock `json:"root,omitempty"`
}

// ToneIRBlock represents a single sanitized Tone IR UI block rendered natively on Web, iOS, and Android.
type ToneIRBlock struct {
	ID          string           `json:"id"`
	Type        string           `json:"type"`
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description,omitempty"`
	Binding     map[string]any   `json:"binding,omitempty"`
	Items       []map[string]any `json:"items,omitempty"`
	Columns     []ToneIRColumn   `json:"columns,omitempty"`
	Rows        [][]any          `json:"rows,omitempty"`
	Chart       *ToneIRChart     `json:"chart,omitempty"`
	Action      map[string]any   `json:"action,omitempty"`
	Props       map[string]any   `json:"props,omitempty"`
	Children    []*ToneIRBlock   `json:"children,omitempty"`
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

// NewMobileSummaryDocument builds a standard `tone.blocks/v1` AppPage mobile summary document.
func NewMobileSummaryDocument(rootID, title, description string, children []*ToneIRBlock) ToneIRDocument {
	cleanTitle := SanitizeToneIRText(title, 64)
	cleanDesc := SanitizeToneIRText(description, 160)
	return ToneIRDocument{
		SchemaVersion: extsdk.ToneBlocksSchemaVersionV1,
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
