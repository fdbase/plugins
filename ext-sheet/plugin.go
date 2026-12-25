package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

const (
	DefaultPluginSlug    = "ext-sheet"
	DefaultPluginVersion = "0.1.0"

	ToolCreateWorkbook = "sheet.create_workbook"
	ToolImportXLSX     = "sheet.import_xlsx"
	ToolExportXLSX     = "sheet.export_xlsx"
	ToolPromoteToTable = "sheet.promote_to_table"
	ToolRenderToneIR   = "sheet.render_tone_ir"

	internalTransparentHeader = "X-ExtSheet-Wire-Body"
	sheetIframeCSP            = "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data: blob:; object-src 'none'; base-uri 'none'"
)

// PluginConfig configures the ext-sheet sidecar plugin.
type PluginConfig struct {
	Slug              string
	Version           string
	Transport         string // "unix_socket" | "reverse_ws" | "streamable_http"
	SocketPath        string
	Endpoint          string
	Token             string
	HeartbeatInterval time.Duration
	Dialer            func(ctx context.Context) (wireclient.Transport, error)
	TableQueryFunc    HostTableQueryFunc // optional host read-only callback for =FDB_TABLE()
}

// Plugin wires ext-sheet AI tools, embedded UI assets, and REST endpoints into FDBase ext/wire v2.
type Plugin struct {
	cfg      PluginConfig
	manifest *extsdk.ManifestV2
	client   *wireclient.Client
	tables   *SnapshotTableStore

	mu        sync.RWMutex
	workbooks map[string]*WorkbookData
}

// NewPlugin initializes a validated, offline ext-sheet sidecar plugin.
func NewPlugin(cfg PluginConfig) (*Plugin, error) {
	manifest, err := extsdk.ParseManifestV2(embeddedManifestJSON)
	if err != nil {
		return nil, fmt.Errorf("parse embedded ext-sheet manifest: %w", err)
	}
	if len(manifest.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-sheet must declare empty egressDomains (offline plugin)")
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

	tableStore := NewSnapshotTableStore()
	if cfg.TableQueryFunc != nil {
		tableStore.SetHostCallback(cfg.TableQueryFunc)
	}

	sample := DefaultSampleWorkbook()
	RecalculateWorkbook(sample, tableStore)
	sample.Normalize()

	p := &Plugin{
		cfg:      cfg,
		manifest: &mCopy,
		tables:   tableStore,
		workbooks: map[string]*WorkbookData{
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
			"cap.sheet.workbook/v1",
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
		HandleTools(SheetToolSpecs(cfg.Slug), p.executeTool)

	return p, nil
}

// Client returns the underlying wireclient.Client.
func (p *Plugin) Client() *wireclient.Client { return p.client }

// TableStore exposes the local/host =FDB_TABLE() resolver store.
func (p *Plugin) TableStore() *SnapshotTableStore { return p.tables }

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
		Message:   "ext-sheet Univer IWorkbookData engine ready",
		CheckedAt: time.Now().UTC(),
		Details: map[string]string{
			"slug":    p.cfg.Slug,
			"version": p.cfg.Version,
			"schema":  DocIRSchemaV2,
		},
	}
}

// SheetToolSpecs returns the 5 AI Agent tools provided by ext-sheet.
func SheetToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = DefaultPluginSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolCreateWorkbook,
			Title:          "Create Spreadsheet Workbook",
			Description:    "Create and validate a Univer Core IWorkbookData (.fdbsheet.json) workbook with multi-sheet data, formulas, merges, styles, and freeze panes.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":          map[string]any{"type": "string", "description": "Optional workbook ID."},
					"name":        map[string]any{"type": "string", "description": "Workbook title."},
					"space_slug":  map[string]any{"type": "string", "description": "Optional FDBase space slug."},
					"rel_path":    map[string]any{"type": "string", "description": "Optional VFS relative path."},
					"workbook":    map[string]any{"type": "object", "description": "Optional complete Univer IWorkbookData object."},
					"sheets":      map[string]any{"type": "array", "description": "Simplified sheets [{name, headers, rows, freeze_row, merges}] when workbook is omitted."},
					"recalculate": map[string]any{"type": "boolean", "description": "Evaluate formulas immediately (default true)."},
				},
			},
		},
		{
			Name:           ToolImportXLSX,
			Title:          "Import XLSX Workbook",
			Description:    "Convert an OOXML .xlsx file (base64) into Univer Core IWorkbookData (.fdbsheet.json) via excelize/v2 with a structured FidelityReport.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"content_base64"},
				"properties": map[string]any{
					"content_base64":    map[string]any{"type": "string", "description": "Base64-encoded .xlsx archive."},
					"filename":          map[string]any{"type": "string", "description": "Original .xlsx filename."},
					"space_slug":        map[string]any{"type": "string", "description": "Optional space slug."},
					"rel_path":          map[string]any{"type": "string", "description": "Optional VFS relative path."},
					"evaluate_formulas": map[string]any{"type": "boolean", "description": "Evaluate missing cached formula values during import."},
				},
			},
		},
		{
			Name:           ToolExportXLSX,
			Title:          "Export XLSX Workbook",
			Description:    "Export a Univer Core IWorkbookData (.fdbsheet.json) workbook into a standards-compliant OOXML .xlsx file via excelize/v2 with FidelityReport.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workbook_id":          map[string]any{"type": "string", "description": "Stored workbook ID."},
					"workbook":             map[string]any{"type": "object", "description": "Inline Univer IWorkbookData object."},
					"filename":             map[string]any{"type": "string", "description": "Desired .xlsx output filename."},
					"materialize_live_ref": map[string]any{"type": "boolean", "description": "Write cached values for =FDB_TABLE() cells (default true)."},
				},
			},
		},
		{
			Name:           ToolPromoteToTable,
			Title:          "Promote Selection to Table",
			Description:    "Auto-detect header row and infer FDBase strongly typed columns (text/number/currency/percent/date/checkbox/single_select) from a worksheet range, outputting an ext-tables create schema and cleaned records payload.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"range"},
				"properties": map[string]any{
					"workbook_id":      map[string]any{"type": "string", "description": "Stored workbook ID."},
					"workbook":         map[string]any{"type": "object", "description": "Inline Univer IWorkbookData object."},
					"sheet_name":       map[string]any{"type": "string", "description": "Worksheet name or ID (defaults to first sheet)."},
					"range":            map[string]any{"type": "string", "description": "A1 cell range such as A1:G20."},
					"table_name":       map[string]any{"type": "string", "description": "Optional target ext-tables display name."},
					"table_slug":       map[string]any{"type": "string", "description": "Optional target ext-tables slug."},
					"space_slug":       map[string]any{"type": "string", "description": "Optional target space slug."},
					"default_currency": map[string]any{"type": "string", "description": "Default currency code (CNY/USD/EUR)."},
					"header_row":       map[string]any{"type": "integer", "description": "Optional 1-based explicit header row index."},
				},
			},
		},
		{
			Name:           ToolRenderToneIR,
			Title:          "Render Mobile Tone IR",
			Description:    "Compile workbook KPIs and worksheet previews into validated FDBase L1 Tone IR (tone.blocks/v1) for zero-WebView native mobile browsing.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workbook_id":      map[string]any{"type": "string", "description": "Stored workbook ID."},
					"workbook":         map[string]any{"type": "object", "description": "Inline Univer IWorkbookData object."},
					"max_preview_rows": map[string]any{"type": "integer", "description": "Max rows per sheet previewed in Tone IR (default 20)."},
				},
			},
		},
	}
}

func (p *Plugin) executeTool(_ context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case ToolCreateWorkbook:
		return p.toolCreateWorkbook(inv.Arguments, inv.Principal)
	case ToolImportXLSX:
		return p.toolImportXLSX(inv.Arguments, inv.Principal)
	case ToolExportXLSX:
		return p.toolExportXLSX(inv.Arguments)
	case ToolPromoteToTable:
		return p.toolPromoteToTable(inv.Arguments, inv.Principal)
	case ToolRenderToneIR:
		return p.toolRenderToneIR(inv.Arguments)
	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown sheet tool %q", inv.ToolName),
		}
	}
}

type simpleSheetCreateSpec struct {
	Name      string   `json:"name"`
	Headers   []string `json:"headers"`
	Rows      [][]any  `json:"rows"`
	FreezeRow int      `json:"freeze_row"`
	Merges    []string `json:"merges"`
}

func (p *Plugin) toolCreateWorkbook(rawArgs json.RawMessage, pr extsdk.Principal) (*extsdk.ToolResult, error) {
	var in struct {
		ID          string                  `json:"id"`
		Name        string                  `json:"name"`
		SpaceSlug   string                  `json:"space_slug"`
		RelPath     string                  `json:"rel_path"`
		Workbook    *WorkbookData           `json:"workbook"`
		Sheets      []simpleSheetCreateSpec `json:"sheets"`
		Recalculate *bool                   `json:"recalculate"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid create_workbook input: " + err.Error()), nil
	}

	var wb *WorkbookData
	if in.Workbook != nil {
		cp, err := in.Workbook.Clone()
		if err != nil {
			return toolErr("clone workbook failed: " + err.Error()), nil
		}
		wb = cp
	} else {
		wb = &WorkbookData{
			ID:         strings.TrimSpace(in.ID),
			Name:       strings.TrimSpace(in.Name),
			AppVersion: UniverAppVersion,
			Locale:     "zh-CN",
			Styles:     map[string]*StyleData{},
			SheetOrder: []string{},
			Sheets:     map[string]*WorksheetData{},
		}
		if len(in.Sheets) == 0 {
			wb.Sheets["sheet_1"] = newEmptyWorksheet("sheet_1", "Sheet1")
			wb.SheetOrder = []string{"sheet_1"}
		} else {
			wb.Styles["s_header"] = &StyleData{BL: 1, BG: &ColorStyle{RGB: "#E4E4E7"}}
			for idx, spec := range in.Sheets {
				sid := fmt.Sprintf("sheet_%d", idx+1)
				sName := strings.TrimSpace(spec.Name)
				if sName == "" {
					sName = fmt.Sprintf("Sheet%d", idx+1)
				}
				sh := newEmptyWorksheet(sid, sName)
				rowCursor := 0
				if len(spec.Headers) > 0 {
					for cIdx, h := range spec.Headers {
						sh.SetCell(rowCursor, cIdx, &CellData{V: h, T: CellTypeString, S: "s_header"})
					}
					rowCursor++
				}
				for _, row := range spec.Rows {
					for cIdx, val := range row {
						if val == nil {
							continue
						}
						if sVal, ok := val.(string); ok && strings.HasPrefix(strings.TrimSpace(sVal), "=") {
							sh.SetCell(rowCursor, cIdx, &CellData{F: strings.TrimSpace(sVal)})
						} else {
							sh.SetCell(rowCursor, cIdx, &CellData{V: val, T: inferCellValueType(val)})
						}
					}
					rowCursor++
				}
				if spec.FreezeRow > 0 {
					sh.Freeze = &FreezeData{XSplit: 0, YSplit: spec.FreezeRow, StartRow: spec.FreezeRow, StartColumn: 0}
				}
				for _, m := range spec.Merges {
					if r1, c1, r2, c2, err := ParseA1Range(m); err == nil {
						sh.MergeData = append(sh.MergeData, MergeRange{StartRow: r1, StartColumn: c1, EndRow: r2, EndColumn: c2})
					}
				}
				wb.SheetOrder = append(wb.SheetOrder, sid)
				wb.Sheets[sid] = sh
			}
		}
	}

	if strings.TrimSpace(in.ID) != "" {
		wb.ID = strings.TrimSpace(in.ID)
	}
	if wb.ID == "" {
		wb.ID = fmt.Sprintf("wb_%d", time.Now().UTC().UnixNano())
	}
	if strings.TrimSpace(in.Name) != "" {
		wb.Name = strings.TrimSpace(in.Name)
	}
	if wb.Meta == nil {
		wb.Meta = &WorkbookMeta{}
	}
	if strings.TrimSpace(in.SpaceSlug) != "" {
		wb.Meta.SpaceSlug = strings.TrimSpace(in.SpaceSlug)
	} else if wb.Meta.SpaceSlug == "" && pr.SpaceSlug != "" {
		wb.Meta.SpaceSlug = pr.SpaceSlug
	}
	if strings.TrimSpace(in.RelPath) != "" {
		wb.Meta.RelPath = strings.TrimSpace(in.RelPath)
	}
	wb.Meta.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	wb.Normalize()
	if err := wb.Validate(); err != nil {
		return toolErr("invalid workbook: " + err.Error()), nil
	}

	var recalc *RecalcReport
	if in.Recalculate == nil || *in.Recalculate {
		recalc = RecalculateWorkbook(wb, p.tables)
		wb.Normalize()
	}

	p.saveWorkbook(wb)
	docIR, _ := wb.ToDocIREnvelope(DocIROptions{RelPath: wb.Meta.RelPath})

	return toolOK(fmt.Sprintf("Created workbook %q (%d sheet(s)).", wb.Name, len(wb.SheetOrder)), map[string]any{
		"workbook_id": wb.ID,
		"sheet_count": len(wb.SheetOrder),
		"workbook":    wb,
		"recalc":      recalc,
		"doc_ir":      docIR,
	}), nil
}

func (p *Plugin) toolImportXLSX(rawArgs json.RawMessage, pr extsdk.Principal) (*extsdk.ToolResult, error) {
	var in struct {
		ContentBase64    string `json:"content_base64"`
		Filename         string `json:"filename"`
		SpaceSlug        string `json:"space_slug"`
		RelPath          string `json:"rel_path"`
		EvaluateFormulas bool   `json:"evaluate_formulas"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid import_xlsx input: " + err.Error()), nil
	}
	if strings.TrimSpace(in.ContentBase64) == "" {
		return toolErr("content_base64 is required"), nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(in.ContentBase64))
	if err != nil {
		return toolErr("invalid base64 content: " + err.Error()), nil
	}
	space := strings.TrimSpace(in.SpaceSlug)
	if space == "" {
		space = pr.SpaceSlug
	}
	wb, report, err := ImportXLSX(raw, ImportXLSXOptions{
		Filename:         in.Filename,
		SpaceSlug:        space,
		RelPath:          in.RelPath,
		EvaluateFormulas: in.EvaluateFormulas,
	})
	if err != nil {
		return toolErr("import xlsx failed: " + err.Error()), nil
	}
	p.saveWorkbook(wb)

	return toolOK(fmt.Sprintf("Imported %q (%d sheet(s), fidelity=%d/100).", wb.Name, len(wb.SheetOrder), report.FidelityScore), map[string]any{
		"workbook_id":     wb.ID,
		"sheet_count":     len(wb.SheetOrder),
		"workbook":        wb,
		"fidelity_report": report,
	}), nil
}

func (p *Plugin) toolExportXLSX(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		WorkbookID         string        `json:"workbook_id"`
		Workbook           *WorkbookData `json:"workbook"`
		Filename           string        `json:"filename"`
		MaterializeLiveRef *bool         `json:"materialize_live_ref"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid export_xlsx input: " + err.Error()), nil
	}
	wb, err := p.resolveWorkbookInput(in.WorkbookID, in.Workbook)
	if err != nil {
		return toolErr(err.Error()), nil
	}
	mat := true
	if in.MaterializeLiveRef != nil {
		mat = *in.MaterializeLiveRef
	}
	raw, stats, report, err := ExportXLSX(wb, ExportXLSXOptions{
		MaterializeLiveTableRef: mat,
	})
	if err != nil {
		return toolErr("export xlsx failed: " + err.Error()), nil
	}
	filename := sanitizeXLSXFilename(in.Filename, wb.Name)
	sum := sha256.Sum256(raw)

	return toolOK(fmt.Sprintf("Exported %q (%d sheet(s), %d bytes).", filename, stats.SheetCount, stats.SizeBytes), map[string]any{
		"filename":        filename,
		"mime_type":       mimeXLSX,
		"stats":           stats,
		"fidelity_report": report,
		"sha256":          hex.EncodeToString(sum[:]),
		"content_base64":  base64.StdEncoding.EncodeToString(raw),
	}), nil
}

func (p *Plugin) toolPromoteToTable(rawArgs json.RawMessage, pr extsdk.Principal) (*extsdk.ToolResult, error) {
	var in struct {
		WorkbookID      string        `json:"workbook_id"`
		Workbook        *WorkbookData `json:"workbook"`
		SheetName       string        `json:"sheet_name"`
		Range           string        `json:"range"`
		TableName       string        `json:"table_name"`
		TableSlug       string        `json:"table_slug"`
		SpaceSlug       string        `json:"space_slug"`
		RelPath         string        `json:"rel_path"`
		DefaultCurrency string        `json:"default_currency"`
		HeaderRow       *int          `json:"header_row"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid promote_to_table input: " + err.Error()), nil
	}
	wb, err := p.resolveWorkbookInput(in.WorkbookID, in.Workbook)
	if err != nil {
		return toolErr(err.Error()), nil
	}
	space := strings.TrimSpace(in.SpaceSlug)
	if space == "" {
		space = pr.SpaceSlug
	}
	payload, err := PromoteSelectionToTable(wb, PromoteSelectionRequest{
		SheetName:       in.SheetName,
		Range:           in.Range,
		TableName:       in.TableName,
		TableSlug:       in.TableSlug,
		SpaceSlug:       space,
		RelPath:         in.RelPath,
		DefaultCurrency: in.DefaultCurrency,
		HeaderRow:       in.HeaderRow,
	})
	if err != nil {
		return toolErr("promote_to_table failed: " + err.Error()), nil
	}

	return toolOK(fmt.Sprintf("Promoted %s!%s into ext-tables payload %q (%d fields, %d records).",
		payload.SheetName, payload.Range, payload.CreateTable.Slug, payload.ColumnCount, payload.RowCount), payload), nil
}

func (p *Plugin) toolRenderToneIR(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		WorkbookID     string        `json:"workbook_id"`
		Workbook       *WorkbookData `json:"workbook"`
		MaxPreviewRows int           `json:"max_preview_rows"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return toolErr("invalid render_tone_ir input: " + err.Error()), nil
	}
	wb, err := p.resolveWorkbookInput(in.WorkbookID, in.Workbook)
	if err != nil {
		return toolErr(err.Error()), nil
	}
	doc, err := RenderToneIR(wb, ToneIROptions{MaxPreviewRows: in.MaxPreviewRows})
	if err != nil {
		return toolErr("render tone_ir failed: " + err.Error()), nil
	}
	return toolOK(fmt.Sprintf("Rendered %d L1 Tone IR blocks for workbook %q.", doc.BlockCount, doc.Title), map[string]any{
		"tone_ir": doc,
	}), nil
}

func (p *Plugin) resolveWorkbookInput(wbID string, inline *WorkbookData) (*WorkbookData, error) {
	if inline != nil {
		cp, err := inline.Clone()
		if err != nil {
			return nil, err
		}
		cp.Normalize()
		return cp, nil
	}
	id := strings.TrimSpace(wbID)
	if id == "" {
		id = "default"
	}
	wb, ok := p.getWorkbook(id)
	if !ok {
		return nil, fmt.Errorf("workbook %q not found", id)
	}
	return wb, nil
}

func (p *Plugin) saveWorkbook(wb *WorkbookData) {
	if wb == nil {
		return
	}
	cp, err := wb.Clone()
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if cp.ID != "" {
		p.workbooks[cp.ID] = cp
	}
	p.workbooks["default"] = cp
}

func (p *Plugin) getWorkbook(id string) (*WorkbookData, bool) {
	p.mu.RLock()
	wb, ok := p.workbooks[id]
	p.mu.RUnlock()
	if !ok {
		return nil, false
	}
	cp, err := wb.Clone()
	if err != nil {
		return nil, false
	}
	return cp, true
}

func (p *Plugin) listWorkbooks() []map[string]any {
	p.mu.RLock()
	defer p.mu.RUnlock()
	seen := map[string]bool{}
	ids := make([]string, 0, len(p.workbooks))
	for k, wb := range p.workbooks {
		if k == "default" && wb.ID != "" {
			continue
		}
		if seen[wb.ID] {
			continue
		}
		seen[wb.ID] = true
		ids = append(ids, k)
	}
	sort.Strings(ids)
	out := make([]map[string]any, 0, len(ids))
	for _, k := range ids {
		wb := p.workbooks[k]
		out = append(out, map[string]any{
			"id":          wb.ID,
			"name":        wb.Name,
			"sheet_count": len(wb.SheetOrder),
		})
	}
	return out
}

// --- Wire v2 HTTP Router (`/apps/ext-sheet/*` + `/api/v1/ext/routes/ext-sheet/*`) ---

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}

	// 1. Embedded static frontend assets for SandboxedSlotIframe (/apps/ext-sheet/*)
	if rawPath == "/apps/ext-sheet" || strings.HasPrefix(rawPath, "/apps/ext-sheet/") {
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
			headers["Content-Security-Policy"] = sheetIframeCSP
		}
		if strings.HasPrefix(ct, "text/") || ct == "image/svg+xml" || ct == "application/json" {
			return transparentTextResponse(http.StatusOK, ct, string(data), headers), nil
		}
		return transparentBytesResponse(http.StatusOK, ct, data, headers), nil
	}

	cleanPath := strings.TrimPrefix(rawPath, "/api/v1/ext/routes/ext-sheet")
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
	case len(segs) == 1 && segs[0] == "workbooks":
		if method == http.MethodGet {
			return wireclient.JSONResponse(http.StatusOK, map[string]any{"workbooks": p.listWorkbooks()}), nil
		}
		if method == http.MethodPost {
			if !canWriteSpace(req.Principal) {
				return apiErrResponse(http.StatusForbidden, "FORBIDDEN", "write permission required"), nil
			}
			var wb WorkbookData
			if err := json.Unmarshal(req.Body, &wb); err != nil {
				return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
			}
			if wb.ID == "" {
				wb.ID = fmt.Sprintf("wb_%d", time.Now().UTC().UnixNano())
			}
			wb.Normalize()
			if err := wb.Validate(); err != nil {
				return apiErrResponse(http.StatusUnprocessableEntity, "INVALID_WORKBOOK", err.Error()), nil
			}
			RecalculateWorkbook(&wb, p.tables)
			wb.Normalize()
			p.saveWorkbook(&wb)
			return wireclient.JSONResponse(http.StatusCreated, wb), nil
		}

	case len(segs) == 2 && segs[0] == "workbooks":
		wbID := segs[1]
		if method == http.MethodGet {
			wb, ok := p.getWorkbook(wbID)
			if !ok {
				return apiErrResponse(http.StatusNotFound, "NOT_FOUND", "workbook not found"), nil
			}
			return wireclient.JSONResponse(http.StatusOK, wb), nil
		}
		if method == http.MethodPut {
			if !canWriteSpace(req.Principal) {
				return apiErrResponse(http.StatusForbidden, "FORBIDDEN", "write permission required"), nil
			}
			var wb WorkbookData
			if err := json.Unmarshal(req.Body, &wb); err != nil {
				return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
			}
			if wb.ID == "" {
				wb.ID = wbID
			}
			wb.Normalize()
			if err := wb.Validate(); err != nil {
				return apiErrResponse(http.StatusUnprocessableEntity, "INVALID_WORKBOOK", err.Error()), nil
			}
			RecalculateWorkbook(&wb, p.tables)
			wb.Normalize()
			p.saveWorkbook(&wb)
			return wireclient.JSONResponse(http.StatusOK, wb), nil
		}

	case len(segs) == 3 && segs[0] == "workbooks" && segs[2] == "recalc" && method == http.MethodPost:
		var wb *WorkbookData
		if len(req.Body) > 0 && strings.TrimSpace(string(req.Body)) != "{}" {
			var body WorkbookData
			if err := json.Unmarshal(req.Body, &body); err != nil {
				return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
			}
			wb = &body
		} else {
			var ok bool
			wb, ok = p.getWorkbook(segs[1])
			if !ok {
				return apiErrResponse(http.StatusNotFound, "NOT_FOUND", "workbook not found"), nil
			}
		}
		wb.Normalize()
		if err := wb.Validate(); err != nil {
			return apiErrResponse(http.StatusUnprocessableEntity, "INVALID_WORKBOOK", err.Error()), nil
		}
		report := RecalculateWorkbook(wb, p.tables)
		wb.Normalize()
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"workbook": wb,
			"recalc":   report,
		}), nil

	case len(segs) == 2 && segs[0] == "import" && segs[1] == "xlsx" && method == http.MethodPost:
		if !canWriteSpace(req.Principal) {
			return apiErrResponse(http.StatusForbidden, "FORBIDDEN", "write permission required"), nil
		}
		var body struct {
			ContentBase64    string `json:"content_base64"`
			Filename         string `json:"filename"`
			SpaceSlug        string `json:"space_slug"`
			RelPath          string `json:"rel_path"`
			EvaluateFormulas bool   `json:"evaluate_formulas"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(body.ContentBase64))
		if err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_BASE64", err.Error()), nil
		}
		wb, report, err := ImportXLSX(raw, ImportXLSXOptions{
			Filename:         body.Filename,
			SpaceSlug:        firstNonEmptyStr(body.SpaceSlug, req.Principal.SpaceSlug),
			RelPath:          body.RelPath,
			EvaluateFormulas: body.EvaluateFormulas,
		})
		if err != nil {
			return apiErrResponse(http.StatusUnprocessableEntity, "IMPORT_FAILED", err.Error()), nil
		}
		p.saveWorkbook(wb)
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"workbook":        wb,
			"fidelity_report": report,
		}), nil

	case len(segs) == 2 && segs[0] == "export" && segs[1] == "xlsx" && method == http.MethodPost:
		var body struct {
			WorkbookID         string        `json:"workbook_id"`
			Workbook           *WorkbookData `json:"workbook"`
			Filename           string        `json:"filename"`
			MaterializeLiveRef *bool         `json:"materialize_live_ref"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
		}
		wb, err := p.resolveWorkbookInput(body.WorkbookID, body.Workbook)
		if err != nil {
			return apiErrResponse(http.StatusBadRequest, "MISSING_WORKBOOK", err.Error()), nil
		}
		mat := true
		if body.MaterializeLiveRef != nil {
			mat = *body.MaterializeLiveRef
		}
		raw, stats, report, err := ExportXLSX(wb, ExportXLSXOptions{MaterializeLiveTableRef: mat})
		if err != nil {
			return apiErrResponse(http.StatusUnprocessableEntity, "EXPORT_FAILED", err.Error()), nil
		}
		sum := sha256.Sum256(raw)
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"filename":        sanitizeXLSXFilename(body.Filename, wb.Name),
			"mime_type":       mimeXLSX,
			"stats":           stats,
			"fidelity_report": report,
			"sha256":          hex.EncodeToString(sum[:]),
			"content_base64":  base64.StdEncoding.EncodeToString(raw),
		}), nil

	case len(segs) == 1 && segs[0] == "promote-to-table" && method == http.MethodPost:
		if !canWriteSpace(req.Principal) {
			return apiErrResponse(http.StatusForbidden, "FORBIDDEN", "write permission required"), nil
		}
		var body struct {
			WorkbookID      string        `json:"workbook_id"`
			Workbook        *WorkbookData `json:"workbook"`
			SheetName       string        `json:"sheet_name"`
			Range           string        `json:"range"`
			TableName       string        `json:"table_name"`
			TableSlug       string        `json:"table_slug"`
			SpaceSlug       string        `json:"space_slug"`
			RelPath         string        `json:"rel_path"`
			DefaultCurrency string        `json:"default_currency"`
			HeaderRow       *int          `json:"header_row"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
		}
		wb, err := p.resolveWorkbookInput(body.WorkbookID, body.Workbook)
		if err != nil {
			return apiErrResponse(http.StatusBadRequest, "MISSING_WORKBOOK", err.Error()), nil
		}
		payload, err := PromoteSelectionToTable(wb, PromoteSelectionRequest{
			SheetName:       body.SheetName,
			Range:           body.Range,
			TableName:       body.TableName,
			TableSlug:       body.TableSlug,
			SpaceSlug:       firstNonEmptyStr(body.SpaceSlug, req.Principal.SpaceSlug),
			RelPath:         body.RelPath,
			DefaultCurrency: body.DefaultCurrency,
			HeaderRow:       body.HeaderRow,
		})
		if err != nil {
			return apiErrResponse(http.StatusUnprocessableEntity, "PROMOTE_FAILED", err.Error()), nil
		}
		return wireclient.JSONResponse(http.StatusOK, payload), nil

	case len(segs) == 1 && segs[0] == "table-snapshots" && method == http.MethodPost:
		if !canWriteSpace(req.Principal) {
			return apiErrResponse(http.StatusForbidden, "FORBIDDEN", "write permission required"), nil
		}
		var body struct {
			Table string           `json:"table"`
			Rows  []map[string]any `json:"rows"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
		}
		if err := p.tables.PutSnapshot(body.Table, body.Rows); err != nil {
			return apiErrResponse(http.StatusUnprocessableEntity, "INVALID_SNAPSHOT", err.Error()), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"table": body.Table,
			"rows":  len(body.Rows),
		}), nil

	case len(segs) == 1 && segs[0] == "mobile-view":
		var wb *WorkbookData
		maxRows := defaultToneIRPreviewRows
		if v := strings.TrimSpace(q.Get("max_rows")); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				maxRows = n
			}
		}
		if method == http.MethodGet {
			wbID := strings.TrimSpace(q.Get("workbook_id"))
			if wbID == "" {
				wbID = "default"
			}
			var ok bool
			wb, ok = p.getWorkbook(wbID)
			if !ok {
				return apiErrResponse(http.StatusNotFound, "NOT_FOUND", "workbook not found"), nil
			}
		} else if method == http.MethodPost {
			var body struct {
				WorkbookID     string        `json:"workbook_id"`
				Workbook       *WorkbookData `json:"workbook"`
				MaxPreviewRows int           `json:"max_preview_rows"`
			}
			if err := json.Unmarshal(req.Body, &body); err != nil {
				return apiErrResponse(http.StatusBadRequest, "INVALID_JSON", err.Error()), nil
			}
			if body.MaxPreviewRows > 0 {
				maxRows = body.MaxPreviewRows
			}
			var err error
			wb, err = p.resolveWorkbookInput(body.WorkbookID, body.Workbook)
			if err != nil {
				return apiErrResponse(http.StatusBadRequest, "MISSING_WORKBOOK", err.Error()), nil
			}
		} else {
			return apiErrResponse(http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed"), nil
		}
		ir, err := RenderToneIR(wb, ToneIROptions{MaxPreviewRows: maxRows})
		if err != nil {
			return apiErrResponse(http.StatusUnprocessableEntity, "TONE_IR_FAILED", err.Error()), nil
		}
		return wireclient.JSONResponse(http.StatusOK, ir), nil
	}

	return apiErrResponse(http.StatusNotFound, "NOT_FOUND", "route not found"), nil
}

// StandaloneHandler returns a standard net/http.Handler for local standalone preview outside FDBase.
func (p *Plugin) StandaloneHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var bodyBytes json.RawMessage
		if r.Body != nil {
			defer r.Body.Close()
			raw, err := io.ReadAll(io.LimitReader(r.Body, MaxWorkbookPayloadBytes+1))
			if err != nil {
				http.Error(w, "read body failed", http.StatusBadRequest)
				return
			}
			if len(raw) > MaxWorkbookPayloadBytes {
				http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
				return
			}
			bodyBytes = raw
		}
		res, err := p.handleWireHTTP(r.Context(), wireclient.HTTPInvokeParams{
			Principal: extsdk.Principal{UserID: "standalone", Role: extsdk.RoleAdmin, SpaceSlug: "finance"},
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

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func sanitizeXLSXFilename(requested, fallbackTitle string) string {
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
		out = "workbook"
	}
	if !strings.HasSuffix(strings.ToLower(out), ".xlsx") {
		out += ".xlsx"
	}
	return out
}
