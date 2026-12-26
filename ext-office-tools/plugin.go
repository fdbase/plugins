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
	"github.com/fdbase/plugins/internal/netsecutil"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultOfficeToolsSlug = "ext-office-tools"

	ToolInspectTemplate   = "office.inspect_template"
	ToolInspectFidelity   = "office.inspect_fidelity"
	ToolFillDocxTemplate  = "office.fill_docx_template"
	ToolRenderXLSXReport  = "office.render_xlsx_report"
	ToolExtractWorkbookIR = "office.extract_workbook_ir"
	ToolBuildPPTX         = "office.build_pptx"
	ToolFillPPTXTemplate  = "office.fill_pptx_template"
	ToolRenderPDFTypst    = "office.render_pdf_typst"
	ToolRenderPresetDoc   = "office.render_preset_doc"
	ToolWatermarkPDF      = "office.watermark_pdf"
	ToolSignDocument      = "office.sign_document"
	ToolVerifyDocument    = "office.verify_document"

	mimeDocx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	mimeXlsx = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	mimePptx = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	mimePDF  = "application/pdf"
	mimeJSON = "application/json"
)

// Config configures the ext-office-tools sidecar plugin.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	FDBaseInternalURL string
	Token             string
	HeartbeatInterval time.Duration
	ZipLimits         ZipLimits
	TypstBin          string
	TypstFontDir      string
	TypstTimeout      time.Duration
	TypstMaxPDFBytes  int64
	HTTPClient        *http.Client
}

// Plugin serves the offline AI Agent Office bidirectional tools over FDBase ext/wire v2.
type Plugin struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client
	vfsClient  *netsecutil.VFSStreamClient
	limits     ZipLimits
	typstOpts  TypstExecOptions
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

	if strings.TrimSpace(cfg.FDBaseInternalURL) == "" && strings.TrimSpace(cfg.Endpoint) != "" {
		cfg.FDBaseInternalURL = netsecutil.DeriveOriginFromEndpoint(cfg.Endpoint)
	}
	vfsClient := netsecutil.NewVFSStreamClient(cfg.FDBaseInternalURL, cfg.Token, defaultVFSHTTPTimeout, cfg.HTTPClient)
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
		vfsClient:  vfsClient,
		limits:     cfg.ZipLimits.normalized(),
		typstOpts: TypstExecOptions{
			TypstBin:    cfg.TypstBin,
			FontDir:     cfg.TypstFontDir,
			Timeout:     cfg.TypstTimeout,
			MaxPDFBytes: cfg.TypstMaxPDFBytes,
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
		Reconnect:         true,
		Manifest:          &mCopy,
		Capabilities: []string{
			"cap.office.tools/v1",
			"cap.office.converter/v2",
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodHTTPInvoke,
			wireclient.MethodPluginHealth,
		},
	})

	p.client.
		HandleHealth(p.handleHealth).
		HandleHTTP(p.handleWireHTTP).
		HandleTools(OfficeToolSpecs(cfg.Slug), p.executeTool)

	return p, nil
}

func (p *Plugin) handleHealth(_ context.Context) extsdk.HealthStatus {
	_, typstAvail, _ := resolveTypstBinary(p.typstOpts.TypstBin)
	typstState := "unavailable"
	if typstAvail {
		typstState = "available"
	}
	return extsdk.HealthStatus{
		Healthy:   true,
		State:     "ready",
		Message:   "ext-office-tools offline OOXML & bidirectional converter ready",
		CheckedAt: time.Now().UTC(),
		Details: map[string]string{
			"slug":            p.cfg.Slug,
			"version":         p.cfg.Version,
			"typst_available": typstState,
		},
	}
}

// OfficeToolSpecs returns all standardized AI Agent ToolSpecs registered by ext-office-tools.
func OfficeToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = defaultOfficeToolsSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolInspectTemplate,
			Title:          "Inspect Office Template",
			Description:    "Parse .docx, .xlsx, or .pptx templates and extract deduplicated {{var}} placeholders, {{#rows}}...{{/rows}} repeating blocks, {{#if flag}} conditionals, and {{{slot}}} block slots.",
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
			Name:           ToolInspectFidelity,
			Title:          "Inspect Office Fidelity (90/10 Triage)",
			Description:    "Deterministically scan .docx, .xlsx, or .pptx archives for VBA macros, digital signatures, ActiveX/OLE embeddings, SmartArt/DrawingML complexity, and high merged-cell/formula density to recommend wash_and_live vs wopi_fallback.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename":       map[string]any{"type": "string", "description": "Optional filename hint (e.g. financial-model.xlsx)."},
					"content_base64": map[string]any{"type": "string", "description": "Base64-encoded OOXML file bytes."},
					"vfs_stream_url": map[string]any{"type": "string", "description": "FDBase scoped VFS stream GET URL to read the file without Base64."},
					"plugin_token":   map[string]any{"type": "string", "description": "Optional X-FDBase-Plugin-Token override for VFS stream requests."},
				},
			},
		},
		{
			Name:           ToolFillDocxTemplate,
			Title:          "Fill Word (.docx) Template",
			Description:    "Fill a .docx master template across body, headers, footers, repeating table rows ({{#rows}}...{{/rows}}), conditional blocks ({{#if flag}}...{{/if}}), and structured paragraph/list/callout blocks inheriting styles.xml.",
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
					"conditions":      map[string]any{"type": "object", "description": "Optional map of boolean flags for {{#if flag}}...{{/if}} conditional blocks."},
					"block_slots":     map[string]any{"type": "object", "description": "Map of {{{slot}}} names to arrays of structured DocxBlockSpec objects."},
					"append_blocks":   map[string]any{"type": "array", "description": "Structured DocxBlockSpec blocks appended into word/document.xml before <w:sectPr>."},
					"replace_body":    map[string]any{"type": "boolean", "description": "When true with append_blocks, replaces existing template body content while keeping headers/footers/styles."},
				},
			},
		},
		{
			Name:           ToolRenderXLSXReport,
			Title:          "Render Excel (.xlsx) Report or Template",
			Description:    "Generate or template-fill a multi-sheet OOXML .xlsx workbook via excelize/v2 with preserved master styles, typed values, custom number formats, formulas, merged cells, frozen headers, and auto-filters.",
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
					"template_base64": map[string]any{"type": "string", "description": "Optional Base64-encoded .xlsx master template to fill while preserving styles/widths/headers."},
					"content_base64":  map[string]any{"type": "string", "description": "Alias for template_base64."},
					"vfs_stream_url":  map[string]any{"type": "string", "description": "Optional FDBase scoped VFS stream GET URL for an .xlsx template."},
					"vfs_output_url":  map[string]any{"type": "string", "description": "FDBase scoped VFS stream PUT URL to upload the generated .xlsx."},
					"expected_sha256": map[string]any{"type": "string", "description": "Optional optimistic-lock SHA-256 sent as X-Expected-SHA256 on PUT."},
					"plugin_token":    map[string]any{"type": "string", "description": "Optional X-FDBase-Plugin-Token override."},
					"include_base64":  map[string]any{"type": "boolean", "description": "Return content_base64 even when uploaded to vfs_output_url."},
					"sheets": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"name":           map[string]any{"type": "string"},
								"headers":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
								"rows":           map[string]any{"type": "array", "items": map[string]any{"type": "array"}},
								"freeze_header":  map[string]any{"type": "boolean"},
								"auto_filter":    map[string]any{"type": "boolean"},
								"start_row":      map[string]any{"type": "integer"},
								"start_col":      map[string]any{"type": "integer"},
								"column_widths":  map[string]any{"type": "object"},
								"column_formats": map[string]any{"type": "object"},
								"merges":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
								"cells":          map[string]any{"type": "array"},
								"placeholders":   map[string]any{"type": "object"},
							},
						},
					},
				},
			},
		},
		{
			Name:           ToolExtractWorkbookIR,
			Title:          "Extract Excel (.xlsx) Workbook IR (fdb.docir/v2)",
			Description:    "Extract an .xlsx workbook into a structured fdb.docir/v2 Workbook JSON envelope containing sheet names, freeze panes, merged ranges, column hints, typed cell values, formulas, cached values, and number formats.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename":          map[string]any{"type": "string", "description": "Optional source .xlsx filename."},
					"content_base64":    map[string]any{"type": "string", "description": "Base64-encoded .xlsx workbook bytes."},
					"vfs_stream_url":    map[string]any{"type": "string", "description": "FDBase scoped VFS stream GET URL to read the .xlsx file."},
					"plugin_token":      map[string]any{"type": "string", "description": "Optional X-FDBase-Plugin-Token override."},
					"max_rows_per_sheet": map[string]any{"type": "integer", "description": "Optional maximum rows extracted per sheet (default: 10000)."},
					"evaluate_formulas": map[string]any{"type": "boolean", "description": "When true (default), evaluates formulas via excelize when cached values are absent."},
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
		{
			Name:           ToolFillPPTXTemplate,
			Title:          "Fill Corporate PowerPoint (.pptx) Master Template",
			Description:    "Replace {{placeholder}} tokens across existing slides and notes in a corporate .pptx master template (coalescing split runs) and optionally append semantic card slides reusing the master's theme and slideLayouts.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename":        map[string]any{"type": "string", "description": "Source template filename."},
					"output_filename": map[string]any{"type": "string", "description": "Desired output .pptx filename."},
					"content_base64":  map[string]any{"type": "string", "description": "Base64-encoded source .pptx master template."},
					"vfs_stream_url":  map[string]any{"type": "string", "description": "FDBase scoped VFS stream GET URL for the source .pptx template."},
					"vfs_output_url":  map[string]any{"type": "string", "description": "FDBase scoped VFS stream PUT URL to upload the filled .pptx."},
					"expected_sha256": map[string]any{"type": "string", "description": "Optional optimistic-lock SHA-256 sent as X-Expected-SHA256 on PUT."},
					"plugin_token":    map[string]any{"type": "string", "description": "Optional X-FDBase-Plugin-Token override."},
					"include_base64":  map[string]any{"type": "boolean", "description": "Return content_base64 even when uploaded to vfs_output_url."},
					"accent_color":    map[string]any{"type": "string", "description": "Optional 6-digit hex accent color override (defaults to master theme1.xml accent1)."},
					"values":          map[string]any{"type": "object", "description": "Map of placeholder keys to replacement values across slides and notes."},
					"append_slides":   map[string]any{"type": "array", "description": "Semantic card slides (content/cover/section/two_col/metric_strip/quote) appended using the master's slideLayouts."},
				},
			},
		},
		{
			Name:           ToolRenderPDFTypst,
			Title:          "Render Publication PDF via Safe Typst Bridge",
			Description:    "Deterministically transpile Markdown or fdb.docir/v2 Document IR into hardened Typst source (with corporate header/footer, headings, tables, code blocks, callouts, and strict injection defense) and compile to PDF when Typst CLI is available.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename":            map[string]any{"type": "string", "description": "Output .pdf filename (default: document.pdf)."},
					"title":               map[string]any{"type": "string", "description": "Document title."},
					"subtitle":            map[string]any{"type": "string", "description": "Document subtitle."},
					"author":              map[string]any{"type": "string", "description": "Document author."},
					"header_text":         map[string]any{"type": "string", "description": "Corporate running header text."},
					"footer_text":         map[string]any{"type": "string", "description": "Corporate running footer text."},
					"page_size":           map[string]any{"type": "string", "description": "Page paper size: a4 (default) | us-letter | a5."},
					"accent_color":        map[string]any{"type": "string", "description": "Optional 6-digit hex accent color."},
					"font_family":         map[string]any{"type": "string", "description": "Optional primary font family name."},
					"markdown":            map[string]any{"type": "string", "description": "Markdown source to transpile and compile."},
					"document_ir":         map[string]any{"type": "object", "description": "Structured fdb.docir/v2 Document IR payload."},
					"compile_only_source": map[string]any{"type": "boolean", "description": "When true, return safe .typ source without invoking Typst CLI."},
					"vfs_output_url":      map[string]any{"type": "string", "description": "FDBase scoped VFS stream PUT URL to upload compiled PDF bytes."},
					"expected_sha256":     map[string]any{"type": "string", "description": "Optional optimistic-lock SHA-256 sent as X-Expected-SHA256 on PUT."},
					"plugin_token":        map[string]any{"type": "string", "description": "Optional X-FDBase-Plugin-Token override."},
					"include_base64":      map[string]any{"type": "boolean", "description": "Return content_base64 even when uploaded to vfs_output_url."},
				},
			},
		},
		{
			Name:           ToolRenderPresetDoc,
			Title:          "Render Corporate Master Preset Document",
			Description:    "Generate publication-grade Typst (.typ) source and/or OOXML (.docx) corporate master documents from 4 built-in enterprise presets: corp_standard, gov_redhead (red-header official notice), bid_proposal (tender bid), and financial_brief (quarterly executive brief).",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"preset"},
				"properties": map[string]any{
					"preset":          map[string]any{"type": "string", "enum": []string{PresetCorpStandard, PresetGovRedhead, PresetBidProposal, PresetFinancialBrief}, "description": "Corporate master preset ID."},
					"format":          map[string]any{"type": "string", "enum": []string{"both", "typst", "docx"}, "description": "Output format: both (default), typst, or docx."},
					"compile_pdf":     map[string]any{"type": "boolean", "description": "When true and Typst CLI is installed, also compile the generated .typ source to PDF."},
					"filename":        map[string]any{"type": "string", "description": "Desired output filename stem (without extension)."},
					"title":           map[string]any{"type": "string"},
					"subtitle":        map[string]any{"type": "string"},
					"doc_code":        map[string]any{"type": "string"},
					"version":         map[string]any{"type": "string"},
					"department":      map[string]any{"type": "string"},
					"author":          map[string]any{"type": "string"},
					"date":            map[string]any{"type": "string"},
					"summary":         map[string]any{"type": "string"},
					"sections":        map[string]any{"type": "array"},
					"issuing_org":     map[string]any{"type": "string", "description": "gov_redhead issuing organization masthead."},
					"doc_number":      map[string]any{"type": "string", "description": "gov_redhead official document number."},
					"signer":          map[string]any{"type": "string", "description": "gov_redhead approving signer."},
					"addressee":       map[string]any{"type": "string", "description": "gov_redhead addressee."},
					"attachments":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"cc_orgs":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"project_name":    map[string]any{"type": "string", "description": "bid_proposal project name."},
					"tender_code":     map[string]any{"type": "string", "description": "bid_proposal tender code."},
					"bidder_name":     map[string]any{"type": "string", "description": "bid_proposal bidder legal name."},
					"qualifications":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"pricing_items":   map[string]any{"type": "array"},
					"grand_total":     map[string]any{"type": "string"},
					"period":          map[string]any{"type": "string", "description": "financial_brief reporting period."},
					"company_name":    map[string]any{"type": "string"},
					"kpi_cards":       map[string]any{"type": "array"},
					"financial_table": map[string]any{"type": "object"},
					"risk_alerts":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"outlook":         map[string]any{"type": "string"},
					"vfs_output_url":  map[string]any{"type": "string", "description": "Optional FDBase VFS PUT URL to upload the generated .docx (or .typ if format=typst)."},
					"expected_sha256": map[string]any{"type": "string"},
					"plugin_token":    map[string]any{"type": "string"},
					"include_base64":  map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:           ToolWatermarkPDF,
			Title:          "Watermark PDF (Visible + Blind Fingerprint)",
			Description:    "Apply a pure-Go ISO 32000 incremental update to embed an enterprise blind watermark fingerprint (/FDBaseWatermark HMAC-SHA256/SHA-256) and optional visible diagonal text overlay without altering original PDF bytes. Also supports extracting/verifying existing blind watermarks when action='extract'.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":          map[string]any{"type": "string", "enum": []string{"apply", "extract"}, "description": "apply (default) or extract blind watermark."},
					"filename":        map[string]any{"type": "string"},
					"output_filename": map[string]any{"type": "string"},
					"content_base64":  map[string]any{"type": "string"},
					"vfs_stream_url":  map[string]any{"type": "string"},
					"vfs_output_url":  map[string]any{"type": "string"},
					"expected_sha256": map[string]any{"type": "string"},
					"plugin_token":    map[string]any{"type": "string"},
					"include_base64":  map[string]any{"type": "boolean"},
					"visible_text":    map[string]any{"type": "string", "description": "Optional visible diagonal watermark text."},
					"tenant_id":       map[string]any{"type": "string"},
					"user_id":         map[string]any{"type": "string"},
					"document_id":     map[string]any{"type": "string"},
					"label":           map[string]any{"type": "string"},
					"secret":          map[string]any{"type": "string", "description": "Optional HMAC-SHA256 secret for keyed blind watermark verification."},
					"issued_at":       map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolSignDocument,
			Title:          "Sign Document with Ed25519 Tamper-Evident Seal",
			Description:    "Cryptographically sign any .pdf, .docx, .xlsx, or .pptx document with pure-Go Ed25519 + SHA-256, producing a standalone verifiable .fdbseal.json credential and optional embedded ISO 32000 PDF incremental seal metadata.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename":           map[string]any{"type": "string"},
					"mime_type":          map[string]any{"type": "string"},
					"content_base64":     map[string]any{"type": "string"},
					"vfs_stream_url":     map[string]any{"type": "string"},
					"vfs_output_url":     map[string]any{"type": "string", "description": "Optional VFS PUT URL for the embedded sealed PDF (if embed_in_pdf=true) or .fdbseal.json."},
					"expected_sha256":    map[string]any{"type": "string"},
					"plugin_token":       map[string]any{"type": "string"},
					"include_base64":     map[string]any{"type": "boolean"},
					"signer":             map[string]any{"type": "string"},
					"reason":             map[string]any{"type": "string"},
					"private_key_base64": map[string]any{"type": "string", "description": "Optional Ed25519 32B seed or 64B private key (base64 or hex); generates ephemeral key if omitted."},
					"embed_in_pdf":       map[string]any{"type": "boolean", "description": "When true for PDF input, also embeds deterministic ISO 32000 /FDBaseSeal incremental metadata."},
					"signed_at":          map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolVerifyDocument,
			Title:          "Verify Ed25519 Document Seal & Tamper-Evidence",
			Description:    "Verify a document (.pdf/.docx/.xlsx/.pptx) against a detached .fdbseal.json credential or embedded PDF /FDBaseSeal metadata. Detects any 1-byte tampering, key mismatch, or modified incremental update, and inspects PDF blind watermark fingerprints.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename":                   map[string]any{"type": "string"},
					"content_base64":             map[string]any{"type": "string"},
					"vfs_stream_url":             map[string]any{"type": "string"},
					"plugin_token":               map[string]any{"type": "string"},
					"seal":                       map[string]any{"type": "object", "description": "Detached .fdbseal.json object."},
					"seal_json_base64":           map[string]any{"type": "string", "description": "Optional Base64-encoded .fdbseal.json bytes."},
					"seal_json":                  map[string]any{"type": "string", "description": "Optional raw .fdbseal.json string."},
					"expected_public_key_base64": map[string]any{"type": "string", "description": "Optional expected Ed25519 public key (base64) to pin signer identity."},
					"watermark_secret":           map[string]any{"type": "string", "description": "Optional HMAC secret to verify embedded PDF /FDBaseWatermark."},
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
	if p.vfsClient != nil {
		p.vfsClient.CloseIdleConnections()
	}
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
	Conditions         map[string]bool             `json:"conditions,omitempty"`
	BlockSlots         map[string][]DocxBlockSpec  `json:"block_slots,omitempty"`
	AppendBlocks       []DocxBlockSpec             `json:"append_blocks,omitempty"`
	ReplaceBody        bool                        `json:"replace_body,omitempty"`
}

type renderXLSXInput struct {
	Filename           string          `json:"filename,omitempty"`
	Title              string          `json:"title,omitempty"`
	Creator            string          `json:"creator,omitempty"`
	Sheets             []XLSXSheetSpec `json:"sheets"`
	TemplateBase64     string          `json:"template_base64,omitempty"`
	ContentBase64      string          `json:"content_base64,omitempty"`
	VFSStreamURL       string          `json:"vfs_stream_url,omitempty"`
	VFSOutputURL       string          `json:"vfs_output_url,omitempty"`
	OutputVFSStreamURL string          `json:"output_vfs_stream_url,omitempty"`
	ExpectedSHA256     string          `json:"expected_sha256,omitempty"`
	PluginToken        string          `json:"plugin_token,omitempty"`
	IncludeBase64      bool            `json:"include_base64,omitempty"`
}

type extractWorkbookIRInput struct {
	Filename         string `json:"filename,omitempty"`
	ContentBase64    string `json:"content_base64,omitempty"`
	VFSStreamURL     string `json:"vfs_stream_url,omitempty"`
	PluginToken      string `json:"plugin_token,omitempty"`
	MaxRowsPerSheet  int    `json:"max_rows_per_sheet,omitempty"`
	EvaluateFormulas *bool  `json:"evaluate_formulas,omitempty"`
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

type fillPPTXTemplateInput struct {
	Filename           string              `json:"filename,omitempty"`
	OutputFilename     string              `json:"output_filename,omitempty"`
	ContentBase64      string              `json:"content_base64,omitempty"`
	VFSStreamURL       string              `json:"vfs_stream_url,omitempty"`
	VFSOutputURL       string              `json:"vfs_output_url,omitempty"`
	OutputVFSStreamURL string              `json:"output_vfs_stream_url,omitempty"`
	ExpectedSHA256     string              `json:"expected_sha256,omitempty"`
	PluginToken        string              `json:"plugin_token,omitempty"`
	IncludeBase64      bool                `json:"include_base64,omitempty"`
	AccentColor        string              `json:"accent_color,omitempty"`
	Values             map[string]any      `json:"values,omitempty"`
	AppendSlides       []PPTXCardSlideSpec `json:"append_slides,omitempty"`
}

type renderPDFTypstInput struct {
	Filename           string           `json:"filename,omitempty"`
	Title              string           `json:"title,omitempty"`
	Subtitle           string           `json:"subtitle,omitempty"`
	Author             string           `json:"author,omitempty"`
	HeaderText         string           `json:"header_text,omitempty"`
	FooterText         string           `json:"footer_text,omitempty"`
	PageSize           string           `json:"page_size,omitempty"`
	AccentColor        string           `json:"accent_color,omitempty"`
	FontFamily         string           `json:"font_family,omitempty"`
	Markdown           string           `json:"markdown,omitempty"`
	DocumentIR         *TypstDocumentIR `json:"document_ir,omitempty"`
	CompileOnlySource  bool             `json:"compile_only_source,omitempty"`
	VFSOutputURL       string           `json:"vfs_output_url,omitempty"`
	OutputVFSStreamURL string           `json:"output_vfs_stream_url,omitempty"`
	ExpectedSHA256     string           `json:"expected_sha256,omitempty"`
	PluginToken        string           `json:"plugin_token,omitempty"`
	IncludeBase64      bool             `json:"include_base64,omitempty"`
}

// --- Wire v2 HTTP Route Handler (/api/v1/ext/routes/ext-office-tools/*) ---

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}
	cleanPath := strings.TrimPrefix(rawPath, "/api/v1/ext/routes/"+p.cfg.Slug)
	cleanPath = strings.TrimPrefix(cleanPath, "/api/v1/ext/routes/"+defaultOfficeToolsSlug)
	if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}
	cleanPath = strings.TrimSuffix(cleanPath, "/")
	if cleanPath == "" {
		cleanPath = "/"
	}

	switch cleanPath {
	case "/healthz":
		if method != http.MethodGet && method != http.MethodHead {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, p.handleHealth(ctx)), nil

	case "/inspect-fidelity", "/v1/inspect-fidelity", "/fidelity/inspect":
		if method != http.MethodPost {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		var in inspectTemplateInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": scrubSecrets(err.Error())}), nil
		}
		token := p.resolveToken(in.PluginToken)
		raw, err := p.loadInputBytes(ctx, in.ContentBase64, in.VFSStreamURL, token)
		if err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": scrubSecrets(err.Error(), token)}), nil
		}
		report, err := InspectOfficeFidelity(raw, in.Filename, p.limits)
		if err != nil {
			return wireclient.JSONResponse(http.StatusUnprocessableEntity, map[string]string{"error": scrubSecrets(err.Error(), token)}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, report), nil

	case "/extract-workbook-ir", "/v1/extract-workbook-ir":
		if method != http.MethodPost {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		var in extractWorkbookIRInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": scrubSecrets(err.Error())}), nil
		}
		token := p.resolveToken(in.PluginToken)
		raw, err := p.loadInputBytes(ctx, in.ContentBase64, in.VFSStreamURL, token)
		if err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": scrubSecrets(err.Error(), token)}), nil
		}
		evalFormulas := true
		if in.EvaluateFormulas != nil {
			evalFormulas = *in.EvaluateFormulas
		}
		env, err := ExtractWorkbookIR(raw, ExtractWorkbookOptions{
			Filename:         in.Filename,
			MaxRowsPerSheet:  in.MaxRowsPerSheet,
			EvaluateFormulas: evalFormulas,
		}, p.limits)
		if err != nil {
			return wireclient.JSONResponse(http.StatusUnprocessableEntity, map[string]string{"error": scrubSecrets(err.Error(), token)}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, env), nil

	case "/render-pdf-typst", "/v1/render-pdf-typst":
		if method != http.MethodPost {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		res, rpcErr := p.handleRenderPDFTypst(ctx, req.Body)
		if rpcErr != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": scrubSecrets(rpcErr.Error())}), nil
		}
		if res.IsError {
			return wireclient.JSONResponse(http.StatusUnprocessableEntity, map[string]string{"error": res.Content}), nil
		}
		var payload any
		_ = json.Unmarshal(res.Data, &payload)
		return wireclient.JSONResponse(http.StatusOK, payload), nil

	case "/render-preset-doc", "/v1/render-preset-doc":
		if method != http.MethodPost {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		res, rpcErr := p.handleRenderPresetDoc(ctx, req.Body)
		if rpcErr != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": scrubSecrets(rpcErr.Error())}), nil
		}
		if res.IsError {
			return wireclient.JSONResponse(http.StatusUnprocessableEntity, map[string]string{"error": res.Content}), nil
		}
		var payload any
		_ = json.Unmarshal(res.Data, &payload)
		return wireclient.JSONResponse(http.StatusOK, payload), nil

	case "/watermark-pdf", "/v1/watermark-pdf":
		if method != http.MethodPost {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		res, rpcErr := p.handleWatermarkPDF(ctx, req.Body)
		if rpcErr != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": scrubSecrets(rpcErr.Error())}), nil
		}
		if res.IsError {
			return wireclient.JSONResponse(http.StatusUnprocessableEntity, map[string]string{"error": res.Content}), nil
		}
		var payload any
		_ = json.Unmarshal(res.Data, &payload)
		return wireclient.JSONResponse(http.StatusOK, payload), nil

	case "/sign-document", "/v1/sign-document":
		if method != http.MethodPost {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		res, rpcErr := p.handleSignDocument(ctx, req.Body)
		if rpcErr != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": scrubSecrets(rpcErr.Error())}), nil
		}
		if res.IsError {
			return wireclient.JSONResponse(http.StatusUnprocessableEntity, map[string]string{"error": res.Content}), nil
		}
		var payload any
		_ = json.Unmarshal(res.Data, &payload)
		return wireclient.JSONResponse(http.StatusOK, payload), nil

	case "/verify-document", "/v1/verify-document":
		if method != http.MethodPost {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		res, rpcErr := p.handleVerifyDocument(ctx, req.Body)
		if rpcErr != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": scrubSecrets(rpcErr.Error())}), nil
		}
		if res.IsError {
			return wireclient.JSONResponse(http.StatusUnprocessableEntity, map[string]string{"error": res.Content}), nil
		}
		var payload any
		_ = json.Unmarshal(res.Data, &payload)
		return wireclient.JSONResponse(http.StatusOK, payload), nil

	default:
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
	}
}

func (p *Plugin) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case ToolInspectTemplate:
		return p.handleInspectTemplate(ctx, inv.Arguments)
	case ToolInspectFidelity:
		return p.handleInspectFidelity(ctx, inv.Arguments)
	case ToolFillDocxTemplate:
		return p.handleFillDocxTemplate(ctx, inv.Arguments)
	case ToolRenderXLSXReport:
		return p.handleRenderXLSXReport(ctx, inv.Arguments)
	case ToolExtractWorkbookIR:
		return p.handleExtractWorkbookIR(ctx, inv.Arguments)
	case ToolBuildPPTX:
		return p.handleBuildPPTX(ctx, inv.Arguments)
	case ToolFillPPTXTemplate:
		return p.handleFillPPTXTemplate(ctx, inv.Arguments)
	case ToolRenderPDFTypst:
		return p.handleRenderPDFTypst(ctx, inv.Arguments)
	case ToolRenderPresetDoc:
		return p.handleRenderPresetDoc(ctx, inv.Arguments)
	case ToolWatermarkPDF:
		return p.handleWatermarkPDF(ctx, inv.Arguments)
	case ToolSignDocument:
		return p.handleSignDocument(ctx, inv.Arguments)
	case ToolVerifyDocument:
		return p.handleVerifyDocument(ctx, inv.Arguments)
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

func (p *Plugin) handleInspectFidelity(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in inspectTemplateInput
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
	}
	token := p.resolveToken(in.PluginToken)
	raw, err := p.loadInputBytes(ctx, in.ContentBase64, in.VFSStreamURL, token)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}
	report, err := InspectOfficeFidelity(raw, in.Filename, p.limits)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}
	data, _ := json.Marshal(report)
	summary := fmt.Sprintf("Fidelity triage (%s): route=%s score=%d/100 warnings=%d features=%d.",
		report.Format, report.RecommendedRoute, report.Score, len(report.Warnings), len(report.DetectedFeatures))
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
	req.Conditions = in.Conditions
	req.BlockSlots = in.BlockSlots
	req.AppendBlocks = in.AppendBlocks
	req.ReplaceBody = in.ReplaceBody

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

	extra := map[string]any{
		"parts_modified":  stats.PartsModified,
		"replaced_count":  stats.ReplacedCount,
		"tables_expanded": stats.TablesExpanded,
	}
	if stats.ConditionsEvaluated > 0 {
		extra["conditions_evaluated"] = stats.ConditionsEvaluated
	}
	if stats.BlocksInjected > 0 {
		extra["blocks_injected"] = stats.BlocksInjected
	}

	outputURL := firstNonEmpty(in.VFSOutputURL, in.OutputVFSStreamURL)
	payload, err := p.deliverOutput(ctx, outBytes, outName, mimeDocx, outputURL, in.ExpectedSHA256, token, in.IncludeBase64, extra)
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

	var templateBytes []byte
	tmplB64 := firstNonEmpty(in.TemplateBase64, in.ContentBase64)
	if tmplB64 != "" || strings.TrimSpace(in.VFSStreamURL) != "" {
		var err error
		templateBytes, err = p.loadInputBytes(ctx, tmplB64, in.VFSStreamURL, token)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
		}
	}

	outBytes, stats, err := RenderXLSXReport(XLSXReportRequest{
		Title:         in.Title,
		Creator:       in.Creator,
		Sheets:        in.Sheets,
		TemplateBytes: templateBytes,
		ZipLimits:     p.limits,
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

	extra := map[string]any{
		"sheet_count": stats.SheetCount,
		"sheet_names": stats.SheetNames,
		"total_rows":  stats.TotalRows,
	}
	if stats.TemplateUsed {
		extra["template_used"] = true
	}
	if stats.MergesApplied > 0 {
		extra["merges_applied"] = stats.MergesApplied
	}
	if stats.FormulasWritten > 0 {
		extra["formulas_written"] = stats.FormulasWritten
	}
	if stats.PlaceholdersReplaced > 0 {
		extra["placeholders_replaced"] = stats.PlaceholdersReplaced
	}

	outputURL := firstNonEmpty(in.VFSOutputURL, in.OutputVFSStreamURL)
	payload, err := p.deliverOutput(ctx, outBytes, outName, mimeXlsx, outputURL, in.ExpectedSHA256, token, in.IncludeBase64, extra)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}
	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("Rendered %s (%d sheet(s), %d data row(s), %d bytes).", outName, stats.SheetCount, stats.TotalRows, len(outBytes))
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleExtractWorkbookIR(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in extractWorkbookIRInput
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
	}
	token := p.resolveToken(in.PluginToken)
	raw, err := p.loadInputBytes(ctx, in.ContentBase64, in.VFSStreamURL, token)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}
	evalFormulas := true
	if in.EvaluateFormulas != nil {
		evalFormulas = *in.EvaluateFormulas
	}
	env, err := ExtractWorkbookIR(raw, ExtractWorkbookOptions{
		Filename:         in.Filename,
		MaxRowsPerSheet:  in.MaxRowsPerSheet,
		EvaluateFormulas: evalFormulas,
	}, p.limits)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}
	data, _ := json.Marshal(env)
	summary := fmt.Sprintf("Extracted fdb.docir/v2 workbook: %d sheet(s), %d row(s), %d cell(s), %d formula(s), %d merge(s).",
		env.Stats.SheetCount, env.Stats.TotalRows, env.Stats.TotalCells, env.Stats.FormulaCount, env.Stats.MergeCount)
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

func (p *Plugin) handleFillPPTXTemplate(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in fillPPTXTemplateInput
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

	vals := make(map[string]string, len(in.Values))
	for k, v := range in.Values {
		vals[k] = anyToString(v)
	}

	outBytes, stats, err := FillPPTXTemplate(raw, PPTXTemplateFillRequest{
		Values:       vals,
		AppendSlides: in.AppendSlides,
		AccentColor:  in.AccentColor,
	}, p.limits)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}

	outName := strings.TrimSpace(in.OutputFilename)
	if outName == "" {
		outName = strings.TrimSpace(in.Filename)
	}
	if outName == "" {
		outName = "filled-presentation.pptx"
	}
	if !strings.HasSuffix(strings.ToLower(outName), ".pptx") {
		outName += ".pptx"
	}

	outputURL := firstNonEmpty(in.VFSOutputURL, in.OutputVFSStreamURL)
	payload, err := p.deliverOutput(ctx, outBytes, outName, mimePptx, outputURL, in.ExpectedSHA256, token, in.IncludeBase64, map[string]any{
		"parts_modified":  stats.PartsModified,
		"replaced_count":  stats.ReplacedCount,
		"slides_appended": stats.SlidesAppended,
		"total_slides":    stats.TotalSlides,
		"layouts_used":    stats.LayoutsUsed,
	})
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}
	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("Filled %s (%d replacement(s), %d appended slide(s), %d total slides, %d bytes).",
		outName, stats.ReplacedCount, stats.SlidesAppended, stats.TotalSlides, len(outBytes))
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleRenderPDFTypst(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in renderPDFTypstInput
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
	}
	token := p.resolveToken(in.PluginToken)

	res, err := RenderPDFWithTypst(ctx, RenderPDFTypstRequest{
		Title:             in.Title,
		Subtitle:          in.Subtitle,
		Author:            in.Author,
		HeaderText:        in.HeaderText,
		FooterText:        in.FooterText,
		PageSize:          in.PageSize,
		AccentColor:       in.AccentColor,
		FontFamily:        in.FontFamily,
		Markdown:          in.Markdown,
		DocumentIR:        in.DocumentIR,
		CompileOnlySource: in.CompileOnlySource,
	}, p.typstOpts)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}

	outName := strings.TrimSpace(in.Filename)
	if outName == "" {
		outName = "document.pdf"
	}
	if !strings.HasSuffix(strings.ToLower(outName), ".pdf") {
		outName += ".pdf"
	}

	if !res.Compiled {
		payload := map[string]any{
			"filename":            outName,
			"typst_available":     res.TypstAvailable,
			"compiled":            false,
			"typst_source":        res.TypstSource,
			"typst_source_sha256": res.TypstSourceSHA256,
			"install_hint":        res.InstallHint,
		}
		data, _ := json.Marshal(payload)
		summary := fmt.Sprintf("Generated safe Typst source for %s (%d bytes); Typst CLI not installed (graceful fallback).", outName, len(res.TypstSource))
		return &extsdk.ToolResult{Content: summary, Data: data}, nil
	}

	outputURL := firstNonEmpty(in.VFSOutputURL, in.OutputVFSStreamURL)
	payload, err := p.deliverOutput(ctx, res.PDFBytes, outName, mimePDF, outputURL, in.ExpectedSHA256, token, in.IncludeBase64, map[string]any{
		"typst_available":     true,
		"compiled":            true,
		"typst_source":        res.TypstSource,
		"typst_source_sha256": res.TypstSourceSHA256,
	})
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}
	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("Compiled %s via Typst (%d bytes).", outName, len(res.PDFBytes))
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

type renderPresetDocInput struct {
	RenderPresetDocRequest
	VFSOutputURL       string `json:"vfs_output_url,omitempty"`
	OutputVFSStreamURL string `json:"output_vfs_stream_url,omitempty"`
	ExpectedSHA256     string `json:"expected_sha256,omitempty"`
	PluginToken        string `json:"plugin_token,omitempty"`
	IncludeBase64      bool   `json:"include_base64,omitempty"`
}

func (p *Plugin) handleRenderPresetDoc(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in renderPresetDocInput
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
	}
	token := p.resolveToken(in.PluginToken)

	res, err := RenderPresetDocument(ctx, in.RenderPresetDocRequest, p.typstOpts)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}

	payload := map[string]any{
		"preset": res.Preset,
		"format": res.Format,
	}
	if res.TypstSource != "" {
		payload["typst_filename"] = res.TypstFilename
		payload["typst_source"] = res.TypstSource
		payload["typst_source_sha256"] = res.TypstSourceSHA256
	}
	if in.CompilePDF {
		payload["typst_available"] = res.TypstAvailable
		payload["pdf_compiled"] = res.PDFCompiled
		if res.PDFCompiled {
			payload["pdf_filename"] = res.PDFFilename
			payload["pdf_sha256"] = sha256Hex(res.PDFBytes)
			payload["pdf_base64"] = base64.StdEncoding.EncodeToString(res.PDFBytes)
		} else if res.InstallHint != "" {
			payload["install_hint"] = res.InstallHint
		}
	}

	outputURL := firstNonEmpty(in.VFSOutputURL, in.OutputVFSStreamURL)
	if len(res.DocxBytes) > 0 {
		out, err := p.deliverOutput(ctx, res.DocxBytes, res.DocxFilename, mimeDocx, outputURL, in.ExpectedSHA256, token, in.IncludeBase64, payload)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
		}
		out["docx_filename"] = res.DocxFilename
		out["docx_sha256"] = res.DocxSHA256
		out["docx_size_bytes"] = res.DocxSizeBytes
		if b64, ok := out["content_base64"]; ok {
			out["docx_base64"] = b64
		}
		data, _ := json.Marshal(out)
		summary := fmt.Sprintf("Rendered preset %q (%s): docx=%d bytes, typst=%d bytes.", res.Preset, res.Format, res.DocxSizeBytes, len(res.TypstSource))
		return &extsdk.ToolResult{Content: summary, Data: data}, nil
	}

	if outputURL != "" && res.TypstSource != "" {
		out, err := p.deliverOutput(ctx, []byte(res.TypstSource), res.TypstFilename, "text/plain; charset=utf-8", outputURL, in.ExpectedSHA256, token, in.IncludeBase64, payload)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
		}
		data, _ := json.Marshal(out)
		summary := fmt.Sprintf("Rendered preset %q (%s): typst=%d bytes.", res.Preset, res.Format, len(res.TypstSource))
		return &extsdk.ToolResult{Content: summary, Data: data}, nil
	}

	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("Rendered preset %q (%s): typst=%d bytes.", res.Preset, res.Format, len(res.TypstSource))
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

type watermarkPDFInput struct {
	Action             string `json:"action,omitempty"` // "apply" (default) | "extract"
	Filename           string `json:"filename,omitempty"`
	OutputFilename     string `json:"output_filename,omitempty"`
	ContentBase64      string `json:"content_base64,omitempty"`
	VFSStreamURL       string `json:"vfs_stream_url,omitempty"`
	VFSOutputURL       string `json:"vfs_output_url,omitempty"`
	OutputVFSStreamURL string `json:"output_vfs_stream_url,omitempty"`
	ExpectedSHA256     string `json:"expected_sha256,omitempty"`
	PluginToken        string `json:"plugin_token,omitempty"`
	IncludeBase64      bool   `json:"include_base64,omitempty"`
	VisibleText        string `json:"visible_text,omitempty"`
	TenantID           string `json:"tenant_id,omitempty"`
	UserID             string `json:"user_id,omitempty"`
	DocumentID         string `json:"document_id,omitempty"`
	Label              string `json:"label,omitempty"`
	Secret             string `json:"secret,omitempty"`
	IssuedAt           string `json:"issued_at,omitempty"`
}

func (p *Plugin) handleWatermarkPDF(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in watermarkPDFInput
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
	}
	token := p.resolveToken(in.PluginToken)
	raw, err := p.loadInputBytes(ctx, in.ContentBase64, in.VFSStreamURL, token)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token, in.Secret), IsError: true}, nil
	}

	action := strings.ToLower(strings.TrimSpace(in.Action))
	if action == "extract" {
		rec, err := ExtractPDFBlindWatermark(raw, in.Secret)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token, in.Secret), IsError: true}, nil
		}
		data, _ := json.Marshal(map[string]any{
			"found":           true,
			"blind_watermark": rec,
		})
		summary := fmt.Sprintf("Extracted PDF blind watermark (algorithm=%s, verified=%v).", rec.Algorithm, rec.Verified)
		return &extsdk.ToolResult{Content: summary, Data: data}, nil
	}

	res, err := WatermarkPDF(raw, PDFWatermarkRequest{
		VisibleText: in.VisibleText,
		TenantID:    in.TenantID,
		UserID:      in.UserID,
		DocumentID:  in.DocumentID,
		Label:       in.Label,
		Secret:      in.Secret,
		IssuedAt:    in.IssuedAt,
	})
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token, in.Secret), IsError: true}, nil
	}

	outName := firstNonEmpty(in.OutputFilename, in.Filename, "watermarked.pdf")
	if !strings.HasSuffix(strings.ToLower(outName), ".pdf") {
		outName += ".pdf"
	}

	extra := map[string]any{
		"source_sha256":       res.SourceSHA256,
		"original_size_bytes": res.OriginalSizeBytes,
		"original_preserved":  res.OriginalPreserved,
		"visible_applied":     res.VisibleApplied,
		"pages_watermarked":   res.PagesWatermarked,
		"blind_watermark":     res.BlindWatermark,
	}
	if res.VisibleNote != "" {
		extra["visible_note"] = res.VisibleNote
	}

	outputURL := firstNonEmpty(in.VFSOutputURL, in.OutputVFSStreamURL)
	payload, err := p.deliverOutput(ctx, res.PDFBytes, outName, mimePDF, outputURL, in.ExpectedSHA256, token, in.IncludeBase64, extra)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token, in.Secret), IsError: true}, nil
	}
	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("Watermarked %s via ISO 32000 incremental update (%d -> %d bytes, visible=%v, pages=%d).",
		outName, res.OriginalSizeBytes, res.OutputSizeBytes, res.VisibleApplied, res.PagesWatermarked)
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

type signDocumentInput struct {
	Filename           string `json:"filename,omitempty"`
	MimeType           string `json:"mime_type,omitempty"`
	ContentBase64      string `json:"content_base64,omitempty"`
	VFSStreamURL       string `json:"vfs_stream_url,omitempty"`
	VFSOutputURL       string `json:"vfs_output_url,omitempty"`
	OutputVFSStreamURL string `json:"output_vfs_stream_url,omitempty"`
	ExpectedSHA256     string `json:"expected_sha256,omitempty"`
	PluginToken        string `json:"plugin_token,omitempty"`
	IncludeBase64      bool   `json:"include_base64,omitempty"`
	Signer             string `json:"signer,omitempty"`
	Reason             string `json:"reason,omitempty"`
	PrivateKeyBase64   string `json:"private_key_base64,omitempty"`
	EmbedInPDF         bool   `json:"embed_in_pdf,omitempty"`
	SignedAt           string `json:"signed_at,omitempty"`
}

func (p *Plugin) handleSignDocument(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in signDocumentInput
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
	}
	token := p.resolveToken(in.PluginToken)
	raw, err := p.loadInputBytes(ctx, in.ContentBase64, in.VFSStreamURL, token)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token, in.PrivateKeyBase64), IsError: true}, nil
	}

	res, err := SignDocument(raw, SignDocumentRequest{
		Filename:         in.Filename,
		MimeType:         in.MimeType,
		Signer:           in.Signer,
		Reason:           in.Reason,
		PrivateKeyBase64: in.PrivateKeyBase64,
		EmbedInPDF:       in.EmbedInPDF,
		SignedAt:         in.SignedAt,
	})
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token, in.PrivateKeyBase64), IsError: true}, nil
	}

	extra := map[string]any{
		"seal":                res.Envelope,
		"seal_filename":       res.SealFilename,
		"seal_json":           string(res.SealJSON),
		"key_id":              res.KeyID,
		"public_key_base64":   res.PublicKeyBase64,
		"ephemeral_key":       res.EphemeralKey,
		"original_sha256":     res.OriginalSHA256,
		"original_size_bytes": res.OriginalSizeBytes,
		"embedded_in_pdf":     res.EmbeddedInPDF,
	}

	outputURL := firstNonEmpty(in.VFSOutputURL, in.OutputVFSStreamURL)
	if res.EmbeddedInPDF {
		pdfName := firstNonEmpty(in.Filename, "sealed.pdf")
		if !strings.HasSuffix(strings.ToLower(pdfName), ".pdf") {
			pdfName += ".pdf"
		}
		extra["embedded_pdf_sha256"] = res.EmbeddedPDFSHA256
		extra["embedded_pdf_size_bytes"] = res.EmbeddedPDFSize
		extra["original_preserved"] = res.OriginalPreserved
		extra["embedded_byte_range_end"] = res.EmbeddedByteRangeTo
		payload, err := p.deliverOutput(ctx, res.EmbeddedPDFBytes, pdfName, mimePDF, outputURL, in.ExpectedSHA256, token, in.IncludeBase64, extra)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token, in.PrivateKeyBase64), IsError: true}, nil
		}
		data, _ := json.Marshal(payload)
		summary := fmt.Sprintf("Signed %s with Ed25519 key %s and embedded ISO 32000 /FDBaseSeal (%d bytes).", pdfName, res.KeyID, res.EmbeddedPDFSize)
		return &extsdk.ToolResult{Content: summary, Data: data}, nil
	}

	payload, err := p.deliverOutput(ctx, res.SealJSON, res.SealFilename, mimeJSON, outputURL, in.ExpectedSHA256, token, in.IncludeBase64, extra)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token, in.PrivateKeyBase64), IsError: true}, nil
	}
	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("Signed %s with Ed25519 key %s (sha256=%s).", firstNonEmpty(in.Filename, "document"), res.KeyID, res.OriginalSHA256[:12])
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

type verifyDocumentInput struct {
	Filename                string                `json:"filename,omitempty"`
	ContentBase64           string                `json:"content_base64,omitempty"`
	VFSStreamURL            string                `json:"vfs_stream_url,omitempty"`
	PluginToken             string                `json:"plugin_token,omitempty"`
	Seal                    *DocumentSealEnvelope `json:"seal,omitempty"`
	SealJSONBase64          string                `json:"seal_json_base64,omitempty"`
	SealJSON                string                `json:"seal_json,omitempty"`
	ExpectedPublicKeyBase64 string                `json:"expected_public_key_base64,omitempty"`
	WatermarkSecret         string                `json:"watermark_secret,omitempty"`
}

func (p *Plugin) handleVerifyDocument(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in verifyDocumentInput
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
	}
	token := p.resolveToken(in.PluginToken)
	raw, err := p.loadInputBytes(ctx, in.ContentBase64, in.VFSStreamURL, token)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token, in.WatermarkSecret), IsError: true}, nil
	}

	var sealBytes []byte
	if strings.TrimSpace(in.SealJSONBase64) != "" {
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(in.SealJSONBase64))
		if err != nil {
			return &extsdk.ToolResult{Content: "invalid seal_json_base64", IsError: true}, nil
		}
		sealBytes = decoded
	} else if strings.TrimSpace(in.SealJSON) != "" {
		sealBytes = []byte(in.SealJSON)
	}

	res, err := VerifyDocument(raw, VerifyDocumentRequest{
		SealJSON:                sealBytes,
		Seal:                    in.Seal,
		ExpectedPublicKeyBase64: in.ExpectedPublicKeyBase64,
		WatermarkSecret:         in.WatermarkSecret,
	})
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token, in.WatermarkSecret), IsError: true}, nil
	}

	data, _ := json.Marshal(res)
	summary := fmt.Sprintf("Document verification (%s): valid=%v hash_match=%v sig_valid=%v errors=%d.",
		res.Mode, res.Valid, res.HashMatch, res.SignatureValid, len(res.Errors))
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
		data, err := p.vfsClient.GetBytes(ctx, vfsStreamURL, token, p.limits.MaxArchiveBytes)
		if err != nil {
			if strings.Contains(err.Error(), "exceeds max") {
				return nil, fmt.Errorf("%w: %v", ErrZipBomb, err)
			}
			return nil, err
		}
		return data, nil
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
		extraHdrs := map[string]string{}
		if exp := strings.TrimSpace(expectedSHA256); exp != "" {
			extraHdrs["X-Expected-SHA256"] = exp
		}
		if err := p.vfsClient.PutBytes(ctx, vfsOutputURL, token, mimeType, outBytes, extraHdrs); err != nil {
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
