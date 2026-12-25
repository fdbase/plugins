package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
)

var (
	// Matches {{var}}, {{#loop}}, and {{/loop}} tokens with optional inner whitespace.
	reTemplateToken = regexp.MustCompile(`\{\{\s*(#|/)?\s*([A-Za-z0-9_.-]+)\s*\}\}`)
	// Matches {{#if flag}} conditional open tokens.
	reIfOpenToken = regexp.MustCompile(`\{\{\s*#if\s+([A-Za-z0-9_.-]+)\s*\}\}`)
	// Matches {{/if}} conditional close tokens.
	reIfCloseToken = regexp.MustCompile(`\{\{\s*/if\s*\}\}`)
	// Matches {{{slot}}} structured block slot tokens.
	reBlockSlotToken = regexp.MustCompile(`\{\{\{\s*([A-Za-z0-9_.-]+)\s*\}\}\}`)
)

// TemplateLoopSpec describes a repeating block {{#name}}...{{/name}} and its nested fields.
type TemplateLoopSpec struct {
	Name   string   `json:"name"`
	Fields []string `json:"fields"`
}

// InspectTemplateResult is the structured output of office.inspect_template.
type InspectTemplateResult struct {
	Format       string             `json:"format"`
	Variables    []string           `json:"variables"`
	Loops        []TemplateLoopSpec `json:"loops"`
	Conditions   []string           `json:"conditions,omitempty"`
	BlockSlots   []string           `json:"block_slots,omitempty"`
	PartsScanned []string           `json:"parts_scanned"`
}

// InspectOfficeTemplate parses a .docx, .xlsx, or .pptx template and extracts all deduplicated
// {{var}} scalar placeholders and {{#rows}}...{{/rows}} repeating block specifications.
// It coalesces text across split XML run nodes (<w:r><w:t>, <a:r><a:t>, <r><t>) so placeholders
// broken up by Word/PowerPoint spellcheck or formatting runs are accurately reconstructed.
func InspectOfficeTemplate(raw []byte, filename string, limits ZipLimits) (*InspectTemplateResult, error) {
	arch, err := OpenSafeZip(raw, limits)
	if err != nil {
		return nil, err
	}
	format, err := detectOfficeFormat(filename, arch)
	if err != nil {
		return nil, err
	}

	topVars := make(map[string]struct{})
	loopFields := make(map[string]map[string]struct{})
	condSet := make(map[string]struct{})
	slotSet := make(map[string]struct{})
	var partsScanned []string

	scanLogicalUnits := func(units []string) {
		var loopStack []string
		for _, text := range units {
			if !strings.Contains(text, "{{") {
				continue
			}
			for _, m := range reIfOpenToken.FindAllStringSubmatch(text, -1) {
				condSet[m[1]] = struct{}{}
			}
			for _, m := range reBlockSlotToken.FindAllStringSubmatch(text, -1) {
				slotSet[m[1]] = struct{}{}
			}
			// Strip triple-brace block slots and conditional tokens before scalar/loop extraction.
			cleaned := reBlockSlotToken.ReplaceAllString(text, "")
			cleaned = reIfOpenToken.ReplaceAllString(cleaned, "")
			cleaned = reIfCloseToken.ReplaceAllString(cleaned, "")

			matches := reTemplateToken.FindAllStringSubmatch(cleaned, -1)
			for _, m := range matches {
				kind := m[1]
				name := m[2]
				switch kind {
				case "#":
					if _, exists := loopFields[name]; !exists {
						loopFields[name] = make(map[string]struct{})
					}
					loopStack = append(loopStack, name)
				case "/":
					if name == "if" {
						continue
					}
					for i := len(loopStack) - 1; i >= 0; i-- {
						if loopStack[i] == name {
							loopStack = append(loopStack[:i], loopStack[i+1:]...)
							break
						}
					}
				default:
					if len(loopStack) > 0 {
						cur := loopStack[len(loopStack)-1]
						loopFields[cur][name] = struct{}{}
					} else {
						topVars[name] = struct{}{}
					}
				}
			}
		}
	}

	switch format {
	case "docx":
		targets := docxTemplateXMLParts(arch)
		for _, part := range targets {
			data := arch.Files[part]
			if err := ValidateXMLWellFormed(data); err != nil {
				return nil, fmt.Errorf("invalid xml in %s: %w", part, err)
			}
			units, err := extractWordParagraphTexts(data)
			if err != nil {
				return nil, fmt.Errorf("inspect %s: %w", part, err)
			}
			scanLogicalUnits(units)
			partsScanned = append(partsScanned, part)
		}

	case "xlsx":
		targets := xlsxTemplateXMLParts(arch)
		for _, part := range targets {
			data := arch.Files[part]
			if err := ValidateXMLWellFormed(data); err != nil {
				return nil, fmt.Errorf("invalid xml in %s: %w", part, err)
			}
			units, err := extractXLSXTexts(part, data)
			if err != nil {
				return nil, fmt.Errorf("inspect %s: %w", part, err)
			}
			scanLogicalUnits(units)
			partsScanned = append(partsScanned, part)
		}

	case "pptx":
		targets := pptxTemplateXMLParts(arch)
		for _, part := range targets {
			data := arch.Files[part]
			if err := ValidateXMLWellFormed(data); err != nil {
				return nil, fmt.Errorf("invalid xml in %s: %w", part, err)
			}
			units, err := extractPPTXParagraphTexts(data)
			if err != nil {
				return nil, fmt.Errorf("inspect %s: %w", part, err)
			}
			scanLogicalUnits(units)
			partsScanned = append(partsScanned, part)
		}
	}

	variables := make([]string, 0, len(topVars))
	for v := range topVars {
		variables = append(variables, v)
	}
	sort.Strings(variables)

	loopNames := make([]string, 0, len(loopFields))
	for name := range loopFields {
		loopNames = append(loopNames, name)
	}
	sort.Strings(loopNames)

	loops := make([]TemplateLoopSpec, 0, len(loopNames))
	for _, name := range loopNames {
		fset := loopFields[name]
		fields := make([]string, 0, len(fset))
		for f := range fset {
			fields = append(fields, f)
		}
		sort.Strings(fields)
		loops = append(loops, TemplateLoopSpec{
			Name:   name,
			Fields: fields,
		})
	}

	var conditions []string
	if len(condSet) > 0 {
		conditions = make([]string, 0, len(condSet))
		for c := range condSet {
			conditions = append(conditions, c)
		}
		sort.Strings(conditions)
	}
	var blockSlots []string
	if len(slotSet) > 0 {
		blockSlots = make([]string, 0, len(slotSet))
		for s := range slotSet {
			blockSlots = append(blockSlots, s)
		}
		sort.Strings(blockSlots)
	}

	if partsScanned == nil {
		partsScanned = []string{}
	}

	return &InspectTemplateResult{
		Format:       format,
		Variables:    variables,
		Loops:        loops,
		Conditions:   conditions,
		BlockSlots:   blockSlots,
		PartsScanned: partsScanned,
	}, nil
}

func detectOfficeFormat(filename string, arch *SafeZipArchive) (string, error) {
	if _, ok := arch.Files["word/document.xml"]; ok {
		return "docx", nil
	}
	if _, ok := arch.Files["xl/workbook.xml"]; ok {
		return "xlsx", nil
	}
	if _, ok := arch.Files["ppt/presentation.xml"]; ok {
		return "pptx", nil
	}
	switch strings.ToLower(path.Ext(strings.TrimSpace(filename))) {
	case ".docx":
		return "", errors.New("archive missing word/document.xml")
	case ".xlsx":
		return "", errors.New("archive missing xl/workbook.xml")
	case ".pptx":
		return "", errors.New("archive missing ppt/presentation.xml")
	default:
		return "", errors.New("unsupported OOXML archive: expected .docx, .xlsx, or .pptx")
	}
}

func docxTemplateXMLParts(arch *SafeZipArchive) []string {
	var out []string
	if _, ok := arch.Files["word/document.xml"]; ok {
		out = append(out, "word/document.xml")
	}
	var extras []string
	for name := range arch.Files {
		if !strings.HasSuffix(name, ".xml") {
			continue
		}
		if strings.HasPrefix(name, "word/header") || strings.HasPrefix(name, "word/footer") {
			extras = append(extras, name)
		}
	}
	sort.Strings(extras)
	return append(out, extras...)
}

func xlsxTemplateXMLParts(arch *SafeZipArchive) []string {
	var out []string
	if _, ok := arch.Files["xl/sharedStrings.xml"]; ok {
		out = append(out, "xl/sharedStrings.xml")
	}
	var sheets []string
	for name := range arch.Files {
		if strings.HasPrefix(name, "xl/worksheets/sheet") && strings.HasSuffix(name, ".xml") {
			sheets = append(sheets, name)
		}
	}
	sort.Strings(sheets)
	return append(out, sheets...)
}

func pptxTemplateXMLParts(arch *SafeZipArchive) []string {
	var slides, notes []string
	for name := range arch.Files {
		if !strings.HasSuffix(name, ".xml") {
			continue
		}
		if strings.HasPrefix(name, "ppt/slides/slide") {
			slides = append(slides, name)
		} else if strings.HasPrefix(name, "ppt/notesSlides/notesSlide") {
			notes = append(notes, name)
		}
	}
	sort.Strings(slides)
	sort.Strings(notes)
	return append(slides, notes...)
}

// extractWordParagraphTexts concatenates all <w:t> text runs within each <w:p> paragraph,
// handling nested paragraphs (such as inside text boxes) via a stack of builders.
func extractWordParagraphTexts(data []byte) ([]string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	dec.Entity = map[string]string{}

	var units []string
	var pStack []*strings.Builder
	tDepth := 0

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "p":
				pStack = append(pStack, &strings.Builder{})
			case "t":
				if len(pStack) > 0 {
					tDepth++
				}
			case "tab":
				if len(pStack) > 0 {
					pStack[len(pStack)-1].WriteByte('\t')
				}
			case "br", "cr":
				if len(pStack) > 0 {
					pStack[len(pStack)-1].WriteByte('\n')
				}
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "t":
				if tDepth > 0 {
					tDepth--
				}
			case "p":
				if len(pStack) > 0 {
					sb := pStack[len(pStack)-1]
					pStack = pStack[:len(pStack)-1]
					if s := sb.String(); s != "" {
						units = append(units, s)
					}
				}
			}
		case xml.CharData:
			if tDepth > 0 && len(pStack) > 0 {
				pStack[len(pStack)-1].Write(el)
			}
		}
	}
	return units, nil
}

// extractXLSXTexts extracts logical string units from sharedStrings.xml (<si>) and sheet*.xml (<is> / string <v>).
func extractXLSXTexts(part string, data []byte) ([]string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	dec.Entity = map[string]string{}

	isSharedStrings := part == "xl/sharedStrings.xml"
	var units []string
	var cur *strings.Builder
	inText := false
	inStrCell := false

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "si":
				if isSharedStrings {
					cur = &strings.Builder{}
				}
			case "is":
				if !isSharedStrings {
					cur = &strings.Builder{}
				}
			case "c":
				inStrCell = false
				for _, attr := range el.Attr {
					if attr.Name.Local == "t" && (attr.Value == "str" || attr.Value == "inlineStr") {
						inStrCell = true
					}
				}
			case "t":
				if cur != nil {
					inText = true
				}
			case "v":
				if !isSharedStrings && inStrCell {
					cur = &strings.Builder{}
					inText = true
				}
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "t":
				inText = false
			case "v":
				if !isSharedStrings && inStrCell && cur != nil {
					if s := cur.String(); s != "" {
						units = append(units, s)
					}
					cur = nil
					inText = false
				}
			case "c":
				inStrCell = false
			case "si", "is":
				if cur != nil {
					if s := cur.String(); s != "" {
						units = append(units, s)
					}
					cur = nil
					inText = false
				}
			}
		case xml.CharData:
			if inText && cur != nil {
				cur.Write(el)
			}
		}
	}
	return units, nil
}

// extractPPTXParagraphTexts concatenates all <a:t> runs inside each DrawingML <a:p> paragraph.
func extractPPTXParagraphTexts(data []byte) ([]string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	dec.Entity = map[string]string{}

	var units []string
	var pStack []*strings.Builder
	tDepth := 0

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "p":
				pStack = append(pStack, &strings.Builder{})
			case "t":
				if len(pStack) > 0 {
					tDepth++
				}
			case "br":
				if len(pStack) > 0 {
					pStack[len(pStack)-1].WriteByte('\n')
				}
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "t":
				if tDepth > 0 {
					tDepth--
				}
			case "p":
				if len(pStack) > 0 {
					sb := pStack[len(pStack)-1]
					pStack = pStack[:len(pStack)-1]
					if s := sb.String(); s != "" {
						units = append(units, s)
					}
				}
			}
		case xml.CharData:
			if tDepth > 0 && len(pStack) > 0 {
				pStack[len(pStack)-1].Write(el)
			}
		}
	}
	return units, nil
}
