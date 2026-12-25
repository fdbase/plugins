package main

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	pptxMaxSlides        = 100
	pptxDefaultAccentHex = "1D4ED8"
)

// PPTXSlideSpec defines a single content slide in office.build_pptx.
type PPTXSlideSpec struct {
	Title   string   `json:"title"`
	Bullets []string `json:"bullets,omitempty"`
	Body    string   `json:"body,omitempty"`
	Notes   string   `json:"notes,omitempty"`
}

// PPTXBuildRequest defines inputs for generating an OOXML .pptx presentation.
type PPTXBuildRequest struct {
	Title       string          `json:"title"`
	Subtitle    string          `json:"subtitle,omitempty"`
	Author      string          `json:"author,omitempty"`
	CoverNotes  string          `json:"cover_notes,omitempty"`
	AccentColor string          `json:"accent_color,omitempty"`
	Slides      []PPTXSlideSpec `json:"slides,omitempty"`
}

// PPTXBuildStats summarizes the generated presentation.
type PPTXBuildStats struct {
	SlideCount int `json:"slide_count"`
	NotesCount int `json:"notes_count"`
}

// BuildPPTX generates a standards-compliant 16:9 OOXML .pptx deck using only the Go stdlib.
// Produces cover slide + multi-page content slides with DrawingML bullet points and speaker notes.
func BuildPPTX(req PPTXBuildRequest) ([]byte, *PPTXBuildStats, error) {
	title := strings.TrimSpace(req.Title)
	if title == "" && len(req.Slides) == 0 {
		return nil, nil, errors.New("presentation requires a title or at least one slide")
	}
	if title == "" {
		title = "Presentation"
	}
	if len(req.Slides) > pptxMaxSlides {
		return nil, nil, fmt.Errorf("slide count %d exceeds limit %d", len(req.Slides), pptxMaxSlides)
	}

	accent := sanitizeHexColor(req.AccentColor, pptxDefaultAccentHex)

	// Slide 1 is always the Cover Slide; Slides 2..N are content slides.
	totalSlides := 1 + len(req.Slides)
	notesBySlide := make(map[int]string)
	if strings.TrimSpace(req.CoverNotes) != "" {
		notesBySlide[1] = req.CoverNotes
	}
	for i, s := range req.Slides {
		if strings.TrimSpace(s.Notes) != "" {
			notesBySlide[i+2] = s.Notes
		}
	}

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

	if err := writeXML("[Content_Types].xml", buildPPTXContentTypes(totalSlides, notesBySlide)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("_rels/.rels", buildPPTXRootRels()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("docProps/core.xml", buildOOXMLCoreProps(title, req.Author)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("docProps/app.xml", buildPPTXAppProps(totalSlides, len(notesBySlide))); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}

	if err := writeXML("ppt/presentation.xml", buildPPTXPresentationXML(totalSlides)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/_rels/presentation.xml.rels", buildPPTXPresentationRels(totalSlides)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/presProps.xml", buildPPTXPresPropsXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/viewProps.xml", buildPPTXViewPropsXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/tableStyles.xml", buildPPTXTableStylesXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/theme/theme1.xml", buildPPTXThemeXML(accent)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}

	if err := writeXML("ppt/slideMasters/slideMaster1.xml", buildPPTXSlideMasterXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/slideMasters/_rels/slideMaster1.xml.rels", buildPPTXSlideMasterRels()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/slideLayouts/slideLayout1.xml", buildPPTXSlideLayoutXML("Title Slide", "title")); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/slideLayouts/_rels/slideLayout1.xml.rels", buildPPTXSlideLayoutRels()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/slideLayouts/slideLayout2.xml", buildPPTXSlideLayoutXML("Title and Content", "obj")); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/slideLayouts/_rels/slideLayout2.xml.rels", buildPPTXSlideLayoutRels()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/notesMasters/notesMaster1.xml", buildPPTXNotesMasterXML()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if err := writeXML("ppt/notesMasters/_rels/notesMaster1.xml.rels", buildPPTXNotesMasterRels()); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}

	// Cover slide (slide1.xml)
	if err := writeXML("ppt/slides/slide1.xml", buildPPTXCoverSlideXML(title, req.Subtitle, req.Author, accent)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	_, coverHasNotes := notesBySlide[1]
	if err := writeXML("ppt/slides/_rels/slide1.xml.rels", buildPPTXSlideRels(1, 1, coverHasNotes)); err != nil {
		_ = zw.Close()
		return nil, nil, err
	}
	if coverHasNotes {
		if err := writeXML("ppt/notesSlides/notesSlide1.xml", buildPPTXNotesSlideXML(1, notesBySlide[1])); err != nil {
			_ = zw.Close()
			return nil, nil, err
		}
		if err := writeXML("ppt/notesSlides/_rels/notesSlide1.xml.rels", buildPPTXNotesSlideRels(1)); err != nil {
			_ = zw.Close()
			return nil, nil, err
		}
	}

	// Content slides (slide2.xml .. slideN.xml)
	for i, slide := range req.Slides {
		slideNum := i + 2
		if err := writeXML(fmt.Sprintf("ppt/slides/slide%d.xml", slideNum), buildPPTXContentSlideXML(slideNum, totalSlides, slide, accent)); err != nil {
			_ = zw.Close()
			return nil, nil, err
		}
		noteText, hasNotes := notesBySlide[slideNum]
		if err := writeXML(fmt.Sprintf("ppt/slides/_rels/slide%d.xml.rels", slideNum), buildPPTXSlideRels(slideNum, 2, hasNotes)); err != nil {
			_ = zw.Close()
			return nil, nil, err
		}
		if hasNotes {
			if err := writeXML(fmt.Sprintf("ppt/notesSlides/notesSlide%d.xml", slideNum), buildPPTXNotesSlideXML(slideNum, noteText)); err != nil {
				_ = zw.Close()
				return nil, nil, err
			}
			if err := writeXML(fmt.Sprintf("ppt/notesSlides/_rels/notesSlide%d.xml.rels", slideNum), buildPPTXNotesSlideRels(slideNum)); err != nil {
				_ = zw.Close()
				return nil, nil, err
			}
		}
	}

	if err := zw.Close(); err != nil {
		return nil, nil, fmt.Errorf("finalize pptx archive: %w", err)
	}

	return buf.Bytes(), &PPTXBuildStats{
		SlideCount: totalSlides,
		NotesCount: len(notesBySlide),
	}, nil
}

func sanitizeHexColor(raw, fallback string) string {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "#")
	if len(s) != 6 {
		return fallback
	}
	for i := 0; i < 6; i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return fallback
		}
	}
	return strings.ToUpper(s)
}

func buildPPTXContentTypes(slideCount int, notesBySlide map[int]string) string {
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

func buildPPTXRootRels() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="ppt/presentation.xml"/>` +
		`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/package/2006/relationships/metadata/core-properties" Target="docProps/core.xml"/>` +
		`<Relationship Id="rId3" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/extended-properties" Target="docProps/app.xml"/>` +
		`</Relationships>`
}

func buildPPTXAppProps(slideCount, notesCount int) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`+"\n"+
		`<Properties xmlns="http://schemas.openxmlformats.org/officeDocument/2006/extended-properties">`+
		`<Application>FDBase Office Tools</Application>`+
		`<PresentationFormat>Widescreen</PresentationFormat>`+
		`<Slides>%d</Slides>`+
		`<Notes>%d</Notes>`+
		`</Properties>`, slideCount, notesCount)
}

func buildPPTXPresentationXML(slideCount int) string {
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
	b.WriteString(`<p:sldSz cx="12192000" cy="6858000"/>`)
	b.WriteString(`<p:notesSz cx="6858000" cy="9144000"/>`)
	b.WriteString(`</p:presentation>`)
	return b.String()
}

func buildPPTXPresentationRels(slideCount int) string {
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

func buildPPTXPresPropsXML() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<p:presentationPr xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"/>`
}

func buildPPTXViewPropsXML() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<p:viewPr xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">` +
		`<p:normalViewPr><p:restoredLeft sz="15620"/><p:restoredTop sz="94660"/></p:normalViewPr>` +
		`<p:slideViewPr><p:cSldViewPr><p:cViewPr varScale="1"><p:scale><a:sx n="100" d="100"/><a:sy n="100" d="100"/></p:scale><p:origin x="0" y="0"/></p:cViewPr></p:cSldViewPr></p:slideViewPr>` +
		`</p:viewPr>`
}

func buildPPTXTableStylesXML() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<a:tblStyleLst xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" def="{5C22544A-7EE6-4342-B048-85BDC9FD1C3A}"/>`
}

func buildPPTXThemeXML(accentHex string) string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<a:theme xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" name="FDBase Clean Theme">` +
		`<a:themeElements>` +
		`<a:clrScheme name="FDBase">` +
		`<a:dk1><a:sysClr val="windowText" lastClr="111827"/></a:dk1>` +
		`<a:lt1><a:sysClr val="window" lastClr="FFFFFF"/></a:lt1>` +
		`<a:dk2><a:srgbClr val="1F2937"/></a:dk2>` +
		`<a:lt2><a:srgbClr val="F3F4F6"/></a:lt2>` +
		`<a:accent1><a:srgbClr val="` + accentHex + `"/></a:accent1>` +
		`<a:accent2><a:srgbClr val="059669"/></a:accent2>` +
		`<a:accent3><a:srgbClr val="D97706"/></a:accent3>` +
		`<a:accent4><a:srgbClr val="7C3AED"/></a:accent4>` +
		`<a:accent5><a:srgbClr val="0284C7"/></a:accent5>` +
		`<a:accent6><a:srgbClr val="DC2626"/></a:accent6>` +
		`<a:hlink><a:srgbClr val="` + accentHex + `"/></a:hlink>` +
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

func buildPPTXSlideMasterXML() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<p:sldMaster xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">` +
		`<p:cSld>` +
		`<p:bg><p:bgPr><a:solidFill><a:srgbClr val="FFFFFF"/></a:solidFill><a:effectLst/></p:bgPr></p:bg>` +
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

func buildPPTXSlideMasterRels() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideLayout" Target="../slideLayouts/slideLayout1.xml"/>` +
		`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideLayout" Target="../slideLayouts/slideLayout2.xml"/>` +
		`<Relationship Id="rId3" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/theme" Target="../theme/theme1.xml"/>` +
		`</Relationships>`
}

func buildPPTXSlideLayoutXML(name, layoutType string) string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<p:sldLayout xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" type="` + EscapeXMLAttr(layoutType) + `" preserve="1">` +
		`<p:cSld name="` + EscapeXMLAttr(name) + `">` +
		`<p:spTree>` +
		`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr>` +
		`<p:grpSpPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>` +
		`</p:spTree>` +
		`</p:cSld>` +
		`<p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr>` +
		`</p:sldLayout>`
}

func buildPPTXSlideLayoutRels() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideMaster" Target="../slideMasters/slideMaster1.xml"/>` +
		`</Relationships>`
}

func buildPPTXNotesMasterXML() string {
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

func buildPPTXNotesMasterRels() string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/theme" Target="../theme/theme1.xml"/>` +
		`</Relationships>`
}

func buildPPTXSlideRels(slideNum, layoutNum int, hasNotes bool) string {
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

func buildPPTXNotesSlideXML(slideNum int, notes string) string {
	var paras strings.Builder
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(notes, "\r\n", "\n"), "\r", "\n"), "\n")
	for _, line := range lines {
		paras.WriteString(`<a:p><a:r><a:rPr lang="en-US" sz="1200" dirty="0"/><a:t>`)
		paras.WriteString(EscapeXMLText(line))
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

func buildPPTXNotesSlideRels(slideNum int) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`+"\n"+
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`+
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesMaster" Target="../notesMasters/notesMaster1.xml"/>`+
		`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="../slides/slide%d.xml"/>`+
		`</Relationships>`, slideNum)
}

func buildPPTXCoverSlideXML(title, subtitle, author, accentHex string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">`)
	b.WriteString(`<p:cSld><p:spTree>`)
	b.WriteString(`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr>`)
	b.WriteString(`<p:grpSpPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>`)

	// Accent top bar
	b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="2" name="Accent Bar"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr>`)
	b.WriteString(`<p:spPr><a:xfrm><a:off x="914400" y="1600000"/><a:ext cx="1371600" cy="91440"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom><a:solidFill><a:srgbClr val="` + accentHex + `"/></a:solidFill><a:ln><a:noFill/></a:ln></p:spPr></p:sp>`)

	// Main title
	b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="3" name="Cover Title"/><p:cNvSpPr/><p:nvPr><p:ph type="ctrTitle"/></p:nvPr></p:nvSpPr>`)
	b.WriteString(`<p:spPr><a:xfrm><a:off x="914400" y="1920000"/><a:ext cx="10363200" cy="1828800"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`)
	b.WriteString(`<p:txBody><a:bodyPr wrap="square" anchor="ctr"/><a:lstStyle/>`)
	b.WriteString(`<a:p><a:r><a:rPr lang="en-US" sz="4000" b="1" dirty="0"><a:solidFill><a:srgbClr val="111827"/></a:solidFill></a:rPr><a:t>`)
	b.WriteString(EscapeXMLText(title))
	b.WriteString(`</a:t></a:r></a:p></p:txBody></p:sp>`)

	// Subtitle / Author
	subText := strings.TrimSpace(subtitle)
	if strings.TrimSpace(author) != "" {
		if subText != "" {
			subText += "\n" + strings.TrimSpace(author)
		} else {
			subText = strings.TrimSpace(author)
		}
	}
	if subText != "" {
		b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="4" name="Cover Subtitle"/><p:cNvSpPr/><p:nvPr><p:ph type="subTitle" idx="1"/></p:nvPr></p:nvSpPr>`)
		b.WriteString(`<p:spPr><a:xfrm><a:off x="914400" y="3950000"/><a:ext cx="10363200" cy="1371600"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`)
		b.WriteString(`<p:txBody><a:bodyPr wrap="square"/><a:lstStyle/>`)
		for _, line := range strings.Split(strings.ReplaceAll(subText, "\r\n", "\n"), "\n") {
			b.WriteString(`<a:p><a:pPr spcAft="120000"/><a:r><a:rPr lang="en-US" sz="2000" dirty="0"><a:solidFill><a:srgbClr val="4B5563"/></a:solidFill></a:rPr><a:t>`)
			b.WriteString(EscapeXMLText(line))
			b.WriteString(`</a:t></a:r></a:p>`)
		}
		b.WriteString(`</p:txBody></p:sp>`)
	}

	b.WriteString(`</p:spTree></p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:sld>`)
	return b.String()
}

func buildPPTXContentSlideXML(slideNum, totalSlides int, slide PPTXSlideSpec, accentHex string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">`)
	b.WriteString(`<p:cSld><p:spTree>`)
	b.WriteString(`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr>`)
	b.WriteString(`<p:grpSpPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>`)

	// Header accent line
	b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="2" name="Header Rule"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr>`)
	b.WriteString(`<p:spPr><a:xfrm><a:off x="685800" y="1320000"/><a:ext cx="10820400" cy="25400"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom><a:solidFill><a:srgbClr val="` + accentHex + `"/></a:solidFill><a:ln><a:noFill/></a:ln></p:spPr></p:sp>`)

	// Slide title
	slideTitle := strings.TrimSpace(slide.Title)
	if slideTitle == "" {
		slideTitle = fmt.Sprintf("Slide %d", slideNum)
	}
	b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="3" name="Slide Title"/><p:cNvSpPr/><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr>`)
	b.WriteString(`<p:spPr><a:xfrm><a:off x="685800" y="457200"/><a:ext cx="10820400" cy="800000"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`)
	b.WriteString(`<p:txBody><a:bodyPr wrap="square" anchor="b"/><a:lstStyle/>`)
	b.WriteString(`<a:p><a:r><a:rPr lang="en-US" sz="2800" b="1" dirty="0"><a:solidFill><a:srgbClr val="111827"/></a:solidFill></a:rPr><a:t>`)
	b.WriteString(EscapeXMLText(slideTitle))
	b.WriteString(`</a:t></a:r></a:p></p:txBody></p:sp>`)

	// Content body (bullets and/or plain paragraphs)
	b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="4" name="Content Body"/><p:cNvSpPr/><p:nvPr><p:ph idx="1"/></p:nvPr></p:nvSpPr>`)
	b.WriteString(`<p:spPr><a:xfrm><a:off x="685800" y="1600000"/><a:ext cx="10820400" cy="4450000"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`)
	b.WriteString(`<p:txBody><a:bodyPr wrap="square"/><a:lstStyle/>`)

	wrotePara := false
	if strings.TrimSpace(slide.Body) != "" {
		for _, line := range strings.Split(strings.ReplaceAll(strings.ReplaceAll(slide.Body, "\r\n", "\n"), "\r", "\n"), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			b.WriteString(`<a:p><a:pPr spcAft="140000"/><a:r><a:rPr lang="en-US" sz="1800" dirty="0"><a:solidFill><a:srgbClr val="1F2937"/></a:solidFill></a:rPr><a:t>`)
			b.WriteString(EscapeXMLText(line))
			b.WriteString(`</a:t></a:r></a:p>`)
			wrotePara = true
		}
	}
	for _, bullet := range slide.Bullets {
		text := strings.TrimSpace(bullet)
		if text == "" {
			continue
		}
		b.WriteString(`<a:p><a:pPr marL="342900" indent="-228600" spcAft="140000"><a:buClr><a:srgbClr val="` + accentHex + `"/></a:buClr><a:buChar char="•"/></a:pPr>`)
		b.WriteString(`<a:r><a:rPr lang="en-US" sz="2000" dirty="0"><a:solidFill><a:srgbClr val="1F2937"/></a:solidFill></a:rPr><a:t>`)
		b.WriteString(EscapeXMLText(text))
		b.WriteString(`</a:t></a:r></a:p>`)
		wrotePara = true
	}
	if !wrotePara {
		b.WriteString(`<a:p><a:endParaRPr lang="en-US" sz="1800"/></a:p>`)
	}
	b.WriteString(`</p:txBody></p:sp>`)

	// Subtle footer page number
	b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="5" name="Slide Number"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr>`)
	b.WriteString(`<p:spPr><a:xfrm><a:off x="9800000" y="6250000"/><a:ext cx="1706200" cy="365760"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`)
	b.WriteString(`<p:txBody><a:bodyPr/><a:lstStyle/><a:p><a:pPr algn="r"/><a:r><a:rPr lang="en-US" sz="1100" dirty="0"><a:solidFill><a:srgbClr val="9CA3AF"/></a:solidFill></a:rPr><a:t>`)
	fmt.Fprintf(&b, "%d / %d", slideNum, totalSlides)
	b.WriteString(`</a:t></a:r></a:p></p:txBody></p:sp>`)

	b.WriteString(`</p:spTree></p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:sld>`)
	return b.String()
}


// --- Corporate PPTX Master Template Injection (office.fill_pptx_template) ---

var (
	rePPTXSlideNum = regexp.MustCompile(`^ppt/slides/slide(\d+)\.xml$`)
	rePPTXNotesNum = regexp.MustCompile(`^ppt/notesSlides/notesSlide(\d+)\.xml$`)
	reRelIDNum     = regexp.MustCompile(`Id="rId(\d+)"`)
	reSlideIDNum   = regexp.MustCompile(`<p:sldId[^>]*\bid="(\d+)"`)
	reAppSlidesTag = regexp.MustCompile(`<Slides>\d+</Slides>`)
)

// PPTXMetricItem defines a KPI card item on a metric_strip semantic slide.
type PPTXMetricItem struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Delta string `json:"delta,omitempty"`
}

// PPTXCardSlideSpec describes a semantic card slide to append to a corporate .pptx master template.
type PPTXCardSlideSpec struct {
	LayoutHint   string           `json:"layout_hint,omitempty"` // "content" | "cover" | "section" | "two_col" | "metric_strip" | "quote"
	Title        string           `json:"title"`
	Subtitle     string           `json:"subtitle,omitempty"`
	Body         string           `json:"body,omitempty"`
	Bullets      []string         `json:"bullets,omitempty"`
	LeftTitle    string           `json:"left_title,omitempty"`
	LeftBullets  []string         `json:"left_bullets,omitempty"`
	RightTitle   string           `json:"right_title,omitempty"`
	RightBullets []string         `json:"right_bullets,omitempty"`
	Metrics      []PPTXMetricItem `json:"metrics,omitempty"`
	Quote        string           `json:"quote,omitempty"`
	Attribution  string           `json:"attribution,omitempty"`
	Notes        string           `json:"notes,omitempty"`
}

// PPTXTemplateFillRequest defines inputs for office.fill_pptx_template.
type PPTXTemplateFillRequest struct {
	Values       map[string]string   `json:"values,omitempty"`
	AppendSlides []PPTXCardSlideSpec `json:"append_slides,omitempty"`
	AccentColor  string              `json:"accent_color,omitempty"`
}

// PPTXTemplateFillStats reports modifications performed on a corporate .pptx template.
type PPTXTemplateFillStats struct {
	PartsModified  []string `json:"parts_modified"`
	ReplacedCount  int      `json:"replaced_count"`
	SlidesAppended int      `json:"slides_appended"`
	TotalSlides    int      `json:"total_slides"`
	LayoutsUsed    []string `json:"layouts_used,omitempty"`
}

type pptxLayoutInfo struct {
	RelTarget  string // e.g. "../slideLayouts/slideLayout2.xml"
	PartName   string // e.g. "ppt/slideLayouts/slideLayout2.xml"
	LayoutType string // e.g. "title", "obj", "twoObj", "secHead"
	Name       string // e.g. "Title and Content"
}

// FillPPTXTemplate opens an existing corporate .pptx master under SafeZipArchive guardrails,
// replaces {{placeholder}} variables across existing slides and notes (coalescing split <a:r><a:t>
// runs while preserving theme & text formatting), and optionally appends semantic card slides that
// inherit the master's theme and slideLayout parts.
func FillPPTXTemplate(raw []byte, req PPTXTemplateFillRequest, limits ZipLimits) ([]byte, *PPTXTemplateFillStats, error) {
	arch, err := OpenSafeZip(raw, limits)
	if err != nil {
		return nil, nil, err
	}
	if _, ok := arch.Files["ppt/presentation.xml"]; !ok {
		return nil, nil, errors.New("invalid .pptx archive: missing ppt/presentation.xml")
	}
	if len(req.AppendSlides) > pptxMaxSlides {
		return nil, nil, fmt.Errorf("append_slides count %d exceeds limit %d", len(req.AppendSlides), pptxMaxSlides)
	}

	modifiedSet := make(map[string]struct{})
	markModified := func(part string) {
		modifiedSet[part] = struct{}{}
	}
	setEntry := func(part string, data []byte) {
		if _, exists := arch.Files[part]; !exists {
			arch.Order = append(arch.Order, part)
		}
		arch.Files[part] = data
		markModified(part)
	}

	stats := &PPTXTemplateFillStats{
		PartsModified: []string{},
	}

	// Phase 1: Replace {{var}} placeholders across existing slide*.xml and notesSlide*.xml.
	if len(req.Values) > 0 {
		for _, part := range pptxTemplateXMLParts(arch) {
			orig := arch.Files[part]
			if err := ValidateXMLWellFormed(orig); err != nil {
				return nil, nil, fmt.Errorf("invalid xml in %s: %w", part, err)
			}
			updated, rep := replaceParagraphsInPPTXXML(string(orig), req.Values)
			stats.ReplacedCount += rep
			if updated != string(orig) {
				updatedBytes := []byte(updated)
				if err := ValidateXMLWellFormed(updatedBytes); err != nil {
					return nil, nil, fmt.Errorf("generated malformed xml in %s: %w", part, err)
				}
				arch.Files[part] = updatedBytes
				markModified(part)
			}
		}
	}

	existingSlides := 0
	maxSlideNum := 0
	maxNotesNum := 0
	for name := range arch.Files {
		if m := rePPTXSlideNum.FindStringSubmatch(name); m != nil {
			existingSlides++
			if n, err := strconv.Atoi(m[1]); err == nil && n > maxSlideNum {
				maxSlideNum = n
			}
		}
		if m := rePPTXNotesNum.FindStringSubmatch(name); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n > maxNotesNum {
				maxNotesNum = n
			}
		}
	}

	// Phase 2: Append semantic card slides inheriting corporate master theme & slideLayout.
	if len(req.AppendSlides) > 0 {
		if existingSlides+len(req.AppendSlides) > pptxMaxSlides {
			return nil, nil, fmt.Errorf("total slides %d exceeds limit %d", existingSlides+len(req.AppendSlides), pptxMaxSlides)
		}

		presBytes := arch.Files["ppt/presentation.xml"]
		if err := ValidateXMLWellFormed(presBytes); err != nil {
			return nil, nil, fmt.Errorf("invalid xml in ppt/presentation.xml: %w", err)
		}
		presRelsBytes, hasPresRels := arch.Files["ppt/_rels/presentation.xml.rels"]
		if !hasPresRels {
			return nil, nil, errors.New("invalid .pptx archive: missing ppt/_rels/presentation.xml.rels")
		}
		if err := ValidateXMLWellFormed(presRelsBytes); err != nil {
			return nil, nil, fmt.Errorf("invalid xml in ppt/_rels/presentation.xml.rels: %w", err)
		}
		ctBytes, hasCT := arch.Files["[Content_Types].xml"]
		if !hasCT {
			return nil, nil, errors.New("invalid .pptx archive: missing [Content_Types].xml")
		}
		if err := ValidateXMLWellFormed(ctBytes); err != nil {
			return nil, nil, fmt.Errorf("invalid xml in [Content_Types].xml: %w", err)
		}

		layouts := discoverPPTXLayouts(arch)
		if len(layouts) == 0 {
			return nil, nil, errors.New("invalid .pptx template: no ppt/slideLayouts/slideLayout*.xml found")
		}

		accentHex := detectPPTXThemeAccent(arch, req.AccentColor)

		presXML := string(presBytes)
		presRelsXML := string(presRelsBytes)
		ctXML := string(ctBytes)

		nextRelID := maxMatchedInt(reRelIDNum, presRelsXML, 10) + 1
		nextSlideID := maxMatchedInt(reSlideIDNum, presXML, 255) + 1
		if nextSlideID < 256 {
			nextSlideID = 256
		}

		// Ensure notesMaster exists if any appended slide carries speaker notes.
		needsNotesMaster := false
		for _, cs := range req.AppendSlides {
			if strings.TrimSpace(cs.Notes) != "" {
				needsNotesMaster = true
				break
			}
		}
		if needsNotesMaster {
			if _, ok := arch.Files["ppt/notesMasters/notesMaster1.xml"]; !ok {
				setEntry("ppt/notesMasters/notesMaster1.xml", []byte(buildPPTXNotesMasterXML()))
				setEntry("ppt/notesMasters/_rels/notesMaster1.xml.rels", []byte(buildPPTXNotesMasterRels()))
				ctXML = appendContentTypeOverride(ctXML, "/ppt/notesMasters/notesMaster1.xml", "application/vnd.openxmlformats-officedocument.presentationml.notesMaster+xml")
				relID := fmt.Sprintf("rId%d", nextRelID)
				nextRelID++
				presRelsXML = appendRelationshipEntry(presRelsXML, relID, "http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesMaster", "notesMasters/notesMaster1.xml")
			}
		}

		layoutUsedSet := make(map[string]struct{})
		totalAfter := existingSlides + len(req.AppendSlides)

		for idx, card := range req.AppendSlides {
			maxSlideNum++
			slideNum := maxSlideNum
			slidePart := fmt.Sprintf("ppt/slides/slide%d.xml", slideNum)
			slideRelsPart := fmt.Sprintf("ppt/slides/_rels/slide%d.xml.rels", slideNum)

			layout := choosePPTXLayout(layouts, card.LayoutHint)
			layoutUsedSet[path.Base(layout.PartName)] = struct{}{}

			slideXML := buildPPTXCardSlideXML(existingSlides+idx+1, totalAfter, card, accentHex)
			if err := ValidateXMLWellFormed([]byte(slideXML)); err != nil {
				return nil, nil, fmt.Errorf("generated malformed slide xml %s: %w", slidePart, err)
			}
			setEntry(slidePart, []byte(slideXML))

			hasNotes := strings.TrimSpace(card.Notes) != ""
			notesTarget := ""
			if hasNotes {
				maxNotesNum++
				notesNum := maxNotesNum
				notesPart := fmt.Sprintf("ppt/notesSlides/notesSlide%d.xml", notesNum)
				notesRelsPart := fmt.Sprintf("ppt/notesSlides/_rels/notesSlide%d.xml.rels", notesNum)
				notesXML := buildPPTXNotesSlideXML(slideNum, card.Notes)
				notesRelsXML := buildPPTXNotesSlideRels(slideNum)
				if err := ValidateXMLWellFormed([]byte(notesXML)); err != nil {
					return nil, nil, fmt.Errorf("generated malformed notes xml %s: %w", notesPart, err)
				}
				setEntry(notesPart, []byte(notesXML))
				setEntry(notesRelsPart, []byte(notesRelsXML))
				ctXML = appendContentTypeOverride(ctXML, "/"+notesPart, "application/vnd.openxmlformats-officedocument.presentationml.notesSlide+xml")
				notesTarget = fmt.Sprintf("../notesSlides/notesSlide%d.xml", notesNum)
			}

			slideRelsXML := buildCustomPPTXSlideRels(layout.RelTarget, notesTarget)
			setEntry(slideRelsPart, []byte(slideRelsXML))

			ctXML = appendContentTypeOverride(ctXML, "/"+slidePart, "application/vnd.openxmlformats-officedocument.presentationml.slide+xml")

			relID := fmt.Sprintf("rId%d", nextRelID)
			nextRelID++
			presRelsXML = appendRelationshipEntry(presRelsXML, relID, "http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide", fmt.Sprintf("slides/slide%d.xml", slideNum))

			presXML = appendSlideIDEntry(presXML, nextSlideID, relID)
			nextSlideID++
			stats.SlidesAppended++
		}

		for _, check := range []struct {
			name string
			body string
		}{
			{"ppt/presentation.xml", presXML},
			{"ppt/_rels/presentation.xml.rels", presRelsXML},
			{"[Content_Types].xml", ctXML},
		} {
			if err := ValidateXMLWellFormed([]byte(check.body)); err != nil {
				return nil, nil, fmt.Errorf("generated malformed xml in %s: %w", check.name, err)
			}
			setEntry(check.name, []byte(check.body))
		}

		// Update docProps/app.xml <Slides> count if present.
		if appRaw, ok := arch.Files["docProps/app.xml"]; ok {
			updatedApp := reAppSlidesTag.ReplaceAllString(string(appRaw), fmt.Sprintf("<Slides>%d</Slides>", totalAfter))
			if updatedApp != string(appRaw) && ValidateXMLWellFormed([]byte(updatedApp)) == nil {
				setEntry("docProps/app.xml", []byte(updatedApp))
			}
		}

		for l := range layoutUsedSet {
			stats.LayoutsUsed = append(stats.LayoutsUsed, l)
		}
		sort.Strings(stats.LayoutsUsed)
	}

	stats.TotalSlides = existingSlides + stats.SlidesAppended
	for part := range modifiedSet {
		stats.PartsModified = append(stats.PartsModified, part)
	}
	sort.Strings(stats.PartsModified)

	out, err := arch.WriteArchive()
	if err != nil {
		return nil, nil, err
	}
	return out, stats, nil
}

func replaceParagraphsInPPTXXML(src string, values map[string]string) (string, int) {
	pSpans := findTopLevelTagSpans(src, "a:p")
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
		newInner, rep := replaceSinglePPTXParagraphInner(inner, values)
		totalReplaced += rep
		b.WriteString(newInner)
		b.WriteString(src[p.closePos:p.end])
		cursor = p.end
	}
	b.WriteString(src[cursor:])
	return b.String(), totalReplaced
}

func replaceSinglePPTXParagraphInner(inner string, values map[string]string) (string, int) {
	allTSpans := findTopLevelTagSpans(inner, "a:t")
	if len(allTSpans) == 0 {
		return inner, 0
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
	if !strings.Contains(fullText, "{{") {
		return inner, 0
	}

	locMatches := reTemplateToken.FindAllStringSubmatchIndex(fullText, -1)
	if len(locMatches) == 0 {
		return inner, 0
	}

	totalReplaced := 0
	for idx := len(locMatches) - 1; idx >= 0; idx-- {
		m := locMatches[idx]
		kind := ""
		if m[2] >= 0 && m[3] >= 0 {
			kind = fullText[m[2]:m[3]]
		}
		if kind != "" {
			continue
		}
		key := fullText[m[4]:m[5]]
		val, ok := values[key]
		if !ok {
			continue
		}
		if applySegmentReplacement(segs, m[0], m[1], val) {
			totalReplaced++
		}
	}
	if totalReplaced == 0 {
		return inner, 0
	}

	var out strings.Builder
	out.Grow(len(inner) + 32)
	cursor := 0
	for _, seg := range segs {
		if !seg.modified {
			continue
		}
		out.WriteString(inner[cursor:seg.span.start])
		openTag := inner[seg.span.start:seg.span.openEnd]
		out.WriteString(openTag)
		out.WriteString(EscapeXMLText(seg.text))
		out.WriteString("</a:t>")
		cursor = seg.span.end
	}
	out.WriteString(inner[cursor:])
	return out.String(), totalReplaced
}

func discoverPPTXLayouts(arch *SafeZipArchive) []pptxLayoutInfo {
	var names []string
	for name := range arch.Files {
		if strings.HasPrefix(name, "ppt/slideLayouts/slideLayout") && strings.HasSuffix(name, ".xml") {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	layouts := make([]pptxLayoutInfo, 0, len(names))
	for _, part := range names {
		info := pptxLayoutInfo{
			PartName:  part,
			RelTarget: "../slideLayouts/" + path.Base(part),
		}
		dec := xml.NewDecoder(bytes.NewReader(arch.Files[part]))
		dec.Strict = true
		dec.Entity = map[string]string{}
		for {
			tok, err := dec.Token()
			if errors.Is(err, io.EOF) || err != nil {
				break
			}
			se, ok := tok.(xml.StartElement)
			if !ok {
				continue
			}
			if se.Name.Local == "sldLayout" {
				for _, a := range se.Attr {
					if a.Name.Local == "type" {
						info.LayoutType = a.Value
					}
				}
			} else if se.Name.Local == "cSld" {
				for _, a := range se.Attr {
					if a.Name.Local == "name" {
						info.Name = a.Value
					}
				}
				break
			}
		}
		layouts = append(layouts, info)
	}
	return layouts
}

func choosePPTXLayout(layouts []pptxLayoutInfo, hint string) pptxLayoutInfo {
	h := strings.ToLower(strings.TrimSpace(hint))
	matchByType := func(types ...string) (pptxLayoutInfo, bool) {
		for _, want := range types {
			for _, l := range layouts {
				if strings.EqualFold(l.LayoutType, want) {
					return l, true
				}
			}
		}
		return pptxLayoutInfo{}, false
	}

	switch h {
	case "cover", "title":
		if l, ok := matchByType("title", "ctrTitle"); ok {
			return l
		}
	case "section":
		if l, ok := matchByType("secHead", "title"); ok {
			return l
		}
	case "two_col", "two-col", "split":
		if l, ok := matchByType("twoObj", "twoTxTwoObj", "obj"); ok {
			return l
		}
	default:
		if l, ok := matchByType("obj", "tx", "blank"); ok {
			return l
		}
	}
	if len(layouts) >= 2 && h != "cover" && h != "title" {
		return layouts[1]
	}
	return layouts[0]
}

func detectPPTXThemeAccent(arch *SafeZipArchive, explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return sanitizeHexColor(explicit, pptxDefaultAccentHex)
	}
	themeRaw, ok := arch.Files["ppt/theme/theme1.xml"]
	if !ok {
		return pptxDefaultAccentHex
	}
	dec := xml.NewDecoder(bytes.NewReader(themeRaw))
	dec.Strict = true
	dec.Entity = map[string]string{}
	inAccent1 := false
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch el := tok.(type) {
		case xml.StartElement:
			if el.Name.Local == "accent1" {
				inAccent1 = true
			} else if inAccent1 && el.Name.Local == "srgbClr" {
				for _, a := range el.Attr {
					if a.Name.Local == "val" {
						return sanitizeHexColor(a.Value, pptxDefaultAccentHex)
					}
				}
			}
		case xml.EndElement:
			if el.Name.Local == "accent1" {
				inAccent1 = false
			}
		}
	}
	return pptxDefaultAccentHex
}

func maxMatchedInt(re *regexp.Regexp, src string, minVal int) int {
	best := minVal
	for _, m := range re.FindAllStringSubmatch(src, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil && n > best {
			best = n
		}
	}
	return best
}

func buildCustomPPTXSlideRels(layoutTarget, notesTarget string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	fmt.Fprintf(&b, `<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideLayout" Target="%s"/>`, EscapeXMLAttr(layoutTarget))
	if notesTarget != "" {
		fmt.Fprintf(&b, `<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesSlide" Target="%s"/>`, EscapeXMLAttr(notesTarget))
	}
	b.WriteString(`</Relationships>`)
	return b.String()
}

func appendContentTypeOverride(ctXML, partName, contentType string) string {
	override := fmt.Sprintf(`<Override PartName="%s" ContentType="%s"/>`, EscapeXMLAttr(partName), EscapeXMLAttr(contentType))
	if strings.Contains(ctXML, fmt.Sprintf(`PartName="%s"`, EscapeXMLAttr(partName))) {
		return ctXML
	}
	idx := strings.LastIndex(ctXML, "</Types>")
	if idx < 0 {
		return ctXML
	}
	return ctXML[:idx] + override + ctXML[idx:]
}

func appendRelationshipEntry(relsXML, relID, relType, target string) string {
	entry := fmt.Sprintf(`<Relationship Id="%s" Type="%s" Target="%s"/>`, EscapeXMLAttr(relID), EscapeXMLAttr(relType), EscapeXMLAttr(target))
	idx := strings.LastIndex(relsXML, "</Relationships>")
	if idx < 0 {
		return relsXML
	}
	return relsXML[:idx] + entry + relsXML[idx:]
}

func appendSlideIDEntry(presXML string, slideID int, relID string) string {
	entry := fmt.Sprintf(`<p:sldId id="%d" r:id="%s"/>`, slideID, EscapeXMLAttr(relID))
	if idx := strings.LastIndex(presXML, "</p:sldIdLst>"); idx >= 0 {
		return presXML[:idx] + entry + presXML[idx:]
	}
	// If the template had no <p:sldIdLst>, insert one before <p:sldSz or </p:presentation>.
	lst := `<p:sldIdLst>` + entry + `</p:sldIdLst>`
	if idx := strings.Index(presXML, "<p:sldSz"); idx >= 0 {
		return presXML[:idx] + lst + presXML[idx:]
	}
	if idx := strings.LastIndex(presXML, "</p:presentation>"); idx >= 0 {
		return presXML[:idx] + lst + presXML[idx:]
	}
	return presXML
}

func buildPPTXCardSlideXML(slideNum, totalSlides int, card PPTXCardSlideSpec, accentHex string) string {
	layout := strings.ToLower(strings.TrimSpace(card.LayoutHint))
	switch layout {
	case "cover", "title":
		return buildPPTXCoverSlideXML(card.Title, card.Subtitle, card.Body, accentHex)
	case "section":
		return buildPPTXSectionCardSlideXML(card.Title, card.Subtitle, accentHex)
	case "two_col", "two-col", "split":
		return buildPPTXTwoColCardSlideXML(slideNum, totalSlides, card, accentHex)
	case "metric_strip", "metric-strip", "metrics":
		return buildPPTXMetricStripCardSlideXML(slideNum, totalSlides, card, accentHex)
	case "quote":
		return buildPPTXQuoteCardSlideXML(slideNum, totalSlides, card, accentHex)
	default:
		return buildPPTXContentSlideXML(slideNum, totalSlides, PPTXSlideSpec{
			Title:   card.Title,
			Body:    card.Body,
			Bullets: card.Bullets,
			Notes:   card.Notes,
		}, accentHex)
	}
}

func buildPPTXSectionCardSlideXML(title, subtitle, accentHex string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">`)
	b.WriteString(`<p:cSld><p:spTree>`)
	b.WriteString(`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr>`)
	b.WriteString(`<p:grpSpPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>`)
	b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="2" name="Section Accent"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr>`)
	b.WriteString(`<p:spPr><a:xfrm><a:off x="914400" y="2400000"/><a:ext cx="1097280" cy="76200"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom><a:solidFill><a:srgbClr val="` + accentHex + `"/></a:solidFill><a:ln><a:noFill/></a:ln></p:spPr></p:sp>`)
	b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="3" name="Section Title"/><p:cNvSpPr/><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr>`)
	b.WriteString(`<p:spPr><a:xfrm><a:off x="914400" y="2650000"/><a:ext cx="10363200" cy="1400000"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`)
	b.WriteString(`<p:txBody><a:bodyPr wrap="square"/><a:lstStyle/><a:p><a:r><a:rPr lang="en-US" sz="3600" b="1" dirty="0"><a:solidFill><a:srgbClr val="111827"/></a:solidFill></a:rPr><a:t>`)
	b.WriteString(EscapeXMLText(title))
	b.WriteString(`</a:t></a:r></a:p></p:txBody></p:sp>`)
	if strings.TrimSpace(subtitle) != "" {
		b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="4" name="Section Subtitle"/><p:cNvSpPr/><p:nvPr><p:ph type="body" idx="1"/></p:nvPr></p:nvSpPr>`)
		b.WriteString(`<p:spPr><a:xfrm><a:off x="914400" y="4150000"/><a:ext cx="10363200" cy="900000"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`)
		b.WriteString(`<p:txBody><a:bodyPr wrap="square"/><a:lstStyle/><a:p><a:r><a:rPr lang="en-US" sz="2000" dirty="0"><a:solidFill><a:srgbClr val="4B5563"/></a:solidFill></a:rPr><a:t>`)
		b.WriteString(EscapeXMLText(subtitle))
		b.WriteString(`</a:t></a:r></a:p></p:txBody></p:sp>`)
	}
	b.WriteString(`</p:spTree></p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:sld>`)
	return b.String()
}

func buildPPTXTwoColCardSlideXML(slideNum, totalSlides int, card PPTXCardSlideSpec, accentHex string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">`)
	b.WriteString(`<p:cSld><p:spTree>`)
	b.WriteString(`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr>`)
	b.WriteString(`<p:grpSpPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>`)

	// Header accent bar & title
	b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="2" name="Header Rule"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr>`)
	b.WriteString(`<p:spPr><a:xfrm><a:off x="685800" y="1320000"/><a:ext cx="10820400" cy="25400"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom><a:solidFill><a:srgbClr val="` + accentHex + `"/></a:solidFill><a:ln><a:noFill/></a:ln></p:spPr></p:sp>`)
	b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="3" name="Slide Title"/><p:cNvSpPr/><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr>`)
	b.WriteString(`<p:spPr><a:xfrm><a:off x="685800" y="457200"/><a:ext cx="10820400" cy="800000"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`)
	b.WriteString(`<p:txBody><a:bodyPr wrap="square" anchor="b"/><a:lstStyle/><a:p><a:r><a:rPr lang="en-US" sz="2800" b="1" dirty="0"><a:solidFill><a:srgbClr val="111827"/></a:solidFill></a:rPr><a:t>`)
	b.WriteString(EscapeXMLText(card.Title))
	b.WriteString(`</a:t></a:r></a:p></p:txBody></p:sp>`)

	writeColBox := func(id int, name string, x int, heading string, bullets []string) {
		fmt.Fprintf(&b, `<p:sp><p:nvSpPr><p:cNvPr id="%d" name="%s"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr>`, id, EscapeXMLAttr(name))
		fmt.Fprintf(&b, `<p:spPr><a:xfrm><a:off x="%d" y="1600000"/><a:ext cx="5181600" cy="4450000"/></a:xfrm><a:prstGeom prst="roundRect"><a:avLst/></a:prstGeom><a:solidFill><a:srgbClr val="F8FAFC"/></a:solidFill><a:ln w="9525"><a:solidFill><a:srgbClr val="E2E8F0"/></a:solidFill></a:ln></p:spPr>`, x)
		b.WriteString(`<p:txBody><a:bodyPr lIns="228600" tIns="182880" rIns="228600" bIns="182880" wrap="square"/><a:lstStyle/>`)
		if strings.TrimSpace(heading) != "" {
			b.WriteString(`<a:p><a:pPr spcAft="160000"/><a:r><a:rPr lang="en-US" sz="2000" b="1" dirty="0"><a:solidFill><a:srgbClr val="` + accentHex + `"/></a:solidFill></a:rPr><a:t>`)
			b.WriteString(EscapeXMLText(heading))
			b.WriteString(`</a:t></a:r></a:p>`)
		}
		if len(bullets) == 0 {
			b.WriteString(`<a:p><a:endParaRPr lang="en-US" sz="1600"/></a:p>`)
		}
		for _, item := range bullets {
			b.WriteString(`<a:p><a:pPr marL="274320" indent="-182880" spcAft="120000"><a:buClr><a:srgbClr val="` + accentHex + `"/></a:buClr><a:buChar char="•"/></a:pPr><a:r><a:rPr lang="en-US" sz="1700" dirty="0"><a:solidFill><a:srgbClr val="1F2937"/></a:solidFill></a:rPr><a:t>`)
			b.WriteString(EscapeXMLText(item))
			b.WriteString(`</a:t></a:r></a:p>`)
		}
		b.WriteString(`</p:txBody></p:sp>`)
	}

	writeColBox(4, "Left Column", 685800, card.LeftTitle, card.LeftBullets)
	writeColBox(5, "Right Column", 6324600, card.RightTitle, card.RightBullets)

	fmt.Fprintf(&b, `<p:sp><p:nvSpPr><p:cNvPr id="6" name="Slide Number"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr><p:spPr><a:xfrm><a:off x="9800000" y="6250000"/><a:ext cx="1706200" cy="365760"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr><p:txBody><a:bodyPr/><a:lstStyle/><a:p><a:pPr algn="r"/><a:r><a:rPr lang="en-US" sz="1100" dirty="0"><a:solidFill><a:srgbClr val="9CA3AF"/></a:solidFill></a:rPr><a:t>%d / %d</a:t></a:r></a:p></p:txBody></p:sp>`, slideNum, totalSlides)
	b.WriteString(`</p:spTree></p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:sld>`)
	return b.String()
}

func buildPPTXMetricStripCardSlideXML(slideNum, totalSlides int, card PPTXCardSlideSpec, accentHex string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">`)
	b.WriteString(`<p:cSld><p:spTree>`)
	b.WriteString(`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr>`)
	b.WriteString(`<p:grpSpPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>`)

	b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="2" name="Slide Title"/><p:cNvSpPr/><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr>`)
	b.WriteString(`<p:spPr><a:xfrm><a:off x="685800" y="457200"/><a:ext cx="10820400" cy="800000"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`)
	b.WriteString(`<p:txBody><a:bodyPr wrap="square" anchor="b"/><a:lstStyle/><a:p><a:r><a:rPr lang="en-US" sz="2800" b="1" dirty="0"><a:solidFill><a:srgbClr val="111827"/></a:solidFill></a:rPr><a:t>`)
	b.WriteString(EscapeXMLText(card.Title))
	b.WriteString(`</a:t></a:r></a:p></p:txBody></p:sp>`)

	metrics := card.Metrics
	if len(metrics) > 4 {
		metrics = metrics[:4]
	}
	if len(metrics) > 0 {
		totalWidth := 10820400
		gap := 274320
		cardW := (totalWidth - gap*(len(metrics)-1)) / len(metrics)
		for i, m := range metrics {
			x := 685800 + i*(cardW+gap)
			fmt.Fprintf(&b, `<p:sp><p:nvSpPr><p:cNvPr id="%d" name="Metric Card %d"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr>`, 10+i, i+1)
			fmt.Fprintf(&b, `<p:spPr><a:xfrm><a:off x="%d" y="1800000"/><a:ext cx="%d" cy="2400000"/></a:xfrm><a:prstGeom prst="roundRect"><a:avLst/></a:prstGeom><a:solidFill><a:srgbClr val="F8FAFC"/></a:solidFill><a:ln w="12700"><a:solidFill><a:srgbClr val="%s"/></a:solidFill></a:ln></p:spPr>`, x, cardW, accentHex)
			b.WriteString(`<p:txBody><a:bodyPr lIns="200000" tIns="220000" rIns="200000" bIns="200000" wrap="square"/><a:lstStyle/>`)
			b.WriteString(`<a:p><a:pPr spcAft="120000"/><a:r><a:rPr lang="en-US" sz="1400" dirty="0"><a:solidFill><a:srgbClr val="6B7280"/></a:solidFill></a:rPr><a:t>`)
			b.WriteString(EscapeXMLText(m.Label))
			b.WriteString(`</a:t></a:r></a:p>`)
			b.WriteString(`<a:p><a:pPr spcAft="100000"/><a:r><a:rPr lang="en-US" sz="3200" b="1" dirty="0"><a:solidFill><a:srgbClr val="` + accentHex + `"/></a:solidFill></a:rPr><a:t>`)
			b.WriteString(EscapeXMLText(m.Value))
			b.WriteString(`</a:t></a:r></a:p>`)
			if strings.TrimSpace(m.Delta) != "" {
				b.WriteString(`<a:p><a:r><a:rPr lang="en-US" sz="1400" b="1" dirty="0"><a:solidFill><a:srgbClr val="059669"/></a:solidFill></a:rPr><a:t>`)
				b.WriteString(EscapeXMLText(m.Delta))
				b.WriteString(`</a:t></a:r></a:p>`)
			}
			b.WriteString(`</p:txBody></p:sp>`)
		}
	}

	if strings.TrimSpace(card.Body) != "" {
		b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="20" name="Summary Note"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr>`)
		b.WriteString(`<p:spPr><a:xfrm><a:off x="685800" y="4550000"/><a:ext cx="10820400" cy="1300000"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`)
		b.WriteString(`<p:txBody><a:bodyPr wrap="square"/><a:lstStyle/><a:p><a:r><a:rPr lang="en-US" sz="1700" dirty="0"><a:solidFill><a:srgbClr val="374151"/></a:solidFill></a:rPr><a:t>`)
		b.WriteString(EscapeXMLText(card.Body))
		b.WriteString(`</a:t></a:r></a:p></p:txBody></p:sp>`)
	}

	fmt.Fprintf(&b, `<p:sp><p:nvSpPr><p:cNvPr id="21" name="Slide Number"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr><p:spPr><a:xfrm><a:off x="9800000" y="6250000"/><a:ext cx="1706200" cy="365760"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr><p:txBody><a:bodyPr/><a:lstStyle/><a:p><a:pPr algn="r"/><a:r><a:rPr lang="en-US" sz="1100" dirty="0"><a:solidFill><a:srgbClr val="9CA3AF"/></a:solidFill></a:rPr><a:t>%d / %d</a:t></a:r></a:p></p:txBody></p:sp>`, slideNum, totalSlides)
	b.WriteString(`</p:spTree></p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:sld>`)
	return b.String()
}

func buildPPTXQuoteCardSlideXML(slideNum, totalSlides int, card PPTXCardSlideSpec, accentHex string) string {
	quoteText := strings.TrimSpace(card.Quote)
	if quoteText == "" {
		quoteText = card.Body
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">`)
	b.WriteString(`<p:cSld><p:spTree>`)
	b.WriteString(`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr>`)
	b.WriteString(`<p:grpSpPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>`)
	b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="2" name="Quote Bar"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr>`)
	b.WriteString(`<p:spPr><a:xfrm><a:off x="1143000" y="1800000"/><a:ext cx="91440" cy="2800000"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom><a:solidFill><a:srgbClr val="` + accentHex + `"/></a:solidFill><a:ln><a:noFill/></a:ln></p:spPr></p:sp>`)
	b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="3" name="Quote Text"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr>`)
	b.WriteString(`<p:spPr><a:xfrm><a:off x="1500000" y="1800000"/><a:ext cx="9500000" cy="2400000"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`)
	b.WriteString(`<p:txBody><a:bodyPr wrap="square" anchor="ctr"/><a:lstStyle/><a:p><a:r><a:rPr lang="en-US" sz="2800" i="1" dirty="0"><a:solidFill><a:srgbClr val="111827"/></a:solidFill></a:rPr><a:t>`)
	b.WriteString(EscapeXMLText(quoteText))
	b.WriteString(`</a:t></a:r></a:p></p:txBody></p:sp>`)
	if strings.TrimSpace(card.Attribution) != "" {
		b.WriteString(`<p:sp><p:nvSpPr><p:cNvPr id="4" name="Attribution"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr>`)
		b.WriteString(`<p:spPr><a:xfrm><a:off x="1500000" y="4300000"/><a:ext cx="9500000" cy="600000"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>`)
		b.WriteString(`<p:txBody><a:bodyPr wrap="square"/><a:lstStyle/><a:p><a:r><a:rPr lang="en-US" sz="1800" b="1" dirty="0"><a:solidFill><a:srgbClr val="` + accentHex + `"/></a:solidFill></a:rPr><a:t>`)
		b.WriteString(EscapeXMLText("— " + card.Attribution))
		b.WriteString(`</a:t></a:r></a:p></p:txBody></p:sp>`)
	}
	fmt.Fprintf(&b, `<p:sp><p:nvSpPr><p:cNvPr id="5" name="Slide Number"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr><p:spPr><a:xfrm><a:off x="9800000" y="6250000"/><a:ext cx="1706200" cy="365760"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr><p:txBody><a:bodyPr/><a:lstStyle/><a:p><a:pPr algn="r"/><a:r><a:rPr lang="en-US" sz="1100" dirty="0"><a:solidFill><a:srgbClr val="9CA3AF"/></a:solidFill></a:rPr><a:t>%d / %d</a:t></a:r></a:p></p:txBody></p:sp>`, slideNum, totalSlides)
	b.WriteString(`</p:spTree></p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:sld>`)
	return b.String()
}
