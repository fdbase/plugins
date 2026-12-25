package main

import (
	"reflect"
	"strings"
	"testing"
)

func allNineLayoutsDeck() *DeckPayload {
	return &DeckPayload{
		Schema:      DocIRSchemaV2,
		Modality:    DocIRModalityDeck,
		ID:          "deck_all_9",
		Title:       "Complete 9-Layout Test Deck",
		Author:      "QA Team",
		AspectRatio: "16:9",
		Theme: DeckTheme{
			Preset:      "brand",
			AccentColor: "#2563EB",
			FontFamily:  "Inter",
		},
		UpdatedAt: "2026-06-01T10:00:00Z",
		Slides: []SlideCard{
			{
				ID:     "c_cover",
				Layout: LayoutCover,
				Title:  "Executive Strategy",
				Slots: CardSlots{
					Subtitle: "2026 Annual Plan",
					Body:     "Prepared for leadership review.",
					Footer:   "Confidential",
					FDBRefs:  []string{"fdb://eng/vfs/file/plan.fdbdoc.md#block:b1"},
				},
				SpeakerNotes: "Open strongly and watch the arrow --> right here.",
			},
			{
				ID:     "c_section",
				Layout: LayoutSection,
				Title:  "Part I: Growth Engine",
				Slots: CardSlots{
					Subtitle: "Key milestones & operational scale",
				},
			},
			{
				ID:     "c_two_col",
				Layout: LayoutTwoCol,
				Title:  "Before vs After",
				Slots: CardSlots{
					Columns: [][]string{
						{"Legacy Flow", "Manual spreadsheets", "Slow approvals"},
						{"FDBase Flow", "Automated pipelines", "Instant governance"},
					},
				},
			},
			{
				ID:     "c_three_col",
				Layout: LayoutThreeCol,
				Title:  "Three Pillars",
				Slots: CardSlots{
					Columns: [][]string{
						{"Speed", "Sub-second rendering"},
						{"Safety", "Zero egress offline"},
						{"Openness", "Pure Apache-2.0"},
					},
				},
			},
			{
				ID:     "c_metrics",
				Layout: LayoutMetricStrip,
				Title:  "Q4 Metrics",
				Slots: CardSlots{
					Metrics: []MetricItem{
						{Label: "ARR", Value: "$12.4M", Delta: "+28%", Trend: "up"},
						{Label: "NRR", Value: "118%", Delta: "+4%", Trend: "up"},
						{Label: "Cycle Time", Value: "6m", Delta: "-85%", Trend: "down"},
					},
					Body: "Audited as of fiscal close.",
				},
				ThemeOverride: &DeckTheme{Preset: "obsidian", AccentColor: "#16A34A"},
			},
			{
				ID:     "c_timeline",
				Layout: LayoutTimeline,
				Title:  "Delivery Timeline",
				Slots: CardSlots{
					Timeline: []TimelineItem{
						{Date: "2026-Q1", Title: "Schema Freeze", Status: "done", Description: "DocIR v2 parity verified"},
						{Date: "2026-Q2", Title: "Slides MVP", Status: "active", Description: "Card flow and PPTX export"},
					},
				},
			},
			{
				ID:     "c_media",
				Layout: LayoutSplitMedia,
				Title:  "Architecture Diagram",
				Slots: CardSlots{
					Media: &MediaSlot{
						URL:     "fdb://eng/assets/arch.png",
						Alt:     "System Topology",
						Caption: "Isolated Sidecar Pipeline",
						Kind:    "diagram",
					},
					Body:    "All rendering stays out-of-process.",
					Bullets: []string{"Zero main bundle growth", "MessageChannel api_proxy"},
				},
			},
			{
				ID:     "c_quote",
				Layout: LayoutQuote,
				Title:  "Customer Feedback",
				Slots: CardSlots{
					Quote: &QuoteSlot{
						Text:   "We cut quarterly deck prep from two days to twenty minutes.\nZero formatting glitches.",
						Author: "Lin Wei",
						Role:   "VP Operations",
					},
				},
			},
			{
				ID:     "c_table",
				Layout: LayoutTableFocus,
				Title:  "Compliance Summary",
				Slots: CardSlots{
					Table: &TableSlot{
						Headers: []string{"Module", "License", "Status"},
						Rows: [][]string{
							{"ext-slides", "Apache-2.0", "Ready | Verified"},
							{"ext-office-tools", "Apache-2.0", "Ready"},
						},
					},
				},
				Meta: map[string]string{"owner": "platform"},
			},
		},
	}
}

func TestMarkdownRoundTrip_AllNineLayoutsLossless(t *testing.T) {
	orig := allNineLayoutsDeck()
	md, err := EncodeMarkdown(orig)
	if err != nil {
		t.Fatalf("EncodeMarkdown failed: %v", err)
	}
	if !strings.Contains(md, "---") {
		t.Fatalf("expected --- slide separators in markdown")
	}

	decoded, err := DecodeMarkdown(md)
	if err != nil {
		t.Fatalf("DecodeMarkdown failed: %v\nMD:\n%s", err, md)
	}

	if !reflect.DeepEqual(orig, decoded) {
		t.Fatalf("round-trip mismatch:\nwant: %+v\ngot:  %+v", orig, decoded)
	}
}

func TestDecodeMarkdown_FreeformAndCodeFenceHorizontalRule(t *testing.T) {
	raw := `# Kickoff Deck
## Welcome Team

---

# Code Example

` + "```yaml" + `
---
key: value
` + "```" + `

- Point A
- Point B

---

# Customer Quote

> Clean declarative slides save hours.
> — Alex Chen | CTO
`
	deck, err := DecodeMarkdown(raw)
	if err != nil {
		t.Fatalf("DecodeMarkdown freeform failed: %v", err)
	}
	if len(deck.Slides) != 3 {
		t.Fatalf("expected 3 slides (ignoring --- inside code fence), got %d", len(deck.Slides))
	}
	if deck.Slides[0].Layout != LayoutCover {
		t.Fatalf("expected slide 0 inferred as cover, got %q", deck.Slides[0].Layout)
	}
	if deck.Slides[2].Layout != LayoutQuote || deck.Slides[2].Slots.Quote == nil || deck.Slides[2].Slots.Quote.Author != "Alex Chen" {
		t.Fatalf("expected slide 2 inferred as quote with author Alex Chen, got %+v", deck.Slides[2])
	}
}

func TestPatchCard_CRUDReorderAndNegativeCases(t *testing.T) {
	deck := DefaultSampleDeck()
	origLen := len(deck.Slides)

	// Add at index 1
	idx := 1
	d1, err := PatchCard(deck, PatchCardRequest{
		Op:    "add",
		Index: &idx,
		Card: &SlideCard{
			ID:     "card_inserted",
			Layout: LayoutSection,
			Title:  "Inserted Section",
		},
	})
	if err != nil {
		t.Fatalf("PatchCard add failed: %v", err)
	}
	if len(d1.Slides) != origLen+1 || d1.Slides[1].ID != "card_inserted" {
		t.Fatalf("unexpected slides after add: len=%d slide[1]=%q", len(d1.Slides), d1.Slides[1].ID)
	}

	// Update
	d2, err := PatchCard(d1, PatchCardRequest{
		Op:     "update",
		CardID: "card_inserted",
		Card: &SlideCard{
			Layout: LayoutQuote,
			Title:  "Updated Quote",
			Slots:  CardSlots{Quote: &QuoteSlot{Text: "Ship fast", Author: "Team"}},
		},
	})
	if err != nil {
		t.Fatalf("PatchCard update failed: %v", err)
	}
	if d2.Slides[1].Layout != LayoutQuote || d2.Slides[1].Title != "Updated Quote" {
		t.Fatalf("update did not apply cleanly: %+v", d2.Slides[1])
	}

	// Reorder to index 0
	zero := 0
	d3, err := PatchCard(d2, PatchCardRequest{
		Op:     "reorder",
		CardID: "card_inserted",
		Index:  &zero,
	})
	if err != nil {
		t.Fatalf("PatchCard reorder failed: %v", err)
	}
	if d3.Slides[0].ID != "card_inserted" {
		t.Fatalf("expected card_inserted at index 0, got %q", d3.Slides[0].ID)
	}

	// Delete
	d4, err := PatchCard(d3, PatchCardRequest{
		Op:     "delete",
		CardID: "card_inserted",
	})
	if err != nil {
		t.Fatalf("PatchCard delete failed: %v", err)
	}
	if len(d4.Slides) != origLen {
		t.Fatalf("expected %d slides after delete, got %d", origLen, len(d4.Slides))
	}

	// Negative tests
	negIdx := 99
	for _, tc := range []struct {
		name string
		req  PatchCardRequest
	}{
		{"invalid_op", PatchCardRequest{Op: "drop_table"}},
		{"out_of_bounds_add", PatchCardRequest{Op: "add", Index: &negIdx, Card: &SlideCard{Layout: LayoutCover}}},
		{"invalid_layout", PatchCardRequest{Op: "add", Card: &SlideCard{Layout: "freeform-pixel"}}},
		{"missing_card_update", PatchCardRequest{Op: "update", CardID: "nonexistent", Card: &SlideCard{Layout: LayoutCover}}},
		{"out_of_bounds_reorder", PatchCardRequest{Op: "reorder", CardID: "card_1", Index: &negIdx}},
		{"duplicate_id_add", PatchCardRequest{Op: "add", Card: &SlideCard{ID: "card_1", Layout: LayoutCover}}},
	} {
		if _, err := PatchCard(deck, tc.req); err == nil {
			t.Fatalf("%s: expected error, got nil", tc.name)
		}
	}

	// Cannot delete last remaining slide
	oneSlide := &DeckPayload{
		Title:  "Solo",
		Slides: []SlideCard{{ID: "only", Layout: LayoutCover, Title: "Only"}},
	}
	if _, err := PatchCard(oneSlide, PatchCardRequest{Op: "delete", CardID: "only"}); err == nil {
		t.Fatalf("expected error deleting last remaining slide")
	}
}

func TestDeckValidationAndAnchorURI(t *testing.T) {
	if uri := CardAnchorURI("sales", "q4/review.fdbslides.json", "card_4"); uri != "fdb://sales/vfs/file/q4/review.fdbslides.json#card:card_4" {
		t.Fatalf("unexpected anchor URI: %q", uri)
	}

	badDecks := []*DeckPayload{
		nil,
		{Schema: "fdb.docir/v9", Slides: []SlideCard{{ID: "c1", Layout: LayoutCover}}},
		{AspectRatio: "21:9", Slides: []SlideCard{{ID: "c1", Layout: LayoutCover}}},
		{Theme: DeckTheme{Preset: "neon-rainbow"}, Slides: []SlideCard{{ID: "c1", Layout: LayoutCover}}},
		{Theme: DeckTheme{AccentColor: "not-a-hex"}, Slides: []SlideCard{{ID: "c1", Layout: LayoutCover}}},
		{Slides: nil},
		{Slides: []SlideCard{{ID: "dup", Layout: LayoutCover}, {ID: "dup", Layout: LayoutSection}}},
	}
	for i, d := range badDecks {
		if err := d.Validate(); err == nil {
			t.Fatalf("badDecks[%d] expected validation error, got nil", i)
		}
	}

	if _, err := DecodeMarkdown("   "); err == nil {
		t.Fatalf("expected error on empty markdown")
	}

	env := DefaultSampleDeck().ToDocIREnvelope()
	if env["schema"] != DocIRSchemaV2 || env["modality"] != DocIRModalityDeck {
		t.Fatalf("unexpected docir envelope header: %+v", env)
	}
	deckPart, _ := env["deck"].(map[string]any)
	if deckPart["aspect_ratio"] != "16:9" {
		t.Fatalf("expected aspect_ratio 16:9 in docir envelope, got %+v", deckPart)
	}
}
