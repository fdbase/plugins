package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

const (
	ToolCreateBoard  = "whiteboard.create_board"
	ToolFromMermaid  = "whiteboard.from_mermaid"
	ToolUpsertNodes  = "whiteboard.upsert_nodes"
	ToolExportSVG    = "whiteboard.export_svg"
	ToolRenderToneIR = "whiteboard.render_tone_ir"

	maxHTTPBodyBytes = 8 * 1024 * 1024 // 8 MiB

	uiHTMLCSP = "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data: blob:; object-src 'none'; base-uri 'none'"
)

func canWriteSpace(p extsdk.Principal) bool {
	if p.IsPublicChannelPrincipal() {
		return false
	}
	role := strings.ToLower(strings.TrimSpace(p.Role))
	if role == extsdk.RoleViewer {
		return false
	}
	if p.HasMinRole(extsdk.RoleMember) || role == "editor" {
		return true
	}
	return p.HasScope("space:write")
}

// Config configures the ext-whiteboard sidecar plugin.
type Config struct {
	Slug              string
	Version           string
	Transport         string
	Endpoint          string
	SocketPath        string
	Token             string
	HeartbeatInterval time.Duration
	MaxElements       int
	SVGPadding        float64
	Store             *BoardStore
	Now               func() time.Time
	Dialer            func(ctx context.Context) (wireclient.Transport, error)
}

// Plugin serves the 5 dual-mode whiteboard tools, HTTP API, and embedded Tone UI over ext/wire v2.
type Plugin struct {
	cfg      Config
	manifest *extsdk.ManifestV2
	client   *wireclient.Client
	store    *BoardStore
	now      func() time.Time
	seq      atomic.Uint64
}

// NewPlugin parses the embedded ManifestV2 and initializes the ext-whiteboard plugin.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifestJSON)
	if err != nil {
		return nil, fmt.Errorf("parse embedded whiteboard manifest: %w", err)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-whiteboard must declare empty egressDomains (offline plugin)")
	}

	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = m.Slug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = m.Version
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = string(m.Runtime.Transport)
		if cfg.Transport == "" {
			cfg.Transport = string(extsdk.TransportUnixSocket)
		}
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.MaxElements <= 0 {
		cfg.MaxElements = DefaultMaxElements
	}
	if cfg.SVGPadding <= 0 {
		cfg.SVGPadding = DefaultSVGPadding
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	mCopy := *m
	mCopy.Slug = cfg.Slug
	mCopy.Version = cfg.Version
	switch cfg.Transport {
	case string(extsdk.TransportUnixSocket):
		mCopy.Runtime.Transport = extsdk.TransportUnixSocket
		mCopy.Runtime.Endpoint = ""
	case string(extsdk.TransportStreamableHTTP):
		mCopy.Runtime.Transport = extsdk.TransportStreamableHTTP
		if cfg.Endpoint != "" {
			mCopy.Runtime.Endpoint = cfg.Endpoint
		}
	default:
		mCopy.Runtime.Transport = extsdk.TransportReverseWS
		if cfg.Endpoint != "" {
			mCopy.Runtime.Endpoint = cfg.Endpoint
		}
	}

	store := cfg.Store
	if store == nil {
		store = NewBoardStore(cfg.MaxElements, cfg.Now)
	}

	p := &Plugin{
		cfg:      cfg,
		manifest: &mCopy,
		store:    store,
		now:      cfg.Now,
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
		Capabilities: []string{
			"cap.whiteboard.canvas/v1",
			"http.assets",
			wireclient.MethodPluginHealth,
			wireclient.MethodRPCCancel,
			wireclient.MethodHTTPInvoke,
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
		},
		Reconnect: cfg.Dialer == nil,
		Dialer:    p.wrapDialer(cfg),
	})

	p.client.HandleHealth(p.handleHealth).
		HandleTools(WhiteboardToolSpecs(cfg.Slug), p.executeTool).
		HandleHTTP(p.handleWireHTTP)

	return p, nil
}

// Run starts the ext/wire v2 sidecar loop until ctx is canceled.
func (p *Plugin) Run(ctx context.Context) error {
	return p.client.Run(ctx)
}

// Close releases plugin resources.
func (p *Plugin) Close() error {
	if p.client != nil {
		return p.client.Close()
	}
	return nil
}

// Ready returns a channel closed once plugin.register succeeds.
func (p *Plugin) Ready() <-chan struct{} { return p.client.Ready() }

// ManifestV2 returns the validated embedded ManifestV2.
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 { return p.manifest }

// Dispatch exposes direct ext/wire v2 JSON-RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

func (p *Plugin) nextBoardID(prefix string) string {
	n := p.seq.Add(1)
	return fmt.Sprintf("%s_%d_%d", prefix, p.now().UTC().UnixMilli(), n)
}

func (p *Plugin) handleHealth(_ context.Context) extsdk.HealthStatus {
	return extsdk.HealthStatus{
		Healthy:   true,
		State:     "ready",
		Message:   "ext-whiteboard dual-mode canvas ready",
		CheckedAt: p.now().UTC(),
		Details: map[string]string{
			"slug":        p.cfg.Slug,
			"version":     p.cfg.Version,
			"board_count": fmt.Sprintf("%d", p.store.Count()),
			"offline":     "true",
		},
	}
}

// WhiteboardToolSpecs returns the 5 AI Agent Tools registered by ext-whiteboard.
func WhiteboardToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = DefaultPluginSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolCreateBoard,
			Title:          "创建双模白板",
			Description:    "创建并校验一份自由草图（.excalidraw）或空间知识画布（.fdbboard.json），支持初始图元、Frame 分组与 fdb:// 引用节点。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":         map[string]any{"type": "string", "description": "可选白板 ID，未填则自动生成。"},
					"title":      map[string]any{"type": "string", "description": "白板标题。"},
					"mode":       map[string]any{"type": "string", "enum": []string{ModeExcalidraw, ModeSpatial}, "default": ModeExcalidraw},
					"space":      map[string]any{"type": "string", "description": "所属 Space slug（如 eng、product）。"},
					"rel_path":   map[string]any{"type": "string", "description": "VFS 相对路径（如 boards/arch.fdbboard.json）。"},
					"excalidraw": map[string]any{"type": "object", "description": "可选初始 .excalidraw JSON 文档。"},
					"spatial":    map[string]any{"type": "object", "description": "可选初始 .fdbboard.json 空间画布文档。"},
				},
			},
		},
		{
			Name:           ToolFromMermaid,
			Title:          "Mermaid 转可编辑白板",
			Description:    "解析 Mermaid 流程图/架构图（支持 flowchart/graph TD|LR|RL|BT、节点形状、带标签连线与 subgraph 分组），自动分层布局为原生可拖拽的 .excalidraw 元素树，并附带矢量 SVG 预览。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"mermaid"},
				"properties": map[string]any{
					"mermaid":   map[string]any{"type": "string", "description": "Mermaid flowchart/graph 源码。"},
					"roughness": map[string]any{"type": "integer", "minimum": 0, "maximum": 2, "default": 1, "description": "0 为工整矢量风，1 为手绘风。"},
					"title":     map[string]any{"type": "string"},
					"board_id":  map[string]any{"type": "string", "description": "可选：同时保存到内存白板库的 ID。"},
					"save":      map[string]any{"type": "boolean", "default": false},
				},
			},
		},
		{
			Name:           ToolUpsertNodes,
			Title:          "增量写入空间画布节点",
			Description:    "向 .fdbboard.json 空间知识画布增量写入或更新 Frame 分组、定位节点（note/doc_ref/table_ref/slide_ref/entity，含 fdb:// URI 强校验）与连线，返回最新画布与规范 #frame:<id> 锚点清单。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"board_id": map[string]any{"type": "string", "description": "已存在的空间画布 ID（与 inline board 二选一）。"},
					"board":    map[string]any{"type": "object", "description": "内联 .fdbboard.json 文档（未传 board_id 时使用）。"},
					"frames":   map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"nodes":    map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"edges":    map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				},
			},
		},
		{
			Name:           ToolExportSVG,
			Title:          "导出安全矢量 SVG 快照",
			Description:    "将 .excalidraw 或 .fdbboard.json 渲染为防 XSS、零外链、使用系统 CJK 无衬线字体栈的矢量 SVG 快照。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"board_id":   map[string]any{"type": "string"},
					"board":      map[string]any{"type": "object", "description": "内联 .excalidraw 或 .fdbboard.json 对象。"},
					"title":      map[string]any{"type": "string"},
					"padding":    map[string]any{"type": "number"},
					"background": map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolRenderToneIR,
			Title:          "编译移动端 L1 Tone IR",
			Description:    "将白板指标摘要、Frame 分组锚点（#frame:<id>）与 fdb:// 引用节点编译为 FDBase 标准 L1 tone.blocks/v1，供移动端零 WebView 原生浏览与评论。",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"board_id": map[string]any{"type": "string"},
					"board":    map[string]any{"type": "object"},
					"title":    map[string]any{"type": "string"},
					"space":    map[string]any{"type": "string"},
					"rel_path": map[string]any{"type": "string"},
				},
			},
		},
	}
}

func (p *Plugin) executeTool(_ context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case ToolCreateBoard:
		if !canWriteSpace(inv.Principal) {
			return &extsdk.ToolResult{Content: "FORBIDDEN: space write permission required", IsError: true}, nil
		}
		return p.handleCreateBoard(inv.Arguments)
	case ToolFromMermaid:
		return p.handleFromMermaid(inv.Principal, inv.Arguments)
	case ToolUpsertNodes:
		if !canWriteSpace(inv.Principal) {
			return &extsdk.ToolResult{Content: "FORBIDDEN: space write permission required", IsError: true}, nil
		}
		return p.handleUpsertNodes(inv.Arguments)
	case ToolExportSVG:
		return p.handleExportSVG(inv.Arguments)
	case ToolRenderToneIR:
		return p.handleRenderToneIR(inv.Arguments)
	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeMethodNotFound, Message: fmt.Sprintf("unknown whiteboard tool %q", inv.ToolName)}
	}
}

type createBoardReq struct {
	ID         string         `json:"id"`
	Title      string         `json:"title"`
	Mode       string         `json:"mode"`
	Space      string         `json:"space"`
	RelPath    string         `json:"rel_path"`
	Excalidraw *ExcalidrawDoc `json:"excalidraw,omitempty"`
	Spatial    *SpatialBoard  `json:"spatial,omitempty"`
}

func (p *Plugin) handleCreateBoard(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in createBoardReq
	if err := decodeJSON(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
	}
	mode := strings.TrimSpace(in.Mode)
	if mode == "" {
		if in.Spatial != nil {
			mode = ModeSpatial
		} else {
			mode = ModeExcalidraw
		}
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		if mode == ModeSpatial {
			id = p.nextBoardID("canvas")
		} else {
			id = p.nextBoardID("sketch")
		}
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		if mode == ModeSpatial {
			title = "Untitled Spatial Canvas"
		} else {
			title = "Untitled Whiteboard"
		}
	}
	space := strings.TrimSpace(in.Space)
	if space == "" {
		space = "workspace"
	}
	relPath := strings.TrimSpace(in.RelPath)
	if relPath == "" {
		if mode == ModeSpatial {
			relPath = fmt.Sprintf("boards/%s.fdbboard.json", id)
		} else {
			relPath = fmt.Sprintf("boards/%s.excalidraw", id)
		}
	}

	rec, err := p.store.Save(&BoardRecord{
		ID:         id,
		Title:      title,
		Mode:       mode,
		Space:      space,
		RelPath:    relPath,
		Excalidraw: in.Excalidraw,
		Spatial:    in.Spatial,
	})
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}

	var anchors map[string]string
	if rec.Mode == ModeSpatial {
		anchors = SpatialFrameAnchors(rec.Space, rec.RelPath, rec.Spatial.Frames)
	} else {
		anchors = ExcalidrawFrameAnchors(rec.Space, rec.RelPath, rec.Excalidraw)
	}
	payload := map[string]any{
		"board":         rec,
		"frame_anchors": anchors,
		"references":    ExtractFDBReferences(rec.Excalidraw, rec.Spatial),
	}
	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("已创建白板 %q（ID=%s，模式=%s，路径=%s）。", rec.Title, rec.ID, rec.Mode, rec.RelPath)
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

type fromMermaidReq struct {
	Mermaid   string `json:"mermaid"`
	Roughness *int   `json:"roughness,omitempty"`
	Title     string `json:"title,omitempty"`
	BoardID   string `json:"board_id,omitempty"`
	Space     string `json:"space,omitempty"`
	RelPath   string `json:"rel_path,omitempty"`
	Save      bool   `json:"save,omitempty"`
}

func (p *Plugin) handleFromMermaid(principal extsdk.Principal, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in fromMermaidReq
	if err := decodeJSON(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
	}
	wantSave := in.Save || strings.TrimSpace(in.BoardID) != ""
	if wantSave && !canWriteSpace(principal) {
		return &extsdk.ToolResult{Content: "FORBIDDEN: space write permission required to save board", IsError: true}, nil
	}
	roughness := 1
	if in.Roughness != nil {
		roughness = *in.Roughness
	}
	doc, stats, err := MermaidToExcalidraw(in.Mermaid, MermaidOptions{Roughness: roughness})
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}

	svg, svgMetrics, err := ExportExcalidrawSVG(doc, SVGExportOptions{
		Padding: p.cfg.SVGPadding,
		Title:   in.Title,
	})
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}

	resp := map[string]any{
		"excalidraw":  doc,
		"stats":       stats,
		"svg":         svg,
		"svg_metrics": svgMetrics,
	}

	if wantSave {
		id := strings.TrimSpace(in.BoardID)
		if id == "" {
			id = p.nextBoardID("mermaid")
		}
		title := strings.TrimSpace(in.Title)
		if title == "" {
			title = "Mermaid 架构草图"
		}
		space := strings.TrimSpace(in.Space)
		if space == "" {
			space = "workspace"
		}
		relPath := strings.TrimSpace(in.RelPath)
		if relPath == "" {
			relPath = fmt.Sprintf("boards/%s.excalidraw", id)
		}
		saved, saveErr := p.store.Save(&BoardRecord{
			ID:         id,
			Title:      title,
			Mode:       ModeExcalidraw,
			Space:      space,
			RelPath:    relPath,
			Excalidraw: doc,
		})
		if saveErr != nil {
			return &extsdk.ToolResult{Content: saveErr.Error(), IsError: true}, nil
		}
		resp["board"] = saved
		resp["frame_anchors"] = ExcalidrawFrameAnchors(saved.Space, saved.RelPath, saved.Excalidraw)
	}

	data, _ := json.Marshal(resp)
	summary := fmt.Sprintf("已将 Mermaid（%s）转换为 %d 个可编辑 .excalidraw 图元（%d 节点、%d 连线、%d 分组）。",
		stats.Direction, stats.ElementCount, stats.NodeCount, stats.EdgeCount, stats.SubgraphCount)
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

type upsertNodesReq struct {
	BoardID string         `json:"board_id,omitempty"`
	Board   *SpatialBoard  `json:"board,omitempty"`
	Frames  []SpatialFrame `json:"frames,omitempty"`
	Nodes   []SpatialNode  `json:"nodes,omitempty"`
	Edges   []SpatialEdge  `json:"edges,omitempty"`
}

func (p *Plugin) handleUpsertNodes(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in upsertNodesReq
	if err := decodeJSON(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
	}

	var (
		base    *SpatialBoard
		recMeta *BoardRecord
	)
	if id := strings.TrimSpace(in.BoardID); id != "" {
		rec, ok := p.store.Get(id)
		if !ok {
			return &extsdk.ToolResult{Content: fmt.Sprintf("board %q not found", id), IsError: true}, nil
		}
		if rec.Mode != ModeSpatial || rec.Spatial == nil {
			return &extsdk.ToolResult{Content: fmt.Sprintf("board %q is mode %q, expected %q", id, rec.Mode, ModeSpatial), IsError: true}, nil
		}
		base = rec.Spatial
		recMeta = rec
	} else if in.Board != nil {
		base = in.Board
		NormalizeSpatialBoard(base)
	} else {
		return &extsdk.ToolResult{Content: "either board_id or inline spatial board is required", IsError: true}, nil
	}

	updated, err := UpsertSpatial(base, in.Frames, in.Nodes, in.Edges, p.cfg.MaxElements)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}

	space := updated.Space
	relPath := updated.RelPath
	if recMeta != nil {
		recMeta.Spatial = updated
		saved, saveErr := p.store.Save(recMeta)
		if saveErr != nil {
			return &extsdk.ToolResult{Content: saveErr.Error(), IsError: true}, nil
		}
		updated = saved.Spatial
		space = saved.Space
		relPath = saved.RelPath
	}

	anchors := SpatialFrameAnchors(space, relPath, updated.Frames)
	refs := ExtractFDBReferences(nil, updated)
	payload := map[string]any{
		"board":         updated,
		"frame_anchors": anchors,
		"references":    refs,
	}
	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("空间画布更新完成：共 %d 个 Frame、%d 个节点、%d 条连线、%d 处 fdb:// 引用。",
		len(updated.Frames), len(updated.Nodes), len(updated.Edges), len(refs))
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

type exportSVGReq struct {
	BoardID    string          `json:"board_id,omitempty"`
	Board      json.RawMessage `json:"board,omitempty"`
	Title      string          `json:"title,omitempty"`
	Padding    float64         `json:"padding,omitempty"`
	Background string          `json:"background,omitempty"`
}

func (p *Plugin) handleExportSVG(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in exportSVGReq
	if err := decodeJSON(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
	}
	mode, ex, sp, meta, err := p.resolveBoardPayload(in.BoardID, in.Board, in.Title, "", "")
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}

	opts := SVGExportOptions{
		Padding:    in.Padding,
		Title:      meta.Title,
		Background: in.Background,
	}
	if opts.Padding <= 0 {
		opts.Padding = p.cfg.SVGPadding
	}

	var (
		svg     string
		metrics SVGMetrics
	)
	if mode == ModeExcalidraw {
		svg, metrics, err = ExportExcalidrawSVG(ex, opts)
	} else {
		svg, metrics, err = ExportSpatialBoardSVG(sp, opts)
	}
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}

	payload := map[string]any{
		"mode":          mode,
		"svg":           svg,
		"width":         metrics.Width,
		"height":        metrics.Height,
		"element_count": metrics.ElementCount,
		"byte_length":   len(svg),
	}
	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("已导出 %s 安全矢量 SVG 快照（%d×%d，%d 个元素，%d 字节）。",
		mode, metrics.Width, metrics.Height, metrics.ElementCount, len(svg))
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

type renderToneIRReq struct {
	BoardID string          `json:"board_id,omitempty"`
	Board   json.RawMessage `json:"board,omitempty"`
	Title   string          `json:"title,omitempty"`
	Space   string          `json:"space,omitempty"`
	RelPath string          `json:"rel_path,omitempty"`
}

func (p *Plugin) handleRenderToneIR(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in renderToneIRReq
	if err := decodeJSON(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
	}
	mode, ex, sp, meta, err := p.resolveBoardPayload(in.BoardID, in.Board, in.Title, in.Space, in.RelPath)
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}

	var bundle *ToneIRBundle
	if mode == ModeExcalidraw {
		bundle, err = CompileExcalidrawToneIR(ex, meta)
	} else {
		bundle, err = CompileSpatialBoardToneIR(sp, meta)
	}
	if err != nil {
		return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	data, _ := json.Marshal(bundle)
	return &extsdk.ToolResult{Content: bundle.Summary, Data: data}, nil
}

func (p *Plugin) resolveBoardPayload(boardID string, rawBoard json.RawMessage, title, space, relPath string) (string, *ExcalidrawDoc, *SpatialBoard, ToneIRMeta, error) {
	meta := ToneIRMeta{
		BoardID: strings.TrimSpace(boardID),
		Title:   strings.TrimSpace(title),
		Space:   strings.TrimSpace(space),
		RelPath: strings.TrimSpace(relPath),
	}
	if len(bytes.TrimSpace(rawBoard)) > 0 && string(bytes.TrimSpace(rawBoard)) != "null" {
		mode, ex, sp, err := DetectAndParseBoard(rawBoard, p.cfg.MaxElements)
		if err != nil {
			return "", nil, nil, meta, err
		}
		if sp != nil {
			if meta.Title == "" {
				meta.Title = sp.Title
			}
			if meta.Space == "" {
				meta.Space = sp.Space
			}
			if meta.RelPath == "" {
				meta.RelPath = sp.RelPath
			}
		}
		return mode, ex, sp, meta, nil
	}
	id := meta.BoardID
	if id == "" {
		// Default to demo-canvas if neither board_id nor inline payload supplied on GET mobile-view.
		return "", nil, nil, meta, errors.New("either board_id or inline board payload is required")
	}
	rec, ok := p.store.Get(id)
	if !ok {
		return "", nil, nil, meta, fmt.Errorf("board %q not found", id)
	}
	if meta.Title == "" {
		meta.Title = rec.Title
	}
	if meta.Space == "" {
		meta.Space = rec.Space
	}
	if meta.RelPath == "" {
		meta.RelPath = rec.RelPath
	}
	return rec.Mode, rec.Excalidraw, rec.Spatial, meta, nil
}

func (p *Plugin) handleWireHTTP(_ context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}

	// 1. Static embedded Tone UI SPA served at /apps/ext-whiteboard/*
	if rawPath == "/apps/ext-whiteboard" || strings.HasPrefix(rawPath, "/apps/ext-whiteboard/") {
		if method != http.MethodGet && method != http.MethodHead {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		data, ct, ok := ReadEmbeddedUIAsset(rawPath)
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "asset not found"}), nil
		}
		cc := "public, max-age=300"
		hdrs := map[string]string{
			"X-Content-Type-Options": "nosniff",
			"Referrer-Policy":        "no-referrer",
		}
		if strings.HasPrefix(ct, "text/html") {
			cc = "no-cache"
			hdrs["Content-Security-Policy"] = uiHTMLCSP
		}
		hdrs["Cache-Control"] = cc
		if strings.HasPrefix(ct, "text/") || ct == "image/svg+xml" || ct == "application/json" {
			return transparentTextResponse(http.StatusOK, ct, string(data), hdrs), nil
		}
		return transparentBytesResponse(http.StatusOK, ct, data, hdrs), nil
	}

	// 2. Normalize REST API path (accept both host-stripped and full /api/v1/ext/routes/ext-whiteboard/*).
	cleanPath := strings.TrimPrefix(rawPath, "/api/v1/ext/routes/ext-whiteboard")
	if cleanPath == "" {
		cleanPath = "/"
	}
	if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}
	if cleanPath != "/" {
		cleanPath = strings.TrimSuffix(cleanPath, "/")
	}

	switch {
	case cleanPath == "/healthz" && method == http.MethodGet:
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":     true,
			"state":       "ready",
			"plugin":      p.cfg.Slug,
			"version":     p.cfg.Version,
			"board_count": p.store.Count(),
			"offline":     true,
			"checked_at":  p.now().UTC(),
		}), nil

	case cleanPath == "/boards" && method == http.MethodGet:
		list := p.store.List()
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"count":  len(list),
			"boards": list,
		}), nil

	case cleanPath == "/boards" && method == http.MethodPost:
		if !canWriteSpace(req.Principal) {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": "FORBIDDEN", "message": "space write permission required"}), nil
		}
		return p.httpRunTool(p.handleCreateBoard, req.Body), nil

	case strings.HasPrefix(cleanPath, "/boards/") && strings.HasSuffix(cleanPath, "/svg") && method == http.MethodGet:
		id := strings.TrimSuffix(strings.TrimPrefix(cleanPath, "/boards/"), "/svg")
		if strings.Contains(id, "/") || !isValidSafeID(id) {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "board not found"}), nil
		}
		rec, ok := p.store.Get(id)
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "board not found"}), nil
		}
		var (
			svg string
			err error
		)
		if rec.Mode == ModeExcalidraw {
			svg, _, err = ExportExcalidrawSVG(rec.Excalidraw, SVGExportOptions{Padding: p.cfg.SVGPadding, Title: rec.Title})
		} else {
			svg, _, err = ExportSpatialBoardSVG(rec.Spatial, SVGExportOptions{Padding: p.cfg.SVGPadding, Title: rec.Title})
		}
		if err != nil {
			return wireclient.JSONResponse(http.StatusUnprocessableEntity, map[string]string{"error": err.Error()}), nil
		}
		return transparentTextResponse(http.StatusOK, "image/svg+xml; charset=utf-8", svg, map[string]string{
			"Cache-Control":          "no-cache",
			"X-Content-Type-Options": "nosniff",
		}), nil

	case strings.HasPrefix(cleanPath, "/boards/") && method == http.MethodGet:
		id := strings.TrimPrefix(cleanPath, "/boards/")
		if strings.Contains(id, "/") || !isValidSafeID(id) {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "board not found"}), nil
		}
		rec, ok := p.store.Get(id)
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "board not found"}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, rec), nil

	case strings.HasPrefix(cleanPath, "/boards/") && (method == http.MethodPut || method == http.MethodPatch):
		if !canWriteSpace(req.Principal) {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": "FORBIDDEN", "message": "space write permission required"}), nil
		}
		id := strings.TrimPrefix(cleanPath, "/boards/")
		if strings.Contains(id, "/") || !isValidSafeID(id) {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "board not found"}), nil
		}
		var body BoardRecord
		if err := decodeJSON(req.Body, &body); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()}), nil
		}
		body.ID = id
		if body.Mode == "" {
			if body.Spatial != nil {
				body.Mode = ModeSpatial
			} else {
				body.Mode = ModeExcalidraw
			}
		}
		saved, err := p.store.Save(&body)
		if err != nil {
			return wireclient.JSONResponse(http.StatusUnprocessableEntity, map[string]string{"error": err.Error()}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, saved), nil

	case cleanPath == "/from-mermaid" && method == http.MethodPost:
		var probe struct {
			Save    bool   `json:"save"`
			BoardID string `json:"board_id"`
		}
		_ = decodeJSON(req.Body, &probe)
		if (probe.Save || strings.TrimSpace(probe.BoardID) != "") && !canWriteSpace(req.Principal) {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": "FORBIDDEN", "message": "space write permission required"}), nil
		}
		return p.httpRunTool(func(raw json.RawMessage) (*extsdk.ToolResult, error) {
			return p.handleFromMermaid(req.Principal, raw)
		}, req.Body), nil

	case cleanPath == "/upsert-nodes" && method == http.MethodPost:
		if !canWriteSpace(req.Principal) {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": "FORBIDDEN", "message": "space write permission required"}), nil
		}
		return p.httpRunTool(p.handleUpsertNodes, req.Body), nil

	case cleanPath == "/export-svg" && method == http.MethodPost:
		return p.httpRunTool(p.handleExportSVG, req.Body), nil

	case cleanPath == "/mobile-view" && method == http.MethodGet:
		boardID := "demo-canvas"
		if q, err := url.ParseQuery(req.Query); err == nil {
			if v := strings.TrimSpace(q.Get("board_id")); v != "" {
				boardID = v
			}
		}
		args, _ := json.Marshal(renderToneIRReq{BoardID: boardID})
		return p.httpRunTool(p.handleRenderToneIR, args), nil

	case cleanPath == "/mobile-view" && method == http.MethodPost:
		return p.httpRunTool(p.handleRenderToneIR, req.Body), nil

	default:
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
	}
}

func (p *Plugin) httpRunTool(fn func(json.RawMessage) (*extsdk.ToolResult, error), body json.RawMessage) wireclient.HTTPInvokeResult {
	res, rpcErr := fn(body)
	if rpcErr != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": rpcErr.Error()})
	}
	if res.IsError {
		return wireclient.JSONResponse(http.StatusUnprocessableEntity, map[string]string{"error": res.Content})
	}
	return wireclient.HTTPInvokeResult{
		StatusCode: http.StatusOK,
		Headers:    map[string]string{"Content-Type": "application/json"},
		Body:       res.Data,
	}
}

// StandaloneHandler returns a standard net/http Handler for local `-standalone-addr` preview.
func (p *Plugin) StandaloneHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" && r.Method == http.MethodGet {
			http.Redirect(w, r, "/apps/ext-whiteboard/", http.StatusTemporaryRedirect)
			return
		}
		var bodyRaw json.RawMessage
		if r.Body != nil {
			limited := io.LimitReader(r.Body, maxHTTPBodyBytes+1)
			raw, err := io.ReadAll(limited)
			if err != nil {
				http.Error(w, "read request body failed", http.StatusBadRequest)
				return
			}
			if len(raw) > maxHTTPBodyBytes {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			bodyRaw = raw
		}

		res, err := p.handleWireHTTP(r.Context(), wireclient.HTTPInvokeParams{
			Principal: extsdk.Principal{
				UserID: "standalone-preview",
				Role:   "admin",
				Scopes: []string{"space:read", "space:write"},
			},
			Method: r.Method,
			Path:   r.URL.Path,
			Query:  r.URL.RawQuery,
			Body:   bodyRaw,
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
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(res.StatusCode)

		switch mode {
		case "text":
			var txt string
			if json.Unmarshal(res.Body, &txt) == nil {
				_, _ = io.WriteString(w, txt)
				return
			}
		case "base64":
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

func decodeJSON(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if err := json.Unmarshal(trimmed, dst); err != nil {
		return fmt.Errorf("invalid JSON payload: %w", err)
	}
	return nil
}
