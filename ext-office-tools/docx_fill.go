package main

import (
	"errors"
	"fmt"
	"html"
	"sort"
	"strings"
)

// DocxFillRequest defines inputs for filling a .docx template.
type DocxFillRequest struct {
	Values map[string]string              // Top-level scalar {{key}} replacements
	Tables map[string][]map[string]string // Repeating row blocks {{#table}}...{{/table}}
}

// DocxFillStats reports replacement statistics from FillDocxTemplate.
type DocxFillStats struct {
	PartsModified  []string       `json:"parts_modified"`
	ReplacedCount  int            `json:"replaced_count"`
	TablesExpanded map[string]int `json:"tables_expanded"`
}

// FillDocxTemplate opens a .docx template under Zip-Bomb guardrails, coalesces split Word XML runs
// (<w:r><w:t>), expands repeating table rows ({{#rows}}...{{/rows}}), replaces scalar placeholders
// across word/document.xml, word/header*.xml, and word/footer*.xml while preserving styles, and
// validates that every modified XML part remains well-formed before repacking.
func FillDocxTemplate(raw []byte, req DocxFillRequest, limits ZipLimits) ([]byte, *DocxFillStats, error) {
	arch, err := OpenSafeZip(raw, limits)
	if err != nil {
		return nil, nil, err
	}
	if _, ok := arch.Files["word/document.xml"]; !ok {
		return nil, nil, errors.New("invalid .docx archive: missing word/document.xml")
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

		updated, partReplaced, expanded := transformWordXMLPart(string(orig), req.Values, req.Tables)
		for k, v := range expanded {
			stats.TablesExpanded[k] += v
		}
		stats.ReplacedCount += partReplaced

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

func transformWordXMLPart(src string, values map[string]string, tables map[string][]map[string]string) (string, int, map[string]int) {
	totalReplaced := 0
	expandedTables := make(map[string]int)

	// Phase 1: Expand repeating table rows ({{#rows}}...{{/rows}}) within <w:tbl> elements.
	out, tblReplaced := expandWordTableLoops(src, values, tables, expandedTables)
	totalReplaced += tblReplaced

	// Phase 2: Replace remaining scalar {{var}} placeholders across all <w:p> paragraphs.
	out, paraReplaced := replaceParagraphsInWordXML(out, func(kind, key string) (string, bool) {
		if kind != "" {
			return "", false
		}
		val, ok := values[key]
		return val, ok
	})
	totalReplaced += paraReplaced

	return out, totalReplaced, expandedTables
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
