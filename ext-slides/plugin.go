package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

const (
	DefaultPluginSlug    = "ext-slides"
	DefaultPluginVersion = "0.1.0"

	ToolCreateDeck      = "slides.create_deck"
	ToolPatchCard       = "slides.patch_card"
	ToolConvertMarkdown = "slides.convert_markdown"
	ToolExportPPTX      = "slides.export_pptx"
	ToolRenderToneIR    = "slides.render_tone_ir"

	mimePPTX                  = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	internalTransparentHeader = "X-ExtSlides-Wire-Body"
	slidesIframeCSP           = "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data: blob:; object-src 'none'; base-uri 'none'"
)

// PluginConfig configures the ext-slides sidecar plugin.
type PluginConfig struct {
	Slug              string
	Version           string
	Transport         string // "unix_socket" | "reverse_ws" | "streamable_http"
	SocketPath        string
	Endpoint          string
	Token             string
	HeartbeatInterval time.Duration
	Dialer            func(ctx context.Context) (wireclient.Transport, error)
}

// Plugin wires ext-slides AI tools, embedded UI assets, and REST endpoints into FDBase ext/wire v2.
type Plugin struct {
	cfg      PluginConfig
	manifest *extsdk.ManifestV2
	client   *wireclient.Client

	mu    sync.RWMutex
	decks map[string]*DeckPayload
}

// NewPlugin initializes a validated, offline ext-slides sidecar plugin.
func NewPlugin(cfg PluginConfig) (*Plugin, error) {
	manifest, err := extsdk.ParseManifestV2(embeddedManifestJSON)
	if err != nil {
		return nil, fmt.Errorf("parse embedded ext-slides manifest: %w", err)
	}
	if len(manifest.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-slides must declare empty egressDomains (offline plugin)")
	}
	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = manifest.Slug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = manifest.Version
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = string(extsdk.TransportUnixSocket)
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}

	mCopy := *manifest
	mCopy.Slug = cfg.Slug
	mCopy.Version = cfg.Version
	if cfg.Endpoint != "" {
		mCopy.Runtime.Endpoint = cfg.Endpoint
	}
	switch cfg.Transport {
	case string(extsdk.TransportReverseWS):
		mCopy.Runtime.Transport = extsdk.TransportReverseWS
	case string(extsdk.TransportStreamableHTTP):
		mCopy.Runtime.Transport = extsdk.TransportStreamableHTTP
	default:
		mCopy.Runtime.Transport = extsdk.TransportUnixSocket
	}

	sample := DefaultSampleDeck()
	p := &Plugin{
		cfg:      cfg,
		manifest: &mCopy,
		decks: map[string]*DeckPayload{
			"default": sample,
			sample.ID: sample,
		},
	}

	p.client = wireclient.New(wireclient.Config{
		Slug:              cfg.Slug,
		Version:           cfg.Version,
		Transport:         cfg.Transport,
		Endpoint:          cfg.Endpoint,
		SocketPath:        cfg.SocketPath,
		Token:             cfg.Token,
		HeartbeatInterval: cfg.HeartbeatInterval,
		Manifest:          &mCopy,
		Reconnect:         cfg.Dialer == nil,
		Dialer:            p.wrapDialer(cfg),
		Capabilities: []string{
			"cap.slides.deck/v1",
			wireclient.MethodPluginHealth,
			wireclient.MethodRPCCancel,
			wireclient.MethodHTTPInvoke,
			"http.assets",
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
		},
	})

	p.client.
		HandleHealth(p.handleHealth).
		HandleHTTP(p.handleWireHTTP).
		HandleTools(SlidesToolSpecs(cfg.Slug), p.executeTool)

	return p, nil
}

// Client returns the underlying wireclient.Client.
func (p *Plugin) Client() *wireclient.Client { return p.client }

// Run connects to the FDBase host and serves until ctx is canceled.
func (p *Plugin) Run(ctx context.Context) error { return p.client.Run(ctx) }

// Close shuts down the wire client.
func (p *Plugin) Close() error {
	if p.client != nil {
		return p.client.Close()
	}
	return nil
}

func (p *Plugin) handleHealth(_ context.Context) extsdk.HealthStatus {
	return extsdk.HealthStatus{
		Healthy:   true,
		State:     "ready",
		Message:   "ext-slides declarative card-flow engine ready",
		CheckedAt: time.Now().UTC(),
		Details: map[string]string{
			"slug":    p.cfg.Slug,
			"version": p.cfg.Version,
			"schema":  DocIRSchemaV2,
		},
	}
}

// SlidesToolSpecs returns the 5 AI Agent tools provided by ext-slides.
func SlidesToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = DefaultPluginSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolCreateDeck,
			Title:          "Create Slides Deck",
			Description:    "Create a validated fdb.docir/v2 semantic card-flow presentation deck from structured cards or Markdown frontmatter input.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":           map[string]any{"type": "string", "description": "Optional deck ID to store in workspace cache."},
					"title":        map[string]any{"type": "string", "description": "Presentation title."},
					"author":       map[string]any{"type": "string", "description": "Author or team name."},
					"aspect_ratio": map[string]any{"type": "string", "enum": []string{"16:9", "4:3"}},
					"theme":        map[string]any{"type": "object", "description": "DeckTheme {preset, accentColor, fontFamily}."},
					"slides":       map[string]any{"type": "array", "description": "Array of SlideCard objects."},
					"markdown":     map[string]any{"type": "string", "description": "Optional --- paginated Markdown source instead of slides array."},
				},
			},
		},
		{
			Name:           ToolPatchCard,
			Title:          "Patch Slide Card",
			Description:    "Add, update, delete, or reorder an individual semantic slide card inside a deck.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"op"},
				"properties": map[string]any{
					"deck_id": map[string]any{"type": "string", "description": "Stored deck ID (optional when deck object is passed directly)."},
					"deck":    map[string]any{"type": "object", "description": "Inline DeckPayload object to patch."},
					"op":      map[string]any{"type": "string", "enum": []string{"add", "update", "delete", "reorder"}},
					"card_id": map[string]any{"type": "string", "description": "Target card ID for update, delete, or reorder."},
					"index":   map[string]any{"type": "integer", "description": "Target 0-based index for add or reorder."},
					"card":    map[string]any{"type": "object", "description": "SlideCard payload for add or update."},
				},
			},
		},
		{
			Name:           ToolConvertMarkdown,
			Title:          "Convert Deck Markdown",
			Description:    "Bidirectionally convert between .fdbslides.json (DeckPayload) and --- paginated Markdown with YAML frontmatter.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"direction"},
				"properties": map[string]any{
					"direction": map[string]any{"type": "string", "enum": []string{"to_markdown", "from_markdown"}},
					"deck_id":   map[string]any{"type": "string", "description": "Optional stored deck ID when direction is to_markdown."},
					"deck":      map[string]any{"type": "object", "description": "DeckPayload JSON when direction is to_markdown."},
					"markdown":  map[string]any{"type": "string", "description": "Markdown source when direction is from_markdown."},
				},
			},
		},
		{
			Name:           ToolExportPPTX,
			Title:          "Export Editable PPTX",
			Description:    "Compile a semantic card-flow deck into an editable OOXML .pptx archive in pure Go with layout positioning and speaker notes.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"deck_id":  map[string]any{"type": "string", "description": "Optional stored deck ID."},
					"deck":     map[string]any{"type": "object", "description": "Inline DeckPayload object."},
					"markdown": map[string]any{"type": "string", "description": "Optional Markdown source to decode and export."},
					"filename": map[string]any{"type": "string", "description": "Desired .pptx output filename."},
				},
			},
		},
		{
			Name:           ToolRenderToneIR,
			Title:          "Render Mobile Tone IR",
			Description:    "Compile a DeckPayload into FDBase L1 Tone IR (tone.blocks/v1) declarative blocks for zero-WebView native mobile reading.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"deck_id":  map[string]any{"type": "string", "description": "Optional stored deck ID."},
					"deck":     map[string]any{"type": "object", "description": "Inline DeckPayload object."},
					"markdown": map[string]any{"type": "string", "description": "Optional Markdown source."},
				},
			},
		},
	}
}

func (p *Plugin) executeTool(_ context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case ToolCreateDeck:
		return p.toolCreateDeck(inv.Arguments)
	case ToolPatchCard:
		return p.toolPatchCard(inv.Arguments)
	case ToolConvertMarkdown:
		return p.toolConvertMarkdown(inv.Arguments)
	case ToolExportPPTX:
		return p.toolExportPPTX(inv.Arguments)
	case ToolRenderToneIR:
		return p.toolRenderToneIR(inv.Arguments)
	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown slides tool %q", inv.ToolName),
		}
	}
}

func (p *Plugin) toolCreateDeck(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		ID          string      `json:"id"`
		Title       string      `json:"title"`
		Author      string      `json:"author"`
		AspectRatio string      `json:"aspect_ratio"`
		Theme       DeckTheme   `json:"theme"`
		Slides      []SlideCard `json:"slides"`
		Markdown    string      `json:"markdown"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid create_deck input: " + err.Error()), nil
	}

	var deck *DeckPayload
	if strings.TrimSpace(in.Markdown) != "" {
		parsed, err := DecodeMarkdown(in.Markdown)
		if err != nil {
			return toolErr("decode markdown failed: " + err.Error()), nil
		}
		deck = parsed
		if strings.TrimSpace(in.ID) != "" {
			deck.ID = strings.TrimSpace(in.ID)
		}
		if strings.TrimSpace(in.Title) != "" {
			deck.Title = strings.TrimSpace(in.Title)
		}
	} else {
		deck = &DeckPayload{
			Schema:      DocIRSchemaV2,
			Modality:    DocIRModalityDeck,
			ID:          strings.TrimSpace(in.ID),
			Title:       strings.TrimSpace(in.Title),
			Author:      strings.TrimSpace(in.Author),
			AspectRatio: strings.TrimSpace(in.AspectRatio),
			Theme:       in.Theme,
			Slides:      in.Slides,
		}
	}
	if deck.ID == "" {
		deck.ID = fmt.Sprintf("deck_%d", time.Now().UTC().UnixNano())
	}
	deck.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	deck.Normalize()
	if err := deck.Validate(); err != nil {
		return toolErr("invalid deck: " + err.Error()), nil
	}

	md, err := EncodeMarkdown(deck)
	if err != nil {
		return toolErr("encode markdown failed: " + err.Error()), nil
	}
	p.saveDeck(deck)

	return toolOK(fmt.Sprintf("Created deck %q with %d slide(s).", deck.Title, len(deck.Slides)), map[string]any{
		"deck_id":     deck.ID,
		"slide_count": len(deck.Slides),
		"deck":        deck,
		"markdown":    md,
	}), nil
}

func (p *Plugin) toolPatchCard(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		DeckID string       `json:"deck_id"`
		Deck   *DeckPayload `json:"deck"`
		Op     string       `json:"op"`
		CardID string       `json:"card_id"`
		Index  *int         `json:"index"`
		Card   *SlideCard   `json:"card"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid patch_card input: " + err.Error()), nil
	}

	base, err := p.resolveDeckInput(in.DeckID, in.Deck, "")
	if err != nil {
		return toolErr(err.Error()), nil
	}
	patched, err := PatchCard(base, PatchCardRequest{
		Op:     in.Op,
		CardID: in.CardID,
		Index:  in.Index,
		Card:   in.Card,
	})
	if err != nil {
		return toolErr(err.Error()), nil
	}
	patched.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if strings.TrimSpace(in.DeckID) != "" || patched.ID != "" {
		p.saveDeck(patched)
	}

	return toolOK(fmt.Sprintf("Applied %q on deck %q (%d slides).", in.Op, patched.Title, len(patched.Slides)), map[string]any{
		"op":          in.Op,
		"slide_count": len(patched.Slides),
		"deck":        patched,
	}), nil
}

func (p *Plugin) toolConvertMarkdown(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		Direction string       `json:"direction"`
		DeckID    string       `json:"deck_id"`
		Deck      *DeckPayload `json:"deck"`
		Markdown  string       `json:"markdown"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid convert_markdown input: " + err.Error()), nil
	}

	switch strings.ToLower(strings.TrimSpace(in.Direction)) {
	case "to_markdown":
		deck, err := p.resolveDeckInput(in.DeckID, in.Deck, "")
		if err != nil {
			return toolErr(err.Error()), nil
		}
		md, err := EncodeMarkdown(deck)
		if err != nil {
			return toolErr(err.Error()), nil
		}
		return toolOK(fmt.Sprintf("Converted deck %q (%d slides) to Markdown.", deck.Title, len(deck.Slides)), map[string]any{
			"direction":   "to_markdown",
			"slide_count": len(deck.Slides),
			"markdown":    md,
		}), nil

	case "from_markdown":
		deck, err := DecodeMarkdown(in.Markdown)
		if err != nil {
			return toolErr(err.Error()), nil
		}
		return toolOK(fmt.Sprintf("Parsed Markdown into deck %q (%d slides).", deck.Title, len(deck.Slides)), map[string]any{
			"direction":   "from_markdown",
			"slide_count": len(deck.Slides),
			"deck":        deck,
		}), nil

	default:
		return toolErr(fmt.Sprintf("unsupported direction %q (expected to_markdown or from_markdown)", in.Direction)), nil
	}
}

func (p *Plugin) toolExportPPTX(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		DeckID   string       `json:"deck_id"`
		Deck     *DeckPayload `json:"deck"`
		Markdown string       `json:"markdown"`
		Filename string       `json:"filename"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid export_pptx input: " + err.Error()), nil
	}

	deck, err := p.resolveDeckInput(in.DeckID, in.Deck, in.Markdown)
	if err != nil {
		return toolErr(err.Error()), nil
	}
	raw, stats, err := ExportPPTX(deck)
	if err != nil {
		return toolErr("export pptx failed: " + err.Error()), nil
	}
	filename := sanitizePPTXFilename(in.Filename, deck.Title)
	sum := sha256.Sum256(raw)

	return toolOK(fmt.Sprintf("Exported %q (%d slides, %d notes, %d bytes).", filename, stats.SlideCount, stats.NotesCount, stats.SizeBytes), map[string]any{
		"filename":       filename,
		"mime_type":      mimePPTX,
		"slide_count":    stats.SlideCount,
		"notes_count":    stats.NotesCount,
		"size_bytes":     stats.SizeBytes,
		"aspect_ratio":   stats.Aspect,
		"sha256":         hex.EncodeToString(sum[:]),
		"content_base64": base64.StdEncoding.EncodeToString(raw),
	}), nil
}

func (p *Plugin) toolRenderToneIR(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		DeckID   string       `json:"deck_id"`
		Deck     *DeckPayload `json:"deck"`
		Markdown string       `json:"markdown"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid render_tone_ir input: " + err.Error()), nil
	}

	deck, err := p.resolveDeckInput(in.DeckID, in.Deck, in.Markdown)
	if err != nil {
		return toolErr(err.Error()), nil
	}
	doc, err := RenderToneIR(deck)
	if err != nil {
		return toolErr("render tone_ir failed: " + err.Error()), nil
	}

	return toolOK(fmt.Sprintf("Rendered %d L1 Tone IR blocks for deck %q.", doc.BlockCount, doc.Title), map[string]any{
		"tone_ir": doc,
	}), nil
}

func (p *Plugin) resolveDeckInput(deckID string, inline *DeckPayload, md string) (*DeckPayload, error) {
	if inline != nil {
		return inline, nil
	}
	if strings.TrimSpace(md) != "" {
		return DecodeMarkdown(md)
	}
	if id := strings.TrimSpace(deckID); id != "" {
		d, ok := p.getDeck(id)
		if !ok {
			return nil, fmt.Errorf("deck %q not found", id)
		}
		return d, nil
	}
	return nil, errors.New("provide deck, deck_id, or markdown")
}

func (p *Plugin) saveDeck(d *DeckPayload) {
	if d == nil {
		return
	}
	cp, err := d.Clone()
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if cp.ID != "" {
		p.decks[cp.ID] = cp
	}
	p.decks["default"] = cp
}

func (p *Plugin) getDeck(id string) (*DeckPayload, bool) {
	p.mu.RLock()
	d, ok := p.decks[id]
	p.mu.RUnlock()
	if !ok {
		return nil, false
	}
	cp, err := d.Clone()
	if err != nil {
		return nil, false
	}
	return cp, true
}

func (p *Plugin) listDecks() []map[string]any {
	p.mu.RLock()
	defer p.mu.RUnlock()
	seen := make(map[string]bool)
	ids := make([]string, 0, len(p.decks))
	for k, d := range p.decks {
		if k == "default" && d.ID != "" {
			continue
		}
		if seen[d.ID] {
			continue
		}
		seen[d.ID] = true
		ids = append(ids, k)
	}
	sort.Strings(ids)
	out := make([]map[string]any, 0, len(ids))
	for _, k := range ids {
		d := p.decks[k]
		out = append(out, map[string]any{
			"id":           d.ID,
			"title":        d.Title,
			"slide_count":  len(d.Slides),
			"aspect_ratio": d.AspectRatio,
			"theme":        d.Theme.Preset,
		})
	}
	return out
}

// --- Wire v2 HTTP Router (`/apps/ext-slides/*` + `/api/v1/ext/routes/ext-slides/*`) ---

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}

	// 1. Embedded static frontend assets for SandboxedSlotIframe (/apps/ext-slides/*)
	if rawPath == "/apps/ext-slides" || strings.HasPrefix(rawPath, "/apps/ext-slides/") {
		if method != http.MethodGet && method != http.MethodHead {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		data, ct, ok := ReadEmbeddedUIAsset(rawPath)
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "asset not found"}), nil
		}
		headers := map[string]string{
			"X-Content-Type-Options": "nosniff",
			"Referrer-Policy":        "no-referrer",
			"Cache-Control":          "public, max-age=300",
		}
		if strings.HasPrefix(ct, "text/html") {
			headers["Cache-Control"] = "no-cache"
			headers["Content-Security-Policy"] = slidesIframeCSP
		}
		if strings.HasPrefix(ct, "text/") || ct == "image/svg+xml" || ct == "application/json" {
			return transparentTextResponse(http.StatusOK, ct, string(data), headers), nil
		}
		return transparentBytesResponse(http.StatusOK, ct, data, headers), nil
	}

	// Normalize API route path (accept with or without /api/v1/ext/routes/ext-slides prefix).
	cleanPath := strings.TrimPrefix(rawPath, "/api/v1/ext/routes/ext-slides")
	if cleanPath == "" {
		cleanPath = "/"
	}
	if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}
	cleanPath = strings.TrimSuffix(cleanPath, "/")
	if cleanPath == "" {
		cleanPath = "/"
	}
	q, _ := url.ParseQuery(req.Query)
	segs := splitPathSegments(cleanPath)

	if cleanPath == "/healthz" && method == http.MethodGet {
		return wireclient.JSONResponse(http.StatusOK, p.handleHealth(ctx)), nil
	}

	switch {
	case len(segs) == 1 && segs[0] == "decks":
		if method == http.MethodGet {
			return wireclient.JSONResponse(http.StatusOK, map[string]any{"decks": p.listDecks()}), nil
		}
		if method == http.MethodPost {
			if !canWriteSpace(req.Principal) {
				return apiErrResponse(http.StatusForbidden, "FORBIDDEN", "write permission required"), nil
			}
			var d DeckPayload
			if err := json.Unmarshal(req.Body, &d); err != nil {
				return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
			}
			if d.ID == "" {
				d.ID = fmt.Sprintf("deck_%d", time.Now().UTC().UnixNano())
			}
			d.Normalize()
			if err := d.Validate(); err != nil {
				return apiErrResponse(http.StatusUnprocessableEntity, "INVALID_DECK", err.Error()), nil
			}
			p.saveDeck(&d)
			return wireclient.JSONResponse(http.StatusCreated, d), nil
		}

	case len(segs) == 2 && segs[0] == "decks":
		deckID := segs[1]
		if method == http.MethodGet {
			d, ok := p.getDeck(deckID)
			if !ok {
				return apiErrResponse(http.StatusNotFound, "NOT_FOUND", "deck not found"), nil
			}
			return wireclient.JSONResponse(http.StatusOK, d), nil
		}
		if method == http.MethodPut {
			if !canWriteSpace(req.Principal) {
				return apiErrResponse(http.StatusForbidden, "FORBIDDEN", "write permission required"), nil
			}
			var d DeckPayload
			if err := json.Unmarshal(req.Body, &d); err != nil {
				return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
			}
			if d.ID == "" {
				d.ID = deckID
			}
			d.Normalize()
			if err := d.Validate(); err != nil {
				return apiErrResponse(http.StatusUnprocessableEntity, "INVALID_DECK", err.Error()), nil
			}
			p.saveDeck(&d)
			return wireclient.JSONResponse(http.StatusOK, d), nil
		}

	case len(segs) == 3 && segs[0] == "decks" && segs[2] == "patch" && method == http.MethodPost:
		if !canWriteSpace(req.Principal) {
			return apiErrResponse(http.StatusForbidden, "FORBIDDEN", "write permission required"), nil
		}
		base, ok := p.getDeck(segs[1])
		if !ok {
			return apiErrResponse(http.StatusNotFound, "NOT_FOUND", "deck not found"), nil
		}
		var patchReq PatchCardRequest
		if err := json.Unmarshal(req.Body, &patchReq); err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
		}
		patched, err := PatchCard(base, patchReq)
		if err != nil {
			return apiErrResponse(http.StatusUnprocessableEntity, "PATCH_FAILED", err.Error()), nil
		}
		p.saveDeck(patched)
		return wireclient.JSONResponse(http.StatusOK, patched), nil

	case len(segs) == 2 && segs[0] == "convert" && segs[1] == "to-markdown" && method == http.MethodPost:
		var d DeckPayload
		if err := json.Unmarshal(req.Body, &d); err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
		}
		md, err := EncodeMarkdown(&d)
		if err != nil {
			return apiErrResponse(http.StatusUnprocessableEntity, "ENCODE_FAILED", err.Error()), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{"markdown": md}), nil

	case len(segs) == 2 && segs[0] == "convert" && segs[1] == "from-markdown" && method == http.MethodPost:
		var body struct {
			Markdown string `json:"markdown"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
		}
		d, err := DecodeMarkdown(body.Markdown)
		if err != nil {
			return apiErrResponse(http.StatusUnprocessableEntity, "DECODE_FAILED", err.Error()), nil
		}
		return wireclient.JSONResponse(http.StatusOK, d), nil

	case len(segs) == 2 && segs[0] == "export" && segs[1] == "pptx" && method == http.MethodPost:
		var body struct {
			DeckID   string       `json:"deck_id"`
			Deck     *DeckPayload `json:"deck"`
			Markdown string       `json:"markdown"`
			Filename string       `json:"filename"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
		}
		d, err := p.resolveDeckInput(body.DeckID, body.Deck, body.Markdown)
		if err != nil {
			return apiErrResponse(http.StatusBadRequest, "MISSING_DECK", err.Error()), nil
		}
		raw, stats, err := ExportPPTX(d)
		if err != nil {
			return apiErrResponse(http.StatusUnprocessableEntity, "EXPORT_FAILED", err.Error()), nil
		}
		sum := sha256.Sum256(raw)
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"filename":       sanitizePPTXFilename(body.Filename, d.Title),
			"mime_type":      mimePPTX,
			"slide_count":    stats.SlideCount,
			"notes_count":    stats.NotesCount,
			"size_bytes":     stats.SizeBytes,
			"sha256":         hex.EncodeToString(sum[:]),
			"content_base64": base64.StdEncoding.EncodeToString(raw),
		}), nil

	case len(segs) == 1 && segs[0] == "mobile-view":
		var d *DeckPayload
		if method == http.MethodGet {
			deckID := strings.TrimSpace(q.Get("deck_id"))
			if deckID == "" {
				deckID = "default"
			}
			var ok bool
			d, ok = p.getDeck(deckID)
			if !ok {
				return apiErrResponse(http.StatusNotFound, "NOT_FOUND", "deck not found"), nil
			}
		} else if method == http.MethodPost {
			var body struct {
				DeckID   string       `json:"deck_id"`
				Deck     *DeckPayload `json:"deck"`
				Markdown string       `json:"markdown"`
			}
			if err := json.Unmarshal(req.Body, &body); err != nil {
				return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
			}
			var err error
			d, err = p.resolveDeckInput(body.DeckID, body.Deck, body.Markdown)
			if err != nil {
				return apiErrResponse(http.StatusBadRequest, "MISSING_DECK", err.Error()), nil
			}
		} else {
			return apiErrResponse(http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed"), nil
		}
		ir, err := RenderToneIR(d)
		if err != nil {
			return apiErrResponse(http.StatusUnprocessableEntity, "TONE_IR_FAILED", err.Error()), nil
		}
		return wireclient.JSONResponse(http.StatusOK, ir), nil
	}

	return apiErrResponse(http.StatusNotFound, "NOT_FOUND", "route not found"), nil
}

// StandaloneHandler returns a standard net/http.Handler for optional standalone local preview.
func (p *Plugin) StandaloneHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var bodyBytes json.RawMessage
		if r.Body != nil {
			defer r.Body.Close()
			var buf [MaxDeckPayloadBytes + 1]byte
			n, _ := r.Body.Read(buf[:])
			if n > MaxDeckPayloadBytes {
				http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
				return
			}
			bodyBytes = buf[:n]
		}
		res, err := p.handleWireHTTP(r.Context(), wireclient.HTTPInvokeParams{
			Principal: extsdk.Principal{UserID: "standalone", Role: extsdk.RoleAdmin},
			Method:    r.Method,
			Path:      r.URL.Path,
			Query:     r.URL.RawQuery,
			Body:      bodyBytes,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		mode := res.Headers[internalTransparentHeader]
		for k, v := range res.Headers {
			if k == internalTransparentHeader {
				continue
			}
			w.Header().Set(k, v)
		}
		w.WriteHeader(res.StatusCode)
		if mode == "text" {
			var s string
			if json.Unmarshal(res.Body, &s) == nil {
				_, _ = w.Write([]byte(s))
				return
			}
		} else if mode == "base64" {
			var b64 string
			if json.Unmarshal(res.Body, &b64) == nil {
				if raw, decErr := base64.StdEncoding.DecodeString(b64); decErr == nil {
					_, _ = w.Write(raw)
					return
				}
			}
		}
		_, _ = w.Write(res.Body)
	})
}

func canWriteSpace(pr extsdk.Principal) bool {
	if pr.Role == extsdk.RoleAdmin || pr.Role == extsdk.RoleMember {
		return true
	}
	if pr.SpaceSlug != "" {
		r := strings.ToLower(strings.TrimSpace(pr.SpaceRoles[pr.SpaceSlug]))
		if r == "admin" || r == "write" || r == "editor" || r == "member" {
			return true
		}
	}
	return false
}

// --- Transparent HTTP Transport Adapter (rewrites X-ExtSlides-Wire-Body into body_text/body_base64) ---

func (p *Plugin) wrapDialer(cfg PluginConfig) func(ctx context.Context) (wireclient.Transport, error) {
	return func(ctx context.Context) (wireclient.Transport, error) {
		var (
			tr  wireclient.Transport
			err error
		)
		if cfg.Dialer != nil {
			tr, err = cfg.Dialer(ctx)
		} else {
			switch cfg.Transport {
			case string(extsdk.TransportUnixSocket):
				tr, err = wireclient.DialUDS(ctx, cfg.SocketPath, wireclient.DefaultMaxFrameBytes, wireclient.DefaultReadTimeout)
			case string(extsdk.TransportStreamableHTTP):
				tr, err = wireclient.DialHTTPStream(ctx, cfg.Endpoint, cfg.Token, wireclient.DefaultMaxFrameBytes)
			default:
				tr, err = wireclient.DialWS(ctx, cfg.Endpoint, cfg.Token, wireclient.DefaultMaxFrameBytes)
			}
		}
		if err != nil {
			return nil, err
		}
		return &transparentHTTPTransport{Transport: tr}, nil
	}
}

type transparentHTTPTransport struct {
	wireclient.Transport
}

func (t *transparentHTTPTransport) WriteFrame(ctx context.Context, payload []byte) error {
	return t.Transport.WriteFrame(ctx, rewriteTransparentHTTPFrame(payload))
}

func rewriteTransparentHTTPFrame(payload []byte) []byte {
	if !strings.Contains(string(payload), internalTransparentHeader) {
		return payload
	}
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(payload, &frame); err != nil {
		return payload
	}
	resRaw, ok := frame["result"]
	if !ok || len(resRaw) == 0 {
		return payload
	}
	var res struct {
		StatusCode int               `json:"status_code"`
		Headers    map[string]string `json:"headers,omitempty"`
		Body       json.RawMessage   `json:"body,omitempty"`
	}
	if err := json.Unmarshal(resRaw, &res); err != nil {
		return payload
	}
	mode := res.Headers[internalTransparentHeader]
	if mode != "text" && mode != "base64" {
		return payload
	}
	var strVal string
	if err := json.Unmarshal(res.Body, &strVal); err != nil {
		return payload
	}
	hdrs := make(map[string]string, len(res.Headers))
	for k, v := range res.Headers {
		if k == internalTransparentHeader {
			continue
		}
		hdrs[k] = v
	}
	outRes := struct {
		StatusCode int               `json:"status_code"`
		Headers    map[string]string `json:"headers,omitempty"`
		BodyBase64 string            `json:"body_base64,omitempty"`
		BodyText   string            `json:"body_text,omitempty"`
	}{
		StatusCode: res.StatusCode,
		Headers:    hdrs,
	}
	if mode == "base64" {
		outRes.BodyBase64 = strVal
	} else {
		outRes.BodyText = strVal
	}
	newRes, err := json.Marshal(outRes)
	if err != nil {
		return payload
	}
	frame["result"] = newRes
	out, err := json.Marshal(frame)
	if err != nil {
		return payload
	}
	return out
}

func transparentTextResponse(status int, contentType, text string, extraHeaders map[string]string) wireclient.HTTPInvokeResult {
	hdrs := map[string]string{
		"Content-Type":            contentType,
		internalTransparentHeader: "text",
	}
	for k, v := range extraHeaders {
		hdrs[k] = v
	}
	encoded, _ := json.Marshal(text)
	return wireclient.HTTPInvokeResult{
		StatusCode: status,
		Headers:    hdrs,
		Body:       encoded,
	}
}

func transparentBytesResponse(status int, contentType string, data []byte, extraHeaders map[string]string) wireclient.HTTPInvokeResult {
	hdrs := map[string]string{
		"Content-Type":            contentType,
		internalTransparentHeader: "base64",
	}
	for k, v := range extraHeaders {
		hdrs[k] = v
	}
	encoded, _ := json.Marshal(base64.StdEncoding.EncodeToString(data))
	return wireclient.HTTPInvokeResult{
		StatusCode: status,
		Headers:    hdrs,
		Body:       encoded,
	}
}

func apiErrResponse(status int, code, msg string) wireclient.HTTPInvokeResult {
	return wireclient.JSONResponse(status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": msg,
		},
	})
}

func toolOK(content string, data any) *extsdk.ToolResult {
	raw, _ := json.Marshal(data)
	return &extsdk.ToolResult{
		Content: content,
		Data:    raw,
	}
}

func toolErr(msg string) *extsdk.ToolResult {
	return &extsdk.ToolResult{
		Content: msg,
		IsError: true,
	}
}

func splitPathSegments(cleanPath string) []string {
	trimmed := strings.Trim(cleanPath, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

func sanitizePPTXFilename(requested, fallbackTitle string) string {
	name := strings.TrimSpace(requested)
	if name == "" {
		name = strings.TrimSpace(fallbackTitle)
	}
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else if r == ' ' {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), ".-")
	if out == "" {
		out = "presentation"
	}
	if !strings.HasSuffix(strings.ToLower(out), ".pptx") {
		out += ".pptx"
	}
	return out
}
