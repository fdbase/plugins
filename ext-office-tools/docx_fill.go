package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// DocxBlockSpec describes a structured document block to inject into a .docx master template,
// inheriting paragraph styles from the template's word/styles.xml.
type DocxBlockSpec struct {
	Type    string   `json:"type"`               // "heading" | "paragraph" | "bullet_list" | "ordered_list" | "callout" | "divider"
	Level   int      `json:"level,omitempty"`    // Heading level 1..6
	StyleID string   `json:"style_id,omitempty"` // Optional explicit styles.xml styleId override
	Title   string   `json:"title,omitempty"`    // Optional title for callout blocks
	Variant string   `json:"variant,omitempty"`  // NOTE | TIP | WARNING | CAUTION
	Text    string   `json:"text,omitempty"`     // Paragraph / heading / callout body text
	Items   []string `json:"items,omitempty"`    // List items for bullet_list / ordered_list
}

// DocxFillRequest defines inputs for filling a .docx template.
type DocxFillRequest struct {
	Values       map[string]string              // Top-level scalar {{key}} replacements
	Tables       map[string][]map[string]string // Repeating row blocks {{#table}}...{{/table}}
	Conditions   map[string]bool                // Optional explicit boolean flags for {{#if flag}}...{{/if}}
	BlockSlots   map[string][]DocxBlockSpec     // Structured blocks injected at {{{slot}}} (or {{slot}}) paragraphs
	AppendBlocks []DocxBlockSpec                // Structured blocks appended to word/document.xml before <w:sectPr>
	ReplaceBody  bool                           // When true with AppendBlocks, replaces existing <w:body> content before <w:sectPr>
}

// DocxFillStats reports replacement statistics from FillDocxTemplate.
type DocxFillStats struct {
	PartsModified       []string       `json:"parts_modified"`
	ReplacedCount       int            `json:"replaced_count"`
	TablesExpanded      map[string]int `json:"tables_expanded"`
	ConditionsEvaluated int            `json:"conditions_evaluated,omitempty"`
	BlocksInjected      int            `json:"blocks_injected,omitempty"`
}

// FillDocxTemplate opens a .docx template under Zip-Bomb guardrails, coalesces split Word XML runs
// (<w:r><w:t>), evaluates conditional blocks ({{#if flag}}...{{/if}}), expands repeating table rows
// ({{#rows}}...{{/rows}}), injects structured paragraph/list/heading/callout blocks inheriting master
// styles.xml definitions, replaces scalar placeholders across word/document.xml, word/header*.xml,
// and word/footer*.xml while preserving styles, and validates every modified XML part before repacking.
func FillDocxTemplate(raw []byte, req DocxFillRequest, limits ZipLimits) ([]byte, *DocxFillStats, error) {
	arch, err := OpenSafeZip(raw, limits)
	if err != nil {
		return nil, nil, err
	}
	if _, ok := arch.Files["word/document.xml"]; !ok {
		return nil, nil, errors.New("invalid .docx archive: missing word/document.xml")
	}

	var catalog *docxStyleCatalog
	if stylesRaw, ok := arch.Files["word/styles.xml"]; ok {
		if err := ValidateXMLWellFormed(stylesRaw); err != nil {
			return nil, nil, fmt.Errorf("invalid template xml in word/styles.xml: %w", err)
		}
		catalog = parseDocxStyleCatalog(stylesRaw)
	} else {
		catalog = &docxStyleCatalog{byID: map[string]string{}, byLowerName: map[string]string{}}
	}

	stats := &DocxFillStats{
		PartsModified:  []string{},
		TablesExpanded: make(map[string]int),
	}

	parts := docxTemplateXMLParts(arch)
	for _, part := range parts {
		orig := arch.Files[part]
		if err := ValidateXMLWellFormed(orig); err != nil {
			return nil, nil, fmt.Errorf("invalid template xml in %s: %w", part, err)
		}

		updated, partReplaced, expanded, condCount, blockCount := transformWordXMLPartV2(string(orig), part == "word/document.xml", req, catalog)
		for k, v := range expanded {
			stats.TablesExpanded[k] += v
		}
		stats.ReplacedCount += partReplaced
		stats.ConditionsEvaluated += condCount
		stats.BlocksInjected += blockCount

		if updated != string(orig) {
			updatedBytes := []byte(updated)
			if err := ValidateXMLWellFormed(updatedBytes); err != nil {
				return nil, nil, fmt.Errorf("generated malformed xml in %s: %w", part, err)
			}
			arch.Files[part] = updatedBytes
			stats.PartsModified = append(stats.PartsModified, part)
		}
	}

	sort.Strings(stats.PartsModified)
	out, err := arch.WriteArchive()
	if err != nil {
		return nil, nil, err
	}
	return out, stats, nil
}

type xmlSpan struct {
	start    int // start of <tag ...>
	openEnd  int // byte immediately after opening '>'
	closePos int // start of </tag>
	end      int // byte immediately after closing '>'
}

// findTopLevelTagSpans returns all top-level (non-nested) <tagName ...>...</tagName> spans in src.
// It safely skips XML comments, CDATA sections, quoted attributes, self-closing tags, and
// prefix-colliding tag names (e.g. <w:pPr> when searching for <w:p>, or <w:trPr> for <w:tr>).
func findTopLevelTagSpans(src, tagName string) []xmlSpan {
	var spans []xmlSpan
	openPrefix := "<" + tagName
	closeTag := "</" + tagName + ">"
	n := len(src)

	depth := 0
	var cur xmlSpan

	for i := 0; i < n; {
		if src[i] != '<' {
			i++
			continue
		}
		// Skip XML comments <!-- ... -->
		if strings.HasPrefix(src[i:], "<!--") {
			if end := strings.Index(src[i+4:], "-->"); end >= 0 {
				i += 4 + end + 3
				continue
			}
			break
		}
		// Skip CDATA <![CDATA[ ... ]]>
		if strings.HasPrefix(src[i:], "<![CDATA[") {
			if end := strings.Index(src[i+9:], "]]>"); end >= 0 {
				i += 9 + end + 3
				continue
			}
			break
		}
		// Closing tag </tagName>
		if strings.HasPrefix(src[i:], closeTag) {
			if depth > 0 {
				depth--
				if depth == 0 {
					cur.closePos = i
					cur.end = i + len(closeTag)
					spans = append(spans, cur)
				}
			}
			i += len(closeTag)
			continue
		}
		// Potential opening tag <tagName
		if strings.HasPrefix(src[i:], openPrefix) {
			nextIdx := i + len(openPrefix)
			if nextIdx < n && isTagNameBoundary(src[nextIdx]) {
				tagEnd, selfClosing := scanOpenTagEnd(src, nextIdx)
				if tagEnd < 0 {
					break
				}
				if !selfClosing {
					if depth == 0 {
						cur = xmlSpan{start: i, openEnd: tagEnd}
					}
					depth++
				}
				i = tagEnd
				continue
			}
		}
		// Advance past any other tag cleanly (respecting quotes)
		tagEnd, _ := scanOpenTagEnd(src, i+1)
		if tagEnd < 0 {
			break
		}
		i = tagEnd
	}
	return spans
}

func isTagNameBoundary(c byte) bool {
	return c == '>' || c == '/' || c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// scanOpenTagEnd scans from inside a tag starting at pos until its closing '>',
// skipping single- and double-quoted attribute values. Returns index immediately after '>'
// and whether the tag was self-closing ("/>").
func scanOpenTagEnd(src string, pos int) (int, bool) {
	n := len(src)
	var quote byte
	for i := pos; i < n; i++ {
		c := src[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '>' {
			selfClosing := i > pos && src[i-1] == '/'
			return i + 1, selfClosing
		}
	}
	return -1, false
}

func transformWordXMLPartV2(src string, isMainDocument bool, req DocxFillRequest, catalog *docxStyleCatalog) (string, int, map[string]int, int, int) {
	totalReplaced := 0
	expandedTables := make(map[string]int)
	condEvaluated := 0
	blocksInjected := 0
	out := src

	// Phase 0: Evaluate {{#if flag}}...{{/if}} conditional blocks (table rows, multi-paragraph, inline).
	if strings.Contains(out, "{{") {
		var c int
		out, c = evaluateWordConditionals(out, req.Conditions, req.Values)
		condEvaluated += c
	}

	// Phase 1: Expand repeating table rows ({{#rows}}...{{/rows}}) within <w:tbl> elements.
	out, tblReplaced := expandWordTableLoops(out, req.Values, req.Tables, expandedTables)
	totalReplaced += tblReplaced

	// Phase 2: Inject structured block slots ({{{slot}}} or {{slot}} when declared in BlockSlots).
	if len(req.BlockSlots) > 0 && strings.Contains(out, "{{") {
		var bCount int
		out, bCount = injectWordBlockSlots(out, req.BlockSlots, catalog)
		blocksInjected += bCount
		totalReplaced += bCount
	}

	// Phase 3: Replace remaining scalar {{var}} placeholders across all <w:p> paragraphs.
	out, paraReplaced := replaceParagraphsInWordXML(out, func(kind, key string) (string, bool) {
		if kind != "" {
			return "", false
		}
		val, ok := req.Values[key]
		return val, ok
	})
	totalReplaced += paraReplaced

	// Phase 4: Append or replace body with structured blocks on word/document.xml, preserving <w:sectPr>.
	if isMainDocument && len(req.AppendBlocks) > 0 {
		var bCount int
		out, bCount = appendWordBodyBlocks(out, req.AppendBlocks, req.ReplaceBody, catalog)
		blocksInjected += bCount
	}

	return out, totalReplaced, expandedTables, condEvaluated, blocksInjected
}

func expandWordTableLoops(src string, values map[string]string, tables map[string][]map[string]string, expandedCounts map[string]int) (string, int) {
	if len(tables) == 0 {
		return src, 0
	}
	tblSpans := findTopLevelTagSpans(src, "w:tbl")
	if len(tblSpans) == 0 {
		return src, 0
	}

	var b strings.Builder
	b.Grow(len(src))
	cursor := 0
	totalReplaced := 0

	for _, tbl := range tblSpans {
		b.WriteString(src[cursor:tbl.openEnd])
		inner := src[tbl.openEnd:tbl.closePos]
		// Recursively handle nested tables inside cells first? Wait: top-level rows of this table:
		newInner, rep := expandRowsInTableBody(inner, values, tables, expandedCounts)
		totalReplaced += rep
		b.WriteString(newInner)
		b.WriteString(src[tbl.closePos:tbl.end])
		cursor = tbl.end
	}
	b.WriteString(src[cursor:])
	return b.String(), totalReplaced
}

func expandRowsInTableBody(tblInner string, values map[string]string, tables map[string][]map[string]string, expandedCounts map[string]int) (string, int) {
	trSpans := findTopLevelTagSpans(tblInner, "w:tr")
	if len(trSpans) == 0 {
		return tblInner, 0
	}

	var b strings.Builder
	b.Grow(len(tblInner))
	cursor := 0
	totalReplaced := 0

	for i := 0; i < len(trSpans); i++ {
		tr := trSpans[i]
		trXML := tblInner[tr.start:tr.end]
		rowText := collectWordPlainText(trXML)

		openName, hasOpen := findLoopOpen(rowText)
		if !hasOpen {
			// Recurse into nested tables inside this row if any exist.
			if strings.Contains(trXML, "<w:tbl") {
				b.WriteString(tblInner[cursor:tr.start])
				nested, rep := expandWordTableLoops(trXML, values, tables, expandedCounts)
				totalReplaced += rep
				b.WriteString(nested)
				cursor = tr.end
			}
			continue
		}

		rows, hasData := tables[openName]
		if !hasData {
			continue
		}

		// Pattern A: Both {{#name}} and {{/name}} appear inside this single <w:tr>.
		if hasLoopClose(rowText, openName) {
			b.WriteString(tblInner[cursor:tr.start])
			cleanedRow, _ := stripLoopMarkersInWordXML(trXML, openName)
			for _, rowMap := range rows {
				filled, rep := replaceParagraphsInWordXML(cleanedRow, makeRowLookup(rowMap, values))
				totalReplaced += rep
				b.WriteString(filled)
			}
			expandedCounts[openName] += len(rows)
			cursor = tr.end
			continue
		}

		// Pattern B: {{#name}} in row i, {{/name}} in a subsequent row j.
		closeIdx := -1
		for j := i + 1; j < len(trSpans); j++ {
			if hasLoopClose(collectWordPlainText(tblInner[trSpans[j].start:trSpans[j].end]), openName) {
				closeIdx = j
				break
			}
		}
		if closeIdx < 0 {
			continue
		}

		b.WriteString(tblInner[cursor:tr.start])

		openRowStripped, _ := stripLoopMarkersInWordXML(trXML, openName)
		closeRowXML := tblInner[trSpans[closeIdx].start:trSpans[closeIdx].end]
		closeRowStripped, _ := stripLoopMarkersInWordXML(closeRowXML, openName)

		openPureMarker := strings.TrimSpace(collectWordPlainText(openRowStripped)) == ""
		closePureMarker := strings.TrimSpace(collectWordPlainText(closeRowStripped)) == ""

		var templateBlock string
		if openPureMarker && closePureMarker {
			// Repeat only the rows strictly between the marker rows.
			templateBlock = tblInner[tr.end:trSpans[closeIdx].start]
		} else {
			var tb strings.Builder
			tb.WriteString(openRowStripped)
			tb.WriteString(tblInner[tr.end:trSpans[closeIdx].start])
			tb.WriteString(closeRowStripped)
			templateBlock = tb.String()
		}

		for _, rowMap := range rows {
			filled, rep := replaceParagraphsInWordXML(templateBlock, makeRowLookup(rowMap, values))
			totalReplaced += rep
			b.WriteString(filled)
		}
		expandedCounts[openName] += len(rows)
		cursor = trSpans[closeIdx].end
		i = closeIdx
	}

	b.WriteString(tblInner[cursor:])
	return b.String(), totalReplaced
}

func makeRowLookup(rowMap, fallback map[string]string) func(kind, key string) (string, bool) {
	return func(kind, key string) (string, bool) {
		if kind != "" {
			return "", false
		}
		if rowMap != nil {
			if v, ok := rowMap[key]; ok {
				return v, true
			}
		}
		if fallback != nil {
			if v, ok := fallback[key]; ok {
				return v, true
			}
		}
		return "", false
	}
}

func findLoopOpen(text string) (string, bool) {
	matches := reTemplateToken.FindAllStringSubmatch(text, -1)
	for _, m := range matches {
		if m[1] == "#" {
			return m[2], true
		}
	}
	return "", false
}

func hasLoopClose(text, name string) bool {
	matches := reTemplateToken.FindAllStringSubmatch(text, -1)
	for _, m := range matches {
		if m[1] == "/" && m[2] == name {
			return true
		}
	}
	return false
}

func stripLoopMarkersInWordXML(src, loopName string) (string, int) {
	return replaceParagraphsInWordXML(src, func(kind, key string) (string, bool) {
		if (kind == "#" || kind == "/") && key == loopName {
			return "", true
		}
		return "", false
	})
}

func collectWordPlainText(xmlFragment string) string {
	tSpans := findTopLevelTagSpans(xmlFragment, "w:t")
	if len(tSpans) == 0 {
		return ""
	}
	var b strings.Builder
	for _, sp := range tSpans {
		b.WriteString(unescapeXMLText(xmlFragment[sp.openEnd:sp.closePos]))
	}
	return b.String()
}

type textRunSeg struct {
	span       xmlSpan
	text       string
	plainStart int
	plainEnd   int
	modified   bool
}

// replaceParagraphsInWordXML scans every <w:p> (including nested <w:p> inside text boxes),
// coalesces split <w:t> runs within each paragraph, applies replacer to matched tokens,
// preserves original <w:rPr> styling & namespaces, and escapes replacement text safely.
func replaceParagraphsInWordXML(src string, replacer func(kind, key string) (string, bool)) (string, int) {
	pSpans := findTopLevelTagSpans(src, "w:p")
	if len(pSpans) == 0 {
		return src, 0
	}

	var b strings.Builder
	b.Grow(len(src))
	cursor := 0
	totalReplaced := 0

	for _, p := range pSpans {
		b.WriteString(src[cursor:p.openEnd])
		inner := src[p.openEnd:p.closePos]
		newInner, rep := replaceSingleParagraphInner(inner, replacer)
		totalReplaced += rep
		b.WriteString(newInner)
		b.WriteString(src[p.closePos:p.end])
		cursor = p.end
	}
	b.WriteString(src[cursor:])
	return b.String(), totalReplaced
}

func replaceSingleParagraphInner(inner string, replacer func(kind, key string) (string, bool)) (string, int) {
	totalReplaced := 0

	// If there are nested <w:p> elements (e.g. inside <w:txbxContent>), process them first
	// while keeping their byte ranges excluded from the outer paragraph's <w:t> list.
	nestedPSpans := findTopLevelTagSpans(inner, "w:p")
	if len(nestedPSpans) > 0 {
		var nb strings.Builder
		nb.Grow(len(inner))
		cur := 0
		for _, np := range nestedPSpans {
			nb.WriteString(inner[cur:np.openEnd])
			updated, rep := replaceSingleParagraphInner(inner[np.openEnd:np.closePos], replacer)
			totalReplaced += rep
			nb.WriteString(updated)
			nb.WriteString(inner[np.closePos:np.end])
			cur = np.end
		}
		nb.WriteString(inner[cur:])
		inner = nb.String()
		nestedPSpans = findTopLevelTagSpans(inner, "w:p")
	}

	allTSpans := findTopLevelTagSpans(inner, "w:t")
	if len(allTSpans) == 0 {
		return inner, totalReplaced
	}

	// Filter out <w:t> spans that live inside nested <w:p> elements.
	segs := make([]textRunSeg, 0, len(allTSpans))
	var fullBuf strings.Builder
	for _, sp := range allTSpans {
		if insideAnySpan(sp.start, nestedPSpans) {
			continue
		}
		plain := unescapeXMLText(inner[sp.openEnd:sp.closePos])
		start := fullBuf.Len()
		fullBuf.WriteString(plain)
		end := fullBuf.Len()
		segs = append(segs, textRunSeg{
			span:       sp,
			text:       plain,
			plainStart: start,
			plainEnd:   end,
		})
	}
	if len(segs) == 0 {
		return inner, totalReplaced
	}

	fullText := fullBuf.String()
	if !strings.Contains(fullText, "{{") {
		return inner, totalReplaced
	}

	locMatches := reTemplateToken.FindAllStringSubmatchIndex(fullText, -1)
	if len(locMatches) == 0 {
		return inner, totalReplaced
	}

	// Apply matches right-to-left so earlier segment offsets remain exact even when
	// multiple placeholders share or span the same <w:t> runs.
	changed := false
	for idx := len(locMatches) - 1; idx >= 0; idx-- {
		m := locMatches[idx]
		mStart, mEnd := m[0], m[1]
		kind := ""
		if m[2] >= 0 && m[3] >= 0 {
			kind = fullText[m[2]:m[3]]
		}
		key := fullText[m[4]:m[5]]

		val, ok := replacer(kind, key)
		if !ok {
			continue
		}

		firstSeg := findSegmentAtOffset(segs, mStart)
		lastSeg := findSegmentAtOffset(segs, mEnd-1)
		if firstSeg < 0 || lastSeg < 0 {
			continue
		}

		localStart := mStart - segs[firstSeg].plainStart
		localEnd := mEnd - segs[lastSeg].plainStart

		if firstSeg == lastSeg {
			orig := segs[firstSeg].text
			segs[firstSeg].text = orig[:localStart] + val + orig[localEnd:]
			segs[firstSeg].modified = true
		} else {
			segs[firstSeg].text = segs[firstSeg].text[:localStart] + val
			segs[firstSeg].modified = true
			for mid := firstSeg + 1; mid < lastSeg; mid++ {
				segs[mid].text = ""
				segs[mid].modified = true
			}
			segs[lastSeg].text = segs[lastSeg].text[localEnd:]
			segs[lastSeg].modified = true
		}
		changed = true
		totalReplaced++
	}

	if !changed {
		return inner, totalReplaced
	}

	// Rebuild paragraph XML by substituting only the modified <w:t> elements.
	var out strings.Builder
	out.Grow(len(inner) + 64)
	cursor := 0
	for _, seg := range segs {
		if !seg.modified {
			continue
		}
		out.WriteString(inner[cursor:seg.span.start])
		openTag := inner[seg.span.start:seg.span.openEnd]
		out.WriteString(renderWordTextElement(openTag, seg.text))
		cursor = seg.span.end
	}
	out.WriteString(inner[cursor:])
	return out.String(), totalReplaced
}

func insideAnySpan(pos int, spans []xmlSpan) bool {
	for _, sp := range spans {
		if pos >= sp.start && pos < sp.end {
			return true
		}
	}
	return false
}

func findSegmentAtOffset(segs []textRunSeg, offset int) int {
	for i := range segs {
		if offset >= segs[i].plainStart && offset < segs[i].plainEnd {
			return i
		}
	}
	return -1
}

// renderWordTextElement writes an updated <w:t> element, adding xml:space="preserve" when
// needed and converting '\n' newlines into Word <w:br/> line breaks.
func renderWordTextElement(openTag, plainText string) string {
	// Normalize CRLF -> LF.
	normalized := strings.ReplaceAll(plainText, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")

	lines := strings.Split(normalized, "\n")
	if len(lines) == 1 {
		tag := ensureXMLSpacePreserve(openTag, lines[0])
		return tag + EscapeXMLText(lines[0]) + "</w:t>"
	}

	var b strings.Builder
	for i, line := range lines {
		if i > 0 {
			b.WriteString("<w:br/>")
		}
		tag := ensureXMLSpacePreserve(openTag, line)
		b.WriteString(tag)
		b.WriteString(EscapeXMLText(line))
		b.WriteString("</w:t>")
	}
	return b.String()
}

func ensureXMLSpacePreserve(openTag, text string) string {
	if text == "" {
		return openTag
	}
	needsPreserve := text[0] == ' ' || text[0] == '\t' || text[len(text)-1] == ' ' || text[len(text)-1] == '\t'
	if !needsPreserve || strings.Contains(openTag, "xml:space=") {
		return openTag
	}
	if strings.HasSuffix(openTag, ">") {
		return openTag[:len(openTag)-1] + ` xml:space="preserve">`
	}
	return openTag
}

func unescapeXMLText(raw string) string {
	if !strings.Contains(raw, "&") {
		return raw
	}
	return html.UnescapeString(raw)
}


// --- Conditional blocks ({{#if flag}}...{{/if}}) & Master styles.xml structured block injection ---

var reInlineIfBlock = regexp.MustCompile(`\{\{\s*#if\s+([A-Za-z0-9_.-]+)\s*\}\}([\s\S]*?)\{\{\s*/if\s*\}\}`)

type docxStyleCatalog struct {
	byID        map[string]string
	byLowerName map[string]string
}

func parseDocxStyleCatalog(stylesXML []byte) *docxStyleCatalog {
	cat := &docxStyleCatalog{
		byID:        make(map[string]string),
		byLowerName: make(map[string]string),
	}
	dec := xml.NewDecoder(bytes.NewReader(stylesXML))
	dec.Strict = true
	dec.Entity = map[string]string{}

	var curStyleID string
	var curIsPara bool

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) || err != nil {
			break
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "style":
				curStyleID = ""
				curIsPara = false
				for _, a := range el.Attr {
					switch a.Name.Local {
					case "type":
						if a.Value == "paragraph" {
							curIsPara = true
						}
					case "styleId":
						curStyleID = a.Value
					}
				}
				if curIsPara && curStyleID != "" {
					cat.byID[curStyleID] = curStyleID
					cat.byLowerName[strings.ToLower(curStyleID)] = curStyleID
				}
			case "name":
				if curIsPara && curStyleID != "" {
					for _, a := range el.Attr {
						if a.Name.Local == "val" && a.Value != "" {
							cat.byLowerName[strings.ToLower(a.Value)] = curStyleID
						}
					}
				}
			}
		case xml.EndElement:
			if el.Name.Local == "style" {
				curStyleID = ""
				curIsPara = false
			}
		}
	}
	return cat
}

func (c *docxStyleCatalog) lookup(candidates ...string) string {
	if c == nil {
		return ""
	}
	for _, cand := range candidates {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			continue
		}
		if id, ok := c.byID[cand]; ok {
			return id
		}
		if id, ok := c.byLowerName[strings.ToLower(cand)]; ok {
			return id
		}
	}
	return ""
}

func (c *docxStyleCatalog) resolveHeadingStyle(level int, explicit string) string {
	if id := c.lookup(explicit); id != "" {
		return id
	}
	if explicit != "" {
		return sanitizeStyleID(explicit)
	}
	if level < 1 {
		level = 1
	}
	if level > 6 {
		level = 6
	}
	s := strconv.Itoa(level)
	return c.lookup("Heading"+s, "heading "+s, "Heading "+s, "Title")
}

func (c *docxStyleCatalog) resolveListStyle(ordered bool, explicit string) string {
	if id := c.lookup(explicit); id != "" {
		return id
	}
	if explicit != "" {
		return sanitizeStyleID(explicit)
	}
	if ordered {
		return c.lookup("ListNumber", "List Paragraph", "ListParagraph", "Normal")
	}
	return c.lookup("ListBullet", "List Paragraph", "ListParagraph", "Normal")
}

func (c *docxStyleCatalog) resolveParagraphStyle(explicit string) string {
	if id := c.lookup(explicit); id != "" {
		return id
	}
	if explicit != "" {
		return sanitizeStyleID(explicit)
	}
	return c.lookup("Normal", "BodyText", "Body Text")
}

func (c *docxStyleCatalog) resolveCalloutStyle(explicit string) string {
	if id := c.lookup(explicit); id != "" {
		return id
	}
	if explicit != "" {
		return sanitizeStyleID(explicit)
	}
	return c.lookup("IntenseQuote", "Quote", "Normal")
}

func sanitizeStyleID(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == ' ' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func evalConditionFlag(flag string, conditions map[string]bool, values map[string]string) bool {
	if conditions != nil {
		if b, ok := conditions[flag]; ok {
			return b
		}
	}
	if values != nil {
		if raw, ok := values[flag]; ok {
			s := strings.ToLower(strings.TrimSpace(raw))
			if s == "" || s == "false" || s == "0" || s == "no" || s == "off" {
				return false
			}
			return true
		}
	}
	return false
}

func evaluateWordConditionals(src string, conditions map[string]bool, values map[string]string) (string, int) {
	total := 0
	out := src

	// Step 1: Table-row conditionals inside <w:tbl>.
	out, rowConds := evaluateWordTableRowConditionals(out, conditions, values)
	total += rowConds

	// Step 2: Block-level & inline paragraph conditionals inside <w:tc> cells and outer body/header/footer.
	out, cellConds := evaluateWordTableCellConditionals(out, conditions, values)
	total += cellConds

	out, paraConds := evaluateWordParagraphConditionals(out, conditions, values, false)
	total += paraConds

	return out, total
}

func evaluateWordTableRowConditionals(src string, conditions map[string]bool, values map[string]string) (string, int) {
	tblSpans := findTopLevelTagSpans(src, "w:tbl")
	if len(tblSpans) == 0 {
		return src, 0
	}
	var b strings.Builder
	b.Grow(len(src))
	cursor := 0
	total := 0

	for _, tbl := range tblSpans {
		b.WriteString(src[cursor:tbl.openEnd])
		inner := src[tbl.openEnd:tbl.closePos]
		newInner, cnt := evaluateRowsConditionalsInTable(inner, conditions, values)
		total += cnt
		b.WriteString(newInner)
		b.WriteString(src[tbl.closePos:tbl.end])
		cursor = tbl.end
	}
	b.WriteString(src[cursor:])
	return b.String(), total
}

func evaluateRowsConditionalsInTable(tblInner string, conditions map[string]bool, values map[string]string) (string, int) {
	trSpans := findTopLevelTagSpans(tblInner, "w:tr")
	if len(trSpans) == 0 {
		return tblInner, 0
	}

	var b strings.Builder
	b.Grow(len(tblInner))
	cursor := 0
	total := 0

	for i := 0; i < len(trSpans); i++ {
		tr := trSpans[i]
		trXML := tblInner[tr.start:tr.end]
		rowText := collectWordPlainText(trXML)
		mOpen := reIfOpenToken.FindStringSubmatch(rowText)
		if mOpen == nil {
			continue
		}
		flag := mOpen[1]

		// Case A: Both {{#if flag}} and {{/if}} on the same row.
		if reIfCloseToken.MatchString(rowText) {
			// If a single cell/paragraph contains inline {{#if}}...{{/if}}, let paragraph-level handle it
			// unless the entire row's open/close are in separate cells (multi-cell row conditional).
			if rowHasSingleParagraphIf(trXML) {
				continue
			}
			b.WriteString(tblInner[cursor:tr.start])
			total++
			if evalConditionFlag(flag, conditions, values) {
				stripped := stripWordRegexMarkers(trXML, reIfOpenToken)
				stripped = stripWordRegexMarkers(stripped, reIfCloseToken)
				b.WriteString(stripped)
			}
			cursor = tr.end
			continue
		}

		// Case B: Multi-row conditional: {{#if flag}} in row i, matching {{/if}} in row j.
		closeIdx := findMatchingCloseSpan(trSpans, i, func(sp xmlSpan) string {
			return collectWordPlainText(tblInner[sp.start:sp.end])
		})
		if closeIdx < 0 {
			continue
		}
		b.WriteString(tblInner[cursor:tr.start])
		total++
		if evalConditionFlag(flag, conditions, values) {
			openStripped := stripWordRegexMarkers(trXML, reIfOpenToken)
			closeXML := tblInner[trSpans[closeIdx].start:trSpans[closeIdx].end]
			closeStripped := stripWordRegexMarkers(closeXML, reIfCloseToken)
			if strings.TrimSpace(collectWordPlainText(openStripped)) != "" {
				b.WriteString(openStripped)
			}
			b.WriteString(tblInner[tr.end:trSpans[closeIdx].start])
			if strings.TrimSpace(collectWordPlainText(closeStripped)) != "" {
				b.WriteString(closeStripped)
			}
		}
		cursor = trSpans[closeIdx].end
		i = closeIdx
	}

	b.WriteString(tblInner[cursor:])
	return b.String(), total
}

func rowHasSingleParagraphIf(trXML string) bool {
	pSpans := findTopLevelTagSpans(trXML, "w:p")
	for _, p := range pSpans {
		txt := collectWordPlainText(trXML[p.start:p.end])
		if reIfOpenToken.MatchString(txt) && reIfCloseToken.MatchString(txt) {
			return true
		}
	}
	return false
}

func evaluateWordTableCellConditionals(src string, conditions map[string]bool, values map[string]string) (string, int) {
	tcSpans := findTopLevelTagSpans(src, "w:tc")
	if len(tcSpans) == 0 {
		return src, 0
	}
	var b strings.Builder
	b.Grow(len(src))
	cursor := 0
	total := 0
	for _, tc := range tcSpans {
		b.WriteString(src[cursor:tc.openEnd])
		inner := src[tc.openEnd:tc.closePos]
		if strings.Contains(inner, "{{") {
			updated, cnt := evaluateWordParagraphConditionals(inner, conditions, values, true)
			total += cnt
			b.WriteString(updated)
		} else {
			b.WriteString(inner)
		}
		b.WriteString(src[tc.closePos:tc.end])
		cursor = tc.end
	}
	b.WriteString(src[cursor:])
	return b.String(), total
}

func evaluateWordParagraphConditionals(src string, conditions map[string]bool, values map[string]string, insideCell bool) (string, int) {
	total := 0
	cur := src

	// Iterate up to 8 passes to resolve nested {{#if ...}}...{{/if}} cleanly.
	for pass := 0; pass < 8; pass++ {
		if !strings.Contains(cur, "{{") {
			break
		}
		pSpans := findTopLevelTagSpans(cur, "w:p")
		if len(pSpans) == 0 {
			break
		}

		// Exclude paragraphs that sit inside <w:tbl> when running at document/body level (tables handled in tc pass).
		var tblSpans []xmlSpan
		if !insideCell {
			tblSpans = findTopLevelTagSpans(cur, "w:tbl")
		}

		var b strings.Builder
		b.Grow(len(cur))
		cursor := 0
		passCount := 0

		for i := 0; i < len(pSpans); i++ {
			p := pSpans[i]
			if !insideCell && insideAnySpan(p.start, tblSpans) {
				continue
			}
			pXML := cur[p.start:p.end]
			pText := collectWordPlainText(pXML)
			mOpen := reIfOpenToken.FindStringSubmatch(pText)
			if mOpen == nil {
				continue
			}

			// Inline conditional inside a single paragraph: {{#if flag}}...{{/if}}
			if reInlineIfBlock.MatchString(pText) {
				b.WriteString(cur[cursor:p.start])
				updatedP, cnt := replaceInlineConditionalsInParagraph(pXML, conditions, values)
				passCount += cnt
				b.WriteString(updatedP)
				cursor = p.end
				continue
			}

			// Multi-paragraph conditional: {{#if flag}} in paragraph i, {{/if}} in paragraph j.
			flag := mOpen[1]
			closeIdx := findMatchingCloseSpan(pSpans, i, func(sp xmlSpan) string {
				if !insideCell && insideAnySpan(sp.start, tblSpans) {
					return ""
				}
				return collectWordPlainText(cur[sp.start:sp.end])
			})
			if closeIdx < 0 {
				continue
			}

			b.WriteString(cur[cursor:p.start])
			passCount++
			if evalConditionFlag(flag, conditions, values) {
				openStripped := stripWordRegexMarkers(pXML, reIfOpenToken)
				closeXML := cur[pSpans[closeIdx].start:pSpans[closeIdx].end]
				closeStripped := stripWordRegexMarkers(closeXML, reIfCloseToken)
				if strings.TrimSpace(collectWordPlainText(openStripped)) != "" {
					b.WriteString(openStripped)
				}
				b.WriteString(cur[p.end:pSpans[closeIdx].start])
				if strings.TrimSpace(collectWordPlainText(closeStripped)) != "" {
					b.WriteString(closeStripped)
				}
			}
			cursor = pSpans[closeIdx].end
			i = closeIdx
		}

		if passCount == 0 {
			break
		}
		b.WriteString(cur[cursor:])
		cur = b.String()
		total += passCount
	}

	// OOXML requires every <w:tc> to contain at least one <w:p>.
	if insideCell && len(findTopLevelTagSpans(cur, "w:p")) == 0 {
		cur += "<w:p/>"
	}

	return cur, total
}

func findMatchingCloseSpan(spans []xmlSpan, openIdx int, textOf func(xmlSpan) string) int {
	depth := 1
	for j := openIdx + 1; j < len(spans); j++ {
		txt := textOf(spans[j])
		if txt == "" {
			continue
		}
		opens := len(reIfOpenToken.FindAllStringIndex(txt, -1))
		closes := len(reIfCloseToken.FindAllStringIndex(txt, -1))
		depth += opens - closes
		if depth <= 0 {
			return j
		}
	}
	return -1
}

func replaceInlineConditionalsInParagraph(pXML string, conditions map[string]bool, values map[string]string) (string, int) {
	pSpans := findTopLevelTagSpans(pXML, "w:p")
	if len(pSpans) != 1 {
		return pXML, 0
	}
	p := pSpans[0]
	inner := pXML[p.openEnd:p.closePos]

	allTSpans := findTopLevelTagSpans(inner, "w:t")
	if len(allTSpans) == 0 {
		return pXML, 0
	}

	segs := make([]textRunSeg, 0, len(allTSpans))
	var fullBuf strings.Builder
	for _, sp := range allTSpans {
		plain := unescapeXMLText(inner[sp.openEnd:sp.closePos])
		start := fullBuf.Len()
		fullBuf.WriteString(plain)
		end := fullBuf.Len()
		segs = append(segs, textRunSeg{
			span:       sp,
			text:       plain,
			plainStart: start,
			plainEnd:   end,
		})
	}
	fullText := fullBuf.String()
	matches := reInlineIfBlock.FindAllStringSubmatchIndex(fullText, -1)
	if len(matches) == 0 {
		return pXML, 0
	}

	count := 0
	for idx := len(matches) - 1; idx >= 0; idx-- {
		m := matches[idx]
		mStart, mEnd := m[0], m[1]
		flag := fullText[m[2]:m[3]]
		body := fullText[m[4]:m[5]]
		replacement := ""
		if evalConditionFlag(flag, conditions, values) {
			replacement = body
		}
		if applySegmentReplacement(segs, mStart, mEnd, replacement) {
			count++
		}
	}
	if count == 0 {
		return pXML, 0
	}

	var out strings.Builder
	out.Grow(len(pXML))
	out.WriteString(pXML[:p.openEnd])
	cursor := 0
	for _, seg := range segs {
		if !seg.modified {
			continue
		}
		out.WriteString(inner[cursor:seg.span.start])
		openTag := inner[seg.span.start:seg.span.openEnd]
		out.WriteString(renderWordTextElement(openTag, seg.text))
		cursor = seg.span.end
	}
	out.WriteString(inner[cursor:])
	out.WriteString(pXML[p.closePos:])
	return out.String(), count
}

func stripWordRegexMarkers(src string, re *regexp.Regexp) string {
	pSpans := findTopLevelTagSpans(src, "w:p")
	if len(pSpans) == 0 {
		return src
	}
	var b strings.Builder
	b.Grow(len(src))
	cursor := 0
	for _, p := range pSpans {
		b.WriteString(src[cursor:p.openEnd])
		inner := src[p.openEnd:p.closePos]
		b.WriteString(stripRegexInParagraphInner(inner, re))
		b.WriteString(src[p.closePos:p.end])
		cursor = p.end
	}
	b.WriteString(src[cursor:])
	return b.String()
}

func stripRegexInParagraphInner(inner string, re *regexp.Regexp) string {
	allTSpans := findTopLevelTagSpans(inner, "w:t")
	if len(allTSpans) == 0 {
		return inner
	}
	segs := make([]textRunSeg, 0, len(allTSpans))
	var fullBuf strings.Builder
	for _, sp := range allTSpans {
		plain := unescapeXMLText(inner[sp.openEnd:sp.closePos])
		start := fullBuf.Len()
		fullBuf.WriteString(plain)
		end := fullBuf.Len()
		segs = append(segs, textRunSeg{
			span:       sp,
			text:       plain,
			plainStart: start,
			plainEnd:   end,
		})
	}
	fullText := fullBuf.String()
	matches := re.FindAllStringIndex(fullText, -1)
	if len(matches) == 0 {
		return inner
	}
	changed := false
	for idx := len(matches) - 1; idx >= 0; idx-- {
		if applySegmentReplacement(segs, matches[idx][0], matches[idx][1], "") {
			changed = true
		}
	}
	if !changed {
		return inner
	}
	var out strings.Builder
	out.Grow(len(inner))
	cursor := 0
	for _, seg := range segs {
		if !seg.modified {
			continue
		}
		out.WriteString(inner[cursor:seg.span.start])
		openTag := inner[seg.span.start:seg.span.openEnd]
		out.WriteString(renderWordTextElement(openTag, seg.text))
		cursor = seg.span.end
	}
	out.WriteString(inner[cursor:])
	return out.String()
}

func applySegmentReplacement(segs []textRunSeg, mStart, mEnd int, val string) bool {
	firstSeg := findSegmentAtOffset(segs, mStart)
	lastSeg := findSegmentAtOffset(segs, mEnd-1)
	if firstSeg < 0 || lastSeg < 0 {
		return false
	}
	localStart := mStart - segs[firstSeg].plainStart
	localEnd := mEnd - segs[lastSeg].plainStart
	if firstSeg == lastSeg {
		orig := segs[firstSeg].text
		segs[firstSeg].text = orig[:localStart] + val + orig[localEnd:]
		segs[firstSeg].modified = true
	} else {
		segs[firstSeg].text = segs[firstSeg].text[:localStart] + val
		segs[firstSeg].modified = true
		for mid := firstSeg + 1; mid < lastSeg; mid++ {
			segs[mid].text = ""
			segs[mid].modified = true
		}
		segs[lastSeg].text = segs[lastSeg].text[localEnd:]
		segs[lastSeg].modified = true
	}
	return true
}

func injectWordBlockSlots(src string, slots map[string][]DocxBlockSpec, catalog *docxStyleCatalog) (string, int) {
	pSpans := findTopLevelTagSpans(src, "w:p")
	if len(pSpans) == 0 {
		return src, 0
	}

	var b strings.Builder
	b.Grow(len(src) + 256)
	cursor := 0
	injected := 0

	for _, p := range pSpans {
		pXML := src[p.start:p.end]
		trimmed := strings.TrimSpace(collectWordPlainText(pXML))
		if trimmed == "" || !strings.Contains(trimmed, "{{") {
			continue
		}

		var slotName string
		if m := reBlockSlotToken.FindStringSubmatch(trimmed); m != nil && m[0] == trimmed {
			slotName = m[1]
		} else if m := reTemplateToken.FindStringSubmatch(trimmed); m != nil && m[0] == trimmed && m[1] == "" {
			if _, exists := slots[m[2]]; exists {
				slotName = m[2]
			}
		}
		if slotName == "" {
			continue
		}
		blocks, ok := slots[slotName]
		if !ok {
			continue
		}

		b.WriteString(src[cursor:p.start])
		rendered := renderDocxBlocksXML(blocks, catalog)
		if rendered == "" {
			// Preserve minimal empty paragraph if slot was cleared so table cells stay valid.
			rendered = "<w:p/>"
		}
		b.WriteString(rendered)
		cursor = p.end
		injected += len(blocks)
	}

	b.WriteString(src[cursor:])
	return b.String(), injected
}

func appendWordBodyBlocks(docXML string, blocks []DocxBlockSpec, replaceBody bool, catalog *docxStyleCatalog) (string, int) {
	bodySpans := findTopLevelTagSpans(docXML, "w:body")
	if len(bodySpans) != 1 {
		return docXML, 0
	}
	body := bodySpans[0]
	inner := docXML[body.openEnd:body.closePos]
	rendered := renderDocxBlocksXML(blocks, catalog)
	if rendered == "" {
		return docXML, 0
	}

	// Preserve trailing <w:sectPr> (page margins, headers, footers, orientation).
	sectSpans := findTopLevelTagSpans(inner, "w:sectPr")
	var newInner string
	if len(sectSpans) > 0 {
		lastSect := sectSpans[len(sectSpans)-1]
		if replaceBody {
			newInner = rendered + inner[lastSect.start:]
		} else {
			newInner = inner[:lastSect.start] + rendered + inner[lastSect.start:]
		}
	} else {
		if replaceBody {
			newInner = rendered
		} else {
			newInner = inner + rendered
		}
	}

	return docXML[:body.openEnd] + newInner + docXML[body.closePos:], len(blocks)
}

func renderDocxBlocksXML(blocks []DocxBlockSpec, catalog *docxStyleCatalog) string {
	var b strings.Builder
	for _, blk := range blocks {
		switch strings.ToLower(strings.TrimSpace(blk.Type)) {
		case "heading":
			styleID := catalog.resolveHeadingStyle(blk.Level, blk.StyleID)
			b.WriteString(renderStyledWordParagraph(blk.Text, styleID, blk.Level, true, ""))
		case "bullet_list", "unordered_list":
			styleID := catalog.resolveListStyle(false, blk.StyleID)
			for _, item := range blk.Items {
				b.WriteString(renderWordListItemParagraph(item, styleID, "• "))
			}
		case "ordered_list":
			styleID := catalog.resolveListStyle(true, blk.StyleID)
			for idx, item := range blk.Items {
				b.WriteString(renderWordListItemParagraph(item, styleID, fmt.Sprintf("%d. ", idx+1)))
			}
		case "callout":
			styleID := catalog.resolveCalloutStyle(blk.StyleID)
			b.WriteString(renderWordCalloutParagraph(blk.Variant, blk.Title, blk.Text, styleID))
		case "divider", "hr":
			b.WriteString(`<w:p><w:pPr><w:pBdr><w:bottom w:val="single" w:sz="6" w:space="1" w:color="D1D5DB"/></w:pBdr></w:pPr></w:p>`)
		default:
			styleID := catalog.resolveParagraphStyle(blk.StyleID)
			b.WriteString(renderStyledWordParagraph(blk.Text, styleID, 0, false, ""))
		}
	}
	return b.String()
}

func renderStyledWordParagraph(text, styleID string, headingLevel int, isHeading bool, borderColor string) string {
	var b strings.Builder
	b.WriteString(`<w:p>`)
	if styleID != "" || isHeading || borderColor != "" {
		b.WriteString(`<w:pPr>`)
		if styleID != "" {
			fmt.Fprintf(&b, `<w:pStyle w:val="%s"/>`, EscapeXMLAttr(styleID))
		}
		if isHeading {
			b.WriteString(`<w:keepNext/>`)
		}
		if borderColor != "" {
			fmt.Fprintf(&b, `<w:pBdr><w:left w:val="single" w:sz="18" w:space="8" w:color="%s"/></w:pBdr>`, borderColor)
			b.WriteString(`<w:shd w:val="clear" w:color="auto" w:fill="F8FAFC"/>`)
		}
		b.WriteString(`</w:pPr>`)
	}
	b.WriteString(`<w:r>`)
	// Only emit inline font fallback when no styles.xml style was inherited.
	if styleID == "" && isHeading {
		sz := 28
		switch headingLevel {
		case 1:
			sz = 36
		case 2:
			sz = 30
		case 3:
			sz = 26
		default:
			sz = 24
		}
		fmt.Fprintf(&b, `<w:rPr><w:b/><w:sz w:val="%d"/><w:szCs w:val="%d"/></w:rPr>`, sz, sz)
	}
	b.WriteString(renderWordTextElement(`<w:t>`, text))
	b.WriteString(`</w:r></w:p>`)
	return b.String()
}

func renderWordListItemParagraph(item, styleID, marker string) string {
	var b strings.Builder
	b.WriteString(`<w:p><w:pPr>`)
	if styleID != "" {
		fmt.Fprintf(&b, `<w:pStyle w:val="%s"/>`, EscapeXMLAttr(styleID))
	}
	b.WriteString(`<w:ind w:left="720" w:hanging="360"/>`)
	b.WriteString(`</w:pPr><w:r>`)
	b.WriteString(renderWordTextElement(`<w:t>`, marker+item))
	b.WriteString(`</w:r></w:p>`)
	return b.String()
}

func renderWordCalloutParagraph(variant, title, text, styleID string) string {
	accent := "1D4ED8"
	label := strings.ToUpper(strings.TrimSpace(variant))
	switch label {
	case "TIP":
		accent = "059669"
	case "WARNING":
		accent = "D97706"
	case "CAUTION", "DANGER":
		accent = "DC2626"
	default:
		if label == "" {
			label = "NOTE"
		}
	}
	prefix := "[" + label + "]"
	if strings.TrimSpace(title) != "" {
		prefix = strings.TrimSpace(title)
	}
	combined := prefix
	if strings.TrimSpace(text) != "" {
		combined += "\n" + text
	}
	return renderStyledWordParagraph(combined, styleID, 0, false, accent)
}
