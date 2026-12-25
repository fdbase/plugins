package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultCaptureSlug      = "ext-ambient-capture"
	defaultMaxInputBytes    = 512 * 1024
	defaultMinMarginPct     = 15.0
	defaultCompanyNameEN    = "FDBase Trading Co., Ltd."
	defaultCompanyNameZH    = "星核商贸有限公司"
	defaultFallbackCurrency = "CNY"

	ToolCaptureIngest       = "capture.ingest"
	ToolCaptureListDrafts   = "capture.list_drafts"
	ToolCaptureConfirmDraft = "capture.confirm_draft"
	ToolCaptureRejectDraft  = "capture.reject_draft"
	ToolCaptureRenderQuote  = "capture.render_quote"
	ToolCaptureWeeklyReport = "capture.weekly_report"
)

// Config configures the ext-ambient-capture plugin.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	HeartbeatInterval time.Duration
	CompanyName       string
	CompanyNameZH     string
	DefaultCurrency   string
	MinMarginPct      float64
	HasMinMarginPct   bool // true if caller explicitly set MinMarginPct (including 0)
	StorePath         string
	MaxInputBytes     int
	Now               func() time.Time
}

// Plugin serves the 6 capture/draft/quote/report tools and HTTP routes over FDBase ext/wire v2.
type Plugin struct {
	cfg      Config
	manifest *extsdk.ManifestV2
	client   *wireclient.Client
	store    *DraftStore
	now      func() time.Time
}

// NewPlugin validates the embedded manifest and initializes the plugin and draft store.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded capture manifest: %w", err)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-ambient-capture must declare empty egressDomains (offline plugin)")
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
	if strings.TrimSpace(cfg.CompanyName) == "" {
		cfg.CompanyName = defaultCompanyNameEN
	}
	if strings.TrimSpace(cfg.CompanyNameZH) == "" {
		cfg.CompanyNameZH = defaultCompanyNameZH
	}
	cfg.DefaultCurrency = normalizeCurrency(cfg.DefaultCurrency, defaultFallbackCurrency)
	if !cfg.HasMinMarginPct && cfg.MinMarginPct == 0 {
		cfg.MinMarginPct = defaultMinMarginPct
	}
	if cfg.MinMarginPct < 0 || cfg.MinMarginPct > 95 {
		return nil, fmt.Errorf("min_margin_pct must be within [0, 95], got %.2f", cfg.MinMarginPct)
	}
	if cfg.MaxInputBytes <= 0 {
		cfg.MaxInputBytes = defaultMaxInputBytes
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	store, err := NewDraftStore(StoreConfig{
		StorePath:       cfg.StorePath,
		CompanyName:     cfg.CompanyName,
		CompanyNameZH:   cfg.CompanyNameZH,
		DefaultCurrency: cfg.DefaultCurrency,
		MinMarginPct:    cfg.MinMarginPct,
		Now:             cfg.Now,
	})
	if err != nil {
		return nil, fmt.Errorf("init draft store: %w", err)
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
			"cap.capture.autofill/v1",
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodHTTPInvoke,
			wireclient.MethodPluginHealth,
		},
	})

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		total, pending, confirmed, rejected := p.store.Stats()
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   fmt.Sprintf("拍照语音自动录单引擎就绪 (草稿 %d / 已确认 %d / 已驳回 %d / 总计 %d)", pending, confirmed, rejected, total),
			CheckedAt: p.now().UTC(),
		}
	}).HandleTools(CaptureToolSpecs(cfg.Slug), p.executeTool).
		HandleHTTP(p.handleWireHTTP)

	return p, nil
}

// CaptureToolSpecs returns the 6 standardized ToolSpecs registered by ext-ambient-capture.
func CaptureToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = defaultCaptureSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolCaptureIngest,
			Title:          "Capture & Extract Order Draft",
			Description:    "Extract customer name, contact info, currency, delivery date, line items, and totals from an email, voice transcript, OCR slip text, or chat forward, and run pre-checks for missing fields, math mismatches, and low gross margin.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"source_type", "raw_text"},
				"properties": map[string]any{
					"source_type":      map[string]any{"type": "string", "enum": []string{SourceTypeEmail, SourceTypeVoiceTranscript, SourceTypeOCRText, SourceTypeChatForward}},
					"raw_text":         map[string]any{"type": "string", "description": "Raw text from an order email, voice transcript, OCR scan, or forwarded chat."},
					"owner":            map[string]any{"type": "string", "description": "Salesperson or operator name/ID owning this order draft."},
					"source_ref":       map[string]any{"type": "string", "description": "Optional external message ID, filename, or link reference."},
					"default_currency": map[string]any{"type": "string", "description": "Fallback currency code (e.g. CNY, USD, EUR)."},
					"min_margin_pct":   map[string]any{"type": "number", "description": "Optional per-request gross margin alert threshold (%)."},
					"cost_catalog":     map[string]any{"type": "object", "description": "Optional map of SKU or product name to unit cost in integer cents."},
					"idempotency_key":  map[string]any{"type": "string", "description": "Optional idempotency key to prevent duplicate drafts on retry."},
					"notes":            map[string]any{"type": "string", "description": "Optional remarks attached to the draft."},
				},
			},
		},
		{
			Name:           ToolCaptureListDrafts,
			Title:          "List Order Drafts",
			Description:    "List and filter order drafts by status (pending, confirmed, rejected, all), owner, source type, or customer name.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"status":      map[string]any{"type": "string", "enum": []string{"all", DraftStatusPending, DraftStatusConfirmed, DraftStatusRejected}},
					"owner":       map[string]any{"type": "string"},
					"source_type": map[string]any{"type": "string", "enum": []string{SourceTypeEmail, SourceTypeVoiceTranscript, SourceTypeOCRText, SourceTypeChatForward}},
					"customer":    map[string]any{"type": "string", "description": "Case-insensitive customer name substring filter."},
					"limit":       map[string]any{"type": "integer", "minimum": 1, "maximum": 200},
					"offset":      map[string]any{"type": "integer", "minimum": 0},
				},
			},
		},
		{
			Name:           ToolCaptureConfirmDraft,
			Title:          "Confirm Draft & Generate Docs",
			Description:    "Idempotently confirm a pending order draft (with optional manual patch) and immediately generate: (1) bilingual Markdown & HTML quotation, (2) pending-settlement reconciliation JSON, and (3) updated weekly work report.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"draft_id"},
				"properties": map[string]any{
					"draft_id":        map[string]any{"type": "string"},
					"confirmed_by":    map[string]any{"type": "string"},
					"patch":           map[string]any{"type": "object", "description": "Optional manual corrections to customer, contact, delivery_date, currency, items, or notes."},
					"force":           map[string]any{"type": "boolean", "description": "Override math/margin pre-check errors after manual verification."},
					"language":        map[string]any{"type": "string", "enum": []string{QuoteLangBilingual, QuoteLangZH, QuoteLangEN}},
					"company_name":    map[string]any{"type": "string"},
					"company_name_zh": map[string]any{"type": "string"},
					"valid_days":      map[string]any{"type": "integer", "minimum": 1, "maximum": 365},
				},
			},
		},
		{
			Name:           ToolCaptureRejectDraft,
			Title:          "Reject Order Draft",
			Description:    "Idempotently reject a pending order draft with a clear reason.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"draft_id", "reason"},
				"properties": map[string]any{
					"draft_id":    map[string]any{"type": "string"},
					"rejected_by": map[string]any{"type": "string"},
					"reason":      map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolCaptureRenderQuote,
			Title:          "Render Bilingual Quotation",
			Description:    "Generate a clean Markdown and print-ready HTML quotation/confirmation sheet with company letterhead from any draft or confirmed order.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"draft_id"},
				"properties": map[string]any{
					"draft_id":        map[string]any{"type": "string"},
					"language":        map[string]any{"type": "string", "enum": []string{QuoteLangBilingual, QuoteLangZH, QuoteLangEN}},
					"company_name":    map[string]any{"type": "string"},
					"company_name_zh": map[string]any{"type": "string"},
					"valid_days":      map[string]any{"type": "integer", "minimum": 1, "maximum": 365},
				},
			},
		},
		{
			Name:           ToolCaptureWeeklyReport,
			Title:          "Generate Weekly Work Report",
			Description:    "Aggregate confirmed orders by ISO week and optional salesperson into structured currency totals, top products, and a ready-to-share Markdown weekly work report.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"week":  map[string]any{"type": "string", "description": "Target ISO week (e.g. 2026-W20). Defaults to current week."},
					"date":  map[string]any{"type": "string", "description": "Alternative target date (YYYY-MM-DD) inside the desired week."},
					"owner": map[string]any{"type": "string", "description": "Optional salesperson filter; omit for team-wide report."},
				},
			},
		},
	}
}

// Run starts the ext/wire v2 session until ctx is canceled.
func (p *Plugin) Run(ctx context.Context) error {
	defer p.Close()
	err := p.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close releases plugin resources (no-op for local store, kept for lifecycle parity).
func (p *Plugin) Close() {}

// Ready returns a channel closed once plugin.register succeeds.
func (p *Plugin) Ready() <-chan struct{} { return p.client.Ready() }

// ManifestV2 returns the validated embedded ManifestV2.
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 { return p.manifest }

// Dispatch exposes direct ext/wire v2 JSON-RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

func (p *Plugin) executeTool(_ context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case ToolCaptureIngest:
		var in IngestInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token)}
		}
		if len(in.RawText) > p.cfg.MaxInputBytes {
			return &extsdk.ToolResult{
				Content: fmt.Sprintf("输入内容过大（%d 字节），超过单次上限 %d 字节。", len(in.RawText), p.cfg.MaxInputBytes),
				IsError: true,
			}, nil
		}
		out, err := p.store.Ingest(in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token), IsError: true}, nil
		}
		data, _ := json.Marshal(out)
		summary := fmt.Sprintf("已生成待确认草稿 %s（客户：%s，明细 %d 项，合计 %s，提醒 %d 条）。",
			out.Draft.ID, fallbackStr(out.Draft.CustomerName, "待补充"), len(out.Draft.Items), out.Draft.TotalDisplay, len(out.Draft.Alerts))
		return &extsdk.ToolResult{Content: summary, Data: data}, nil

	case ToolCaptureListDrafts:
		var in ListDraftsInput
		if len(inv.Arguments) > 0 {
			if err := json.Unmarshal(inv.Arguments, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token)}
			}
		}
		out := p.store.List(in)
		data, _ := json.Marshal(out)
		summary := fmt.Sprintf("共匹配 %d 条草稿（待确认 %d / 已确认 %d / 已驳回 %d）。",
			out.Total, out.Pending, out.Confirmed, out.Rejected)
		return &extsdk.ToolResult{Content: summary, Data: data}, nil

	case ToolCaptureConfirmDraft:
		var in ConfirmDraftInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token)}
		}
		out, err := p.store.Confirm(in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token), IsError: true}, nil
		}
		data, _ := json.Marshal(out)
		summary := fmt.Sprintf("单据 %s（%s）已确认入库，金额 %s；已自动生成报价确认单、待对账明细与本周工作周报。",
			out.Draft.ID, out.Draft.QuoteNo, out.Draft.TotalDisplay)
		return &extsdk.ToolResult{Content: summary, Data: data}, nil

	case ToolCaptureRejectDraft:
		var in RejectDraftInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token)}
		}
		out, err := p.store.Reject(in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token), IsError: true}, nil
		}
		data, _ := json.Marshal(out)
		summary := fmt.Sprintf("草稿 %s 已驳回（原因：%s）。", out.Draft.ID, out.Draft.RejectReason)
		return &extsdk.ToolResult{Content: summary, Data: data}, nil

	case ToolCaptureRenderQuote:
		var in RenderQuoteInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token)}
		}
		out, err := p.store.RenderQuote(in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token), IsError: true}, nil
		}
		data, _ := json.Marshal(out)
		summary := fmt.Sprintf("已生成报价单 %s（语言：%s，有效期至 %s）。", out.QuoteNo, out.Language, out.ValidUntil)
		return &extsdk.ToolResult{Content: summary, Data: data}, nil

	case ToolCaptureWeeklyReport:
		var in WeeklyReportInput
		if len(inv.Arguments) > 0 {
			if err := json.Unmarshal(inv.Arguments, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.Token)}
			}
		}
		out, err := p.store.WeeklyReport(in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.Token), IsError: true}, nil
		}
		data, _ := json.Marshal(out)
		summary := fmt.Sprintf("已生成 %s 工作周报（已确认 %d 单，待确认 %d 单）。", out.Week, out.ConfirmedCount, out.PendingCount)
		return &extsdk.ToolResult{Content: summary, Data: data}, nil

	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown capture tool %q", inv.ToolName),
		}
	}
}

func (p *Plugin) handleWireHTTP(_ context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	cleanPath := "/" + strings.TrimLeft(strings.TrimSpace(req.Path), "/")
	cleanPath = strings.TrimRight(cleanPath, "/")
	if cleanPath == "" {
		cleanPath = "/"
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	q, _ := url.ParseQuery(req.Query)

	switch {
	case cleanPath == "/healthz" && method == http.MethodGet:
		total, pending, confirmed, rejected := p.store.Stats()
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":   true,
			"state":     "ready",
			"plugin":    p.cfg.Slug,
			"version":   p.cfg.Version,
			"total":     total,
			"pending":   pending,
			"confirmed": confirmed,
			"rejected":  rejected,
		}), nil

	case cleanPath == "/ingest" && method == http.MethodPost:
		var in IngestInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid ingest payload"}), nil
		}
		if len(in.RawText) > p.cfg.MaxInputBytes {
			return wireclient.JSONResponse(http.StatusRequestEntityTooLarge, map[string]string{
				"error": fmt.Sprintf("raw_text exceeds max_input_bytes (%d)", p.cfg.MaxInputBytes),
			}), nil
		}
		if strings.TrimSpace(in.Owner) == "" && strings.TrimSpace(req.Principal.UserID) != "" {
			in.Owner = req.Principal.UserID
		}
		out, err := p.store.Ingest(in)
		if err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": scrubSecrets(err.Error(), p.cfg.Token)}), nil
		}
		status := http.StatusCreated
		if out.Idempotent {
			status = http.StatusOK
		}
		return wireclient.JSONResponse(status, out), nil

	case cleanPath == "/drafts" && method == http.MethodGet:
		limit, _ := strconv.Atoi(q.Get("limit"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		out := p.store.List(ListDraftsInput{
			Status:     q.Get("status"),
			Owner:      q.Get("owner"),
			SourceType: q.Get("source_type"),
			Customer:   q.Get("customer"),
			Limit:      limit,
			Offset:     offset,
		})
		return wireclient.JSONResponse(http.StatusOK, out), nil

	case cleanPath == "/reports/weekly" && (method == http.MethodGet || method == http.MethodPost):
		var in WeeklyReportInput
		if method == http.MethodPost && len(req.Body) > 0 {
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid weekly report payload"}), nil
			}
		}
		if in.Week == "" {
			in.Week = q.Get("week")
		}
		if in.Date == "" {
			in.Date = q.Get("date")
		}
		if in.Owner == "" {
			in.Owner = q.Get("owner")
		}
		rep, err := p.store.WeeklyReport(in)
		if err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": scrubSecrets(err.Error(), p.cfg.Token)}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, rep), nil

	case strings.HasPrefix(cleanPath, "/drafts/"):
		rest := strings.TrimPrefix(cleanPath, "/drafts/")
		parts := strings.Split(rest, "/")
		draftID := strings.TrimSpace(parts[0])
		if draftID == "" || strings.Contains(draftID, "..") {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid draft_id"}), nil
		}

		// GET /drafts/{id}
		if len(parts) == 1 && method == http.MethodGet {
			d, err := p.store.Get(draftID)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token), nil
			}
			return wireclient.JSONResponse(http.StatusOK, d), nil
		}

		// POST /drafts/{id}/confirm
		if len(parts) == 2 && parts[1] == "confirm" && method == http.MethodPost {
			var in ConfirmDraftInput
			if len(req.Body) > 0 {
				if err := json.Unmarshal(req.Body, &in); err != nil {
					return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid confirm payload"}), nil
				}
			}
			in.DraftID = draftID
			if strings.TrimSpace(in.ConfirmedBy) == "" && strings.TrimSpace(req.Principal.UserID) != "" {
				in.ConfirmedBy = req.Principal.UserID
			}
			out, err := p.store.Confirm(in)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token), nil
			}
			return wireclient.JSONResponse(http.StatusOK, out), nil
		}

		// POST /drafts/{id}/reject
		if len(parts) == 2 && parts[1] == "reject" && method == http.MethodPost {
			var in RejectDraftInput
			if len(req.Body) > 0 {
				if err := json.Unmarshal(req.Body, &in); err != nil {
					return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid reject payload"}), nil
				}
			}
			in.DraftID = draftID
			if strings.TrimSpace(in.RejectedBy) == "" && strings.TrimSpace(req.Principal.UserID) != "" {
				in.RejectedBy = req.Principal.UserID
			}
			out, err := p.store.Reject(in)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token), nil
			}
			return wireclient.JSONResponse(http.StatusOK, out), nil
		}

		// GET or POST /drafts/{id}/quote
		if len(parts) == 2 && parts[1] == "quote" && (method == http.MethodGet || method == http.MethodPost) {
			var in RenderQuoteInput
			if method == http.MethodPost && len(req.Body) > 0 {
				if err := json.Unmarshal(req.Body, &in); err != nil {
					return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid quote payload"}), nil
				}
			}
			in.DraftID = draftID
			if in.Language == "" {
				in.Language = q.Get("lang")
			}
			if in.CompanyName == "" {
				in.CompanyName = q.Get("company_name")
			}
			if in.CompanyNameZH == "" {
				in.CompanyNameZH = q.Get("company_name_zh")
			}
			if in.ValidDays == 0 {
				if vd, err := strconv.Atoi(q.Get("valid_days")); err == nil && vd > 0 {
					in.ValidDays = vd
				}
			}
			out, err := p.store.RenderQuote(in)
			if err != nil {
				return httpErrorResponse(err, p.cfg.Token), nil
			}
			return wireclient.JSONResponse(http.StatusOK, out), nil
		}
	}

	return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
}

func httpErrorResponse(err error, secrets ...string) wireclient.HTTPInvokeResult {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, ErrDraftNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrInvalidTransition):
		status = http.StatusConflict
	case errors.Is(err, ErrBlockingRedlines):
		status = http.StatusUnprocessableEntity
	}
	return wireclient.JSONResponse(status, map[string]string{
		"error": scrubSecrets(err.Error(), secrets...),
	})
}

func scrubSecrets(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	return out
}
