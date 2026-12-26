package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/fdbase/open-office-kit/go/docir"
)

const (
	// DocIRSchemaV2 aligns .fdbslides.json with FDBase Document IR v2 DeckPayload.
	DocIRSchemaV2 = docir.SchemaVersion
	// DocIRModalityDeck identifies the presentation modality in fdb.docir/v2.
	DocIRModalityDeck = string(docir.ModalityDeck)

	// MaxDeckCards caps slides per presentation to prevent memory/CPU abuse.
	MaxDeckCards = 100
	// MaxDeckPayloadBytes caps raw JSON or Markdown payload size (4 MiB, aligned with api_proxy).
	MaxDeckPayloadBytes = 4 << 20
)

// CardLayout enumerates the 9 industrial-grade semantic slide layout primitives.
type CardLayout string

const (
	LayoutCover       CardLayout = "cover"
	LayoutSection     CardLayout = "section"
	LayoutTwoCol      CardLayout = "two-col"
	LayoutThreeCol    CardLayout = "three-col"
	LayoutMetricStrip CardLayout = "metric-strip"
	LayoutTimeline    CardLayout = "timeline"
	LayoutSplitMedia  CardLayout = "split-media"
	LayoutQuote       CardLayout = "quote"
	LayoutTableFocus  CardLayout = "table-focus"
)

// AllCardLayouts lists every supported semantic layout primitive in canonical order.
var AllCardLayouts = []CardLayout{
	LayoutCover,
	LayoutSection,
	LayoutTwoCol,
	LayoutThreeCol,
	LayoutMetricStrip,
	LayoutTimeline,
	LayoutSplitMedia,
	LayoutQuote,
	LayoutTableFocus,
}

var validLayoutSet = func() map[CardLayout]bool {
	m := make(map[CardLayout]bool, len(AllCardLayouts))
	for _, l := range AllCardLayouts {
		m[l] = true
	}
	return m
}()

// IsValidLayout reports whether layout is one of the 9 canonical semantic primitives.
func IsValidLayout(layout CardLayout) bool {
	return validLayoutSet[layout]
}

// DeckTheme configures visual skin tokens layered over Tone UI v1.3 variables.
type DeckTheme struct {
	Preset      string `json:"preset,omitempty"`      // "paper" | "obsidian" | "brand"
	AccentColor string `json:"accentColor,omitempty"` // optional hex color for PPTX export e.g. "#2563EB"
	FontFamily  string `json:"fontFamily,omitempty"`  // optional font family hint
}

// MetricItem represents a KPI stat card inside a metric-strip layout.
type MetricItem struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Delta string `json:"delta,omitempty"`
	Trend string `json:"trend,omitempty"` // "up" | "down" | "flat"
}

// TimelineItem represents a milestone node inside a timeline layout.
type TimelineItem struct {
	Date        string `json:"date"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Status      string `json:"status,omitempty"` // "done" | "active" | "planned"
}

// MediaSlot represents an image, diagram, or embedded visual inside a split-media layout.
type MediaSlot struct {
	URL     string `json:"url,omitempty"`
	Alt     string `json:"alt,omitempty"`
	Caption string `json:"caption,omitempty"`
	Kind    string `json:"kind,omitempty"` // "image" | "diagram" | "chart"
}

// QuoteSlot represents a featured quotation inside a quote layout.
type QuoteSlot struct {
	Text   string `json:"text"`
	Author string `json:"author,omitempty"`
	Role   string `json:"role,omitempty"`
}

// TableSlot represents structured tabular data inside a table-focus layout.
type TableSlot struct {
	Headers []string   `json:"headers,omitempty"`
	Rows    [][]string `json:"rows,omitempty"`
}

// CardSlots holds typed semantic content slots for any layout primitive.
type CardSlots struct {
	Subtitle string         `json:"subtitle,omitempty"`
	Body     string         `json:"body,omitempty"`
	Bullets  []string       `json:"bullets,omitempty"`
	Columns  [][]string     `json:"columns,omitempty"`
	Metrics  []MetricItem   `json:"metrics,omitempty"`
	Timeline []TimelineItem `json:"timeline,omitempty"`
	Media    *MediaSlot     `json:"media,omitempty"`
	Quote    *QuoteSlot     `json:"quote,omitempty"`
	Table    *TableSlot     `json:"table,omitempty"`
	Footer   string         `json:"footer,omitempty"`
	FDBRefs  []string       `json:"fdbRefs,omitempty"`
}

// SlideCard is a single declarative semantic slide in a DeckPayload.
type SlideCard struct {
	ID            string            `json:"id"`
	Layout        CardLayout        `json:"layout"`
	Title         string            `json:"title"`
	Slots         CardSlots         `json:"slots"`
	SpeakerNotes  string            `json:"speakerNotes,omitempty"`
	ThemeOverride *DeckTheme        `json:"themeOverride,omitempty"`
	Meta          map[string]string `json:"meta,omitempty"`
}

// DeckPayload is the canonical .fdbslides.json document aligned with fdb.docir/v2.
type DeckPayload struct {
	Schema      string      `json:"schema"`
	Modality    string      `json:"modality"`
	ID          string      `json:"id,omitempty"`
	Title       string      `json:"title"`
	Author      string      `json:"author,omitempty"`
	AspectRatio string      `json:"aspect_ratio"`
	Theme       DeckTheme   `json:"theme"`
	Slides      []SlideCard `json:"slides"`
	UpdatedAt   string      `json:"updatedAt,omitempty"`
}

// PatchCardRequest specifies a targeted AI or UI mutation on a single card inside a DeckPayload.
type PatchCardRequest struct {
	Op     string     `json:"op"`               // "add" | "update" | "delete" | "reorder"
	CardID string     `json:"card_id,omitempty"`
	Index  *int       `json:"index,omitempty"`
	Card   *SlideCard `json:"card,omitempty"`
}

// Normalize fills safe defaults on DeckPayload without overwriting explicit values.
func (d *DeckPayload) Normalize() {
	if strings.TrimSpace(d.Schema) == "" {
		d.Schema = DocIRSchemaV2
	}
	if strings.TrimSpace(d.Modality) == "" {
		d.Modality = DocIRModalityDeck
	}
	if strings.TrimSpace(d.AspectRatio) == "" {
		d.AspectRatio = "16:9"
	}
	if strings.TrimSpace(d.Theme.Preset) == "" {
		d.Theme.Preset = "paper"
	}
	if strings.TrimSpace(d.Title) == "" && len(d.Slides) > 0 && strings.TrimSpace(d.Slides[0].Title) != "" {
		d.Title = strings.TrimSpace(d.Slides[0].Title)
	}
	if strings.TrimSpace(d.Title) == "" {
		d.Title = "Untitled Deck"
	}
	usedIDs := make(map[string]bool, len(d.Slides))
	for i := range d.Slides {
		id := strings.TrimSpace(d.Slides[i].ID)
		if id == "" || usedIDs[id] {
			n := i + 1
			for {
				cand := fmt.Sprintf("card_%d", n)
				if !usedIDs[cand] {
					id = cand
					break
				}
				n++
			}
		}
		d.Slides[i].ID = id
		usedIDs[id] = true
		if d.Slides[i].Layout == "" {
			if i == 0 {
				d.Slides[i].Layout = LayoutCover
			} else {
				d.Slides[i].Layout = LayoutTwoCol
			}
		}
	}
}

// Validate enforces structural, bounds, and semantic layout invariants on a DeckPayload.
func (d *DeckPayload) Validate() error {
	if d == nil {
		return errors.New("deck payload is required")
	}
	if d.Schema != "" && d.Schema != DocIRSchemaV2 {
		return fmt.Errorf("unsupported deck schema %q (expected %q)", d.Schema, DocIRSchemaV2)
	}
	if d.Modality != "" && d.Modality != DocIRModalityDeck {
		return fmt.Errorf("unsupported deck modality %q (expected %q)", d.Modality, DocIRModalityDeck)
	}
	if d.AspectRatio != "" && d.AspectRatio != "16:9" && d.AspectRatio != "4:3" {
		return fmt.Errorf("unsupported aspect_ratio %q (expected 16:9 or 4:3)", d.AspectRatio)
	}
	if err := validateTheme(d.Theme); err != nil {
		return err
	}
	if len(d.Slides) == 0 {
		return errors.New("deck must contain at least one slide card")
	}
	if len(d.Slides) > MaxDeckCards {
		return fmt.Errorf("deck contains %d slides, exceeding limit %d", len(d.Slides), MaxDeckCards)
	}

	seen := make(map[string]bool, len(d.Slides))
	for i, c := range d.Slides {
		if strings.TrimSpace(c.ID) == "" {
			return fmt.Errorf("slide[%d] is missing required id", i)
		}
		if seen[c.ID] {
			return fmt.Errorf("duplicate slide card id %q", c.ID)
		}
		seen[c.ID] = true
		if !IsValidLayout(c.Layout) {
			return fmt.Errorf("slide %q uses unsupported layout %q", c.ID, c.Layout)
		}
		if c.ThemeOverride != nil {
			if err := validateTheme(*c.ThemeOverride); err != nil {
				return fmt.Errorf("slide %q themeOverride: %w", c.ID, err)
			}
		}
	}
	return nil
}

func validateTheme(t DeckTheme) error {
	switch strings.TrimSpace(t.Preset) {
	case "", "paper", "obsidian", "brand":
	default:
		return fmt.Errorf("unsupported theme preset %q (expected paper, obsidian, or brand)", t.Preset)
	}
	if strings.TrimSpace(t.AccentColor) != "" {
		if _, ok := parseHexColorStrict(t.AccentColor); !ok {
			return fmt.Errorf("invalid theme accentColor %q (expected 6-digit hex e.g. #2563EB)", t.AccentColor)
		}
	}
	return nil
}

func parseHexColorStrict(raw string) (string, bool) {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "#")
	if len(s) != 6 {
		return "", false
	}
	for i := 0; i < 6; i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return "", false
		}
	}
	return strings.ToUpper(s), true
}

// Clone deep-copies a DeckPayload via JSON round-trip.
func (d *DeckPayload) Clone() (*DeckPayload, error) {
	raw, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	var out DeckPayload
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CardAnchorURI builds the canonical FDBase resource anchor URI for a slide card.
func CardAnchorURI(space, relPath, cardID string) string {
	sp := strings.Trim(strings.TrimSpace(space), "/")
	if sp == "" {
		sp = "default"
	}
	rp := strings.TrimPrefix(strings.TrimSpace(relPath), "/")
	if rp == "" {
		rp = "deck.fdbslides.json"
	}
	return fmt.Sprintf("fdb://%s/vfs/file/%s#card:%s", sp, rp, strings.TrimSpace(cardID))
}

// ToCanonicalDocIR projects DeckPayload into a typed open-office-kit/go/docir.Envelope.
func (d *DeckPayload) ToCanonicalDocIR() *docir.Envelope {
	c, err := d.Clone()
	if err != nil {
		c = d
	}
	c.Normalize()
	slides := make([]docir.Slide, 0, len(c.Slides))
	for _, s := range c.Slides {
		slots := make(map[string][]docir.Block)
		if s.Slots.Body != "" {
			slots["body"] = []docir.Block{{
				ID:      s.ID + "_body",
				Type:    docir.BlockParagraph,
				Inlines: []docir.Inline{{Kind: docir.InlineText, Text: s.Slots.Body}},
			}}
		}
		if len(s.Slots.Bullets) > 0 {
			items := make([]docir.Block, 0, len(s.Slots.Bullets))
			for i, b := range s.Slots.Bullets {
				items = append(items, docir.Block{
					ID:      fmt.Sprintf("%s_li_%d", s.ID, i+1),
					Type:    docir.BlockListItem,
					Inlines: []docir.Inline{{Kind: docir.InlineText, Text: b}},
				})
			}
			slots["bullets"] = []docir.Block{{
				ID:       s.ID + "_list",
				Type:     docir.BlockList,
				Children: items,
			}}
		}
		slideObj := docir.Slide{
			ID:         s.ID,
			LayoutHint: string(s.Layout),
			Title:      s.Title,
			Notes:      s.SpeakerNotes,
		}
		if len(slots) > 0 {
			slideObj.Slots = slots
		}
		slides = append(slides, slideObj)
	}
	return &docir.Envelope{
		Schema:   docir.SchemaVersion,
		Modality: docir.ModalityDeck,
		DocMeta: docir.DocMeta{
			DocID: c.ID,
			Title: c.Title,
		},
		Deck: &docir.DeckPayload{
			AspectRatio: c.AspectRatio,
			Theme:       c.Theme.Preset,
			Slides:      slides,
		},
	}
}

// ToDocIREnvelope projects DeckPayload into a canonical fdb.docir/v2 Envelope
// interoperable with github.com/fdbase/open-office-kit/go/docir.
func (d *DeckPayload) ToDocIREnvelope() map[string]any {
	env := d.ToCanonicalDocIR()
	raw, err := json.Marshal(env)
	if err != nil {
		return map[string]any{
			"schema":   DocIRSchemaV2,
			"modality": DocIRModalityDeck,
		}
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// PatchCard applies a validated add, update, delete, or reorder operation to a copy of deck.
func PatchCard(deck *DeckPayload, req PatchCardRequest) (*DeckPayload, error) {
	if deck == nil {
		return nil, errors.New("deck is required")
	}
	out, err := deck.Clone()
	if err != nil {
		return nil, err
	}
	out.Normalize()

	op := strings.ToLower(strings.TrimSpace(req.Op))
	switch op {
	case "add":
		if req.Card == nil {
			return nil, errors.New("add requires card payload")
		}
		if len(out.Slides) >= MaxDeckCards {
			return nil, fmt.Errorf("cannot add slide: deck already has %d slides (max %d)", len(out.Slides), MaxDeckCards)
		}
		card := *req.Card
		if card.Layout == "" {
			card.Layout = LayoutTwoCol
		}
		if !IsValidLayout(card.Layout) {
			return nil, fmt.Errorf("unsupported layout %q", card.Layout)
		}
		if strings.TrimSpace(card.ID) == "" {
			card.ID = nextUniqueCardID(out.Slides)
		} else {
			for _, existing := range out.Slides {
				if existing.ID == card.ID {
					return nil, fmt.Errorf("card id %q already exists", card.ID)
				}
			}
		}
		idx := len(out.Slides)
		if req.Index != nil {
			idx = *req.Index
			if idx < 0 || idx > len(out.Slides) {
				return nil, fmt.Errorf("insert index %d out of range [0..%d]", idx, len(out.Slides))
			}
		}
		out.Slides = append(out.Slides, SlideCard{})
		copy(out.Slides[idx+1:], out.Slides[idx:])
		out.Slides[idx] = card

	case "update":
		targetID := strings.TrimSpace(req.CardID)
		if targetID == "" && req.Card != nil {
			targetID = strings.TrimSpace(req.Card.ID)
		}
		if targetID == "" {
			return nil, errors.New("update requires card_id")
		}
		if req.Card == nil {
			return nil, errors.New("update requires card payload")
		}
		pos := findCardIndex(out.Slides, targetID)
		if pos < 0 {
			return nil, fmt.Errorf("card %q not found", targetID)
		}
		updated := *req.Card
		updated.ID = targetID
		if updated.Layout == "" {
			updated.Layout = out.Slides[pos].Layout
		}
		if !IsValidLayout(updated.Layout) {
			return nil, fmt.Errorf("unsupported layout %q", updated.Layout)
		}
		out.Slides[pos] = updated

	case "delete":
		targetID := strings.TrimSpace(req.CardID)
		if targetID == "" {
			return nil, errors.New("delete requires card_id")
		}
		if len(out.Slides) <= 1 {
			return nil, errors.New("cannot delete the last remaining slide card")
		}
		pos := findCardIndex(out.Slides, targetID)
		if pos < 0 {
			return nil, fmt.Errorf("card %q not found", targetID)
		}
		out.Slides = append(out.Slides[:pos], out.Slides[pos+1:]...)

	case "reorder":
		targetID := strings.TrimSpace(req.CardID)
		if targetID == "" {
			return nil, errors.New("reorder requires card_id")
		}
		if req.Index == nil {
			return nil, errors.New("reorder requires target index")
		}
		newIdx := *req.Index
		if newIdx < 0 || newIdx >= len(out.Slides) {
			return nil, fmt.Errorf("reorder index %d out of range [0..%d]", newIdx, len(out.Slides)-1)
		}
		oldIdx := findCardIndex(out.Slides, targetID)
		if oldIdx < 0 {
			return nil, fmt.Errorf("card %q not found", targetID)
		}
		if oldIdx != newIdx {
			card := out.Slides[oldIdx]
			without := append(out.Slides[:oldIdx], out.Slides[oldIdx+1:]...)
			res := make([]SlideCard, 0, len(out.Slides))
			res = append(res, without[:newIdx]...)
			res = append(res, card)
			res = append(res, without[newIdx:]...)
			out.Slides = res
		}

	default:
		return nil, fmt.Errorf("unsupported patch op %q (expected add, update, delete, or reorder)", req.Op)
	}

	if err := out.Validate(); err != nil {
		return nil, err
	}
	return out, nil
}

func findCardIndex(slides []SlideCard, cardID string) int {
	for i, s := range slides {
		if s.ID == cardID {
			return i
		}
	}
	return -1
}

func nextUniqueCardID(slides []SlideCard) string {
	used := make(map[string]bool, len(slides))
	for _, s := range slides {
		used[s.ID] = true
	}
	for n := len(slides) + 1; ; n++ {
		cand := fmt.Sprintf("card_%d", n)
		if !used[cand] {
			return cand
		}
	}
}

// DefaultSampleDeck creates a polished multi-layout showcase deck for standalone preview and demos.
func DefaultSampleDeck() *DeckPayload {
	d := &DeckPayload{
		Schema:      DocIRSchemaV2,
		Modality:    DocIRModalityDeck,
		ID:          "deck_sample_fdbase",
		Title:       "FDBase AI-Native Slides Studio",
		Author:      "FDBase Open Office Suite",
		AspectRatio: "16:9",
		Theme: DeckTheme{
			Preset:      "paper",
			AccentColor: "#2563EB",
		},
		Slides: []SlideCard{
			{
				ID:     "card_1",
				Layout: LayoutCover,
				Title:  "AI-Native Declarative Presentations",
				Slots: CardSlots{
					Subtitle: "Semantic Card Flow • Lossless Markdown • Editable PPTX • Zero-WebView Mobile",
					Footer:   "FDBase ext-slides · Apache-2.0 · Offline-First",
				},
				SpeakerNotes: "Welcome to ext-slides. Press Arrow keys or Space to advance, N to toggle speaker notes, and Esc for Grid Overview.",
			},
			{
				ID:     "card_2",
				Layout: LayoutMetricStrip,
				Title:  "Engineering & Performance Highlights",
				Slots: CardSlots{
					Subtitle: "Built for zero main-bundle overhead and instant AI patching",
					Metrics: []MetricItem{
						{Label: "Host Web Delta", Value: "0 B", Delta: "Sandboxed iframe", Trend: "flat"},
						{Label: "Studio Bundle", Value: "< 20 KiB", Delta: "Gzipped", Trend: "up"},
						{Label: "Semantic Layouts", Value: "9", Delta: "Zero overlap", Trend: "up"},
						{Label: "Egress Domains", Value: "0", Delta: "100% Offline", Trend: "flat"},
					},
					Body: "Every visual token inherits live from FDBase Tone UI v1.3 via MessageChannel.",
				},
				SpeakerNotes: "Emphasize that ext-slides runs completely offline with zero external CDN dependencies.",
			},
			{
				ID:     "card_3",
				Layout: LayoutTwoCol,
				Title:  "Why Declarative Cards Beat Freeform Pixel Canvases",
				Slots: CardSlots{
					Columns: [][]string{
						{
							"Freeform Canvas Risks",
							"LLMs miscalculate pixel bounding boxes and CJK line wrap heights",
							"Text boxes collide and overflow across screen sizes",
							"Fixed 16:9 canvas shrinks unreadable on mobile phones",
						},
						{
							"Declarative Card Flow",
							"AI chooses one of 9 semantic layout primitives and structured slots",
							"CSS Grid/Flex guarantees balanced whitespace and zero overlap",
							"Compiles directly to L1 Tone IR for native zero-WebView mobile",
						},
					},
				},
				SpeakerNotes: "Contrast freeform canvas failures with semantic layout stability.",
			},
			{
				ID:     "card_4",
				Layout: LayoutTimeline,
				Title:  "Open Office Suite Delivery Roadmap",
				Slots: CardSlots{
					Timeline: []TimelineItem{
						{Date: "Phase 0", Title: "DocIR v2 Freeze", Description: "Unified fdb.docir/v2 schema & golden parity vectors", Status: "done"},
						{Date: "Phase 1", Title: "ext-slides MVP", Description: "Card flow editor, Markdown sync, pure-Go PPTX & Tone IR", Status: "active"},
						{Date: "Phase 2", Title: "Live Ontology Cards", Description: "Embed live fdb:// metrics and ext-tables slices", Status: "planned"},
					},
				},
				SpeakerNotes: "Walk through Phase 0 completion and Phase 1 deliverables.",
			},
			{
				ID:     "card_5",
				Layout: LayoutTableFocus,
				Title:  "Multi-Surface Delivery Matrix",
				Slots: CardSlots{
					Table: &TableSlot{
						Headers: []string{"Surface", "Format / Engine", "Offline", "License"},
						Rows: [][]string{
							{"Web / Desktop", "Sandboxed Slot Iframe (Tone UI)", "Yes", "Apache-2.0"},
							{"Mobile App", "Native L1 Tone IR (Zero WebView)", "Yes", "Apache-2.0"},
							{"AI Agent / Git", ".slides.md <-> .fdbslides.json", "Yes", "Apache-2.0"},
							{"Customer Export", "Pure-Go Editable OOXML .pptx", "Yes", "Apache-2.0"},
						},
					},
				},
				SpeakerNotes: "Highlight full Apache-2.0 licensing across every delivery channel.",
			},
			{
				ID:     "card_6",
				Layout: LayoutQuote,
				Title:  "Design Philosophy",
				Slots: CardSlots{
					Quote: &QuoteSlot{
						Text:   "Structure content once in semantic cards; render beautifully on stage, in Git diffs, in PowerPoint, and on mobile without manual pixel pushing.",
						Author: "FDBase Architecture Group",
						Role:   "ADR-0008 / Open Office Suite",
					},
				},
				SpeakerNotes: "Close with the core architectural philosophy and open Q&A.",
			},
		},
	}
	d.Normalize()
	return d
}

// --- Bidirectional Lossless Markdown (--- pagination + YAML Frontmatter) Codec ---

var (
	reYAMLKeyLine = regexp.MustCompile(`^[a-zA-Z0-9_-]+:\s*.*$`)
	reMetricLine  = regexp.MustCompile(`^-\s+\*\*(.+?)\*\*:\s*(.+)$`)
	reTimeline    = regexp.MustCompile(`^-\s+\[([^\]]+)\]\s+\*\*(.+?)\*\*(?:\s+\(([^)]+)\))?(?::\s*(.*))?$`)
	reMediaLine   = regexp.MustCompile(`^!\[([^\]]*)\]\(([^)\s]+)(?:\s+"([^"]*)")?\)$`)
)

// EncodeMarkdown serializes a DeckPayload into lossless --- paginated Markdown with YAML frontmatter.
func EncodeMarkdown(deck *DeckPayload) (string, error) {
	if deck == nil {
		return "", errors.New("deck is required")
	}
	c, err := deck.Clone()
	if err != nil {
		return "", err
	}
	c.Normalize()
	if err := c.Validate(); err != nil {
		return "", err
	}

	var b strings.Builder
	for i, slide := range c.Slides {
		b.WriteString("---\n")
		if i == 0 {
			writeYAMLField(&b, "schema", c.Schema)
			if c.ID != "" {
				writeYAMLField(&b, "deck_id", c.ID)
			}
			writeYAMLField(&b, "deck_title", c.Title)
			if c.Author != "" {
				writeYAMLField(&b, "author", c.Author)
			}
			writeYAMLField(&b, "aspect_ratio", c.AspectRatio)
			if c.Theme.Preset != "" {
				writeYAMLField(&b, "theme", c.Theme.Preset)
			}
			if c.Theme.AccentColor != "" {
				writeYAMLField(&b, "accent_color", c.Theme.AccentColor)
			}
			if c.Theme.FontFamily != "" {
				writeYAMLField(&b, "font_family", c.Theme.FontFamily)
			}
			if c.UpdatedAt != "" {
				writeYAMLField(&b, "updated_at", c.UpdatedAt)
			}
		}
		writeSlideFrontmatter(&b, slide)
		b.WriteString("---\n\n")
		writeSlideMarkdownBody(&b, slide)
		if i < len(c.Slides)-1 {
			b.WriteString("\n")
		}
	}
	return b.String(), nil
}

func writeYAMLField(b *strings.Builder, key, val string) {
	enc, _ := json.Marshal(val)
	b.WriteString(key)
	b.WriteString(": ")
	b.Write(enc)
	b.WriteByte('\n')
}

func writeYAMLJSONField(b *strings.Builder, key string, val any) {
	enc, err := json.Marshal(val)
	if err != nil {
		return
	}
	b.WriteString(key)
	b.WriteString(": ")
	b.Write(enc)
	b.WriteByte('\n')
}

func writeSlideFrontmatter(b *strings.Builder, s SlideCard) {
	writeYAMLField(b, "id", s.ID)
	writeYAMLField(b, "layout", string(s.Layout))
	if s.Slots.Footer != "" {
		writeYAMLField(b, "footer", s.Slots.Footer)
	}
	if len(s.Slots.FDBRefs) > 0 {
		writeYAMLJSONField(b, "fdb_refs", s.Slots.FDBRefs)
	}
	if s.Slots.Media != nil && s.Slots.Media.Kind != "" {
		writeYAMLField(b, "media_kind", s.Slots.Media.Kind)
	}
	if s.ThemeOverride != nil {
		writeYAMLJSONField(b, "theme_override", s.ThemeOverride)
	}
	if len(s.Meta) > 0 {
		writeYAMLJSONField(b, "meta", s.Meta)
	}
}

func writeSlideMarkdownBody(b *strings.Builder, s SlideCard) {
	if s.Title != "" {
		b.WriteString("# ")
		b.WriteString(encodeInlineNewlines(s.Title))
		b.WriteString("\n")
	}
	if s.Slots.Subtitle != "" {
		b.WriteString("## ")
		b.WriteString(encodeInlineNewlines(s.Slots.Subtitle))
		b.WriteString("\n")
	}
	if s.Title != "" || s.Slots.Subtitle != "" {
		b.WriteString("\n")
	}

	switch s.Layout {
	case LayoutTwoCol, LayoutThreeCol:
		if len(s.Slots.Columns) > 0 {
			for ci, col := range s.Slots.Columns {
				if ci > 0 {
					b.WriteString("\n::col::\n\n")
				}
				for _, item := range col {
					b.WriteString("- ")
					b.WriteString(encodeInlineNewlines(item))
					b.WriteString("\n")
				}
			}
		}
		writeOptionalBodyAndBullets(b, s.Slots.Body, s.Slots.Bullets)

	case LayoutMetricStrip:
		for _, m := range s.Slots.Metrics {
			b.WriteString("- **")
			b.WriteString(encodeInlineNewlines(m.Label))
			b.WriteString("**: ")
			b.WriteString(encodeInlineNewlines(m.Value))
			if m.Delta != "" || m.Trend != "" {
				b.WriteString(" (")
				b.WriteString(encodeInlineNewlines(m.Delta))
				if m.Trend != "" {
					b.WriteString(" | ")
					b.WriteString(encodeInlineNewlines(m.Trend))
				}
				b.WriteString(")")
			}
			b.WriteString("\n")
		}
		if len(s.Slots.Metrics) > 0 && (s.Slots.Body != "" || len(s.Slots.Bullets) > 0) {
			b.WriteString("\n")
		}
		writeOptionalBodyAndBullets(b, s.Slots.Body, s.Slots.Bullets)

	case LayoutTimeline:
		for _, item := range s.Slots.Timeline {
			b.WriteString("- [")
			b.WriteString(encodeInlineNewlines(item.Date))
			b.WriteString("] **")
			b.WriteString(encodeInlineNewlines(item.Title))
			b.WriteString("**")
			if item.Status != "" {
				b.WriteString(" (")
				b.WriteString(encodeInlineNewlines(item.Status))
				b.WriteString(")")
			}
			if item.Description != "" {
				b.WriteString(": ")
				b.WriteString(encodeInlineNewlines(item.Description))
			}
			b.WriteString("\n")
		}
		if len(s.Slots.Timeline) > 0 && (s.Slots.Body != "" || len(s.Slots.Bullets) > 0) {
			b.WriteString("\n")
		}
		writeOptionalBodyAndBullets(b, s.Slots.Body, s.Slots.Bullets)

	case LayoutSplitMedia:
		if s.Slots.Media != nil && (s.Slots.Media.URL != "" || s.Slots.Media.Alt != "" || s.Slots.Media.Caption != "") {
			urlStr := s.Slots.Media.URL
			if urlStr == "" {
				urlStr = "about:blank"
			}
			b.WriteString("![")
			b.WriteString(escapeBrackets(s.Slots.Media.Alt))
			b.WriteString("](")
			b.WriteString(urlStr)
			if s.Slots.Media.Caption != "" {
				b.WriteString(` "`)
				b.WriteString(strings.ReplaceAll(s.Slots.Media.Caption, `"`, `\"`))
				b.WriteString(`"`)
			}
			b.WriteString(")\n\n")
		}
		writeOptionalBodyAndBullets(b, s.Slots.Body, s.Slots.Bullets)

	case LayoutQuote:
		if s.Slots.Quote != nil {
			for _, line := range strings.Split(strings.ReplaceAll(s.Slots.Quote.Text, "\r\n", "\n"), "\n") {
				b.WriteString("> ")
				b.WriteString(line)
				b.WriteString("\n")
			}
			if s.Slots.Quote.Author != "" || s.Slots.Quote.Role != "" {
				b.WriteString("> — ")
				b.WriteString(encodeInlineNewlines(s.Slots.Quote.Author))
				if s.Slots.Quote.Role != "" {
					b.WriteString(" | ")
					b.WriteString(encodeInlineNewlines(s.Slots.Quote.Role))
				}
				b.WriteString("\n")
			}
		}
		if s.Slots.Body != "" || len(s.Slots.Bullets) > 0 {
			b.WriteString("\n")
			writeOptionalBodyAndBullets(b, s.Slots.Body, s.Slots.Bullets)
		}

	case LayoutTableFocus:
		if s.Slots.Table != nil && len(s.Slots.Table.Headers) > 0 {
			writeTableRow(b, s.Slots.Table.Headers)
			seps := make([]string, len(s.Slots.Table.Headers))
			for i := range seps {
				seps[i] = "---"
			}
			writeTableRow(b, seps)
			for _, row := range s.Slots.Table.Rows {
				writeTableRow(b, row)
			}
			if s.Slots.Body != "" || len(s.Slots.Bullets) > 0 {
				b.WriteString("\n")
			}
		}
		writeOptionalBodyAndBullets(b, s.Slots.Body, s.Slots.Bullets)

	default: // cover, section
		writeOptionalBodyAndBullets(b, s.Slots.Body, s.Slots.Bullets)
	}

	if s.SpeakerNotes != "" {
		b.WriteString("\n<!-- notes:\n")
		b.WriteString(strings.ReplaceAll(s.SpeakerNotes, "-->", `--\>`))
		b.WriteString("\n-->\n")
	}
}

func writeOptionalBodyAndBullets(b *strings.Builder, body string, bullets []string) {
	if body != "" {
		b.WriteString(body)
		b.WriteString("\n")
	}
	if body != "" && len(bullets) > 0 {
		b.WriteString("\n")
	}
	for _, item := range bullets {
		b.WriteString("- ")
		b.WriteString(encodeInlineNewlines(item))
		b.WriteString("\n")
	}
}

func writeTableRow(b *strings.Builder, cells []string) {
	b.WriteString("|")
	for _, cell := range cells {
		escaped := strings.ReplaceAll(encodeInlineNewlines(cell), "|", `\|`)
		b.WriteString(" ")
		b.WriteString(escaped)
		b.WriteString(" |")
	}
	b.WriteString("\n")
}

func encodeInlineNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\\n"), "\n", "\\n")
}

func decodeInlineNewlines(s string) string {
	return strings.ReplaceAll(s, "\\n", "\n")
}

func escapeBrackets(s string) string {
	s = strings.ReplaceAll(s, "[", `\[`)
	return strings.ReplaceAll(s, "]", `\]`)
}

// DecodeMarkdown parses --- paginated Markdown + YAML frontmatter into a validated DeckPayload.
func DecodeMarkdown(raw string) (*DeckPayload, error) {
	if len(raw) > MaxDeckPayloadBytes {
		return nil, fmt.Errorf("markdown input size %d exceeds limit %d bytes", len(raw), MaxDeckPayloadBytes)
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	if strings.TrimSpace(normalized) == "" {
		return nil, errors.New("markdown input is empty")
	}

	segments := splitMarkdownSegments(normalized)
	deck := &DeckPayload{
		Schema:      DocIRSchemaV2,
		Modality:    DocIRModalityDeck,
		AspectRatio: "16:9",
		Theme:       DeckTheme{Preset: "paper"},
	}

	type rawSlide struct {
		fm   map[string]string
		body string
	}
	var rawSlides []rawSlide

	idx := 0
	if len(segments) >= 2 && strings.TrimSpace(segments[0]) == "" && isYAMLFrontmatter(segments[1]) {
		topFM := parseYAMLFrontmatter(segments[1])
		applyDeckFrontmatter(deck, topFM)
		body := ""
		if len(segments) >= 3 {
			body = segments[2]
			idx = 3
		} else {
			idx = 2
		}
		if strings.TrimSpace(body) != "" || topFM["id"] != "" || topFM["layout"] != "" {
			rawSlides = append(rawSlides, rawSlide{fm: topFM, body: body})
		}
	}

	for idx < len(segments) {
		seg := segments[idx]
		if isYAMLFrontmatter(seg) && idx+1 < len(segments) {
			fm := parseYAMLFrontmatter(seg)
			rawSlides = append(rawSlides, rawSlide{fm: fm, body: segments[idx+1]})
			idx += 2
			continue
		}
		if strings.TrimSpace(seg) != "" {
			rawSlides = append(rawSlides, rawSlide{fm: map[string]string{}, body: seg})
		}
		idx++
	}

	if len(rawSlides) == 0 {
		return nil, errors.New("markdown did not produce any slide cards")
	}
	if len(rawSlides) > MaxDeckCards {
		return nil, fmt.Errorf("markdown contains %d slides, exceeding limit %d", len(rawSlides), MaxDeckCards)
	}

	for i, rs := range rawSlides {
		card, err := parseSlideFromMarkdown(i, rs.fm, rs.body)
		if err != nil {
			return nil, fmt.Errorf("parse slide %d: %w", i+1, err)
		}
		deck.Slides = append(deck.Slides, card)
	}

	deck.Normalize()
	if err := deck.Validate(); err != nil {
		return nil, err
	}
	return deck, nil
}

// splitMarkdownSegments splits on standalone "---" lines outside fenced code blocks and HTML note comments.
func splitMarkdownSegments(md string) []string {
	lines := strings.Split(md, "\n")
	var segments []string
	var cur []string
	inFence := false
	fenceChar := byte(0)
	inNotes := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inNotes && (strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")) {
			ch := trimmed[0]
			if !inFence {
				inFence = true
				fenceChar = ch
			} else if ch == fenceChar {
				inFence = false
				fenceChar = 0
			}
			cur = append(cur, line)
			continue
		}
		if !inFence {
			if strings.HasPrefix(trimmed, "<!-- notes:") {
				inNotes = true
				if strings.HasSuffix(trimmed, "-->") && len(trimmed) > len("<!-- notes:-->") {
					inNotes = false
				}
				cur = append(cur, line)
				continue
			}
			if inNotes {
				cur = append(cur, line)
				if strings.Contains(trimmed, "-->") {
					inNotes = false
				}
				continue
			}
			if trimmed == "---" {
				segments = append(segments, strings.Join(cur, "\n"))
				cur = nil
				continue
			}
		}
		cur = append(cur, line)
	}
	segments = append(segments, strings.Join(cur, "\n"))
	return segments
}

func isYAMLFrontmatter(block string) bool {
	trimmed := strings.TrimSpace(block)
	if trimmed == "" {
		return false
	}
	lines := strings.Split(trimmed, "\n")
	validKeys := 0
	for _, line := range lines {
		l := strings.TrimSpace(line)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if !reYAMLKeyLine.MatchString(l) {
			return false
		}
		validKeys++
	}
	return validKeys > 0
}

func parseYAMLFrontmatter(block string) map[string]string {
	out := make(map[string]string)
	for _, line := range strings.Split(block, "\n") {
		l := strings.TrimSpace(line)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		colon := strings.IndexByte(l, ':')
		if colon <= 0 {
			continue
		}
		key := strings.TrimSpace(l[:colon])
		val := strings.TrimSpace(l[colon+1:])
		out[key] = val
	}
	return out
}

func parseYAMLScalar(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, `"`) && strings.HasSuffix(raw, `"`) {
		var s string
		if err := json.Unmarshal([]byte(raw), &s); err == nil {
			return s
		}
	}
	if strings.HasPrefix(raw, `'`) && strings.HasSuffix(raw, `'`) && len(raw) >= 2 {
		return strings.ReplaceAll(raw[1:len(raw)-1], "''", "'")
	}
	return raw
}

func applyDeckFrontmatter(deck *DeckPayload, fm map[string]string) {
	if v := parseYAMLScalar(fm["schema"]); v != "" {
		deck.Schema = v
	}
	if v := parseYAMLScalar(fm["deck_id"]); v != "" {
		deck.ID = v
	}
	if v := parseYAMLScalar(fm["deck_title"]); v != "" {
		deck.Title = v
	} else if v := parseYAMLScalar(fm["title"]); v != "" {
		deck.Title = v
	}
	if v := parseYAMLScalar(fm["author"]); v != "" {
		deck.Author = v
	}
	if v := parseYAMLScalar(fm["aspect_ratio"]); v != "" {
		deck.AspectRatio = v
	}
	if v := parseYAMLScalar(fm["theme"]); v != "" {
		deck.Theme.Preset = v
	}
	if v := parseYAMLScalar(fm["accent_color"]); v != "" {
		deck.Theme.AccentColor = v
	}
	if v := parseYAMLScalar(fm["font_family"]); v != "" {
		deck.Theme.FontFamily = v
	}
	if v := parseYAMLScalar(fm["updated_at"]); v != "" {
		deck.UpdatedAt = v
	}
}

func parseSlideFromMarkdown(index int, fm map[string]string, rawBody string) (SlideCard, error) {
	card := SlideCard{
		ID: parseYAMLScalar(fm["id"]),
	}
	if layoutStr := parseYAMLScalar(fm["layout"]); layoutStr != "" {
		card.Layout = CardLayout(layoutStr)
		if !IsValidLayout(card.Layout) {
			return card, fmt.Errorf("unsupported layout %q", layoutStr)
		}
	}
	if footer := parseYAMLScalar(fm["footer"]); footer != "" {
		card.Slots.Footer = footer
	}
	if rawRefs := strings.TrimSpace(fm["fdb_refs"]); rawRefs != "" {
		var refs []string
		if err := json.Unmarshal([]byte(rawRefs), &refs); err == nil && len(refs) > 0 {
			card.Slots.FDBRefs = refs
		}
	}
	if rawTheme := strings.TrimSpace(fm["theme_override"]); rawTheme != "" {
		var to DeckTheme
		if err := json.Unmarshal([]byte(rawTheme), &to); err == nil {
			card.ThemeOverride = &to
		}
	}
	if rawMeta := strings.TrimSpace(fm["meta"]); rawMeta != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(rawMeta), &m); err == nil && len(m) > 0 {
			card.Meta = m
		}
	}
	mediaKind := parseYAMLScalar(fm["media_kind"])

	// Extract speaker notes comment if present.
	body, notes := extractSpeakerNotes(rawBody)
	card.SpeakerNotes = notes

	lines := strings.Split(strings.TrimSpace(body), "\n")
	var contentLines []string
	titleParsed := false
	subtitleParsed := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !titleParsed && strings.HasPrefix(trimmed, "# ") {
			card.Title = decodeInlineNewlines(strings.TrimSpace(trimmed[2:]))
			titleParsed = true
			continue
		}
		if !subtitleParsed && strings.HasPrefix(trimmed, "## ") {
			card.Slots.Subtitle = decodeInlineNewlines(strings.TrimSpace(trimmed[3:]))
			subtitleParsed = true
			continue
		}
		contentLines = append(contentLines, line)
	}
	content := strings.TrimSpace(strings.Join(contentLines, "\n"))

	// Infer layout when omitted in hand-written Markdown.
	if card.Layout == "" {
		card.Layout = inferLayoutFromMarkdown(index, content)
	}

	switch card.Layout {
	case LayoutTwoCol, LayoutThreeCol:
		parseColumnsContent(&card.Slots, content)
	case LayoutMetricStrip:
		parseMetricsContent(&card.Slots, content)
	case LayoutTimeline:
		parseTimelineContent(&card.Slots, content)
	case LayoutSplitMedia:
		parseSplitMediaContent(&card.Slots, content, mediaKind)
	case LayoutQuote:
		parseQuoteContent(&card.Slots, content)
	case LayoutTableFocus:
		parseTableContent(&card.Slots, content)
	default:
		parseBodyAndBullets(&card.Slots, content)
	}

	return card, nil
}

func extractSpeakerNotes(raw string) (string, string) {
	start := strings.Index(raw, "<!-- notes:")
	if start < 0 {
		return raw, ""
	}
	after := raw[start+len("<!-- notes:"):]
	end := strings.Index(after, "-->")
	if end < 0 {
		return raw, ""
	}
	notesRaw := after[:end]
	notesRaw = strings.TrimPrefix(notesRaw, "\n")
	notesRaw = strings.TrimSuffix(notesRaw, "\n")
	notes := strings.ReplaceAll(notesRaw, `--\>`, "-->")
	cleaned := strings.TrimSpace(raw[:start]) + "\n" + strings.TrimSpace(after[end+len("-->"):])
	return strings.TrimSpace(cleaned), notes
}

func inferLayoutFromMarkdown(index int, content string) CardLayout {
	if index == 0 {
		return LayoutCover
	}
	if strings.Contains(content, "::col::") {
		if strings.Count(content, "::col::") >= 2 {
			return LayoutThreeCol
		}
		return LayoutTwoCol
	}
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return LayoutSection
	}
	firstLine := strings.TrimSpace(strings.SplitN(trimmed, "\n", 2)[0])
	if strings.HasPrefix(firstLine, "|") && strings.Contains(content, "| ---") {
		return LayoutTableFocus
	}
	if strings.HasPrefix(firstLine, "> ") {
		return LayoutQuote
	}
	if reMediaLine.MatchString(firstLine) {
		return LayoutSplitMedia
	}
	if reTimeline.MatchString(firstLine) {
		return LayoutTimeline
	}
	if reMetricLine.MatchString(firstLine) {
		return LayoutMetricStrip
	}
	return LayoutTwoCol
}

func parseBodyAndBullets(slots *CardSlots, content string) {
	if strings.TrimSpace(content) == "" {
		return
	}
	var bodyLines []string
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
			slots.Bullets = append(slots.Bullets, decodeInlineNewlines(strings.TrimSpace(trimmed[2:])))
			continue
		}
		bodyLines = append(bodyLines, line)
	}
	slots.Body = strings.TrimSpace(strings.Join(bodyLines, "\n"))
}

func parseColumnsContent(slots *CardSlots, content string) {
	if strings.TrimSpace(content) == "" {
		return
	}
	if !strings.Contains(content, "::col::") {
		parseBodyAndBullets(slots, content)
		return
	}
	parts := strings.Split(content, "::col::")
	for _, part := range parts {
		var col []string
		for _, line := range strings.Split(strings.TrimSpace(part), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
				col = append(col, decodeInlineNewlines(strings.TrimSpace(trimmed[2:])))
			} else {
				col = append(col, decodeInlineNewlines(trimmed))
			}
		}
		slots.Columns = append(slots.Columns, col)
	}
}

func parseMetricsContent(slots *CardSlots, content string) {
	var rest []string
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if m := reMetricLine.FindStringSubmatch(trimmed); m != nil {
			item := MetricItem{
				Label: decodeInlineNewlines(strings.TrimSpace(m[1])),
			}
			valPart := strings.TrimSpace(m[2])
			if openIdx := strings.LastIndex(valPart, " ("); openIdx > 0 && strings.HasSuffix(valPart, ")") {
				item.Value = decodeInlineNewlines(strings.TrimSpace(valPart[:openIdx]))
				meta := valPart[openIdx+2 : len(valPart)-1]
				if pipeIdx := strings.LastIndex(meta, " | "); pipeIdx >= 0 {
					item.Delta = decodeInlineNewlines(strings.TrimSpace(meta[:pipeIdx]))
					item.Trend = decodeInlineNewlines(strings.TrimSpace(meta[pipeIdx+3:]))
				} else {
					item.Delta = decodeInlineNewlines(strings.TrimSpace(meta))
				}
			} else {
				item.Value = decodeInlineNewlines(valPart)
			}
			slots.Metrics = append(slots.Metrics, item)
			continue
		}
		rest = append(rest, line)
	}
	parseBodyAndBullets(slots, strings.TrimSpace(strings.Join(rest, "\n")))
}

func parseTimelineContent(slots *CardSlots, content string) {
	var rest []string
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if m := reTimeline.FindStringSubmatch(trimmed); m != nil {
			slots.Timeline = append(slots.Timeline, TimelineItem{
				Date:        decodeInlineNewlines(strings.TrimSpace(m[1])),
				Title:       decodeInlineNewlines(strings.TrimSpace(m[2])),
				Status:      decodeInlineNewlines(strings.TrimSpace(m[3])),
				Description: decodeInlineNewlines(strings.TrimSpace(m[4])),
			})
			continue
		}
		rest = append(rest, line)
	}
	parseBodyAndBullets(slots, strings.TrimSpace(strings.Join(rest, "\n")))
}

func parseSplitMediaContent(slots *CardSlots, content, mediaKind string) {
	var rest []string
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if slots.Media == nil {
			if m := reMediaLine.FindStringSubmatch(trimmed); m != nil {
				urlStr := strings.TrimSpace(m[2])
				if urlStr == "about:blank" {
					urlStr = ""
				}
				slots.Media = &MediaSlot{
					Alt:     strings.ReplaceAll(strings.ReplaceAll(m[1], `\[`, "["), `\]`, "]"),
					URL:     urlStr,
					Caption: strings.ReplaceAll(m[3], `\"`, `"`),
					Kind:    mediaKind,
				}
				continue
			}
		}
		rest = append(rest, line)
	}
	if slots.Media == nil && mediaKind != "" {
		slots.Media = &MediaSlot{Kind: mediaKind}
	}
	parseBodyAndBullets(slots, strings.TrimSpace(strings.Join(rest, "\n")))
}

func parseQuoteContent(slots *CardSlots, content string) {
	var quoteLines []string
	var author, role string
	var rest []string
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "> ") || trimmed == ">" {
			qText := strings.TrimPrefix(trimmed, "> ")
			if trimmed == ">" {
				qText = ""
			}
			if strings.HasPrefix(qText, "— ") || strings.HasPrefix(qText, "-- ") {
				attr := strings.TrimPrefix(strings.TrimPrefix(qText, "— "), "-- ")
				if pipeIdx := strings.Index(attr, " | "); pipeIdx >= 0 {
					author = decodeInlineNewlines(strings.TrimSpace(attr[:pipeIdx]))
					role = decodeInlineNewlines(strings.TrimSpace(attr[pipeIdx+3:]))
				} else {
					author = decodeInlineNewlines(strings.TrimSpace(attr))
				}
				continue
			}
			quoteLines = append(quoteLines, qText)
			continue
		}
		rest = append(rest, line)
	}
	if len(quoteLines) > 0 || author != "" || role != "" {
		slots.Quote = &QuoteSlot{
			Text:   strings.Join(quoteLines, "\n"),
			Author: author,
			Role:   role,
		}
	}
	parseBodyAndBullets(slots, strings.TrimSpace(strings.Join(rest, "\n")))
}

func parseTableContent(slots *CardSlots, content string) {
	var tableLines []string
	var rest []string
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "|") && strings.HasSuffix(trimmed, "|") {
			tableLines = append(tableLines, trimmed)
			continue
		}
		rest = append(rest, line)
	}
	if len(tableLines) >= 2 {
		headers := parseMarkdownTableRow(tableLines[0])
		startRow := 1
		if isMarkdownTableSepRow(tableLines[1]) {
			startRow = 2
		}
		var rows [][]string
		for _, tl := range tableLines[startRow:] {
			rows = append(rows, parseMarkdownTableRow(tl))
		}
		slots.Table = &TableSlot{
			Headers: headers,
			Rows:    rows,
		}
	}
	parseBodyAndBullets(slots, strings.TrimSpace(strings.Join(rest, "\n")))
}

func parseMarkdownTableRow(line string) []string {
	inner := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(line), "|"), "|")
	var cells []string
	var cur strings.Builder
	escaped := false
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && i+1 < len(inner) && inner[i+1] == '|' {
			escaped = true
			continue
		}
		if ch == '|' {
			cells = append(cells, decodeInlineNewlines(strings.TrimSpace(cur.String())))
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	cells = append(cells, decodeInlineNewlines(strings.TrimSpace(cur.String())))
	return cells
}

func isMarkdownTableSepRow(line string) bool {
	cells := parseMarkdownTableRow(line)
	if len(cells) == 0 {
		return false
	}
	for _, c := range cells {
		clean := strings.Trim(c, ":- ")
		if clean != "" {
			return false
		}
	}
	return true
}
