package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultOfficeToolsSlug = "ext-office-tools"

	ToolInspectTemplate  = "office.inspect_template"
	ToolFillDocxTemplate = "office.fill_docx_template"
	ToolRenderXLSXReport = "office.render_xlsx_report"
	ToolBuildPPTX        = "office.build_pptx"

	mimeDocx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	mimeXlsx = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	mimePptx = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
)

// Config configures the ext-office-tools sidecar plugin.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	HeartbeatInterval time.Duration
	ZipLimits         ZipLimits
	HTTPClient        *http.Client
}

// Plugin serves the 4 offline AI Agent Office tools over FDBase ext/wire v2.
type Plugin struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client
	limits     ZipLimits
}

// NewPlugin builds a configured ext-office-tools sidecar plugin.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded office-tools manifest: %w", err)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-office-tools must declare empty egressDomains (offline plugin)")
	}

	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = m.Slug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = m.Version
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = string(extsdk.TransportReverseWS)
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}

	hc := cfg.HTTPClient
	if hc == nil {
		hc = newVFSHTTPClient()
	}

	mCopy := *m
	mCopy.Slug = cfg.Slug
	mCopy.Version = cfg.Version
	if cfg.Endpoint != "" {
		mCopy.Runtime.Endpoint = cfg.Endpoint
	}
	switch cfg.Transport {
	case string(extsdk.TransportUnixSocket):
		mCopy.Runtime.Transport = extsdk.TransportUnixSocket
	case string(extsdk.TransportStreamableHTTP):
		mCopy.Runtime.Transport = extsdk.TransportStreamableHTTP
	default:
		mCopy.Runtime.Transport = extsdk.TransportReverseWS
	}

	p := &Plugin{
		cfg:        cfg,
		manifest:   &mCopy,
		httpClient: hc,
		limits:     cfg.ZipLimits.normalized(),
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
			"cap.office.tools/v1",
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodPluginHealth,
		},
	})

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   "ext-office-tools offline OOXML engine ready",
			CheckedAt: time.Now().UTC(),
		}
	}).HandleTools(OfficeToolSpecs(cfg.Slug), p.executeTool)

	return p, nil
}

// OfficeToolSpecs returns the 4 standardized AI Agent ToolSpecs registered by ext-office-tools.
func OfficeToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = defaultOfficeToolsSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolInspectTemplate,
			Title:          "Inspect Office Template",
			Description:    "Parse .docx, .xlsx, or .pptx templates and extract deduplicated {{var}} placeholders and {{#rows}}...{{/rows}} repeating blocks (coalescing split Word/PPT XML runs).",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename":       map[string]any{"type": "string", "description": "Optional filename hint (e.g. quotation.docx)."},
					"content_base64": map[string]any{"type": "string", "description": "Base64-encoded OOXML template bytes."},
					"vfs_stream_url": map[string]any{"type": "string", "description": "FDBase scoped VFS stream GET URL to read the template without Base64."},
					"plugin_token":   map[string]any{"type": "string", "description": "Optional X-FDBase-Plugin-Token override for VFS stream requests."},
				},
			},
		},
		{
			Name:           ToolFillDocxTemplate,
			Title:          "Fill Word (.docx) Template",
			Description:    "Fill a .docx template across body, headers, footers, and repeating table rows ({{#rows}}...{{/rows}}) while coalescing split runs and preserving Word styles.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename":        map[string]any{"type": "string", "description": "Source template filename."},
					"output_filename": map[string]any{"type": "string", "description": "Desired output .docx filename."},
					"content_base64":  map[string]any{"type": "string", "description": "Base64-encoded source .docx template."},
					"vfs_stream_url":  map[string]any{"type": "string", "description": "FDBase scoped VFS stream GET URL for the source template."},
					"vfs_output_url":  map[string]any{"type": "string", "description": "FDBase scoped VFS stream PUT URL to upload the filled .docx."},
					"expected_sha256": map[string]any{"type": "string", "description": "Optional optimistic-lock SHA-256 sent as X-Expected-SHA256 on PUT."},
					"plugin_token":    map[string]any{"type": "string", "description": "Optional X-FDBase-Plugin-Token override."},
					"include_base64":  map[string]any{"type": "boolean", "description": "Return content_base64 even when uploaded to vfs_output_url."},
					"values":          map[string]any{"type": "object", "description": "Map of scalar placeholder keys to replacement values."},
					"tables":          map[string]any{"type": "object", "description": "Map of loop block names to arrays of row key/value objects."},
				},
			},
		},
		{
			Name:           ToolRenderXLSXReport,
			Title:          "Render Excel (.xlsx) Report",
			Description:    "Generate a valid multi-sheet OOXML .xlsx workbook with bold headers, frozen header rows, numbers, booleans, text, and native Excel formulas (=...).",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"sheets"},
				"properties": map[string]any{
					"filename":        map[string]any{"type": "string", "description": "Output .xlsx filename (default: report.xlsx)."},
					"title":           map[string]any{"type": "string", "description": "Workbook document title metadata."},
					"creator":         map[string]any{"type": "string", "description": "Workbook creator metadata."},
					"vfs_output_url":  map[string]any{"type": "string", "description": "FDBase scoped VFS stream PUT URL to upload the generated .xlsx."},
					"expected_sha256": map[string]any{"type": "string", "description": "Optional optimistic-lock SHA-256 sent as X-Expected-SHA256 on PUT."},
					"plugin_token":    map[string]any{"type": "string", "description": "Optional X-FDBase-Plugin-Token override."},
					"include_base64":  map[string]any{"type": "boolean", "description": "Return content_base64 even when uploaded to vfs_output_url."},
					"sheets": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"name":          map[string]any{"type": "string"},
								"headers":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
								"rows":          map[string]any{"type": "array", "items": map[string]any{"type": "array"}},
								"freeze_header": map[string]any{"type": "boolean"},
								"auto_filter":   map[string]any{"type": "boolean"},
							},
						},
					},
				},
			},
		},
		{
			Name:           ToolBuildPPTX,
			Title:          "Build PowerPoint (.pptx) Deck",
			Description:    "Generate a valid 16:9 OOXML .pptx slide deck with a cover slide, bulleted content slides, and speaker notes.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename":        map[string]any{"type": "string", "description": "Output .pptx filename (default: presentation.pptx)."},
					"title":           map[string]any{"type": "string", "description": "Cover slide title."},
					"subtitle":        map[string]any{"type": "string", "description": "Cover slide subtitle."},
					"author":          map[string]any{"type": "string", "description": "Author metadata / cover attribution."},
					"cover_notes":     map[string]any{"type": "string", "description": "Optional speaker notes for the cover slide."},
					"accent_color":    map[string]any{"type": "string", "description": "Optional 6-digit hex accent color (default #1D4ED8)."},
					"vfs_output_url":  map[string]any{"type": "string", "description": "FDBase scoped VFS stream PUT URL to upload the generated .pptx."},
					"expected_sha256": map[string]any{"type": "string", "description": "Optional optimistic-lock SHA-256 sent as X-Expected-SHA256 on PUT."},
					"plugin_token":    map[string]any{"type": "string", "description": "Optional X-FDBase-Plugin-Token override."},
					"include_base64":  map[string]any{"type": "boolean", "description": "Return content_base64 even when uploaded to vfs_output_url."},
					"slides": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"title":   map[string]any{"type": "string"},
								"bullets": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
								"body":    map[string]any{"type": "string"},
								"notes":   map[string]any{"type": "string"},
							},
						},
					},
				},
			},
		},
	}
}

// Run starts the ext/wire v2 sidecar session and cleans up idle HTTP connections on exit.
func (p *Plugin) Run(ctx context.Context) error {
	defer p.Close()
	err := p.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close releases idle HTTP connections.
func (p *Plugin) Close() {
	if p.httpClient != nil {
		p.httpClient.CloseIdleConnections()
	}
}

// Ready returns a channel closed once plugin.register succeeds.
func (p *Plugin) Ready() <-chan struct{} { return p.client.Ready() }

// ManifestV2 returns the validated ManifestV2 for this plugin.
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 { return p.manifest }

// Dispatch exposes direct wire v2 RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

type inspectTemplateInput struct {
	Filename      string `json:"filename,omitempty"`
	ContentBase64 string `json:"content_base64,omitempty"`
	VFSStreamURL  string `json:"vfs_stream_url,omitempty"`
	PluginToken   string `json:"plugin_token,omitempty"`
}

type fillDocxInput struct {
	Filename           string                      `json:"filename,omitempty"`
	OutputFilename     string                      `json:"output_filename,omitempty"`
	ContentBase64      string                      `json:"content_base64,omitempty"`
	VFSStreamURL       string                      `json:"vfs_stream_url,omitempty"`
	VFSOutputURL       string                      `json:"vfs_output_url,omitempty"`
	OutputVFSStreamURL string                      `json:"output_vfs_stream_url,omitempty"`
	ExpectedSHA256     string                      `json:"expected_sha256,omitempty"`
	PluginToken        string                      `json:"plugin_token,omitempty"`
	IncludeBase64      bool                        `json:"include_base64,omitempty"`
	Values             map[string]any              `json:"values,omitempty"`
	Tables             map[string][]map[string]any `json:"tables,omitempty"`
}

type renderXLSXInput struct {
	Filename           string          `json:"filename,omitempty"`
	Title              string          `json:"title,omitempty"`
	Creator            string          `json:"creator,omitempty"`
	Sheets             []XLSXSheetSpec `json:"sheets"`
	VFSOutputURL       string          `json:"vfs_output_url,omitempty"`
	OutputVFSStreamURL string          `json:"output_vfs_stream_url,omitempty"`
	ExpectedSHA256     string          `json:"expected_sha256,omitempty"`
	PluginToken        string          `json:"plugin_token,omitempty"`
	IncludeBase64      bool            `json:"include_base64,omitempty"`
}

type buildPPTXInput struct {
	Filename           string          `json:"filename,omitempty"`
	Title              string          `json:"title"`
	Subtitle           string          `json:"subtitle,omitempty"`
	Author             string          `json:"author,omitempty"`
	CoverNotes         string          `json:"cover_notes,omitempty"`
	AccentColor        string          `json:"accent_color,omitempty"`
	Slides             []PPTXSlideSpec `json:"slides,omitempty"`
	VFSOutputURL       string          `json:"vfs_output_url,omitempty"`
	OutputVFSStreamURL string          `json:"output_vfs_stream_url,omitempty"`
	ExpectedSHA256     string          `json:"expected_sha256,omitempty"`
	PluginToken        string          `json:"plugin_token,omitempty"`
	IncludeBase64      bool            `json:"include_base64,omitempty"`
}

func (p *Plugin) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case ToolInspectTemplate:
		return p.handleInspectTemplate(ctx, inv.Arguments)
	case ToolFillDocxTemplate:
		return p.handleFillDocxTemplate(ctx, inv.Arguments)
	case ToolRenderXLSXReport:
		return p.handleRenderXLSXReport(ctx, inv.Arguments)
	case ToolBuildPPTX:
		return p.handleBuildPPTX(ctx, inv.Arguments)
	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown office tool %q", inv.ToolName),
		}
	}
}

func (p *Plugin) handleInspectTemplate(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in inspectTemplateInput
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
	}
	token := p.resolveToken(in.PluginToken)
	raw, err := p.loadInputBytes(ctx, in.ContentBase64, in.VFSStreamURL, token)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}
	res, err := InspectOfficeTemplate(raw, in.Filename, p.limits)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}
	data, _ := json.Marshal(res)
	summary := fmt.Sprintf("Inspected %s template: %d scalar variable(s), %d repeating loop(s).", res.Format, len(res.Variables), len(res.Loops))
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleFillDocxTemplate(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in fillDocxInput
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
	}
	token := p.resolveToken(in.PluginToken)
	raw, err := p.loadInputBytes(ctx, in.ContentBase64, in.VFSStreamURL, token)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}

	req := normalizeDocxFillRequest(in.Values, in.Tables)
	outBytes, stats, err := FillDocxTemplate(raw, req, p.limits)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}

	outName := strings.TrimSpace(in.OutputFilename)
	if outName == "" {
		outName = strings.TrimSpace(in.Filename)
	}
	if outName == "" {
		outName = "filled-document.docx"
	}
	if !strings.HasSuffix(strings.ToLower(outName), ".docx") {
		outName += ".docx"
	}

	outputURL := firstNonEmpty(in.VFSOutputURL, in.OutputVFSStreamURL)
	payload, err := p.deliverOutput(ctx, outBytes, outName, mimeDocx, outputURL, in.ExpectedSHA256, token, in.IncludeBase64, map[string]any{
		"parts_modified":  stats.PartsModified,
		"replaced_count":  stats.ReplacedCount,
		"tables_expanded": stats.TablesExpanded,
	})
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}
	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("Filled %s (%d bytes, %d replacement(s)).", outName, len(outBytes), stats.ReplacedCount)
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleRenderXLSXReport(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in renderXLSXInput
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
	}
	token := p.resolveToken(in.PluginToken)
	outBytes, stats, err := RenderXLSXReport(XLSXReportRequest{
		Title:   in.Title,
		Creator: in.Creator,
		Sheets:  in.Sheets,
	})
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}

	outName := strings.TrimSpace(in.Filename)
	if outName == "" {
		outName = "report.xlsx"
	}
	if !strings.HasSuffix(strings.ToLower(outName), ".xlsx") {
		outName += ".xlsx"
	}

	outputURL := firstNonEmpty(in.VFSOutputURL, in.OutputVFSStreamURL)
	payload, err := p.deliverOutput(ctx, outBytes, outName, mimeXlsx, outputURL, in.ExpectedSHA256, token, in.IncludeBase64, map[string]any{
		"sheet_count": stats.SheetCount,
		"sheet_names": stats.SheetNames,
		"total_rows":  stats.TotalRows,
	})
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}
	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("Rendered %s (%d sheet(s), %d data row(s), %d bytes).", outName, stats.SheetCount, stats.TotalRows, len(outBytes))
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleBuildPPTX(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in buildPPTXInput
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
	}
	token := p.resolveToken(in.PluginToken)
	outBytes, stats, err := BuildPPTX(PPTXBuildRequest{
		Title:       in.Title,
		Subtitle:    in.Subtitle,
		Author:      in.Author,
		CoverNotes:  in.CoverNotes,
		AccentColor: in.AccentColor,
		Slides:      in.Slides,
	})
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}

	outName := strings.TrimSpace(in.Filename)
	if outName == "" {
		outName = "presentation.pptx"
	}
	if !strings.HasSuffix(strings.ToLower(outName), ".pptx") {
		outName += ".pptx"
	}

	outputURL := firstNonEmpty(in.VFSOutputURL, in.OutputVFSStreamURL)
	payload, err := p.deliverOutput(ctx, outBytes, outName, mimePptx, outputURL, in.ExpectedSHA256, token, in.IncludeBase64, map[string]any{
		"slide_count": stats.SlideCount,
		"notes_count": stats.NotesCount,
	})
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}
	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("Built %s (%d slide(s), %d speaker note(s), %d bytes).", outName, stats.SlideCount, stats.NotesCount, len(outBytes))
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) resolveToken(override string) string {
	if t := strings.TrimSpace(override); t != "" {
		return t
	}
	return p.cfg.Token
}

func (p *Plugin) loadInputBytes(ctx context.Context, contentBase64, vfsStreamURL, token string) ([]byte, error) {
	if strings.TrimSpace(vfsStreamURL) != "" {
		return fetchVFSStream(ctx, p.httpClient, vfsStreamURL, token, p.limits.MaxArchiveBytes)
	}
	b64 := strings.TrimSpace(contentBase64)
	if b64 == "" {
		return nil, errors.New("either content_base64 or vfs_stream_url is required")
	}
	// Strip optional data URI prefix if caller passed one.
	if idx := strings.Index(b64, ";base64,"); idx >= 0 {
		b64 = b64[idx+len(";base64,"):]
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("invalid content_base64: %w", err)
	}
	if int64(len(raw)) > p.limits.MaxArchiveBytes {
		return nil, fmt.Errorf("%w: decoded archive size %d exceeds max %d bytes", ErrZipBomb, len(raw), p.limits.MaxArchiveBytes)
	}
	return raw, nil
}

func (p *Plugin) deliverOutput(
	ctx context.Context,
	outBytes []byte,
	filename, mimeType, vfsOutputURL, expectedSHA256, token string,
	includeBase64 bool,
	extra map[string]any,
) (map[string]any, error) {
	sum := sha256Hex(outBytes)
	resp := map[string]any{
		"filename":   filename,
		"mime_type":  mimeType,
		"size_bytes": len(outBytes),
		"sha256":     sum,
		"uploaded":   false,
	}
	for k, v := range extra {
		resp[k] = v
	}

	if strings.TrimSpace(vfsOutputURL) != "" {
		if err := putVFSStream(ctx, p.httpClient, vfsOutputURL, token, mimeType, expectedSHA256, outBytes); err != nil {
			return nil, err
		}
		resp["uploaded"] = true
		if includeBase64 {
			resp["content_base64"] = base64.StdEncoding.EncodeToString(outBytes)
		}
		return resp, nil
	}

	resp["content_base64"] = base64.StdEncoding.EncodeToString(outBytes)
	return resp, nil
}

func normalizeDocxFillRequest(rawValues map[string]any, rawTables map[string][]map[string]any) DocxFillRequest {
	values := make(map[string]string, len(rawValues))
	tables := make(map[string][]map[string]string, len(rawTables))

	for k, rows := range rawTables {
		converted := make([]map[string]string, 0, len(rows))
		for _, row := range rows {
			rm := make(map[string]string, len(row))
			for rk, rv := range row {
				rm[rk] = anyToString(rv)
			}
			converted = append(converted, rm)
		}
		tables[k] = converted
	}

	for k, v := range rawValues {
		// Convenience: if caller put a table array directly inside values, promote it to tables.
		if arr, ok := v.([]any); ok {
			if _, exists := tables[k]; !exists {
				converted := make([]map[string]string, 0, len(arr))
				allObjects := true
				for _, elem := range arr {
					obj, ok := elem.(map[string]any)
					if !ok {
						allObjects = false
						break
					}
					rm := make(map[string]string, len(obj))
					for rk, rv := range obj {
						rm[rk] = anyToString(rv)
					}
					converted = append(converted, rm)
				}
				if allObjects {
					tables[k] = converted
					continue
				}
			}
		}
		values[k] = anyToString(v)
	}

	return DocxFillRequest{
		Values: values,
		Tables: tables,
	}
}

func anyToString(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
