package main

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// PPTXExportStats summarizes an exported OOXML .pptx presentation.
type PPTXExportStats struct {
	SlideCount int    `json:"slide_count"`
	NotesCount int    `json:"notes_count"`
	SizeBytes  int    `json:"size_bytes"`
	Aspect     string `json:"aspect_ratio"`
}

type pptxPalette struct {
	bg      string
	surface string
	border  string
	ink     string
	muted   string
	accent  string
	onAcc   string
	zebra   string
}

func paletteForTheme(base, override DeckTheme) pptxPalette {
	preset := strings.TrimSpace(base.Preset)
	accent := base.AccentColor
	if strings.TrimSpace(override.Preset) != "" {
		preset = strings.TrimSpace(override.Preset)
	}
	if strings.TrimSpace(override.AccentColor) != "" {
		accent = override.AccentColor
	}
	accentHex, ok := parseHexColorStrict(accent)
	if !ok {
		accentHex = "2563EB"
	}
	switch preset {
	case "obsidian":
		return pptxPalette{
			bg:      "111318",
			surface: "1D222B",
			border:  "323846",
			ink:     "F4F4F5",
			muted:   "A1A1AA",
			accent:  accentHex,
			onAcc:   "FFFFFF",
			zebra:   "181C24",
		}
	case "brand":
		return pptxPalette{
			bg:      "F8FAFC",
			surface: "FFFFFF",
			border:  "CBD5E1",
			ink:     "0F172A",
			muted:   "475569",
			accent:  accentHex,
			onAcc:   "FFFFFF",
			zebra:   "F1F5F9",
		}
	default: // paper
		return pptxPalette{
			bg:      "FFFFFF",
			surface: "F4F4F5",
			border:  "E4E4E7",
			ink:     "18181B",
			muted:   "52525B",
			accent:  accentHex,
			onAcc:   "FFFFFF",
			zebra:   "FAFAFA",
		}
	}
}

// ExportPPTX compiles a semantic DeckPayload into an editable OOXML .pptx archive using pure Go stdlib.
func ExportPPTX(deck *DeckPayload) ([]byte, *PPTXExportStats, error) {
	if deck == nil {
		return nil, nil, errors.New("deck is required")
	}
	c, err := deck.Clone()
	if err != nil {
		return nil, nil, err
	}
	c.Normalize()
	if err := c.Validate(); err != nil {
		return nil, nil, err
	}

	slideW := int64(12192000) // 16:9 widescreen (13.333 in)
	slideH := int64(6858000)  // 7.5 in
	if c.AspectRatio == "4:3" {
		slideW = 9144000 // 10 in
	}

	totalSlides := len(c.Slides)
	notesBySlide := make(map[int]string)
	for i, s := range c.Slides {
		if strings.TrimSpace(s.SpeakerNotes) != "" {
			notesBySlide[i+1] = s.SpeakerNotes
		}
	}

	rootPalette := paletteForTheme(c.Theme, DeckTheme{})

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	writeXML := func(name, content string) error {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return fmt.Errorf("create pptx entry %s: %w", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			return fmt.Errorf("write pptx entry %s: %w", name, err)
		}
		return nil
	}

	if err := writeXML("[Content_Types].xml", pptxContentTypesXML(totalSlides, notesBySlide)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("_rels/.rels", pptxRootRelsXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("docProps/core.xml", pptxCorePropsXML(c.Title, c.Author)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("docProps/app.xml", pptxAppPropsXML(totalSlides, len(notesBySlide), c.AspectRatio)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/presentation.xml", pptxPresentationXML(totalSlides, slideW, slideH)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/_rels/presentation.xml.rels", pptxPresentationRelsXML(totalSlides)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/presProps.xml", pptxPresPropsXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/viewProps.xml", pptxViewPropsXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/tableStyles.xml", pptxTableStylesXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/theme/theme1.xml", pptxThemeXML(rootPalette)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/slideMasters/slideMaster1.xml", pptxSlideMasterXML(rootPalette)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/slideMasters/_rels/slideMaster1.xml.rels", pptxSlideMasterRelsXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/slideLayouts/slideLayout1.xml", pptxSlideLayoutXML("Title Slide", "title")); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/slideLayouts/_rels/slideLayout1.xml.rels", pptxSlideLayoutRelsXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/slideLayouts/slideLayout2.xml", pptxSlideLayoutXML("Title and Content", "obj")); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/slideLayouts/_rels/slideLayout2.xml.rels", pptxSlideLayoutRelsXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/notesMasters/notesMaster1.xml", pptxNotesMasterXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/notesMasters/_rels/notesMaster1.xml.rels", pptxNotesMasterRelsXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}

	for i, card := range c.Slides {
		slideNum := i + 1
		var override DeckTheme
		if card.ThemeOverride != nil {
			override = *card.ThemeOverride
		}
		pal := paletteForTheme(c.Theme, override)
		layoutNum := 2
		if card.Layout == LayoutCover || card.Layout == LayoutSection {
			layoutNum = 1
		}
		slideXML := renderCardSlideXML(slideNum, totalSlides, slideW, slideH, card, c.Author, pal)
		if err := writeXML(fmt.Sprintf("ppt/slides/slide%d.xml", slideNum), slideXML); err != nil {
			_ = zw.Close()
			return nil, nil, err
		}
		noteText, hasNotes := notesBySlide[slideNum]
		if err := writeXML(fmt.Sprintf("ppt/slides/_rels/slide%d.xml.rels", slideNum), pptxSlideRelsXML(slideNum, layoutNum, hasNotes)); err != nil {
			_ = zw.Close()
			return nil, nil, err
		}
		if hasNotes {
			if err := writeXML(fmt.Sprintf("ppt/notesSlides/notesSlide%d.xml", slideNum), pptxNotesSlideXML(slideNum, noteText)); err != nil {
				_ = zw.Close()
				return nil, nil, err
			}
			if err := writeXML(fmt.Sprintf("ppt/notesSlides/_rels/notesSlide%d.xml.rels", slideNum), pptxNotesSlideRelsXML(slideNum)); err != nil {
				_ = zw.Close()
				return nil, nil, err
			}
		}
	}

	if err := zw.Close(); err != nil {
		return nil, nil, fmt.Errorf("finalize pptx archive: %w", err)
	}
	out := buf.Bytes()
	return out, &PPTXExportStats{
		SlideCount: totalSlides,
		NotesCount: len(notesBySlide),
		SizeBytes:  len(out),
		Aspect:     c.AspectRatio,
	}, nil
}

// escapeXMLText escapes XML 1.0 special characters and strips invalid control runes to prevent XML injection.
func escapeXMLText(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && size == 1 {
			s = s[1:]
			continue
		}
		s = s[size:]
		if !isValidXML10Rune(r) {
			continue
		}
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isValidXML10Rune(r rune) bool {
	return r == 0x09 || r == 0x0A || r == 0x0D ||
		(r >= 0x20 && r <= 0xD7FF) ||
		(r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}

// validateXMLWellFormed strictly checks XML syntax and rejects DTD/ENTITY directives.
func validateXMLWellFormed(data []byte) error {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	dec.Entity = map[string]string{}
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if dir, ok := tok.(xml.Directive); ok {
			upper := strings.ToUpper(string(dir))
			if strings.Contains(upper, "DOCTYPE") || strings.Contains(upper, "ENTITY") {
				return errors.New("forbidden XML DOCTYPE/ENTITY directive")
			}
		}
	}
}

func renderCardSlideXML(slideNum, totalSlides int, slideW, slideH int64, card SlideCard, author string, pal pptxPalette) string {
	marginX := int64(685800)
	contentW := slideW - 2*marginX

	var b strings.Builder
	shapeID := 2
	nextID := func() int {
		id := shapeID
		shapeID++
		return id
	}

	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">`)
	b.WriteString(`<p:cSld>`)
	b.WriteString(`<p:bg><p:bgPr><a:solidFill><a:srgbClr val="` + pal.bg + `"/></a:solidFill><a:effectLst/></p:bgPr></p:bg>`)
	b.WriteString(`<p:spTree>`)
	b.WriteString(`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr>`)
	b.WriteString(`<p:grpSpPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>`)

	writeHeader := func() {
		title := strings.TrimSpace(card.Title)
		if title == "" {
			title = fmt.Sprintf("Slide %d", slideNum)
		}
		writeTextBox(&b, nextID(), "Slide Title", marginX, 420000, contentW, 650000, title, 2800, true, pal.ink, "l", "")
		if strings.TrimSpace(card.Slots.Subtitle) != "" {
			writeTextBox(&b, nextID(), "Slide Subtitle", marginX, 1020000, contentW, 380000, card.Slots.Subtitle, 1500, false, pal.muted, "l", "")
		}
		// Subtle horizontal rule under header
		writeRect(&b, nextID(), "Header Rule", marginX, 1440000, contentW, 22000, pal.border, "")
	}

	switch card.Layout {
	case LayoutCover:
		writeRect(&b, nextID(), "Accent Bar", marginX, 1520000, 1400000, 90000, pal.accent, "")
		title := strings.TrimSpace(card.Title)
		if title == "" {
			title = "Presentation"
		}
		writeTextBox(&b, nextID(), "Cover Title", marginX, 1820000, contentW, 1750000, title, 4000, true, pal.ink, "l", "ctrTitle")
		sub := strings.TrimSpace(card.Slots.Subtitle)
		if sub != "" {
			writeTextBox(&b, nextID(), "Cover Subtitle", marginX, 3750000, contentW, 1100000, sub, 2000, false, pal.muted, "l", "subTitle")
		}
		metaLine := strings.TrimSpace(card.Slots.Footer)
		if metaLine == "" {
			metaLine = strings.TrimSpace(author)
		}
		if metaLine != "" {
			writeTextBox(&b, nextID(), "Cover Meta", marginX, 5300000, contentW, 500000, metaLine, 1400, false, pal.muted, "l", "")
		}

	case LayoutSection:
		writeRect(&b, nextID(), "Section Accent", marginX, 2200000, 120000, 2100000, pal.accent, "")
		writeTextBox(&b, nextID(), "Section Title", marginX+320000, 2200000, contentW-320000, 1150000, card.Title, 3600, true, pal.ink, "l", "ctrTitle")
		if card.Slots.Subtitle != "" {
			writeTextBox(&b, nextID(), "Section Subtitle", marginX+320000, 3450000, contentW-320000, 850000, card.Slots.Subtitle, 1800, false, pal.muted, "l", "subTitle")
		}
		if card.Slots.Body != "" {
			writeTextBox(&b, nextID(), "Section Body", marginX+320000, 4400000, contentW-320000, 1200000, card.Slots.Body, 1600, false, pal.ink, "l", "")
		}

	case LayoutTwoCol, LayoutThreeCol:
		writeHeader()
		cols := card.Slots.Columns
		if len(cols) == 0 && (len(card.Slots.Bullets) > 0 || card.Slots.Body != "") {
			// Gracefully distribute bullets across columns if Columns not populated.
			items := append([]string{}, card.Slots.Bullets...)
			if card.Slots.Body != "" {
				items = append([]string{card.Slots.Body}, items...)
			}
			cols = [][]string{items}
		}
		nCols := len(cols)
		if nCols < 1 {
			nCols = 1
		}
		if card.Layout == LayoutThreeCol && nCols > 3 {
			nCols = 3
		}
		if card.Layout == LayoutTwoCol && nCols > 2 {
			nCols = 2
		}
		gap := int64(260000)
		colW := (contentW - gap*int64(nCols-1)) / int64(nCols)
		for ci := 0; ci < nCols; ci++ {
			x := marginX + int64(ci)*(colW+gap)
			writePanelWithBullets(&b, nextID(), fmt.Sprintf("Column %d", ci+1), x, 1700000, colW, 4250000, cols[ci], pal)
		}

	case LayoutMetricStrip:
		writeHeader()
		metrics := card.Slots.Metrics
		n := len(metrics)
		if n > 4 {
			n = 4
		}
		if n > 0 {
			gap := int64(220000)
			cardW := (contentW - gap*int64(n-1)) / int64(n)
			for mi := 0; mi < n; mi++ {
				m := metrics[mi]
				x := marginX + int64(mi)*(cardW+gap)
				writeRect(&b, nextID(), fmt.Sprintf("Metric Card %d", mi+1), x, 1750000, cardW, 2450000, pal.surface, pal.border)
				writeTextBox(&b, nextID(), fmt.Sprintf("Metric Label %d", mi+1), x+180000, 1950000, cardW-360000, 450000, m.Label, 1400, false, pal.muted, "l", "")
				writeTextBox(&b, nextID(), fmt.Sprintf("Metric Value %d", mi+1), x+180000, 2450000, cardW-360000, 900000, m.Value, 3200, true, pal.accent, "l", "")
				if m.Delta != "" {
					writeTextBox(&b, nextID(), fmt.Sprintf("Metric Delta %d", mi+1), x+180000, 3450000, cardW-360000, 450000, m.Delta, 1300, false, pal.ink, "l", "")
				}
			}
		}
		if card.Slots.Body != "" || len(card.Slots.Bullets) > 0 {
			writeBodyBulletsBox(&b, nextID(), "Metric Notes", marginX, 4500000, contentW, 1450000, card.Slots.Body, card.Slots.Bullets, pal)
		}

	case LayoutTimeline:
		writeHeader()
		items := card.Slots.Timeline
		n := len(items)
		if n > 5 {
			n = 5
		}
		if n > 0 {
			// Horizontal connector rail
			writeRect(&b, nextID(), "Timeline Rail", marginX, 2320000, contentW, 36000, pal.accent, "")
			gap := int64(180000)
			nodeW := (contentW - gap*int64(n-1)) / int64(n)
			for ti := 0; ti < n; ti++ {
				it := items[ti]
				x := marginX + int64(ti)*(nodeW+gap)
				writeTextBox(&b, nextID(), fmt.Sprintf("Timeline Date %d", ti+1), x, 1750000, nodeW, 450000, it.Date, 1400, true, pal.accent, "l", "")
				writeRect(&b, nextID(), fmt.Sprintf("Timeline Dot %d", ti+1), x, 2240000, 180000, 180000, pal.accent, "")
				writeRect(&b, nextID(), fmt.Sprintf("Timeline Card %d", ti+1), x, 2650000, nodeW, 3100000, pal.surface, pal.border)
				heading := it.Title
				if it.Status != "" {
					heading = fmt.Sprintf("%s [%s]", it.Title, it.Status)
				}
				writeTextBox(&b, nextID(), fmt.Sprintf("Timeline Title %d", ti+1), x+140000, 2820000, nodeW-280000, 700000, heading, 1600, true, pal.ink, "l", "")
				if it.Description != "" {
					writeTextBox(&b, nextID(), fmt.Sprintf("Timeline Desc %d", ti+1), x+140000, 3600000, nodeW-280000, 1950000, it.Description, 1300, false, pal.muted, "l", "")
				}
			}
		}

	case LayoutSplitMedia:
		writeHeader()
		gap := int64(320000)
		leftW := (contentW - gap) * 55 / 100
		rightW := contentW - gap - leftW
		writeBodyBulletsBox(&b, nextID(), "Split Text", marginX, 1720000, leftW, 4200000, card.Slots.Body, card.Slots.Bullets, pal)
		rightX := marginX + leftW + gap
		writeRect(&b, nextID(), "Media Frame", rightX, 1720000, rightW, 4200000, pal.surface, pal.border)
		mediaLabel := "Visual Media"
		mediaDetail := ""
		if card.Slots.Media != nil {
			if card.Slots.Media.Caption != "" {
				mediaLabel = card.Slots.Media.Caption
			} else if card.Slots.Media.Alt != "" {
				mediaLabel = card.Slots.Media.Alt
			}
			if card.Slots.Media.URL != "" {
				mediaDetail = card.Slots.Media.URL
			}
		}
		writeTextBox(&b, nextID(), "Media Caption", rightX+220000, 3100000, rightW-440000, 900000, mediaLabel, 1800, true, pal.ink, "ctr", "")
		if mediaDetail != "" {
			writeTextBox(&b, nextID(), "Media Reference", rightX+220000, 4100000, rightW-440000, 700000, mediaDetail, 1200, false, pal.muted, "ctr", "")
		}

	case LayoutQuote:
		if strings.TrimSpace(card.Title) != "" {
			writeTextBox(&b, nextID(), "Quote Header", marginX, 520000, contentW, 500000, card.Title, 1800, true, pal.muted, "l", "")
		}
		writeRect(&b, nextID(), "Quote Accent", marginX, 1850000, 100000, 2900000, pal.accent, "")
		quoteText := card.Slots.Body
		var attribution string
		if card.Slots.Quote != nil {
			if strings.TrimSpace(card.Slots.Quote.Text) != "" {
				quoteText = card.Slots.Quote.Text
			}
			attribution = strings.TrimSpace(card.Slots.Quote.Author)
			if strings.TrimSpace(card.Slots.Quote.Role) != "" {
				if attribution != "" {
					attribution += " — " + strings.TrimSpace(card.Slots.Quote.Role)
				} else {
					attribution = strings.TrimSpace(card.Slots.Quote.Role)
				}
			}
		}
		writeTextBox(&b, nextID(), "Quote Text", marginX+320000, 1850000, contentW-320000, 2300000, `“`+quoteText+`”`, 2600, true, pal.ink, "l", "")
		if attribution != "" {
			writeTextBox(&b, nextID(), "Quote Attribution", marginX+320000, 4300000, contentW-320000, 550000, "— "+attribution, 1600, false, pal.muted, "l", "")
		}

	case LayoutTableFocus:
		writeHeader()
		if card.Slots.Table != nil && len(card.Slots.Table.Headers) > 0 {
			writeDrawingMLTable(&b, nextID(), marginX, 1720000, contentW, 4050000, card.Slots.Table, pal)
		} else {
			writeBodyBulletsBox(&b, nextID(), "Table Fallback", marginX, 1720000, contentW, 4050000, card.Slots.Body, card.Slots.Bullets, pal)
		}
	}

	// Footer & slide number
	if strings.TrimSpace(card.Slots.Footer) != "" && card.Layout != LayoutCover {
		writeTextBox(&b, nextID(), "Slide Footer", marginX, slideH-560000, contentW-1800000, 320000, card.Slots.Footer, 1100, false, pal.muted, "l", "")
	}
	writeTextBox(&b, nextID(), "Slide Number", slideW-marginX-1500000, slideH-560000, 1500000, 320000, fmt.Sprintf("%d / %d", slideNum, totalSlides), 1100, false, pal.muted, "r", "")

	b.WriteString(`</p:spTree></p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:sld>`)
	return b.String()
}

func writeRect(b *strings.Builder, id int, name string, x, y, cx, cy int64, fillHex, strokeHex string) {
	fmt.Fprintf(b, `<p:sp><p:nvSpPr><p:cNvPr id="%d" name="%s"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr>`, id, escapeXMLText(name))
	fmt.Fprintf(b, `<p:spPr><a:xfrm><a:off x="%d" y="%d"/><a:ext cx="%d" cy="%d"/></a:xfrm>`, x, y, cx, cy)
	b.WriteString(`<a:prstGeom prst="roundRect"><a:avLst><a:gd name="adj" fmla="val 4000"/></a:avLst></a:prstGeom>`)
	b.WriteString(`<a:solidFill><a:srgbClr val="` + fillHex + `"/></a:solidFill>`)
	if strokeHex != "" {
		b.WriteString(`<a:ln w="12700"><a:solidFill><a:srgbClr val="` + strokeHex + `"/></a:solidFill></a:ln>`)
	} else {
		b.WriteString(`<a:ln><a:noFill/></a:ln>`)
	}
	b.WriteString(`</p:spPr></p:sp>`)
}

func writeTextBox(b *strings.Builder, id int, name string, x, y, cx, cy int64, text string, sz int, bold bool, colorHex, align, phType string) {
	fmt.Fprintf(b, `<p:sp><p:nvSpPr><p:cNvPr id="%d" name="%s"/><p:cNvSpPr/>`, id, escapeXMLText(name))
	if phType != "" {
		fmt.Fprintf(b, `<p:nvPr><p:ph type="%s"/></p:nvPr>`, escapeXMLText(phType))
	} else {
		b.WriteString(`<p:nvPr/>`)
	}
	b.WriteString(`</p:nvSpPr>`)
	fmt.Fprintf(b, `<p:spPr><a:xfrm><a:off x="%d" y="%d"/><a:ext cx="%d" cy="%d"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`, x, y, cx, cy)
	b.WriteString(`<p:txBody><a:bodyPr wrap="square"/><a:lstStyle/>`)
	boldAttr := ""
	if bold {
		boldAttr = ` b="1"`
	}
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), "\n")
	for _, line := range lines {
		fmt.Fprintf(b, `<a:p><a:pPr algn="%s" spcAft="80000"/><a:r><a:rPr lang="en-US" sz="%d"%s dirty="0"><a:solidFill><a:srgbClr val="%s"/></a:solidFill></a:rPr><a:t>%s</a:t></a:r></a:p>`,
			align, sz, boldAttr, colorHex, escapeXMLText(line))
	}
	b.WriteString(`</p:txBody></p:sp>`)
}

func writePanelWithBullets(b *strings.Builder, id int, name string, x, y, cx, cy int64, items []string, pal pptxPalette) {
	fmt.Fprintf(b, `<p:sp><p:nvSpPr><p:cNvPr id="%d" name="%s"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr>`, id, escapeXMLText(name))
	fmt.Fprintf(b, `<p:spPr><a:xfrm><a:off x="%d" y="%d"/><a:ext cx="%d" cy="%d"/></a:xfrm>`, x, y, cx, cy)
	b.WriteString(`<a:prstGeom prst="roundRect"><a:avLst><a:gd name="adj" fmla="val 3500"/></a:avLst></a:prstGeom>`)
	b.WriteString(`<a:solidFill><a:srgbClr val="` + pal.surface + `"/></a:solidFill>`)
	b.WriteString(`<a:ln w="12700"><a:solidFill><a:srgbClr val="` + pal.border + `"/></a:solidFill></a:ln></p:spPr>`)
	b.WriteString(`<p:txBody><a:bodyPr wrap="square" lIns="200000" tIns="200000" rIns="200000" bIns="200000"/><a:lstStyle/>`)
	if len(items) == 0 {
		b.WriteString(`<a:p><a:endParaRPr lang="en-US" sz="1600"/></a:p>`)
	}
	for i, item := range items {
		if i == 0 && len(items) > 1 {
			// Treat first item in multi-item column as column heading
			fmt.Fprintf(b, `<a:p><a:pPr spcAft="160000"/><a:r><a:rPr lang="en-US" sz="1800" b="1" dirty="0"><a:solidFill><a:srgbClr val="%s"/></a:solidFill></a:rPr><a:t>%s</a:t></a:r></a:p>`,
				pal.ink, escapeXMLText(item))
		} else {
			fmt.Fprintf(b, `<a:p><a:pPr marL="280000" indent="-180000" spcAft="120000"><a:buClr><a:srgbClr val="%s"/></a:buClr><a:buChar char="•"/></a:pPr><a:r><a:rPr lang="en-US" sz="1500" dirty="0"><a:solidFill><a:srgbClr val="%s"/></a:solidFill></a:rPr><a:t>%s</a:t></a:r></a:p>`,
				pal.accent, pal.ink, escapeXMLText(item))
		}
	}
	b.WriteString(`</p:txBody></p:sp>`)
}

func writeBodyBulletsBox(b *strings.Builder, id int, name string, x, y, cx, cy int64, body string, bullets []string, pal pptxPalette) {
	fmt.Fprintf(b, `<p:sp><p:nvSpPr><p:cNvPr id="%d" name="%s"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr>`, id, escapeXMLText(name))
	fmt.Fprintf(b, `<p:spPr><a:xfrm><a:off x="%d" y="%d"/><a:ext cx="%d" cy="%d"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`, x, y, cx, cy)
	b.WriteString(`<p:txBody><a:bodyPr wrap="square"/><a:lstStyle/>`)
	wrote := false
	if strings.TrimSpace(body) != "" {
		for _, line := range strings.Split(strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n"), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			fmt.Fprintf(b, `<a:p><a:pPr spcAft="120000"/><a:r><a:rPr lang="en-US" sz="1600" dirty="0"><a:solidFill><a:srgbClr val="%s"/></a:solidFill></a:rPr><a:t>%s</a:t></a:r></a:p>`,
				pal.ink, escapeXMLText(line))
			wrote = true
		}
	}
	for _, bullet := range bullets {
		if strings.TrimSpace(bullet) == "" {
			continue
		}
		fmt.Fprintf(b, `<a:p><a:pPr marL="300000" indent="-200000" spcAft="120000"><a:buClr><a:srgbClr val="%s"/></a:buClr><a:buChar char="•"/></a:pPr><a:r><a:rPr lang="en-US" sz="1600" dirty="0"><a:solidFill><a:srgbClr val="%s"/></a:solidFill></a:rPr><a:t>%s</a:t></a:r></a:p>`,
			pal.accent, pal.ink, escapeXMLText(bullet))
		wrote = true
	}
	if !wrote {
		b.WriteString(`<a:p><a:endParaRPr lang="en-US" sz="1600"/></a:p>`)
	}
	b.WriteString(`</p:txBody></p:sp>`)
}

func writeDrawingMLTable(b *strings.Builder, id int, x, y, cx, cy int64, tbl *TableSlot, pal pptxPalette) {
	colCount := len(tbl.Headers)
	if colCount == 0 {
		return
	}
	colW := cx / int64(colCount)
	totalRows := 1 + len(tbl.Rows)
	rowH := cy / int64(totalRows)
	if rowH > 620000 {
		rowH = 620000
	}
	if rowH < 320000 {
		rowH = 320000
	}

	fmt.Fprintf(b, `<p:graphicFrame><p:nvGraphicFramePr><p:cNvPr id="%d" name="Data Table"/><p:cNvGraphicFramePr><a:graphicFrameLocks noGrp="1"/></p:cNvGraphicFramePr><p:nvPr/></p:nvGraphicFramePr>`, id)
	fmt.Fprintf(b, `<p:xfrm><a:off x="%d" y="%d"/><a:ext cx="%d" cy="%d"/></p:xfrm>`, x, y, cx, rowH*int64(totalRows))
	b.WriteString(`<a:graphic><a:graphicData uri="http://schemas.openxmlformats.org/drawingml/2006/table"><a:tbl>`)
	b.WriteString(`<a:tblPr firstRow="1" bandRow="1"/>`)
	b.WriteString(`<a:tblGrid>`)
	for i := 0; i < colCount; i++ {
		fmt.Fprintf(b, `<a:gridCol w="%d"/>`, colW)
	}
	b.WriteString(`</a:tblGrid>`)

	// Header row
	fmt.Fprintf(b, `<a:tr h="%d">`, rowH)
	for _, h := range tbl.Headers {
		writeTableCell(b, h, true, pal.accent, pal.onAcc, pal.border)
	}
	b.WriteString(`</a:tr>`)

	// Data rows
	for ri, row := range tbl.Rows {
		fill := pal.surface
		if ri%2 == 1 {
			fill = pal.zebra
		}
		fmt.Fprintf(b, `<a:tr h="%d">`, rowH)
		for ci := 0; ci < colCount; ci++ {
			val := ""
			if ci < len(row) {
				val = row[ci]
			}
			writeTableCell(b, val, false, fill, pal.ink, pal.border)
		}
		b.WriteString(`</a:tr>`)
	}

	b.WriteString(`</a:tbl></a:graphicData></a:graphic></p:graphicFrame>`)
}

func writeTableCell(b *strings.Builder, text string, header bool, fillHex, textHex, borderHex string) {
	boldAttr := ""
	sz := 1300
	if header {
		boldAttr = ` b="1"`
		sz = 1400
	}
	b.WriteString(`<a:tc><a:txBody><a:bodyPr anchor="ctr" lIns="120000" rIns="120000" tIns="60000" bIns="60000"/><a:lstStyle/>`)
	fmt.Fprintf(b, `<a:p><a:r><a:rPr lang="en-US" sz="%d"%s dirty="0"><a:solidFill><a:srgbClr val="%s"/></a:solidFill></a:rPr><a:t>%s</a:t></a:r></a:p>`,
		sz, boldAttr, textHex, escapeXMLText(text))
	b.WriteString(`</a:txBody><a:tcPr>`)
	for _, edge := range []string{"lnL", "lnR", "lnT", "lnB"} {
		fmt.Fprintf(b, `<a:%s w="6350"><a:solidFill><a:srgbClr val="%s"/></a:solidFill></a:%s>`, edge, borderHex, edge)
	}
	b.WriteString(`<a:solidFill><a:srgbClr val="` + fillHex + `"/></a:solidFill></a:tcPr></a:tc>`)
}

func pptxContentTypesXML(slideCount int, notesBySlide map[int]string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">`)
	b.WriteString(`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>`)
	b.WriteString(`<Default Extension="xml" ContentType="application/xml"/>`)
	b.WriteString(`<Override PartName="/ppt/presentation.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"/>`)
	b.WriteString(`<Override PartName="/ppt/presProps.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presProps+xml"/>`)
	b.WriteString(`<Override PartName="/ppt/viewProps.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.viewProps+xml"/>`)
	b.WriteString(`<Override PartName="/ppt/tableStyles.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.tableStyles+xml"/>`)
	b.WriteString(`<Override PartName="/ppt/theme/theme1.xml" ContentType="application/vnd.openxmlformats-officedocument.theme+xml"/>`)
	b.WriteString(`<Override PartName="/ppt/slideMasters/slideMaster1.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slideMaster+xml"/>`)
	b.WriteString(`<Override PartName="/ppt/slideLayouts/slideLayout1.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slideLayout+xml"/>`)
	b.WriteString(`<Override PartName="/ppt/slideLayouts/slideLayout2.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slideLayout+xml"/>`)
	b.WriteString(`<Override PartName="/ppt/notesMasters/notesMaster1.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.notesMaster+xml"/>`)
	for i := 1; i <= slideCount; i++ {
		fmt.Fprintf(&b, `<Override PartName="/ppt/slides/slide%d.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slide+xml"/>`, i)
		if _, has := notesBySlide[i]; has {
			fmt.Fprintf(&b, `<Override PartName="/ppt/notesSlides/notesSlide%d.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.notesSlide+xml"/>`, i)
		}
	}
	b.WriteString(`<Override PartName="/docProps/core.xml" ContentType="application/vnd.openxmlformats-package.core-properties+xml"/>`)
	b.WriteString(`<Override PartName="/docProps/app.xml" ContentType="application/vnd.openxmlformats-officedocument.extended-properties+xml"/>`)
	b.WriteString(`</Types>`)
	return b.String()
}

func pptxRootRelsXML() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="ppt/presentation.xml"/>` +
		`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/metadata/core-properties" Target="docProps/core.xml"/>` +
		`<Relationship Id="rId3" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/extended-properties" Target="docProps/app.xml"/>` +
		`</Relationships>`
}

func pptxCorePropsXML(title, author string) string {
	if strings.TrimSpace(author) == "" {
		author = "FDBase ext-slides"
	}
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<cp:coreProperties xmlns:cp="http://schemas.openxmlformats.org/package/2006/metadata/core-properties" xmlns:dc="http://purl.org/dc/elements/1.1/">` +
		`<dc:title>` + escapeXMLText(title) + `</dc:title>` +
		`<dc:creator>` + escapeXMLText(author) + `</dc:creator>` +
		`</cp:coreProperties>`
}

func pptxAppPropsXML(slideCount, notesCount int, aspect string) string {
	presFmt := "Widescreen"
	if aspect == "4:3" {
		presFmt = "On-screen Show (4:3)"
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`+"\n"+
		`<Properties xmlns="http://schemas.openxmlformats.org/officeDocument/2006/extended-properties">`+
		`<Application>FDBase AI Slides Deck</Application>`+
		`<PresentationFormat>%s</PresentationFormat>`+
		`<Slides>%d</Slides>`+
		`<Notes>%d</Notes>`+
		`</Properties>`, escapeXMLText(presFmt), slideCount, notesCount)
}

func pptxPresentationXML(slideCount int, slideW, slideH int64) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<p:presentation xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">`)
	b.WriteString(`<p:sldMasterIdLst><p:sldMasterId id="2147483648" r:id="rId1"/></p:sldMasterIdLst>`)
	b.WriteString(`<p:notesMasterIdLst><p:notesMasterId r:id="rId2"/></p:notesMasterIdLst>`)
	b.WriteString(`<p:sldIdLst>`)
	for i := 1; i <= slideCount; i++ {
		fmt.Fprintf(&b, `<p:sldId id="%d" r:id="rId%d"/>`, 255+i, 6+i)
	}
	b.WriteString(`</p:sldIdLst>`)
	fmt.Fprintf(&b, `<p:sldSz cx="%d" cy="%d"/>`, slideW, slideH)
	b.WriteString(`<p:notesSz cx="6858000" cy="9144000"/>`)
	b.WriteString(`</p:presentation>`)
	return b.String()
}

func pptxPresentationRelsXML(slideCount int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	b.WriteString(`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideMaster" Target="slideMasters/slideMaster1.xml"/>`)
	b.WriteString(`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesMaster" Target="notesMasters/notesMaster1.xml"/>`)
	b.WriteString(`<Relationship Id="rId3" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/presProps" Target="presProps.xml"/>`)
	b.WriteString(`<Relationship Id="rId4" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/viewProps" Target="viewProps.xml"/>`)
	b.WriteString(`<Relationship Id="rId5" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/tableStyles" Target="tableStyles.xml"/>`)
	b.WriteString(`<Relationship Id="rId6" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/theme" Target="theme/theme1.xml"/>`)
	for i := 1; i <= slideCount; i++ {
		fmt.Fprintf(&b, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide%d.xml"/>`, 6+i, i)
	}
	b.WriteString(`</Relationships>`)
	return b.String()
}

func pptxPresPropsXML() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<p:presentationPr xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"/>`
}

func pptxViewPropsXML() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<p:viewPr xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">` +
		`<p:normalViewPr><p:restoredLeft sz="15620"/><p:restoredTop sz="94660"/></p:normalViewPr>` +
		`<p:slideViewPr><p:cSldViewPr><p:cViewPr varScale="1"><p:scale><a:sx n="100" d="100"/><a:sy n="100" d="100"/></p:scale><p:origin x="0" y="0"/></p:cViewPr></p:cSldViewPr></p:slideViewPr>` +
		`</p:viewPr>`
}

func pptxTableStylesXML() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<a:tblStyleLst xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" def="{5C22544A-7EE6-4342-B048-85BDC9FD1C3A}"/>`
}

func pptxThemeXML(pal pptxPalette) string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<a:theme xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" name="FDBase Tone Theme">` +
		`<a:themeElements>` +
		`<a:clrScheme name="FDBase">` +
		`<a:dk1><a:sysClr val="windowText" lastClr="18181B"/></a:dk1>` +
		`<a:lt1><a:sysClr val="window" lastClr="FFFFFF"/></a:lt1>` +
		`<a:dk2><a:srgbClr val="27272A"/></a:dk2>` +
		`<a:lt2><a:srgbClr val="F4F4F5"/></a:lt2>` +
		`<a:accent1><a:srgbClr val="` + pal.accent + `"/></a:accent1>` +
		`<a:accent2><a:srgbClr val="16A34A"/></a:accent2>` +
		`<a:accent3><a:srgbClr val="D97706"/></a:accent3>` +
		`<a:accent4><a:srgbClr val="7C3AED"/></a:accent4>` +
		`<a:accent5><a:srgbClr val="0284C7"/></a:accent5>` +
		`<a:accent6><a:srgbClr val="DC2626"/></a:accent6>` +
		`<a:hlink><a:srgbClr val="` + pal.accent + `"/></a:hlink>` +
		`<a:folHlink><a:srgbClr val="6D28D9"/></a:folHlink>` +
		`</a:clrScheme>` +
		`<a:fontScheme name="FDBase">` +
		`<a:majorFont><a:latin typeface="Calibri"/><a:ea typeface="PingFang SC"/><a:cs typeface="Calibri"/></a:majorFont>` +
		`<a:minorFont><a:latin typeface="Calibri"/><a:ea typeface="PingFang SC"/><a:cs typeface="Calibri"/></a:minorFont>` +
		`</a:fontScheme>` +
		`<a:fmtScheme name="FDBase">` +
		`<a:fillStyleLst><a:solidFill><a:schemeClr val="phClr"/></a:solidFill><a:solidFill><a:schemeClr val="phClr"/></a:solidFill><a:solidFill><a:schemeClr val="phClr"/></a:solidFill></a:fillStyleLst>` +
		`<a:lnStyleLst><a:ln w="9525"><a:solidFill><a:schemeClr val="phClr"/></a:solidFill></a:ln><a:ln w="19050"><a:solidFill><a:schemeClr val="phClr"/></a:solidFill></a:ln><a:ln w="28575"><a:solidFill><a:schemeClr val="phClr"/></a:solidFill></a:ln></a:lnStyleLst>` +
		`<a:effectStyleLst><a:effectStyle><a:effectLst/></a:effectStyle><a:effectStyle><a:effectLst/></a:effectStyle><a:effectStyle><a:effectLst/></a:effectStyle></a:effectStyleLst>` +
		`<a:bgFillStyleLst><a:solidFill><a:schemeClr val="phClr"/></a:solidFill><a:solidFill><a:schemeClr val="phClr"/></a:solidFill><a:solidFill><a:schemeClr val="phClr"/></a:solidFill></a:bgFillStyleLst>` +
		`</a:fmtScheme>` +
		`</a:themeElements>` +
		`</a:theme>`
}

func pptxSlideMasterXML(pal pptxPalette) string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<p:sldMaster xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">` +
		`<p:cSld>` +
		`<p:bg><p:bgPr><a:solidFill><a:srgbClr val="` + pal.bg + `"/></a:solidFill><a:effectLst/></p:bgPr></p:bg>` +
		`<p:spTree>` +
		`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr>` +
		`<p:grpSpPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>` +
		`</p:spTree>` +
		`</p:cSld>` +
		`<p:clrMap bg1="lt1" tx1="dk1" bg2="lt2" tx2="dk2" accent1="accent1" accent2="accent2" accent3="accent3" accent4="accent4" accent5="accent5" accent6="accent6" hlink="hlink" folHlink="folHlink"/>` +
		`<p:sldLayoutIdLst>` +
		`<p:sldLayoutId id="2147483649" r:id="rId1"/>` +
		`<p:sldLayoutId id="2147483650" r:id="rId2"/>` +
		`</p:sldLayoutIdLst>` +
		`</p:sldMaster>`
}

func pptxSlideMasterRelsXML() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideLayout" Target="../slideLayouts/slideLayout1.xml"/>` +
		`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideLayout" Target="../slideLayouts/slideLayout2.xml"/>` +
		`<Relationship Id="rId3" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/theme" Target="../theme/theme1.xml"/>` +
		`</Relationships>`
}

func pptxSlideLayoutXML(name, layoutType string) string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<p:sldLayout xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" type="` + escapeXMLText(layoutType) + `" preserve="1">` +
		`<p:cSld name="` + escapeXMLText(name) + `">` +
		`<p:spTree>` +
		`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr>` +
		`<p:grpSpPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>` +
		`</p:spTree>` +
		`</p:cSld>` +
		`<p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr>` +
		`</p:sldLayout>`
}

func pptxSlideLayoutRelsXML() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideMaster" Target="../slideMasters/slideMaster1.xml"/>` +
		`</Relationships>`
}

func pptxNotesMasterXML() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<p:notesMaster xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">` +
		`<p:cSld>` +
		`<p:bg><p:bgPr><a:solidFill><a:srgbClr val="FFFFFF"/></a:solidFill><a:effectLst/></p:bgPr></p:bg>` +
		`<p:spTree>` +
		`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr>` +
		`<p:grpSpPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>` +
		`</p:spTree>` +
		`</p:cSld>` +
		`<p:clrMap bg1="lt1" tx1="dk1" bg2="lt2" tx2="dk2" accent1="accent1" accent2="accent2" accent3="accent3" accent4="accent4" accent5="accent5" accent6="accent6" hlink="hlink" folHlink="folHlink"/>` +
		`</p:notesMaster>`
}

func pptxNotesMasterRelsXML() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/theme" Target="../theme/theme1.xml"/>` +
		`</Relationships>`
}

func pptxSlideRelsXML(slideNum, layoutNum int, hasNotes bool) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	fmt.Fprintf(&b, `<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideLayout" Target="../slideLayouts/slideLayout%d.xml"/>`, layoutNum)
	if hasNotes {
		fmt.Fprintf(&b, `<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesSlide" Target="../notesSlides/notesSlide%d.xml"/>`, slideNum)
	}
	b.WriteString(`</Relationships>`)
	return b.String()
}

func pptxNotesSlideXML(slideNum int, notes string) string {
	var paras strings.Builder
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(notes, "\r\n", "\n"), "\r", "\n"), "\n")
	for _, line := range lines {
		paras.WriteString(`<a:p><a:r><a:rPr lang="en-US" sz="1200" dirty="0"/><a:t>`)
		paras.WriteString(escapeXMLText(line))
		paras.WriteString(`</a:t></a:r></a:p>`)
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`+"\n"+
		`<p:notes xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">`+
		`<p:cSld><p:spTree>`+
		`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr>`+
		`<p:grpSpPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>`+
		`<p:sp>`+
		`<p:nvSpPr><p:cNvPr id="2" name="Notes Placeholder %d"/><p:cNvSpPr><a:spLocks noGrp="1"/></p:cNvSpPr><p:nvPr><p:ph type="body" idx="1"/></p:nvPr></p:nvSpPr>`+
		`<p:spPr><a:xfrm><a:off x="685800" y="4343400"/><a:ext cx="5486400" cy="4114800"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`+
		`<p:txBody><a:bodyPr/><a:lstStyle/>%s</p:txBody>`+
		`</p:sp>`+
		`</p:spTree></p:cSld>`+
		`<p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr>`+
		`</p:notes>`, slideNum, paras.String())
}

func pptxNotesSlideRelsXML(slideNum int) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`+"\n"+
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`+
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesMaster" Target="../notesMasters/notesMaster1.xml"/>`+
		`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="../slides/slide%d.xml"/>`+
		`</Relationships>`, slideNum)
}
