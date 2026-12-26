package main

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultPluginSlug        = "ext-office-refinery-pro"
	ToolParseDocument        = "refinery_pro.parse_document"
	ToolVerifyNumbers        = "refinery_pro.verify_numbers"
	ToolHealth               = "refinery_pro.health"
	defaultHeartbeatInterval = 15 * time.Second
)

// Config configures the ext-office-refinery-pro Tier-3 sidecar adapter plugin.
type Config struct {
	Slug                string
	Version             string
	Transport           string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint            string
	SocketPath          string
	Token               string
	HeartbeatInterval   time.Duration
	DefaultEngine       string // "auto" | "xberg" | "docling"
	XbergURL            string
	XbergAPIToken       string
	DoclingURL          string
	DoclingAPIToken     string
	AllowedSidecarHosts string
	AllowedVFSBaseURL   string
	MaxFileBytes        int64
	MaxResponseBytes    int64
	RequestTimeout      time.Duration
	MaxConcurrency      int
	HTTPClient          *http.Client
}

// HealthReport summarizes adapter and Tier-3 sidecar engine readiness.
type HealthReport struct {
	Slug          string                `json:"slug"`
	Version       string                `json:"version"`
	Healthy       bool                  `json:"healthy"`
	DefaultEngine string                `json:"default_engine"`
	Engines       []SidecarEngineHealth `json:"engines"`
	CheckedAt     time.Time             `json:"checked_at"`
}

// Plugin implements ext-office-refinery-pro over FDBase ext/wire v2.
type Plugin struct {
	cfg          Config
	manifest     *extsdk.ManifestV2
	client       *wireclient.Client
	httpClient   *http.Client
	router       *SidecarRouter
	allowedHosts map[string]struct{}
	sem          chan struct{}
}

// NewPlugin validates the embedded manifest and initializes the Tier-3 refinery sidecar adapter.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded refinery-pro manifest: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("validate embedded refinery-pro manifest: %w", err)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-office-refinery-pro must declare empty egressDomains (local/intranet sidecar only)")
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
		cfg.HeartbeatInterval = defaultHeartbeatInterval
	}
	if cfg.MaxFileBytes <= 0 {
		cfg.MaxFileBytes = defaultMaxFileBytes
	}
	if cfg.MaxResponseBytes <= 0 {
		cfg.MaxResponseBytes = defaultMaxResponseBytes
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultRequestTimeout
	}
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = defaultMaxConcurrency
	}
	if strings.TrimSpace(cfg.DefaultEngine) == "" {
		cfg.DefaultEngine = EngineAuto
	}

	allowedHosts := parseHostAllowlist(cfg.AllowedSidecarHosts)
	if strings.TrimSpace(cfg.AllowedVFSBaseURL) != "" {
		if _, err := validateSidecarURL(cfg.AllowedVFSBaseURL, "allowed_vfs_base", allowedHosts); err != nil {
			return nil, err
		}
	}

	hc := newHardenedSidecarHTTPClient(cfg.RequestTimeout, cfg.HTTPClient)
	router, err := NewSidecarRouter(SidecarRouterConfig{
		DefaultEngine:    cfg.DefaultEngine,
		XbergURL:         cfg.XbergURL,
		XbergToken:       cfg.XbergAPIToken,
		DoclingURL:       cfg.DoclingURL,
		DoclingToken:     cfg.DoclingAPIToken,
		AllowedHosts:     allowedHosts,
		MaxResponseBytes: cfg.MaxResponseBytes,
		HTTPClient:       hc,
	})
	if err != nil {
		return nil, fmt.Errorf("init sidecar router: %w", err)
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
		cfg:          cfg,
		manifest:     &mCopy,
		httpClient:   hc,
		router:       router,
		allowedHosts: allowedHosts,
		sem:          make(chan struct{}, cfg.MaxConcurrency),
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
			"cap.office.refinery_pro/v1",
			"cap.office.refinery/v2",
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodHTTPInvoke,
			wireclient.MethodPluginHealth,
		},
	})

	p.client.
		HandleHealth(p.handleWireHealth).
		HandleHTTP(p.handleWireHTTP).
		HandleTools(RefineryProToolSpecs(cfg.Slug), p.executeTool)

	return p, nil
}

// RefineryProToolSpecs returns the 3 AI Agent ToolSpecs registered by ext-office-refinery-pro.
func RefineryProToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = defaultPluginSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolParseDocument,
			Title:          "Parse Document via Tier-3 Sidecar (Xberg / Docling)",
			Description:    "Send a complex PDF, scanned image, or multi-merge table document to local/intranet Kreuzberg/Xberg (MIT) or IBM Docling (MIT) containers, returning normalized fdb.docir/v2, .fdbdoc.md, and ADR-0007 deterministic numeric_integrity verification.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"filename"},
				"properties": map[string]any{
					"filename":       map[string]any{"type": "string", "description": "Document filename with supported extension (e.g. scanned-contract.pdf)."},
					"content_base64": map[string]any{"type": "string", "description": "Base64-encoded document bytes."},
					"vfs_stream_url": map[string]any{"type": "string", "description": "FDBase scoped VFS stream GET URL (loopback/intranet only)."},
					"plugin_token":   map[string]any{"type": "string", "description": "Optional X-FDBase-Plugin-Token override for VFS fetch."},
					"engine":         map[string]any{"type": "string", "enum": []string{EngineAuto, EngineXberg, EngineDocling}, "description": "Routing override: auto (default), xberg, or docling."},
					"prefer_tables":  map[string]any{"type": "boolean", "description": "When true under engine=auto, prefers IBM Docling TableFormer."},
					"enable_ocr":     map[string]any{"type": "boolean", "description": "Enable OCR pass for scanned PDFs/images."},
					"language":       map[string]any{"type": "string", "description": "Optional OCR language hint (e.g. chi_sim+eng)."},
					"reference_text": map[string]any{"type": "string", "description": "Optional coarse raw text to cross-check against refined Markdown with the ADR-0007 numeric zero-tampering guard."},
				},
			},
		},
		{
			Name:           ToolVerifyNumbers,
			Title:          "Verify Numeric Zero-Tampering Integrity (ADR-0007)",
			Description:    "Deterministically extract and compare monetary amounts, percentages, dates, and clause numbers between raw source text and refined Markdown, outputting numeric_integrity {passed, missing_numbers, added_numbers} for 3-second human confirmation cards.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"source_text", "refined_text"},
				"properties": map[string]any{
					"source_text":  map[string]any{"type": "string", "description": "Original raw/coarse extracted document text."},
					"refined_text": map[string]any{"type": "string", "description": "Refined Markdown or washed document text to verify."},
				},
			},
		},
		{
			Name:           ToolHealth,
			Title:          "Check Tier-3 Refinery Sidecar Health",
			Description:    "Probe readiness and latency of configured Kreuzberg/Xberg (MIT) and IBM Docling (MIT) Tier-3 sidecar containers.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}
}

// Run starts the Wire v2 sidecar session.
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

// Dispatch exposes direct wire v2 RPC dispatch for unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

// ProbeHealth checks sidecar engine availability and returns a structured HealthReport.
func (p *Plugin) ProbeHealth(ctx context.Context) HealthReport {
	engines := p.router.Health(ctx)
	anyConfigured := false
	anyHealthy := false
	for _, e := range engines {
		if e.Configured {
			anyConfigured = true
		}
		if e.Healthy {
			anyHealthy = true
		}
	}
	// If no remote sidecars are configured, the adapter itself (numeric verifier + router) is ready;
	// if sidecars are configured, report healthy when at least one engine responds OK.
	healthy := !anyConfigured || anyHealthy
	return HealthReport{
		Slug:          p.cfg.Slug,
		Version:       p.cfg.Version,
		Healthy:       healthy,
		DefaultEngine: p.cfg.DefaultEngine,
		Engines:       engines,
		CheckedAt:     time.Now().UTC(),
	}
}

func (p *Plugin) handleWireHealth(ctx context.Context) extsdk.HealthStatus {
	rep := p.ProbeHealth(ctx)
	state := "ready"
	msg := "ext-office-refinery-pro ready"
	if !rep.Healthy {
		state = "degraded"
		msg = "ext-office-refinery-pro configured tier-3 sidecars unreachable"
	}
	details := map[string]string{
		"slug":           p.cfg.Slug,
		"version":        p.cfg.Version,
		"default_engine": p.cfg.DefaultEngine,
	}
	for _, e := range rep.Engines {
		val := "unconfigured"
		if e.Configured {
			if e.Healthy {
				val = "healthy"
			} else {
				val = "unhealthy"
			}
		}
		details[e.Engine+"_status"] = val
	}
	return extsdk.HealthStatus{
		Healthy:   rep.Healthy,
		State:     state,
		Message:   msg,
		CheckedAt: rep.CheckedAt,
		Details:   details,
	}
}

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}
	cleanPath := strings.TrimPrefix(rawPath, "/api/v1/ext/routes/"+p.cfg.Slug)
	cleanPath = strings.TrimPrefix(cleanPath, "/api/v1/ext/routes/"+defaultPluginSlug)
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
		rep := p.ProbeHealth(ctx)
		code := http.StatusOK
		if !rep.Healthy {
			code = http.StatusServiceUnavailable
		}
		return wireclient.JSONResponse(code, rep), nil

	case "/parse", "/v1/parse":
		if method != http.MethodPost {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		res, rpcErr := p.handleParseDocument(ctx, req.Body)
		if rpcErr != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": scrubSecrets(rpcErr.Error())}), nil
		}
		if res.IsError {
			return wireclient.JSONResponse(http.StatusUnprocessableEntity, map[string]string{"error": res.Content}), nil
		}
		var payload any
		_ = json.Unmarshal(res.Data, &payload)
		return wireclient.JSONResponse(http.StatusOK, payload), nil

	case "/verify-numbers", "/v1/verify-numbers":
		if method != http.MethodPost {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		res, rpcErr := p.handleVerifyNumbers(req.Body)
		if rpcErr != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": scrubSecrets(rpcErr.Error())}), nil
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
	case ToolParseDocument:
		return p.handleParseDocument(ctx, inv.Arguments)
	case ToolVerifyNumbers:
		return p.handleVerifyNumbers(inv.Arguments)
	case ToolHealth:
		return p.handleHealthTool(ctx)
	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown refinery_pro tool %q", inv.ToolName),
		}
	}
}

type parseDocumentInput struct {
	Filename      string `json:"filename"`
	ContentBase64 string `json:"content_base64,omitempty"`
	VFSStreamURL  string `json:"vfs_stream_url,omitempty"`
	PluginToken   string `json:"plugin_token,omitempty"`
	Engine        string `json:"engine,omitempty"`
	PreferTables  bool   `json:"prefer_tables,omitempty"`
	EnableOCR     bool   `json:"enable_ocr,omitempty"`
	Language      string `json:"language,omitempty"`
	ReferenceText string `json:"reference_text,omitempty"`
}

func (p *Plugin) handleParseDocument(ctx context.Context, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in parseDocumentInput
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
	}
	if strings.TrimSpace(in.Filename) == "" {
		return &extsdk.ToolResult{Content: "filename is required", IsError: true}, nil
	}
	token := strings.TrimSpace(in.PluginToken)
	if token == "" {
		token = p.cfg.Token
	}

	// Acquire bounded concurrency slot.
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return &extsdk.ToolResult{Content: "request canceled while waiting for concurrency slot", IsError: true}, nil
	}

	rawBytes, err := p.loadInputBytes(ctx, in.ContentBase64, in.VFSStreamURL, token)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token), IsError: true}, nil
	}

	res, err := p.router.Parse(ctx, in.Filename, rawBytes, ParseDocumentOptions{
		Engine:        in.Engine,
		PreferTables:  in.PreferTables,
		EnableOCR:     in.EnableOCR,
		Language:      in.Language,
		ReferenceText: in.ReferenceText,
	})
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), token, p.cfg.XbergAPIToken, p.cfg.DoclingAPIToken), IsError: true}, nil
	}

	data, _ := json.Marshal(res)
	summary := fmt.Sprintf("Parsed %s via %s (%d page(s), %d table(s), numeric_integrity.passed=%v).",
		res.Filename, res.Engine, res.PageCount, res.TableCount, res.NumericIntegrity.Passed)
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

type verifyNumbersInput struct {
	SourceText  string `json:"source_text"`
	RefinedText string `json:"refined_text"`
}

func (p *Plugin) handleVerifyNumbers(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in verifyNumbersInput
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
	}
	report := VerifyNumericIntegrity(in.SourceText, in.RefinedText)
	data, _ := json.Marshal(map[string]any{
		"numeric_integrity": report,
	})
	return &extsdk.ToolResult{Content: report.Summary, Data: data}, nil
}

func (p *Plugin) handleHealthTool(ctx context.Context) (*extsdk.ToolResult, error) {
	rep := p.ProbeHealth(ctx)
	data, _ := json.Marshal(rep)
	summary := fmt.Sprintf("Refinery Pro health: healthy=%v, default_engine=%s.", rep.Healthy, rep.DefaultEngine)
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) loadInputBytes(ctx context.Context, contentBase64, vfsStreamURL, token string) ([]byte, error) {
	if strings.TrimSpace(vfsStreamURL) != "" {
		u, err := validateVFSStreamURL(vfsStreamURL, p.cfg.AllowedVFSBaseURL, p.allowedHosts)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("build vfs stream GET: %w", err)
		}
		if token != "" {
			req.Header.Set("X-FDBase-Plugin-Token", token)
		}
		resp, err := p.httpClient.Do(req)
		if err != nil {
			return nil, errors.New(scrubSecrets(err.Error(), token))
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			return nil, fmt.Errorf("vfs stream GET failed with HTTP %d", resp.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, p.cfg.MaxFileBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read vfs stream body: %s", scrubSecrets(err.Error(), token))
		}
		if int64(len(data)) > p.cfg.MaxFileBytes {
			return nil, fmt.Errorf("%w: input document exceeds max %d bytes", ErrSizeLimitExceeded, p.cfg.MaxFileBytes)
		}
		return data, nil
	}

	b64 := strings.TrimSpace(contentBase64)
	if b64 == "" {
		return nil, errors.New("either content_base64 or vfs_stream_url is required")
	}
	if idx := strings.Index(b64, ";base64,"); idx >= 0 {
		b64 = b64[idx+len(";base64,"):]
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("invalid content_base64: %w", err)
	}
	if int64(len(raw)) > p.cfg.MaxFileBytes {
		return nil, fmt.Errorf("%w: decoded document size %d exceeds max %d bytes", ErrSizeLimitExceeded, len(raw), p.cfg.MaxFileBytes)
	}
	return raw, nil
}
