package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
)

const (
	// RouteWashAndLive recommends washing the document into FDBase living docs/tables/slides.
	RouteWashAndLive = "wash_and_live"
	// RouteWOPIFallback recommends preserving the binary original and opening via ext-office-wopi.
	RouteWOPIFallback = "wopi_fallback"
)

// FidelityWarning describes a single structural or compatibility finding from the triage probe.
type FidelityWarning struct {
	Code     string `json:"code"`
	Severity string `json:"severity"` // "info" | "warning" | "blocker"
	Message  string `json:"message"`
	Part     string `json:"part,omitempty"`
	Count    int    `json:"count,omitempty"`
}

// FidelityMetrics captures quantitative complexity counters extracted from an OOXML package.
type FidelityMetrics struct {
	EntryCount             int     `json:"entry_count"`
	TotalUncompressedBytes int64   `json:"total_uncompressed_bytes"`
	SmartArtCount          int     `json:"smartart_count"`
	DrawingCount           int     `json:"drawing_count"`
	TextboxCount           int     `json:"textbox_count"`
	OLECount               int     `json:"ole_count"`
	ActiveXCount           int     `json:"activex_count"`
	SheetCount             int     `json:"sheet_count"`
	CellCount              int     `json:"cell_count"`
	MergedRangeCount       int     `json:"merged_range_count"`
	MergedCellCount        int     `json:"merged_cell_count"`
	MergedCellRatio        float64 `json:"merged_cell_ratio"`
	FormulaCount           int     `json:"formula_count"`
	FormulaRatio           float64 `json:"formula_ratio"`
	CrossSheetFormulaCount int     `json:"cross_sheet_formula_count"`
	ArrayFormulaCount      int     `json:"array_formula_count"`
	ExternalLinkCount      int     `json:"external_link_count"`
	SlideCount             int     `json:"slide_count"`
	AnimationCount         int     `json:"animation_count"`
	TrackChangesCount      int     `json:"track_changes_count"`
}

// FidelityReport is the deterministic 90/10 triage output of office.inspect_fidelity.
type FidelityReport struct {
	Format           string            `json:"format"`
	RecommendedRoute string            `json:"recommended_route"`
	Score            int               `json:"score"`
	Warnings         []FidelityWarning `json:"warnings"`
	DetectedFeatures []string          `json:"detected_features"`
	Metrics          FidelityMetrics   `json:"metrics"`
	PartsScanned     []string          `json:"parts_scanned"`
}

// InspectOfficeFidelity deterministically scans a .docx, .xlsx, or .pptx archive under
// SafeZipArchive guardrails to classify whether it should follow the 90% wash-and-live
// conversion flow or be routed to the 10% pixel-faithful WOPI fallback.
func InspectOfficeFidelity(raw []byte, filename string, limits ZipLimits) (*FidelityReport, error) {
	arch, err := OpenSafeZip(raw, limits)
	if err != nil {
		return nil, err
	}
	format, err := detectOfficeFormat(filename, arch)
	if err != nil {
		return nil, err
	}

	report := &FidelityReport{
		Format:           format,
		RecommendedRoute: RouteWashAndLive,
		Score:            100,
		Warnings:         []FidelityWarning{},
		DetectedFeatures: []string{},
		PartsScanned:     []string{},
	}

	featureSet := make(map[string]struct{})
	addFeature := func(tag string) {
		featureSet[tag] = struct{}{}
	}
	addWarning := func(w FidelityWarning) {
		report.Warnings = append(report.Warnings, w)
	}

	var totalBytes int64
	sortedEntries := make([]string, 0, len(arch.Files))
	for name, data := range arch.Files {
		sortedEntries = append(sortedEntries, name)
		totalBytes += int64(len(data))
	}
	sort.Strings(sortedEntries)

	report.Metrics.EntryCount = len(sortedEntries)
	report.Metrics.TotalUncompressedBytes = totalBytes

	var (
		hasVBA              bool
		vbaPart             string
		hasSignature        bool
		sigPart             string
		hasExternalTemplate bool
		extTemplatePart     string
	)

	// Phase 1: Package-level structural scan across all ZIP entries.
	for _, name := range sortedEntries {
		lower := strings.ToLower(name)
		if strings.HasSuffix(lower, "vbaproject.bin") || strings.HasSuffix(lower, "vbadata.xml") || strings.Contains(lower, "/vba/") {
			hasVBA = true
			if vbaPart == "" {
				vbaPart = name
			}
		}
		if strings.HasPrefix(lower, "_xmlsignatures/") || strings.HasSuffix(lower, ".sigs") {
			hasSignature = true
			if sigPart == "" {
				sigPart = name
			}
		}
		if strings.Contains(lower, "/activex/") || strings.HasPrefix(lower, "activex/") {
			report.Metrics.ActiveXCount++
		}
		if strings.Contains(lower, "/embeddings/") || strings.HasPrefix(lower, "embeddings/") || strings.HasSuffix(lower, ".ole") {
			report.Metrics.OLECount++
		}
		if strings.Contains(lower, "/diagrams/data") && strings.HasSuffix(lower, ".xml") {
			report.Metrics.SmartArtCount++
		}
		if strings.HasPrefix(lower, "xl/externallinks/") && strings.HasSuffix(lower, ".xml") {
			report.Metrics.ExternalLinkCount++
		}
		if strings.HasSuffix(lower, ".rels") {
			data := arch.Files[name]
			if err := ValidateXMLWellFormed(data); err != nil {
				return nil, fmt.Errorf("invalid xml in %s: %w", name, err)
			}
			if relsHasExternalTemplate(data) {
				hasExternalTemplate = true
				if extTemplatePart == "" {
					extTemplatePart = name
				}
			}
		}
	}

	// Phase 2: Format-specific XML semantic complexity scan.
	switch format {
	case "docx":
		if err := scanDocxFidelityParts(arch, report, &hasExternalTemplate, &extTemplatePart); err != nil {
			return nil, err
		}
	case "xlsx":
		if err := scanXlsxFidelityParts(arch, report); err != nil {
			return nil, err
		}
	case "pptx":
		if err := scanPptxFidelityParts(arch, report); err != nil {
			return nil, err
		}
	}

	// Phase 3: Deterministic 90/10 scoring & routing.
	score := 100
	forceWOPI := false

	if hasSignature {
		addFeature("digital_signature")
		addWarning(FidelityWarning{
			Code:     "digital_signature",
			Severity: "blocker",
			Message:  "Document contains OOXML digital signatures (_xmlsignatures); modifying or washing will invalidate legal signatures. Route to WOPI/read-only vault.",
			Part:     sigPart,
			Count:    1,
		})
		score -= 50
		forceWOPI = true
	}

	if hasVBA {
		addFeature("vba_macro")
		addWarning(FidelityWarning{
			Code:     "vba_macro",
			Severity: "blocker",
			Message:  "Document contains VBA macros (vbaProject.bin); macros cannot execute in living documents. Route to WOPI fallback.",
			Part:     vbaPart,
			Count:    1,
		})
		score -= 45
		forceWOPI = true
	}

	if report.Metrics.ActiveXCount > 0 {
		addFeature("activex_control")
		addWarning(FidelityWarning{
			Code:     "activex_control",
			Severity: "blocker",
			Message:  fmt.Sprintf("Detected %d ActiveX control(s); interactive ActiveX controls require WOPI/native Office fallback.", report.Metrics.ActiveXCount),
			Count:    report.Metrics.ActiveXCount,
		})
		score -= 35
		forceWOPI = true
	}

	if report.Metrics.OLECount > 0 {
		addFeature("ole_embedding")
		addWarning(FidelityWarning{
			Code:     "ole_embedding",
			Severity: "blocker",
			Message:  fmt.Sprintf("Detected %d embedded OLE object(s); binary OLE attachments cannot be edited in living blocks.", report.Metrics.OLECount),
			Count:    report.Metrics.OLECount,
		})
		score -= 30
		forceWOPI = true
	}

	if hasExternalTemplate {
		addFeature("external_template_ref")
		addWarning(FidelityWarning{
			Code:     "external_template_ref",
			Severity: "warning",
			Message:  "Document references an external attachedTemplate relationship; remote templates are stripped for security (MITRE T1221).",
			Part:     extTemplatePart,
			Count:    1,
		})
		score -= 15
	}

	if report.Metrics.SmartArtCount > 0 {
		addFeature("smartart")
		if report.Metrics.SmartArtCount >= 3 {
			addFeature("complex_drawingml")
			addWarning(FidelityWarning{
				Code:     "complex_smartart",
				Severity: "blocker",
				Message:  fmt.Sprintf("Detected %d SmartArt diagrams; high diagram density is better preserved via WOPI fallback.", report.Metrics.SmartArtCount),
				Count:    report.Metrics.SmartArtCount,
			})
			score -= 35
			forceWOPI = true
		} else {
			addWarning(FidelityWarning{
				Code:     "smartart_snapshot",
				Severity: "warning",
				Message:  fmt.Sprintf("Detected %d SmartArt diagram(s); will degrade to opaque preview snapshot with original archived in CAS.", report.Metrics.SmartArtCount),
				Count:    report.Metrics.SmartArtCount,
			})
			score -= 12 * report.Metrics.SmartArtCount
		}
	}

	if report.Metrics.TextboxCount >= 8 {
		addFeature("floating_textboxes")
		addFeature("complex_drawingml")
		addWarning(FidelityWarning{
			Code:     "floating_textboxes_high",
			Severity: "blocker",
			Message:  fmt.Sprintf("Detected %d floating text boxes (<w:txbxContent>); absolute-positioned layout requires WOPI fallback.", report.Metrics.TextboxCount),
			Count:    report.Metrics.TextboxCount,
		})
		score -= 32
		forceWOPI = true
	} else if report.Metrics.TextboxCount >= 2 {
		addFeature("floating_textboxes")
		addWarning(FidelityWarning{
			Code:     "floating_textboxes",
			Severity: "warning",
			Message:  fmt.Sprintf("Detected %d floating text boxes; absolute coordinates will be linearized into semantic blocks.", report.Metrics.TextboxCount),
			Count:    report.Metrics.TextboxCount,
		})
		score -= 10
	}

	if (format == "docx" || format == "xlsx") && report.Metrics.DrawingCount >= 30 {
		addFeature("complex_drawingml")
		addWarning(FidelityWarning{
			Code:     "complex_drawingml",
			Severity: "blocker",
			Message:  fmt.Sprintf("Detected %d DrawingML shapes/objects; high visual layout density recommends WOPI fallback.", report.Metrics.DrawingCount),
			Count:    report.Metrics.DrawingCount,
		})
		score -= 30
		forceWOPI = true
	} else if format == "pptx" && report.Metrics.SlideCount > 0 && report.Metrics.DrawingCount >= 36 && report.Metrics.DrawingCount > report.Metrics.SlideCount*18 {
		addFeature("complex_drawingml")
		addWarning(FidelityWarning{
			Code:     "complex_drawingml",
			Severity: "blocker",
			Message:  fmt.Sprintf("Detected %d shapes across %d slide(s); dense custom DrawingML artwork recommends WOPI fallback.", report.Metrics.DrawingCount, report.Metrics.SlideCount),
			Count:    report.Metrics.DrawingCount,
		})
		score -= 30
		forceWOPI = true
	}

	if report.Metrics.TrackChangesCount > 0 {
		addFeature("track_changes")
		addWarning(FidelityWarning{
			Code:     "track_changes",
			Severity: "warning",
			Message:  fmt.Sprintf("Detected %d Word Track Changes revisions (<w:ins>/<w:del>); fine-grained revision history stays in original CAS file.", report.Metrics.TrackChangesCount),
			Count:    report.Metrics.TrackChangesCount,
		})
		score -= 10
	}

	// XLSX merge & formula density checks.
	if format == "xlsx" {
		if (report.Metrics.MergedCellRatio > 0.30 && report.Metrics.MergedCellCount >= 6) || report.Metrics.MergedRangeCount >= 20 {
			addFeature("high_merge_density")
			addWarning(FidelityWarning{
				Code:     "high_merge_density",
				Severity: "blocker",
				Message:  fmt.Sprintf("Merged cell density is %.1f%% (%d merged ranges / %d merged cells); irregular multi-header sheet should route to WOPI fallback.", report.Metrics.MergedCellRatio*100, report.Metrics.MergedRangeCount, report.Metrics.MergedCellCount),
				Count:    report.Metrics.MergedRangeCount,
			})
			score -= 35
			forceWOPI = true
		} else if report.Metrics.MergedRangeCount > 0 && report.Metrics.MergedCellRatio > 0.15 {
			addFeature("moderate_merge_density")
			addWarning(FidelityWarning{
				Code:     "moderate_merge_density",
				Severity: "warning",
				Message:  fmt.Sprintf("Sheet has %.1f%% merged cells (%d ranges); verify table header alignment after wash.", report.Metrics.MergedCellRatio*100, report.Metrics.MergedRangeCount),
				Count:    report.Metrics.MergedRangeCount,
			})
			score -= 10
		}

		if report.Metrics.ExternalLinkCount > 0 {
			addFeature("external_links")
			addWarning(FidelityWarning{
				Code:     "external_links",
				Severity: "blocker",
				Message:  fmt.Sprintf("Workbook references %d external workbook link(s); cross-file references require WOPI/native Excel.", report.Metrics.ExternalLinkCount),
				Count:    report.Metrics.ExternalLinkCount,
			})
			score -= 30
			forceWOPI = true
		}

		if (report.Metrics.FormulaRatio > 0.50 && report.Metrics.FormulaCount >= 20) || report.Metrics.CrossSheetFormulaCount >= 10 || report.Metrics.ArrayFormulaCount >= 5 {
			addFeature("high_formula_density")
			addWarning(FidelityWarning{
				Code:     "high_formula_density",
				Severity: "blocker",
				Message:  fmt.Sprintf("High formula complexity (%d formulas, %.1f%% ratio, %d cross-sheet, %d array); route to WOPI fallback.", report.Metrics.FormulaCount, report.Metrics.FormulaRatio*100, report.Metrics.CrossSheetFormulaCount, report.Metrics.ArrayFormulaCount),
				Count:    report.Metrics.FormulaCount,
			})
			score -= 30
			forceWOPI = true
		} else if report.Metrics.FormulaCount > 0 && (report.Metrics.FormulaRatio > 0.25 || report.Metrics.CrossSheetFormulaCount > 0) {
			addFeature("formula_heavy")
			addWarning(FidelityWarning{
				Code:     "formula_heavy",
				Severity: "info",
				Message:  fmt.Sprintf("Workbook contains %d formula(s) (%.1f%% of cells); standard formulas are preserved in Workbook IR.", report.Metrics.FormulaCount, report.Metrics.FormulaRatio*100),
				Count:    report.Metrics.FormulaCount,
			})
			score -= 8
		}
	}

	// PPTX animations.
	if format == "pptx" && report.Metrics.AnimationCount > 0 {
		addFeature("pptx_animations")
		if report.Metrics.AnimationCount >= 3 {
			addWarning(FidelityWarning{
				Code:     "pptx_animations_high",
				Severity: "blocker",
				Message:  fmt.Sprintf("Detected %d animated slides (<p:timing>); complex animation timelines require WOPI fallback.", report.Metrics.AnimationCount),
				Count:    report.Metrics.AnimationCount,
			})
			score -= 32
			forceWOPI = true
		} else {
			addWarning(FidelityWarning{
				Code:     "pptx_animations",
				Severity: "warning",
				Message:  fmt.Sprintf("Detected %d animated slide(s); slide animation timelines are flattened during semantic card conversion.", report.Metrics.AnimationCount),
				Count:    report.Metrics.AnimationCount,
			})
			score -= 10
		}
	}

	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}
	report.Score = score

	if forceWOPI || score < 70 {
		report.RecommendedRoute = RouteWOPIFallback
	} else {
		report.RecommendedRoute = RouteWashAndLive
	}

	for tag := range featureSet {
		report.DetectedFeatures = append(report.DetectedFeatures, tag)
	}
	sort.Strings(report.DetectedFeatures)
	sort.Strings(report.PartsScanned)
	return report, nil
}

func scanDocxFidelityParts(arch *SafeZipArchive, report *FidelityReport, hasExtTemplate *bool, extTemplatePart *string) error {
	parts := docxTemplateXMLParts(arch)
	if _, ok := arch.Files["word/settings.xml"]; ok {
		parts = append(parts, "word/settings.xml")
	}

	for _, part := range parts {
		data := arch.Files[part]
		if err := ValidateXMLWellFormed(data); err != nil {
			return fmt.Errorf("invalid xml in %s: %w", part, err)
		}
		report.PartsScanned = append(report.PartsScanned, part)

		dec := xml.NewDecoder(bytes.NewReader(data))
		dec.Strict = true
		dec.Entity = map[string]string{}
		for {
			tok, err := dec.Token()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("parse %s: %w", part, err)
			}
			se, ok := tok.(xml.StartElement)
			if !ok {
				continue
			}
			switch se.Name.Local {
			case "drawing", "pict", "AlternateContent":
				report.Metrics.DrawingCount++
			case "txbxContent":
				report.Metrics.TextboxCount++
			case "ins", "del":
				report.Metrics.TrackChangesCount++
			case "OLEObject", "object":
				report.Metrics.OLECount++
			case "control":
				report.Metrics.ActiveXCount++
			case "attachedTemplate":
				*hasExtTemplate = true
				if *extTemplatePart == "" {
					*extTemplatePart = part
				}
			}
		}
	}
	return nil
}

func scanXlsxFidelityParts(arch *SafeZipArchive, report *FidelityReport) error {
	var sheets, drawings []string
	for name := range arch.Files {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "xl/worksheets/sheet") && strings.HasSuffix(lower, ".xml") {
			sheets = append(sheets, name)
		} else if strings.HasPrefix(lower, "xl/drawings/drawing") && strings.HasSuffix(lower, ".xml") {
			drawings = append(drawings, name)
		}
	}
	sort.Strings(sheets)
	sort.Strings(drawings)
	report.Metrics.SheetCount = len(sheets)

	for _, part := range sheets {
		data := arch.Files[part]
		if err := ValidateXMLWellFormed(data); err != nil {
			return fmt.Errorf("invalid xml in %s: %w", part, err)
		}
		report.PartsScanned = append(report.PartsScanned, part)

		dec := xml.NewDecoder(bytes.NewReader(data))
		dec.Strict = true
		dec.Entity = map[string]string{}
		inFormula := false
		var formulaBuf strings.Builder

		for {
			tok, err := dec.Token()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("parse %s: %w", part, err)
			}
			switch el := tok.(type) {
			case xml.StartElement:
				switch el.Name.Local {
				case "c":
					report.Metrics.CellCount++
				case "f":
					report.Metrics.FormulaCount++
					inFormula = true
					formulaBuf.Reset()
					for _, a := range el.Attr {
						if a.Name.Local == "t" && strings.EqualFold(a.Value, "array") {
							report.Metrics.ArrayFormulaCount++
						}
					}
				case "mergeCell":
					report.Metrics.MergedRangeCount++
					for _, a := range el.Attr {
						if a.Name.Local == "ref" {
							report.Metrics.MergedCellCount += countCellsInA1Range(a.Value)
						}
					}
				case "oleObject":
					report.Metrics.OLECount++
				case "control":
					report.Metrics.ActiveXCount++
				}
			case xml.EndElement:
				if el.Name.Local == "f" && inFormula {
					fText := formulaBuf.String()
					if strings.Contains(fText, "!") {
						report.Metrics.CrossSheetFormulaCount++
					}
					inFormula = false
				}
			case xml.CharData:
				if inFormula {
					formulaBuf.Write(el)
				}
			}
		}
	}

	for _, part := range drawings {
		data := arch.Files[part]
		if err := ValidateXMLWellFormed(data); err != nil {
			return fmt.Errorf("invalid xml in %s: %w", part, err)
		}
		report.PartsScanned = append(report.PartsScanned, part)
		dec := xml.NewDecoder(bytes.NewReader(data))
		dec.Strict = true
		dec.Entity = map[string]string{}
		for {
			tok, err := dec.Token()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("parse %s: %w", part, err)
			}
			if se, ok := tok.(xml.StartElement); ok {
				switch se.Name.Local {
				case "twoCellAnchor", "oneCellAnchor", "absoluteAnchor":
					report.Metrics.DrawingCount++
				}
			}
		}
	}

	denom := report.Metrics.CellCount
	if report.Metrics.MergedCellCount > denom {
		denom = report.Metrics.MergedCellCount
	}
	if denom > 0 {
		report.Metrics.MergedCellRatio = roundFloat4(float64(report.Metrics.MergedCellCount) / float64(denom))
	}
	if report.Metrics.CellCount > 0 {
		report.Metrics.FormulaRatio = roundFloat4(float64(report.Metrics.FormulaCount) / float64(report.Metrics.CellCount))
	}
	return nil
}

func scanPptxFidelityParts(arch *SafeZipArchive, report *FidelityReport) error {
	var slides []string
	for name := range arch.Files {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "ppt/slides/slide") && strings.HasSuffix(lower, ".xml") {
			slides = append(slides, name)
		}
	}
	sort.Strings(slides)
	report.Metrics.SlideCount = len(slides)

	for _, part := range slides {
		data := arch.Files[part]
		if err := ValidateXMLWellFormed(data); err != nil {
			return fmt.Errorf("invalid xml in %s: %w", part, err)
		}
		report.PartsScanned = append(report.PartsScanned, part)

		dec := xml.NewDecoder(bytes.NewReader(data))
		dec.Strict = true
		dec.Entity = map[string]string{}
		inTiming := false
		slideHasAnim := false
		for {
			tok, err := dec.Token()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("parse %s: %w", part, err)
			}
			switch el := tok.(type) {
			case xml.StartElement:
				switch el.Name.Local {
				case "sp", "grpSp", "graphicFrame", "pic":
					report.Metrics.DrawingCount++
				case "timing":
					inTiming = true
				case "anim", "animEffect", "animMotion", "animScale", "animRot", "animClr", "set":
					if inTiming {
						slideHasAnim = true
					}
				case "oleObj":
					report.Metrics.OLECount++
				case "control":
					report.Metrics.ActiveXCount++
				}
			case xml.EndElement:
				if el.Name.Local == "timing" {
					inTiming = false
				}
			}
		}
		if slideHasAnim {
			report.Metrics.AnimationCount++
		}
	}
	return nil
}

func relsHasExternalTemplate(data []byte) bool {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	dec.Entity = map[string]string{}
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "Relationship" {
			continue
		}
		var relType, targetMode string
		for _, a := range se.Attr {
			switch a.Name.Local {
			case "Type":
				relType = a.Value
			case "TargetMode":
				targetMode = a.Value
			}
		}
		if strings.EqualFold(targetMode, "External") && strings.Contains(strings.ToLower(relType), "attachedtemplate") {
			return true
		}
	}
}

// countCellsInA1Range computes the number of cells covered by an A1 range like "A1:C3".
func countCellsInA1Range(ref string) int {
	parts := strings.Split(strings.TrimSpace(ref), ":")
	if len(parts) == 1 {
		if _, _, ok := parseA1CellRef(parts[0]); ok {
			return 1
		}
		return 0
	}
	if len(parts) != 2 {
		return 0
	}
	c1, r1, ok1 := parseA1CellRef(parts[0])
	c2, r2, ok2 := parseA1CellRef(parts[1])
	if !ok1 || !ok2 {
		return 0
	}
	if c2 < c1 {
		c1, c2 = c2, c1
	}
	if r2 < r1 {
		r1, r2 = r2, r1
	}
	area := (c2 - c1 + 1) * (r2 - r1 + 1)
	if area < 0 {
		return 0
	}
	return area
}

// parseA1CellRef parses "B12" or "$B$12" into 0-based (col, row, ok).
func parseA1CellRef(ref string) (int, int, bool) {
	s := strings.ReplaceAll(strings.TrimSpace(ref), "$", "")
	if s == "" {
		return 0, 0, false
	}
	i := 0
	col := 0
	for i < len(s) {
		ch := s[i]
		if ch >= 'a' && ch <= 'z' {
			ch -= 'a' - 'A'
		}
		if ch < 'A' || ch > 'Z' {
			break
		}
		col = col*26 + int(ch-'A'+1)
		i++
	}
	if i == 0 || i >= len(s) {
		return 0, 0, false
	}
	row, err := strconv.Atoi(s[i:])
	if err != nil || row <= 0 {
		return 0, 0, false
	}
	return col - 1, row - 1, true
}

func roundFloat4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
