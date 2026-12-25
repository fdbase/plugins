package main

import (
	"archive/zip"
	"bytes"
	"io"
	"strings"
	"testing"
)

func readZipEntries(t *testing.T, raw []byte) map[string][]byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("open exported pptx zip: %v", err)
	}
	entries := make(map[string][]byte, len(zr.File))
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open entry %s: %v", f.Name, err)
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read entry %s: %v", f.Name, err)
		}
		entries[f.Name] = data
	}
	return entries
}

func TestExportPPTX_AllNineLayoutsValidOOXML(t *testing.T) {
	deck := allNineLayoutsDeck()
	raw, stats, err := ExportPPTX(deck)
	if err != nil {
		t.Fatalf("ExportPPTX failed: %v", err)
	}
	if stats.SlideCount != 9 {
		t.Fatalf("expected 9 slides, got %d", stats.SlideCount)
	}
	if stats.NotesCount != 1 {
		t.Fatalf("expected 1 notes slide, got %d", stats.NotesCount)
	}
	if stats.SizeBytes != len(raw) || len(raw) < 2000 {
		t.Fatalf("unexpected pptx byte size %d", len(raw))
	}

	entries := readZipEntries(t, raw)
	required := []string{
		"[Content_Types].xml",
		"_rels/.rels",
		"docProps/core.xml",
		"docProps/app.xml",
		"ppt/presentation.xml",
		"ppt/_rels/presentation.xml.rels",
		"ppt/theme/theme1.xml",
		"ppt/slideMasters/slideMaster1.xml",
		"ppt/notesMasters/notesMaster1.xml",
		"ppt/slides/slide1.xml",
		"ppt/slides/slide9.xml",
		"ppt/notesSlides/notesSlide1.xml",
	}
	for _, name := range required {
		if _, ok := entries[name]; !ok {
			t.Fatalf("missing required OOXML part %q", name)
		}
	}

	// Strictly validate every XML and .rels file in the archive.
	for name, data := range entries {
		if strings.HasSuffix(name, ".xml") || strings.HasSuffix(name, ".rels") {
			if err := validateXMLWellFormed(data); err != nil {
				t.Fatalf("OOXML entry %q failed strict XML validation: %v", name, err)
			}
		}
	}

	// Verify table-focus slide contains native DrawingML <a:tbl>
	slide9 := string(entries["ppt/slides/slide9.xml"])
	if !strings.Contains(slide9, "<a:tbl>") || !strings.Contains(slide9, "ext-slides") {
		t.Fatalf("expected native DrawingML table in slide9.xml")
	}

	// Verify metric-strip slide contains KPI value and obsidian theme override background
	slide5 := string(entries["ppt/slides/slide5.xml"])
	if !strings.Contains(slide5, "$12.4M") || !strings.Contains(slide5, `val="111318"`) {
		t.Fatalf("expected KPI value and obsidian dark bg in slide5.xml")
	}

	// Verify speaker notes content
	notes1 := string(entries["ppt/notesSlides/notesSlide1.xml"])
	if !strings.Contains(notes1, "Open strongly") {
		t.Fatalf("expected speaker notes text in notesSlide1.xml")
	}
}

func TestExportPPTX_XMLInjectionAndControlCharDefense(t *testing.T) {
	adversarial := &DeckPayload{
		Title:       `Q4 <script>alert("xss")</script> & ]]> Review`,
		Author:      `<!DOCTYPE foo [<!ENTITY xxe SYSTEM "file:///etc/passwd">]>`,
		AspectRatio: "4:3",
		Theme:       DeckTheme{Preset: "paper", AccentColor: "#1D4ED8"},
		Slides: []SlideCard{
			{
				ID:     "s_evil",
				Layout: LayoutTableFocus,
				Title:  "Evil \x00\x07\x1f </a:t><p:sp/><a:t> Title",
				Slots: CardSlots{
					Subtitle: `Attr "quote" & 'apos' <tag>`,
					Table: &TableSlot{
						Headers: []string{"Col <1>", "Col & 2"},
						Rows: [][]string{
							{`<img src=x onerror=alert(1)>`, "Line\x00Null"},
						},
					},
				},
				SpeakerNotes: `Notes with <!ENTITY bad "boom"> & </a:t><a:t>injected`,
			},
		},
	}

	raw, stats, err := ExportPPTX(adversarial)
	if err != nil {
		t.Fatalf("ExportPPTX adversarial failed: %v", err)
	}
	if stats.Aspect != "4:3" {
		t.Fatalf("expected 4:3 aspect ratio, got %q", stats.Aspect)
	}

	entries := readZipEntries(t, raw)
	for name, data := range entries {
		if err := validateXMLWellFormed(data); err != nil {
			t.Fatalf("adversarial entry %q failed strict XML validation: %v", name, err)
		}
		if bytes.Contains(data, []byte("<script>")) || bytes.Contains(data, []byte("<!DOCTYPE")) || bytes.Contains(data, []byte("<!ENTITY")) {
			t.Fatalf("adversarial entry %q contains unescaped XML/DTD payload", name)
		}
		if bytes.ContainsRune(data, 0) {
			t.Fatalf("adversarial entry %q contains NUL byte", name)
		}
	}

	pres := string(entries["ppt/presentation.xml"])
	if !strings.Contains(pres, `cx="9144000"`) {
		t.Fatalf("expected 4:3 slide width 9144000 EMU in presentation.xml")
	}
}

func TestExportPPTX_RejectsInvalidInputs(t *testing.T) {
	if _, _, err := ExportPPTX(nil); err == nil {
		t.Fatalf("expected error for nil deck")
	}
	if _, _, err := ExportPPTX(&DeckPayload{Title: "Empty"}); err == nil {
		t.Fatalf("expected error for empty slides")
	}
}
