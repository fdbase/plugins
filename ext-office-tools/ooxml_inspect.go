package main

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/fdbase/open-office-kit/go/converter"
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

// TemplateLoopSpec is aliased from github.com/fdbase/open-office-kit/go/converter.
type TemplateLoopSpec = converter.TemplateLoopSpec

// InspectTemplateResult is the structured output of office.inspect_template.
type InspectTemplateResult struct {
	Format       string             `json:"format"`
	Variables    []string           `json:"variables"`
	Loops        []TemplateLoopSpec `json:"loops"`
	Conditions   []string           `json:"conditions,omitempty"`
	BlockSlots   []string           `json:"block_slots,omitempty"`
	PartsScanned []string           `json:"parts_scanned"`
}

// InspectOfficeTemplate parses a .docx, .xlsx, or .pptx template via open-office-kit/go/converter
// and extracts all deduplicated {{var}}, {{#rows}}...{{/rows}}, {{#if}}, and {{{slot}}} placeholders.
func InspectOfficeTemplate(raw []byte, filename string, limits ZipLimits) (*InspectTemplateResult, error) {
	if _, err := OpenSafeZip(raw, limits); err != nil {
		return nil, err
	}
	insp, err := converter.InspectOOXMLTemplate(raw, filename, limits.toConverter())
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "xml") || strings.Contains(msg, "doctype") || strings.Contains(msg, "entity") {
			return nil, fmt.Errorf("%w: %v", ErrUnsafeXML, err)
		}
		return nil, err
	}
	loops := insp.Loops
	if loops == nil {
		loops = []TemplateLoopSpec{}
	}
	vars := insp.Variables
	if vars == nil {
		vars = []string{}
	}
	parts := insp.PartsScanned
	if parts == nil {
		parts = []string{}
	}
	return &InspectTemplateResult{
		Format:       insp.Format,
		Variables:    vars,
		Loops:        loops,
		Conditions:   insp.Conditions,
		BlockSlots:   insp.BlockSlots,
		PartsScanned: parts,
	}, nil
}

func detectOfficeFormat(filename string, arch *SafeZipArchive) (string, error) {
	return converter.DetectOOXMLFormat(filename, &converter.SafeZipArchive{
		Files: arch.Files,
		Order: arch.Order,
	})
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


