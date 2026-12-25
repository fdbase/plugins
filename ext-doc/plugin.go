package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	DefaultPluginSlug    = "ext-doc"
	DefaultPluginVersion = "0.1.0"

	ToolReadBlocks      = "doc.read_blocks"
	ToolPatchBlocks     = "doc.patch_blocks"
	ToolConvertMarkdown = "doc.convert_markdown"
	ToolGetOutline      = "doc.get_outline"
	ToolRenderToneIR    = "doc.render_tone_ir"

	internalTransparentHeader = "X-ExtDoc-Wire-Body"
	docIframeCSP              = "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data: blob:; object-src 'none'; base-uri 'none'"
)

// PluginConfig configures the ext-doc sidecar plugin.
type PluginConfig struct {
	Slug                string
	Version             string
	Transport           string // "unix_socket" | "reverse_ws" | "streamable_http"
	SocketPath          string
	Endpoint            string
	Token               string
	HeartbeatInterval   time.Duration
	Dialer              func(ctx context.Context) (wireclient.Transport, error)
	CollabNodeID        string
	CollabClusterBus    CollabClusterBus
	CollabIdleTimeout   time.Duration
	CollabRevokeChecker func(ctx context.Context, roomID, userID string) (allowed bool, role CollabRole)
	CollabFlushCallback func(ctx context.Context, ev CollabFlushEvent)
}

// Plugin wires ext-doc AI tools, embedded UI assets, realtime collaboration hub, and REST endpoints into FDBase ext/wire v2.
type Plugin struct {
	cfg      PluginConfig
	manifest *extsdk.ManifestV2
	client   *wireclient.Client
	collab   *CollabHub

	mu   sync.RWMutex
	docs map[string]*DocDocument
}

// NewPlugin initializes a validated, strictly offline ext-doc sidecar plugin.
func NewPlugin(cfg PluginConfig) (*Plugin, error) {
	manifest, err := extsdk.ParseManifestV2(embeddedManifestJSON)
	if err != nil {
		return nil, fmt.Errorf("parse embedded ext-doc manifest: %w", err)
	}
	if len(manifest.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-doc must declare empty egressDomains (offline plugin)")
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

	sample := DefaultSampleDoc()
	p := &Plugin{
		cfg:      cfg,
		manifest: &mCopy,
		collab: NewCollabHub(CollabHubConfig{
			NodeID:        cfg.CollabNodeID,
			ClusterBus:    cfg.CollabClusterBus,
			IdleTimeout:   cfg.CollabIdleTimeout,
			RevokeChecker: cfg.CollabRevokeChecker,
			FlushCallback: cfg.CollabFlushCallback,
		}),
		docs: map[string]*DocDocument{
			"default":    sample,
			sample.DocID: sample,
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
			"cap.doc.blocks/v1",
			"cap.doc.collab/v1",
			"collab.channel",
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
		HandleTools(DocToolSpecs(cfg.Slug), p.executeTool)

	return p, nil
}

// Client returns the underlying wireclient.Client.
func (p *Plugin) Client() *wireclient.Client { return p.client }

// CollabHub returns the plugin's realtime y-protocols collaboration hub.
func (p *Plugin) CollabHub() *CollabHub { return p.collab }

// Run connects to the FDBase host and serves until ctx is canceled.
func (p *Plugin) Run(ctx context.Context) error { return p.client.Run(ctx) }

// Close shuts down the collaboration hub and wire client.
func (p *Plugin) Close() error {
	if p.collab != nil {
		p.collab.Close()
	}
	if p.client != nil {
		return p.client.Close()
	}
	return nil
}

func (p *Plugin) handleHealth(_ context.Context) extsdk.HealthStatus {
	hotRooms := 0
	if p.collab != nil {
		hotRooms = p.collab.ActiveRoomCount()
	}
	return extsdk.HealthStatus{
		Healthy:   true,
		State:     "ready",
		Message:   "ext-doc rich block document & realtime collab engine ready",
		CheckedAt: time.Now().UTC(),
		Details: map[string]string{
			"slug":             p.cfg.Slug,
			"version":          p.cfg.Version,
			"schema":           DocIRSchemaV2,
			"collab_hot_rooms": fmt.Sprintf("%d", hotRooms),
		},
	}
}

// DocToolSpecs returns the 5 AI Agent tools provided by ext-doc.
func DocToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = DefaultPluginSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolReadBlocks,
			Title:          "Read Document Blocks",
			Description:    "Read a .fdbdoc.md or stored document as flat Block Map, block-anchored Markdown, or fdb.docir/v2 Envelope with optional block_ids slicing and canonical fdb:// block anchor URIs.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"doc_id":    map[string]any{"type": "string", "description": "Stored document ID (defaults to sample when omitted and no markdown supplied)."},
					"markdown":  map[string]any{"type": "string", "description": "Optional raw .fdbdoc.md content to parse and inspect."},
					"space":     map[string]any{"type": "string", "description": "Optional FDBase space slug for building block anchor URIs."},
					"rel_path":  map[string]any{"type": "string", "description": "Optional VFS relative file path for building block anchor URIs."},
					"format":    map[string]any{"type": "string", "enum": []string{"blocks", "markdown_with_ids", "docir_v2"}},
					"block_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional subset of block IDs to slice."},
				},
			},
		},
		{
			Name:           ToolPatchBlocks,
			Title:          "Patch Document Blocks",
			Description:    "Apply atomic block-level patch ops (replace_block, insert_after, insert_before, insert_child, move_block, delete_block, update_props, set_meta) with optimistic version checking and optional three-way merge.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"ops"},
				"properties": map[string]any{
					"doc_id":        map[string]any{"type": "string", "description": "Target stored document ID."},
					"markdown":      map[string]any{"type": "string", "description": "Optional inline .fdbdoc.md document to patch."},
					"base_version":  map[string]any{"type": "integer", "description": "Optional optimistic lock version check."},
					"base_markdown": map[string]any{"type": "string", "description": "Optional common ancestor .fdbdoc.md to auto three-way merge against current stored document."},
					"ops":           map[string]any{"type": "array", "description": "Ordered list of atomic block patch operations."},
				},
			},
		},
		{
			Name:           ToolConvertMarkdown,
			Title:          "Convert Document Markdown",
			Description:    "Bidirectionally convert between .fdbdoc.md (GFM + CommonMark Directives) and canonical fdb.docir/v2 Envelope / flat Block Map.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"direction"},
				"properties": map[string]any{
					"direction": map[string]any{"type": "string", "enum": []string{"to_markdown", "from_markdown"}},
					"doc_id":    map[string]any{"type": "string", "description": "Optional stored doc_id when direction is to_markdown."},
					"document":  map[string]any{"type": "object", "description": "Inline DocDocument when direction is to_markdown."},
					"envelope":  map[string]any{"type": "object", "description": "Inline fdb.docir/v2 Envelope when direction is to_markdown."},
					"markdown":  map[string]any{"type": "string", "description": ".fdbdoc.md source when direction is from_markdown."},
				},
			},
		},
		{
			Name:           ToolGetOutline,
			Title:          "Get Document Outline",
			Description:    "Extract hierarchical heading TOC outline, canonical block anchor URIs, and structural block statistics from a document.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"doc_id":   map[string]any{"type": "string", "description": "Optional stored document ID."},
					"markdown": map[string]any{"type": "string", "description": "Optional .fdbdoc.md source."},
					"space":    map[string]any{"type": "string", "description": "Optional FDBase space slug for anchor URIs."},
					"rel_path": map[string]any{"type": "string", "description": "Optional VFS rel_path for anchor URIs."},
				},
			},
		},
		{
			Name:           ToolRenderToneIR,
			Title:          "Render Mobile Tone IR",
			Description:    "Compile a rich block document into XSS-sanitized FDBase L1 Tone IR (tone.blocks/v1) declarative blocks for zero-WebView native mobile reading.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"doc_id":   map[string]any{"type": "string", "description": "Optional stored document ID."},
					"document": map[string]any{"type": "object", "description": "Optional inline DocDocument."},
					"markdown": map[string]any{"type": "string", "description": "Optional .fdbdoc.md source."},
				},
			},
		},
	}
}

func (p *Plugin) executeTool(_ context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case ToolReadBlocks:
		return p.toolReadBlocks(inv.Arguments)
	case ToolPatchBlocks:
		return p.toolPatchBlocks(inv.Arguments)
	case ToolConvertMarkdown:
		return p.toolConvertMarkdown(inv.Arguments)
	case ToolGetOutline:
		return p.toolGetOutline(inv.Arguments)
	case ToolRenderToneIR:
		return p.toolRenderToneIR(inv.Arguments)
	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown doc tool %q", inv.ToolName),
		}
	}
}

func (p *Plugin) toolReadBlocks(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		DocID    string   `json:"doc_id"`
		Markdown string   `json:"markdown"`
		Space    string   `json:"space"`
		RelPath  string   `json:"rel_path"`
		Format   string   `json:"format"`
		BlockIDs []string `json:"block_ids"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid read_blocks input: " + err.Error()), nil
	}
	doc, err := p.resolveDocInput(in.DocID, nil, nil, in.Markdown)
	if err != nil {
		return toolErr(err.Error()), nil
	}
	if in.Space != "" {
		doc.Space = strings.TrimSpace(in.Space)
	}
	if in.RelPath != "" {
		if err := ValidateRelPath(in.RelPath); err != nil {
			return toolErr(err.Error()), nil
		}
		doc.RelPath = strings.TrimSpace(in.RelPath)
	}

	ordered := doc.OrderedBlocks()
	if len(in.BlockIDs) > 0 {
		want := make(map[string]bool, len(in.BlockIDs))
		for _, id := range in.BlockIDs {
			want[strings.TrimSpace(id)] = true
		}
		filtered := make([]*DocBlock, 0, len(in.BlockIDs))
		for _, blk := range ordered {
			if want[blk.ID] {
				filtered = append(filtered, blk)
			}
		}
		if len(filtered) == 0 {
			return toolErr("none of the requested block_ids matched"), nil
		}
		ordered = filtered
	}

	format := strings.ToLower(strings.TrimSpace(in.Format))
	if format == "" {
		format = "blocks"
	}

	switch format {
	case "docir_v2":
		env := doc.ToDocIREnvelope()
		return toolOK(fmt.Sprintf("Read fdb.docir/v2 envelope for %q (%d blocks).", doc.Title, len(doc.Blocks)), map[string]any{
			"doc_id":      doc.DocID,
			"version":     doc.Version,
			"block_count": len(doc.Blocks),
			"envelope":    env,
		}), nil

	case "markdown_with_ids":
		md, err := SerializeFdbDocMarkdownWithAllIDs(doc)
		if err != nil {
			return toolErr("serialize markdown_with_ids failed: " + err.Error()), nil
		}
		return toolOK(fmt.Sprintf("Read anchored Markdown for %q (%d blocks).", doc.Title, len(doc.Blocks)), map[string]any{
			"doc_id":      doc.DocID,
			"version":     doc.Version,
			"block_count": len(doc.Blocks),
			"markdown":    md,
		}), nil

	case "blocks":
		anchors := make(map[string]string, len(ordered))
		if doc.Space != "" && doc.RelPath != "" {
			for _, blk := range ordered {
				if uri, err := BlockAnchorURI(doc.Space, doc.RelPath, blk.ID); err == nil {
					anchors[blk.ID] = uri
				}
			}
		}
		return toolOK(fmt.Sprintf("Read %d block(s) from %q (v%d).", len(ordered), doc.Title, doc.Version), map[string]any{
			"doc_id":       doc.DocID,
			"title":        doc.Title,
			"version":      doc.Version,
			"block_count":  len(ordered),
			"blocks":       ordered,
			"anchor_uris":  anchors,
			"content_hash": doc.ContentSHA256(),
		}), nil

	default:
		return toolErr(fmt.Sprintf("unsupported format %q (expected blocks, markdown_with_ids, or docir_v2)", in.Format)), nil
	}
}

func (p *Plugin) toolPatchBlocks(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		DocID        string         `json:"doc_id"`
		Markdown     string         `json:"markdown"`
		BaseVersion  int            `json:"base_version"`
		BaseMarkdown string         `json:"base_markdown"`
		Ops          []BlockPatchOp `json:"ops"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid patch_blocks input: " + err.Error()), nil
	}

	// Optional three-way merge path when base_markdown is supplied against a stored doc_id.
	if strings.TrimSpace(in.BaseMarkdown) != "" && strings.TrimSpace(in.DocID) != "" {
		baseDoc, err := ParseFdbDocMarkdown(in.BaseMarkdown)
		if err != nil {
			return toolErr("parse base_markdown failed: " + err.Error()), nil
		}
		oursPatched, err := ApplyBlockPatches(baseDoc, PatchBlocksRequest{Ops: in.Ops})
		if err != nil {
			return toolErr("patch against base_markdown failed: " + err.Error()), nil
		}
		currentDoc, ok := p.getDoc(in.DocID)
		if !ok {
			return toolErr(fmt.Sprintf("document %q not found", in.DocID)), nil
		}
		res, err := ThreeWayMerge(baseDoc, oursPatched, currentDoc)
		if err != nil {
			return toolErr("three-way merge failed: " + err.Error()), nil
		}
		if res.HasConflicts {
			return toolOK(fmt.Sprintf("Merge detected %d block conflict(s) requiring resolution.", len(res.Conflicts)), map[string]any{
				"has_conflicts":         true,
				"conflicts":             res.Conflicts,
				"auto_merged_block_ids": res.AutoMergedBlockIDs,
				"preview_document":      res.Merged,
			}), nil
		}
		p.saveDoc(res.Merged)
		md, _ := SerializeFdbDocMarkdown(res.Merged)
		return toolOK(fmt.Sprintf("Auto-merged %d block(s) into %q (v%d).", len(res.AutoMergedBlockIDs), res.Merged.Title, res.Merged.Version), map[string]any{
			"has_conflicts":         false,
			"auto_merged_block_ids": res.AutoMergedBlockIDs,
			"version":               res.Merged.Version,
			"block_count":           len(res.Merged.Blocks),
			"document":              res.Merged,
			"markdown":              md,
		}), nil
	}

	target, err := p.resolveDocInput(in.DocID, nil, nil, in.Markdown)
	if err != nil {
		return toolErr(err.Error()), nil
	}
	patched, err := ApplyBlockPatches(target, PatchBlocksRequest{
		BaseVersion: in.BaseVersion,
		Ops:         in.Ops,
	})
	if err != nil {
		return toolErr(err.Error()), nil
	}
	if strings.TrimSpace(in.DocID) != "" {
		if patched.DocID == "" {
			patched.DocID = strings.TrimSpace(in.DocID)
		}
		p.saveDoc(patched)
	}
	md, _ := SerializeFdbDocMarkdown(patched)
	return toolOK(fmt.Sprintf("Applied %d patch op(s) on %q (v%d, %d blocks).", len(in.Ops), patched.Title, patched.Version, len(patched.Blocks)), map[string]any{
		"doc_id":      patched.DocID,
		"version":     patched.Version,
		"block_count": len(patched.Blocks),
		"document":    patched,
		"markdown":    md,
	}), nil
}

func (p *Plugin) toolConvertMarkdown(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		Direction string         `json:"direction"`
		DocID     string         `json:"doc_id"`
		Document  *DocDocument   `json:"document"`
		Envelope  *DocIREnvelope `json:"envelope"`
		Markdown  string         `json:"markdown"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid convert_markdown input: " + err.Error()), nil
	}

	switch strings.ToLower(strings.TrimSpace(in.Direction)) {
	case "to_markdown":
		doc, err := p.resolveDocInput(in.DocID, in.Document, in.Envelope, "")
		if err != nil {
			return toolErr(err.Error()), nil
		}
		md, err := SerializeFdbDocMarkdown(doc)
		if err != nil {
			return toolErr(err.Error()), nil
		}
		return toolOK(fmt.Sprintf("Converted %q (%d blocks) to .fdbdoc.md.", doc.Title, len(doc.Blocks)), map[string]any{
			"direction":   "to_markdown",
			"block_count": len(doc.Blocks),
			"markdown":    md,
		}), nil

	case "from_markdown":
		doc, err := ParseFdbDocMarkdown(in.Markdown)
		if err != nil {
			return toolErr(err.Error()), nil
		}
		return toolOK(fmt.Sprintf("Parsed .fdbdoc.md into %d blocks.", len(doc.Blocks)), map[string]any{
			"direction":   "from_markdown",
			"block_count": len(doc.Blocks),
			"document":    doc,
			"envelope":    doc.ToDocIREnvelope(),
		}), nil

	default:
		return toolErr(fmt.Sprintf("unsupported direction %q (expected to_markdown or from_markdown)", in.Direction)), nil
	}
}

func (p *Plugin) toolGetOutline(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		DocID    string `json:"doc_id"`
		Markdown string `json:"markdown"`
		Space    string `json:"space"`
		RelPath  string `json:"rel_path"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid get_outline input: " + err.Error()), nil
	}
	doc, err := p.resolveDocInput(in.DocID, nil, nil, in.Markdown)
	if err != nil {
		return toolErr(err.Error()), nil
	}
	if in.Space != "" {
		doc.Space = strings.TrimSpace(in.Space)
	}
	if in.RelPath != "" {
		if err := ValidateRelPath(in.RelPath); err != nil {
			return toolErr(err.Error()), nil
		}
		doc.RelPath = strings.TrimSpace(in.RelPath)
	}

	outline := ExtractOutline(doc)
	taskTotal, taskDone := countChecklistTasks(doc)
	return toolOK(fmt.Sprintf("Extracted %d heading(s) from %q.", len(outline), doc.Title), map[string]any{
		"doc_id":        doc.DocID,
		"title":         doc.Title,
		"version":       doc.Version,
		"block_count":   len(doc.Blocks),
		"heading_count": len(outline),
		"task_total":    taskTotal,
		"task_done":     taskDone,
		"outline":       outline,
	}), nil
}

func (p *Plugin) toolRenderToneIR(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		DocID    string       `json:"doc_id"`
		Document *DocDocument `json:"document"`
		Markdown string       `json:"markdown"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid render_tone_ir input: " + err.Error()), nil
	}
	doc, err := p.resolveDocInput(in.DocID, in.Document, nil, in.Markdown)
	if err != nil {
		return toolErr(err.Error()), nil
	}
	ir, err := RenderToneIR(doc)
	if err != nil {
		return toolErr("render tone_ir failed: " + err.Error()), nil
	}
	return toolOK(fmt.Sprintf("Rendered %d L1 Tone IR blocks for %q.", ir.BlockCount, ir.Title), map[string]any{
		"tone_ir": ir,
	}), nil
}

func (p *Plugin) resolveDocInput(docID string, inlineDoc *DocDocument, inlineEnv *DocIREnvelope, md string) (*DocDocument, error) {
	if inlineDoc != nil {
		cp, err := inlineDoc.Clone()
		if err != nil {
			return nil, err
		}
		cp.Normalize()
		if err := cp.Validate(); err != nil {
			return nil, err
		}
		return cp, nil
	}
	if inlineEnv != nil {
		return FromDocIREnvelope(inlineEnv)
	}
	if strings.TrimSpace(md) != "" {
		return ParseFdbDocMarkdown(md)
	}
	if id := strings.TrimSpace(docID); id != "" {
		d, ok := p.getDoc(id)
		if !ok {
			return nil, fmt.Errorf("document %q not found", id)
		}
		return d, nil
	}
	return nil, errors.New("provide doc_id, document, envelope, or markdown")
}

func (p *Plugin) saveDoc(d *DocDocument) {
	if d == nil {
		return
	}
	cp, err := d.Clone()
	if err != nil {
		return
	}
	cp.Normalize()
	p.mu.Lock()
	defer p.mu.Unlock()
	if cp.DocID != "" {
		p.docs[cp.DocID] = cp
	}
	p.docs["default"] = cp
}

func (p *Plugin) getDoc(id string) (*DocDocument, bool) {
	p.mu.RLock()
	d, ok := p.docs[id]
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

func (p *Plugin) listDocs() []map[string]any {
	p.mu.RLock()
	defer p.mu.RUnlock()
	seen := make(map[string]bool)
	ids := make([]string, 0, len(p.docs))
	for k, d := range p.docs {
		if k == "default" && d.DocID != "" {
			continue
		}
		if seen[d.DocID] {
			continue
		}
		seen[d.DocID] = true
		ids = append(ids, k)
	}
	sort.Strings(ids)
	out := make([]map[string]any, 0, len(ids))
	for _, k := range ids {
		d := p.docs[k]
		out = append(out, map[string]any{
			"doc_id":      d.DocID,
			"title":       d.Title,
			"version":     d.Version,
			"block_count": len(d.Blocks),
			"rel_path":    d.RelPath,
		})
	}
	return out
}

// --- Wire v2 HTTP Router (`/apps/ext-doc/*` + `/api/v1/ext/routes/ext-doc/*`) ---

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}

	// 1. Embedded static frontend assets for SandboxedSlotIframe (/apps/ext-doc/*)
	if rawPath == "/apps/ext-doc" || strings.HasPrefix(rawPath, "/apps/ext-doc/") {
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
			headers["Content-Security-Policy"] = docIframeCSP
		}
		if strings.HasPrefix(ct, "text/") || ct == "image/svg+xml" || ct == "application/json" {
			return transparentTextResponse(http.StatusOK, ct, string(data), headers), nil
		}
		return transparentBytesResponse(http.StatusOK, ct, data, headers), nil
	}

	cleanPath := strings.TrimPrefix(rawPath, "/api/v1/ext/routes/ext-doc")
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
	case len(segs) == 1 && segs[0] == "docs":
		if method == http.MethodGet {
			return wireclient.JSONResponse(http.StatusOK, map[string]any{"docs": p.listDocs()}), nil
		}
		if method == http.MethodPost {
			if !canWriteSpace(req.Principal) {
				return apiErrResponse(http.StatusForbidden, "FORBIDDEN", "write permission required"), nil
			}
			var body struct {
				DocID    string       `json:"doc_id"`
				Space    string       `json:"space"`
				RelPath  string       `json:"rel_path"`
				Markdown string       `json:"markdown"`
				Document *DocDocument `json:"document"`
			}
			if err := json.Unmarshal(req.Body, &body); err != nil {
				return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
			}
			doc, err := p.resolveDocInput("", body.Document, nil, body.Markdown)
			if err != nil {
				return apiErrResponse(http.StatusUnprocessableEntity, "INVALID_DOCUMENT", err.Error()), nil
			}
			if strings.TrimSpace(body.DocID) != "" {
				doc.DocID = strings.TrimSpace(body.DocID)
			}
			if doc.DocID == "" {
				doc.DocID = fmt.Sprintf("doc_%d", time.Now().UTC().UnixNano())
			}
			if body.Space != "" {
				doc.Space = strings.TrimSpace(body.Space)
			}
			if body.RelPath != "" {
				if err := ValidateRelPath(body.RelPath); err != nil {
					return apiErrResponse(http.StatusBadRequest, "INVALID_REL_PATH", err.Error()), nil
				}
				doc.RelPath = strings.TrimSpace(body.RelPath)
			}
			doc.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			p.saveDoc(doc)
			md, _ := SerializeFdbDocMarkdown(doc)
			return wireclient.JSONResponse(http.StatusCreated, map[string]any{
				"document": doc,
				"markdown": md,
				"outline":  ExtractOutline(doc),
			}), nil
		}

	case len(segs) == 2 && segs[0] == "docs":
		docID := segs[1]
		if method == http.MethodGet {
			d, ok := p.getDoc(docID)
			if !ok {
				return apiErrResponse(http.StatusNotFound, "NOT_FOUND", "document not found"), nil
			}
			md, _ := SerializeFdbDocMarkdown(d)
			return wireclient.JSONResponse(http.StatusOK, map[string]any{
				"document": d,
				"markdown": md,
				"outline":  ExtractOutline(d),
			}), nil
		}
		if method == http.MethodPut {
			if !canWriteSpace(req.Principal) {
				return apiErrResponse(http.StatusForbidden, "FORBIDDEN", "write permission required"), nil
			}
			var body struct {
				BaseVersion  int          `json:"base_version"`
				BaseMarkdown string       `json:"base_markdown"`
				Markdown     string       `json:"markdown"`
				Document     *DocDocument `json:"document"`
			}
			if err := json.Unmarshal(req.Body, &body); err != nil {
				return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
			}
			incoming, err := p.resolveDocInput("", body.Document, nil, body.Markdown)
			if err != nil {
				return apiErrResponse(http.StatusUnprocessableEntity, "INVALID_DOCUMENT", err.Error()), nil
			}
			if incoming.DocID == "" {
				incoming.DocID = docID
			}
			existing, exists := p.getDoc(docID)
			if exists && body.BaseVersion > 0 && existing.Version != body.BaseVersion {
				if strings.TrimSpace(body.BaseMarkdown) != "" {
					baseDoc, err := ParseFdbDocMarkdown(body.BaseMarkdown)
					if err != nil {
						return apiErrResponse(http.StatusBadRequest, "INVALID_BASE_MARKDOWN", err.Error()), nil
					}
					merged, err := ThreeWayMerge(baseDoc, incoming, existing)
					if err != nil {
						return apiErrResponse(http.StatusUnprocessableEntity, "MERGE_FAILED", err.Error()), nil
					}
					if merged.HasConflicts {
						return wireclient.JSONResponse(http.StatusConflict, map[string]any{
							"error": map[string]string{
								"code":    "MERGE_CONFLICT",
								"message": fmt.Sprintf("block-level merge found %d conflict(s)", len(merged.Conflicts)),
							},
							"conflicts":             merged.Conflicts,
							"auto_merged_block_ids": merged.AutoMergedBlockIDs,
							"preview_document":      merged.Merged,
						}), nil
					}
					incoming = merged.Merged
				} else {
					return apiErrResponse(http.StatusConflict, "VERSION_CONFLICT", fmt.Sprintf("expected version %d, current version is %d", body.BaseVersion, existing.Version)), nil
				}
			} else if exists {
				incoming.Version = existing.Version + 1
			}
			incoming.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			p.saveDoc(incoming)
			md, _ := SerializeFdbDocMarkdown(incoming)
			return wireclient.JSONResponse(http.StatusOK, map[string]any{
				"document": incoming,
				"markdown": md,
				"outline":  ExtractOutline(incoming),
			}), nil
		}

	case len(segs) == 3 && segs[0] == "docs" && segs[2] == "patch" && method == http.MethodPost:
		if !canWriteSpace(req.Principal) {
			return apiErrResponse(http.StatusForbidden, "FORBIDDEN", "write permission required"), nil
		}
		base, ok := p.getDoc(segs[1])
		if !ok {
			return apiErrResponse(http.StatusNotFound, "NOT_FOUND", "document not found"), nil
		}
		var patchReq PatchBlocksRequest
		if err := json.Unmarshal(req.Body, &patchReq); err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
		}
		patched, err := ApplyBlockPatches(base, patchReq)
		if err != nil {
			if strings.Contains(err.Error(), "version_conflict") || strings.Contains(err.Error(), "version conflict") {
				return apiErrResponse(http.StatusConflict, "VERSION_CONFLICT", err.Error()), nil
			}
			return apiErrResponse(http.StatusUnprocessableEntity, "PATCH_FAILED", err.Error()), nil
		}
		p.saveDoc(patched)
		md, _ := SerializeFdbDocMarkdown(patched)
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"document": patched,
			"markdown": md,
			"outline":  ExtractOutline(patched),
		}), nil

	case len(segs) == 3 && segs[0] == "docs" && segs[2] == "outline" && method == http.MethodGet:
		d, ok := p.getDoc(segs[1])
		if !ok {
			return apiErrResponse(http.StatusNotFound, "NOT_FOUND", "document not found"), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"doc_id":  d.DocID,
			"title":   d.Title,
			"outline": ExtractOutline(d),
		}), nil

	case len(segs) == 1 && segs[0] == "merge" && method == http.MethodPost:
		var body struct {
			Base           *DocDocument `json:"base"`
			Ours           *DocDocument `json:"ours"`
			Theirs         *DocDocument `json:"theirs"`
			BaseMarkdown   string       `json:"base_markdown"`
			OursMarkdown   string       `json:"ours_markdown"`
			TheirsMarkdown string       `json:"theirs_markdown"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
		}
		baseDoc, err := p.resolveDocInput("", body.Base, nil, body.BaseMarkdown)
		if err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_BASE", err.Error()), nil
		}
		oursDoc, err := p.resolveDocInput("", body.Ours, nil, body.OursMarkdown)
		if err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_OURS", err.Error()), nil
		}
		theirsDoc, err := p.resolveDocInput("", body.Theirs, nil, body.TheirsMarkdown)
		if err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_THEIRS", err.Error()), nil
		}
		res, err := ThreeWayMerge(baseDoc, oursDoc, theirsDoc)
		if err != nil {
			return apiErrResponse(http.StatusUnprocessableEntity, "MERGE_FAILED", err.Error()), nil
		}
		md, _ := SerializeFdbDocMarkdown(res.Merged)
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"has_conflicts":         res.HasConflicts,
			"auto_merged_block_ids": res.AutoMergedBlockIDs,
			"conflicts":             res.Conflicts,
			"merged":                res.Merged,
			"markdown":              md,
		}), nil

	case len(segs) == 2 && segs[0] == "convert" && segs[1] == "to-markdown" && method == http.MethodPost:
		var body struct {
			DocID    string         `json:"doc_id"`
			Document *DocDocument   `json:"document"`
			Envelope *DocIREnvelope `json:"envelope"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
		}
		doc, err := p.resolveDocInput(body.DocID, body.Document, body.Envelope, "")
		if err != nil {
			return apiErrResponse(http.StatusBadRequest, "MISSING_DOCUMENT", err.Error()), nil
		}
		md, err := SerializeFdbDocMarkdown(doc)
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
		doc, err := ParseFdbDocMarkdown(body.Markdown)
		if err != nil {
			return apiErrResponse(http.StatusUnprocessableEntity, "DECODE_FAILED", err.Error()), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"document": doc,
			"envelope": doc.ToDocIREnvelope(),
			"outline":  ExtractOutline(doc),
		}), nil

	case len(segs) == 1 && segs[0] == "mobile-view":
		var doc *DocDocument
		if method == http.MethodGet {
			docID := strings.TrimSpace(q.Get("doc_id"))
			if docID == "" {
				docID = "default"
			}
			var ok bool
			doc, ok = p.getDoc(docID)
			if !ok {
				return apiErrResponse(http.StatusNotFound, "NOT_FOUND", "document not found"), nil
			}
		} else if method == http.MethodPost {
			var body struct {
				DocID    string       `json:"doc_id"`
				Document *DocDocument `json:"document"`
				Markdown string       `json:"markdown"`
			}
			if err := json.Unmarshal(req.Body, &body); err != nil {
				return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
			}
			var err error
			doc, err = p.resolveDocInput(body.DocID, body.Document, nil, body.Markdown)
			if err != nil {
				return apiErrResponse(http.StatusBadRequest, "MISSING_DOCUMENT", err.Error()), nil
			}
		} else {
			return apiErrResponse(http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed"), nil
		}
		ir, err := RenderToneIR(doc)
		if err != nil {
			return apiErrResponse(http.StatusUnprocessableEntity, "TONE_IR_FAILED", err.Error()), nil
		}
		return wireclient.JSONResponse(http.StatusOK, ir), nil

	case len(segs) == 2 && segs[0] == "collab" && segs[1] == "status" && method == http.MethodGet:
		return p.handleCollabStatusHTTP(q), nil

	case len(segs) == 2 && segs[0] == "collab" && segs[1] == "frame" && method == http.MethodPost:
		return p.handleCollabFrameHTTP(ctx, req, q), nil

	case len(segs) == 2 && segs[0] == "collab" && segs[1] == "ws" && method == http.MethodGet:
		return wireclient.JSONResponse(http.StatusUpgradeRequired, map[string]any{
			"error": map[string]string{
				"code":    "WEBSOCKET_UPGRADE_REQUIRED",
				"message": "connect via WebSocket upgrade or use POST /api/v1/ext/routes/ext-doc/collab/frame HTTP relay fallback",
			},
			"frame_endpoint": "/api/v1/ext/routes/ext-doc/collab/frame",
			"ws_endpoint":    "/api/v1/ext/routes/ext-doc/collab/ws",
		}), nil

	case len(segs) == 2 && segs[0] == "collab" && segs[1] == "materialize" && method == http.MethodPost:
		return p.handleCollabMaterializeHTTP(ctx, req, ""), nil

	case len(segs) == 4 && segs[0] == "collab" && segs[1] == "rooms" && segs[3] == "materialize" && method == http.MethodPost:
		return p.handleCollabMaterializeHTTP(ctx, req, segs[2]), nil

	case len(segs) == 2 && segs[0] == "collab" && segs[1] == "revoke" && method == http.MethodPost:
		return p.handleCollabRevokeHTTP(req), nil
	}

	return apiErrResponse(http.StatusNotFound, "NOT_FOUND", "route not found"), nil
}

func (p *Plugin) handleCollabStatusHTTP(q url.Values) wireclient.HTTPInvokeResult {
	roomParam := strings.TrimSpace(q.Get("room"))
	if roomParam == "" {
		roomParam = strings.TrimSpace(q.Get("room_id"))
	}
	if roomParam == "" {
		roomParam = strings.TrimSpace(q.Get("doc_id"))
	}
	roomID, err := NormalizeRoomID(roomParam)
	if err != nil {
		return apiErrResponse(http.StatusBadRequest, "INVALID_ROOM_ID", err.Error())
	}
	status := p.collab.RoomStatus(roomID)
	docVer := 0
	if d, ok := p.getDoc(status.DocID); ok {
		docVer = d.Version
	} else if d, ok := p.getDoc(roomID); ok {
		docVer = d.Version
	}
	return wireclient.JSONResponse(http.StatusOK, map[string]any{
		"room_id":                   status.RoomID,
		"doc_id":                    status.DocID,
		"state":                     status.State,
		"leader_id":                 status.LeaderID,
		"leader_user_id":            status.LeaderUserID,
		"member_count":              status.MemberCount,
		"members":                   status.Members,
		"buffered_updates":          status.BufferedUpdates,
		"buffered_bytes":            status.BufferedBytes,
		"update_seq":                status.UpdateSeq,
		"rejected_writes":           status.RejectedWrites,
		"dirty":                     status.Dirty,
		"doc_version":               docVer,
		"last_materialized_at":      status.LastMaterializedAt,
		"last_materialized_version": status.LastMaterializedVer,
		"last_materialized_hash":    status.LastMaterializedHash,
		"idle_timeout_ms":           status.IdleTimeoutMS,
	})
}

func (p *Plugin) handleCollabFrameHTTP(ctx context.Context, req wireclient.HTTPInvokeParams, q url.Values) wireclient.HTTPInvokeResult {
	role := intersectCollabRole(collabRoleFromPrincipal(req.Principal), headerGetFold(req.Headers, "X-FDBase-Collab-Role"))
	userID := firstNonEmpty(headerGetFold(req.Headers, "X-FDBase-Collab-User-ID"), req.Principal.UserID, "anonymous")
	hdrRoomID := strings.TrimSpace(headerGetFold(req.Headers, "X-FDBase-Collab-Room-ID"))
	hdrTicketID := strings.TrimSpace(headerGetFold(req.Headers, "X-FDBase-Collab-Ticket-ID"))

	// Support raw binary y-protocols frame relay when Content-Type is application/octet-stream.
	ct := strings.ToLower(strings.TrimSpace(headerGetFold(req.Headers, "Content-Type")))
	if strings.HasPrefix(ct, "application/octet-stream") {
		roomID := firstNonEmpty(hdrRoomID, q.Get("room"), q.Get("room_id"), "default")
		clientID := firstNonEmpty(q.Get("client_id"), hdrTicketID)
		displayName := strings.TrimSpace(q.Get("display_name"))
		sess, _, err := p.collab.GetOrJoinHTTP(ctx, JoinParams{
			RoomID:      roomID,
			DocID:       strings.TrimSpace(q.Get("doc_id")),
			ClientID:    clientID,
			UserID:      userID,
			DisplayName: displayName,
			Role:        role,
		})
		if err != nil {
			return collabErrToHTTP(err)
		}
		parsed, seq, err := p.collab.ProcessFrame(sess.RoomID(), sess.ClientID(), req.Body)
		if err != nil {
			return collabErrToHTTP(err)
		}
		outbound := sess.DrainOutbound(64)
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"accepted":         true,
			"client_id":        sess.ClientID(),
			"role":             sess.Role(),
			"msg_type":         parsed.MsgType,
			"sync_sub":         parsed.SyncSub,
			"update_seq":       seq,
			"frames_base64":    encodeFramesBase64(outbound),
			"reply_frames":     encodeRelayFrames(outbound),
			"broadcast_frames": encodeRelayFrames([][]byte{req.Body}),
			"status":           p.collab.RoomStatus(sess.RoomID()),
		})
	}

	var body struct {
		RoomID        string `json:"room_id"`
		Room          string `json:"room"`
		DocID         string `json:"doc_id"`
		ClientID      string `json:"client_id"`
		UserID        string `json:"user_id"`
		DisplayName   string `json:"display_name"`
		Role          string `json:"role"`
		Action        string `json:"action"` // join | frame | poll | leave | revoke
		FrameBase64   string `json:"frame_base64"`
		PayloadBase64 string `json:"payload_base64"` // host L2 CollabFrameRelayRequest compatibility
		MessageType   string `json:"message_type"`
		SinceSeq      uint64 `json:"since_seq"`
		TargetUserID  string `json:"target_user_id"`
	}
	if len(req.Body) > 0 {
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error())
		}
	}
	// Never escalate role, but honor explicit viewer restriction from host CollabFrameRelayRequest.
	if strings.EqualFold(strings.TrimSpace(body.Role), string(CollabRoleViewer)) {
		role = CollabRoleViewer
	}
	if strings.TrimSpace(userID) == "anonymous" && strings.TrimSpace(body.UserID) != "" {
		userID = strings.TrimSpace(body.UserID)
	}
	roomParam := firstNonEmpty(body.RoomID, body.Room, hdrRoomID, q.Get("room"), q.Get("room_id"), body.DocID, "default")
	roomID, err := NormalizeRoomID(roomParam)
	if err != nil {
		return apiErrResponse(http.StatusBadRequest, "INVALID_ROOM_ID", err.Error())
	}
	effectiveB64 := firstNonEmpty(body.PayloadBase64, body.FrameBase64)
	clientID := firstNonEmpty(body.ClientID, hdrTicketID)
	action := strings.ToLower(strings.TrimSpace(body.Action))
	if action == "" {
		if effectiveB64 != "" {
			action = "frame"
		} else {
			action = "poll"
		}
	}

	switch action {
	case "revoke":
		if !canWriteSpace(req.Principal) {
			return apiErrResponse(http.StatusForbidden, "FORBIDDEN", "write permission required to revoke members")
		}
		count := p.collab.RevokeMember(roomID, body.TargetUserID)
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"revoked_sessions": count,
			"status":           p.collab.RoomStatus(roomID),
		})

	case "leave":
		if clientID != "" {
			p.collab.Leave(roomID, clientID)
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"left":   true,
			"status": p.collab.RoomStatus(roomID),
		})

	case "join":
		sess, status, err := p.collab.GetOrJoinHTTP(ctx, JoinParams{
			RoomID:      roomID,
			DocID:       body.DocID,
			ClientID:    clientID,
			UserID:      userID,
			DisplayName: body.DisplayName,
			Role:        role,
		})
		if err != nil {
			return collabErrToHTTP(err)
		}
		outbound := sess.DrainOutbound(128)
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"client_id":     sess.ClientID(),
			"role":          sess.Role(),
			"frames_base64": encodeFramesBase64(outbound),
			"reply_frames":  encodeRelayFrames(outbound),
			"update_seq":    status.UpdateSeq,
			"status":        status,
		})

	case "poll":
		sess, status, err := p.collab.GetOrJoinHTTP(ctx, JoinParams{
			RoomID:      roomID,
			DocID:       body.DocID,
			ClientID:    clientID,
			UserID:      userID,
			DisplayName: body.DisplayName,
			Role:        role,
		})
		if err != nil {
			return collabErrToHTTP(err)
		}
		frames := sess.DrainOutbound(128)
		if len(frames) == 0 && body.SinceSeq > 0 {
			updates, latestSeq := p.collab.UpdatesSince(roomID, body.SinceSeq)
			return wireclient.JSONResponse(http.StatusOK, map[string]any{
				"client_id":     sess.ClientID(),
				"role":          sess.Role(),
				"frames_base64": encodeFramesBase64(updates),
				"reply_frames":  encodeRelayFrames(updates),
				"update_seq":    latestSeq,
				"status":        status,
			})
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"client_id":     sess.ClientID(),
			"role":          sess.Role(),
			"frames_base64": encodeFramesBase64(frames),
			"reply_frames":  encodeRelayFrames(frames),
			"update_seq":    status.UpdateSeq,
			"status":        status,
		})

	case "frame":
		raw, decErr := base64.StdEncoding.DecodeString(effectiveB64)
		if decErr != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_BASE64", "frame payload must be valid standard base64")
		}
		if len(raw) > MaxCollabFrameBytes {
			return apiErrResponse(http.StatusRequestEntityTooLarge, "FRAME_TOO_LARGE", ErrFrameTooLarge.Error())
		}
		sess, _, err := p.collab.GetOrJoinHTTP(ctx, JoinParams{
			RoomID:      roomID,
			DocID:       body.DocID,
			ClientID:    clientID,
			UserID:      userID,
			DisplayName: body.DisplayName,
			Role:        role,
		})
		if err != nil {
			return collabErrToHTTP(err)
		}
		parsed, seq, err := p.collab.ProcessFrame(roomID, sess.ClientID(), raw)
		if err != nil {
			if errors.Is(err, ErrViewerWriteForbidden) {
				// Return both standard 403 error envelope and host CollabFrameRelayResponse fields.
				return wireclient.JSONResponse(http.StatusForbidden, map[string]any{
					"accepted": false,
					"error": map[string]string{
						"code":    "VIEWER_WRITE_FORBIDDEN",
						"message": err.Error(),
					},
					"reply_frames": encodeRelayFrames([][]byte{EncodeYAuthPermissionDenied(err.Error())}),
				})
			}
			return collabErrToHTTP(err)
		}
		outbound := sess.DrainOutbound(128)
		var broadcast [][]byte
		if parsed.MsgType != YMsgQueryAwareness {
			broadcast = [][]byte{raw}
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"accepted":         true,
			"client_id":        sess.ClientID(),
			"role":             sess.Role(),
			"msg_type":         parsed.MsgType,
			"sync_sub":         parsed.SyncSub,
			"update_seq":       seq,
			"frames_base64":    encodeFramesBase64(outbound),
			"reply_frames":     encodeRelayFrames(outbound),
			"broadcast_frames": encodeRelayFrames(broadcast),
			"status":           p.collab.RoomStatus(roomID),
		})

	default:
		return apiErrResponse(http.StatusBadRequest, "INVALID_ACTION", fmt.Sprintf("unsupported collab action %q", action))
	}
}

func (p *Plugin) handleCollabMaterializeHTTP(ctx context.Context, req wireclient.HTTPInvokeParams, pathRoomID string) wireclient.HTTPInvokeResult {
	if !canWriteSpace(req.Principal) {
		return apiErrResponse(http.StatusForbidden, "FORBIDDEN", "write permission required to materialize collaboration room")
	}
	var body struct {
		RoomID        string       `json:"room_id"`
		DocID         string       `json:"doc_id"`
		ClientID      string       `json:"client_id"`
		RequireLeader bool         `json:"require_leader"`
		BaseVersion   int          `json:"base_version"`
		BaseMarkdown  string       `json:"base_markdown"`
		Markdown      string       `json:"markdown"`
		Document      *DocDocument `json:"document"`
		ClearBuffer   *bool        `json:"clear_buffer"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil {
		return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error())
	}
	roomID, err := NormalizeRoomID(firstNonEmpty(pathRoomID, body.RoomID, body.DocID, "default"))
	if err != nil {
		return apiErrResponse(http.StatusBadRequest, "INVALID_ROOM_ID", err.Error())
	}
	docID := firstNonEmpty(body.DocID, roomID)

	// Guard against non-leader clobbering when the caller specifies client_id or require_leader.
	curStatus := p.collab.RoomStatus(roomID)
	if curStatus.State == CollabStateHot && curStatus.LeaderID != "" {
		if body.RequireLeader && strings.TrimSpace(body.ClientID) != curStatus.LeaderID {
			return wireclient.JSONResponse(http.StatusConflict, map[string]any{
				"error": map[string]string{
					"code":    "NOT_LEADER",
					"message": fmt.Sprintf("only room leader %q may materialize while room is HOT", curStatus.LeaderID),
				},
				"leader_id":      curStatus.LeaderID,
				"leader_user_id": curStatus.LeaderUserID,
			})
		}
		if strings.TrimSpace(body.ClientID) != "" && strings.TrimSpace(body.ClientID) != curStatus.LeaderID {
			return wireclient.JSONResponse(http.StatusConflict, map[string]any{
				"error": map[string]string{
					"code":    "NOT_LEADER",
					"message": fmt.Sprintf("client %q is not the room leader (%q)", body.ClientID, curStatus.LeaderID),
				},
				"leader_id":      curStatus.LeaderID,
				"leader_user_id": curStatus.LeaderUserID,
			})
		}
	}

	incoming, err := p.resolveDocInput("", body.Document, nil, body.Markdown)
	if err != nil {
		return apiErrResponse(http.StatusUnprocessableEntity, "INVALID_DOCUMENT", err.Error())
	}
	if incoming.DocID == "" {
		incoming.DocID = docID
	}

	existing, exists := p.getDoc(docID)
	if exists && body.BaseVersion > 0 && existing.Version != body.BaseVersion {
		if strings.TrimSpace(body.BaseMarkdown) != "" {
			baseDoc, parseErr := ParseFdbDocMarkdown(body.BaseMarkdown)
			if parseErr != nil {
				return apiErrResponse(http.StatusBadRequest, "INVALID_BASE_MARKDOWN", parseErr.Error())
			}
			merged, mergeErr := ThreeWayMerge(baseDoc, incoming, existing)
			if mergeErr != nil {
				return apiErrResponse(http.StatusUnprocessableEntity, "MERGE_FAILED", mergeErr.Error())
			}
			if merged.HasConflicts {
				return wireclient.JSONResponse(http.StatusConflict, map[string]any{
					"error": map[string]string{
						"code":    "MERGE_CONFLICT",
						"message": fmt.Sprintf("materialize merge found %d conflict(s)", len(merged.Conflicts)),
					},
					"conflicts":             merged.Conflicts,
					"auto_merged_block_ids": merged.AutoMergedBlockIDs,
					"preview_document":      merged.Merged,
				})
			}
			incoming = merged.Merged
		} else {
			return apiErrResponse(http.StatusConflict, "VERSION_CONFLICT", fmt.Sprintf("expected version %d, current version is %d", body.BaseVersion, existing.Version))
		}
	} else if exists {
		incoming.Version = existing.Version + 1
	} else if incoming.Version <= 0 {
		incoming.Version = 1
	}

	incoming.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	p.saveDoc(incoming)
	md, _ := SerializeFdbDocMarkdown(incoming)

	clearBuf := true
	if body.ClearBuffer != nil {
		clearBuf = *body.ClearBuffer
	}
	nextStatus := p.collab.MarkMaterialized(ctx, roomID, incoming.DocID, incoming.Version, incoming.ContentSHA256(), clearBuf)
	return wireclient.JSONResponse(http.StatusOK, map[string]any{
		"document":      incoming,
		"markdown":      md,
		"outline":       ExtractOutline(incoming),
		"collab_status": nextStatus,
	})
}

func (p *Plugin) handleCollabRevokeHTTP(req wireclient.HTTPInvokeParams) wireclient.HTTPInvokeResult {
	if !canWriteSpace(req.Principal) {
		return apiErrResponse(http.StatusForbidden, "FORBIDDEN", "write permission required to revoke members")
	}
	var body struct {
		RoomID string `json:"room_id"`
		UserID string `json:"user_id"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil {
		return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error())
	}
	if strings.TrimSpace(body.UserID) == "" {
		return apiErrResponse(http.StatusBadRequest, "INVALID_USER_ID", "user_id is required")
	}
	count := p.collab.RevokeMember(strings.TrimSpace(body.RoomID), strings.TrimSpace(body.UserID))
	var status CollabRoomStatus
	if strings.TrimSpace(body.RoomID) != "" {
		status = p.collab.RoomStatus(strings.TrimSpace(body.RoomID))
	}
	return wireclient.JSONResponse(http.StatusOK, map[string]any{
		"revoked_sessions": count,
		"status":           status,
	})
}

func collabRoleFromPrincipal(pr extsdk.Principal) CollabRole {
	if canWriteSpace(pr) {
		return CollabRoleEditor
	}
	return CollabRoleViewer
}

// intersectCollabRole enforces strict downgrade-only intersection between the resolved Principal role
// and the host-verified X-FDBase-Collab-Role header: viewer can downgrade editor -> viewer,
// and an editor header can NEVER escalate a viewer Principal.
func intersectCollabRole(base CollabRole, hdrRole string) CollabRole {
	if base != CollabRoleEditor {
		return CollabRoleViewer
	}
	r := strings.ToLower(strings.TrimSpace(hdrRole))
	if r != "" && r != string(CollabRoleEditor) {
		return CollabRoleViewer
	}
	return CollabRoleEditor
}

func collabErrToHTTP(err error) wireclient.HTTPInvokeResult {
	switch {
	case errors.Is(err, ErrViewerWriteForbidden):
		return apiErrResponse(http.StatusForbidden, "VIEWER_WRITE_FORBIDDEN", err.Error())
	case errors.Is(err, ErrMemberRevoked):
		return apiErrResponse(http.StatusForbidden, "MEMBER_REVOKED", err.Error())
	case errors.Is(err, ErrFrameTooLarge):
		return apiErrResponse(http.StatusRequestEntityTooLarge, "FRAME_TOO_LARGE", err.Error())
	case errors.Is(err, ErrFrameEmpty), errors.Is(err, ErrFrameMalformed), errors.Is(err, ErrInvalidRoomID):
		return apiErrResponse(http.StatusBadRequest, "INVALID_FRAME", err.Error())
	case errors.Is(err, ErrRoomNotFound), errors.Is(err, ErrMemberNotFound):
		return apiErrResponse(http.StatusNotFound, "NOT_FOUND", err.Error())
	default:
		return apiErrResponse(http.StatusInternalServerError, "COLLAB_ERROR", err.Error())
	}
}

func encodeFramesBase64(frames [][]byte) []string {
	out := make([]string, 0, len(frames))
	for _, f := range frames {
		out = append(out, base64.StdEncoding.EncodeToString(f))
	}
	return out
}

type collabRelayFrameJSON struct {
	MessageType   string `json:"message_type"`
	PayloadBase64 string `json:"payload_base64"`
}

func encodeRelayFrames(frames [][]byte) []collabRelayFrameJSON {
	if len(frames) == 0 {
		return nil
	}
	out := make([]collabRelayFrameJSON, 0, len(frames))
	for _, f := range frames {
		out = append(out, collabRelayFrameJSON{
			MessageType:   "binary",
			PayloadBase64: base64.StdEncoding.EncodeToString(f),
		})
	}
	return out
}

func headerGetFold(hdrs map[string]string, key string) string {
	for k, v := range hdrs {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

// StandaloneHandler returns a standard net/http.Handler for optional local preview (-standalone-addr).
// It serves embedded UI assets, REST endpoints, and direct WebSocket realtime collaboration (/collab/ws).
// Without headers or downgrade query parameters it defaults to standalone/editor for local preview convenience,
// while honoring explicit downgrade parameters (?role=viewer, ?user_id=...) and X-FDBase-Collab-* headers.
func (p *Plugin) StandaloneHandler() http.Handler {
	return p.HTTPHandlerWithPrincipal(func(r *http.Request) (extsdk.Principal, error) {
		pr := extsdk.Principal{UserID: "standalone", Role: extsdk.RoleAdmin}
		q := r.URL.Query()
		if uid := strings.TrimSpace(q.Get("user_id")); uid != "" {
			pr.UserID = uid
		}
		if strings.EqualFold(strings.TrimSpace(q.Get("role")), string(CollabRoleViewer)) {
			pr.Role = extsdk.RoleViewer
		}
		return pr, nil
	})
}

// HTTPHandlerWithPrincipal returns a net/http.Handler with custom Principal resolution for WS & HTTP routes.
func (p *Plugin) HTTPHandlerWithPrincipal(resolve func(*http.Request) (extsdk.Principal, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pr, err := resolve(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}

		// Direct WebSocket transparent y-protocols relay endpoint for host L2 collab_channel & standalone preview.
		cleanWSPath := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/ext/routes/ext-doc"), "/")
		if r.Method == http.MethodGet && cleanWSPath == "/collab/ws" {
			q := r.URL.Query()
			role := intersectCollabRole(collabRoleFromPrincipal(pr), r.Header.Get("X-FDBase-Collab-Role"))

			hdrRoomID := strings.TrimSpace(r.Header.Get("X-FDBase-Collab-Room-ID"))
			queryRoomID := firstNonEmpty(q.Get("room"), q.Get("room_id"))
			if hdrRoomID != "" && queryRoomID != "" && queryRoomID != hdrRoomID {
				http.Error(w, "collab room mismatch", http.StatusForbidden)
				return
			}
			roomID := firstNonEmpty(hdrRoomID, queryRoomID, q.Get("doc_id"), "default")

			userID := firstNonEmpty(r.Header.Get("X-FDBase-Collab-User-ID"), pr.UserID, "anonymous")
			clientID := firstNonEmpty(q.Get("client_id"), r.Header.Get("X-FDBase-Collab-Ticket-ID"))
			displayName := firstNonEmpty(r.Header.Get("X-FDBase-Collab-Display-Name"), q.Get("display_name"), userID)

			p.collab.ServeWS(w, r, JoinParams{
				RoomID:      roomID,
				DocID:       strings.TrimSpace(q.Get("doc_id")),
				ClientID:    clientID,
				UserID:      userID,
				DisplayName: displayName,
				Role:        role,
			})
			return
		}

		var bodyBytes json.RawMessage
		if r.Body != nil {
			defer r.Body.Close()
			limited := io.LimitReader(r.Body, MaxDocPayloadBytes+1)
			raw, err := io.ReadAll(limited)
			if err != nil {
				http.Error(w, "failed reading body", http.StatusBadRequest)
				return
			}
			if len(raw) > MaxDocPayloadBytes {
				http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
				return
			}
			bodyBytes = raw
		}
		hdrs := make(map[string]string, len(r.Header))
		for k, vals := range r.Header {
			if len(vals) > 0 {
				hdrs[k] = vals[0]
			}
		}
		res, err := p.handleWireHTTP(r.Context(), wireclient.HTTPInvokeParams{
			Principal: pr,
			Method:    r.Method,
			Path:      r.URL.Path,
			Query:     r.URL.RawQuery,
			Headers:   hdrs,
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

// --- Transparent HTTP Transport Adapter ---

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
