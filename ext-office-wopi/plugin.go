package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/netsecutil"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultWOPISlug         = "ext-office-wopi"
	defaultWOPIListenAddr   = ":8092"
	ToolOfficeWOPISession   = "office.wopi_session"
	ToolOfficeWOPIStatus    = "office.wopi_status"
)

// Config configures the ext-office-wopi sidecar and embedded WOPI Host.
type Config struct {
	Slug                 string
	Version              string
	Transport            string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint             string
	SocketPath           string
	Token                string
	HeartbeatInterval    time.Duration
	WOPIListenAddr       string
	EngineKind           string // "collabora" | "onlyoffice"
	EnginePublicURL      string
	EngineInternalURL    string
	WOPICallbackBaseURL  string
	FDBaseInternalURL    string
	AllowEdit            bool
	WOPITokenSecret      string
	OnlyOfficeMinVersion string
	SessionTTL           time.Duration
	LockTTL              time.Duration
	HTTPClient           *http.Client
	Now                  func() time.Time
}

// WOPISessionInput is the JSON argument payload for tool `office.wopi_session`.
type WOPISessionInput struct {
	FileID       string `json:"file_id"`
	Filename     string `json:"filename"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
	UserID       string `json:"user_id"`
	UserName     string `json:"user_name,omitempty"`
	Mode         string `json:"mode,omitempty"` // "view" | "edit"
	VFSStreamURL string `json:"vfs_stream_url"`
	VFSTicket    string `json:"vfs_ticket,omitempty"`
	PluginToken  string `json:"plugin_token,omitempty"`
}

// WOPISessionOutput is returned to the frontend for HTML <form method="POST"> iframe launch.
// access_token is NEVER placed in action_url's query string.
type WOPISessionOutput struct {
	ActionURL      string `json:"action_url"`
	AccessToken    string `json:"access_token"`
	AccessTokenTTL int64  `json:"access_token_ttl"` // Unix epoch milliseconds per MS-WOPI spec
	WOPISrc        string `json:"wopi_src"`
	EngineOrigin   string `json:"engine_origin"`
	EngineKind     string `json:"engine_kind"`
	Mode           string `json:"mode"`
	CanWrite       bool   `json:"can_write"`
}

// WOPIStatusOutput is returned by tool `office.wopi_status`.
type WOPIStatusOutput struct {
	Healthy             bool                `json:"healthy"`
	EngineKind          string              `json:"engine_kind"`
	EnginePublicURL     string              `json:"engine_public_url"`
	EngineInternalURL   string              `json:"engine_internal_url"`
	WOPICallbackBaseURL string              `json:"wopi_callback_base_url"`
	AllowEdit           bool                `json:"allow_edit"`
	ActiveLocks         int                 `json:"active_locks"`
	SupportedExtensions []string            `json:"supported_extensions,omitempty"`
	VersionCheck        *VersionCheckResult `json:"version_check,omitempty"`
	Error               string              `json:"error,omitempty"`
}

// Plugin wires together the ext/wire v2 client, Discovery client, ONLYOFFICE
// security version guard, HMAC token signer, and standard MS-WOPI Host.
type Plugin struct {
	cfg          Config
	manifest     *extsdk.ManifestV2
	client       *wireclient.Client
	httpClient   *http.Client
	signer       *TokenSigner
	sessions     *SessionStore
	locks        *LockManager
	fileStates   *FileStateStore
	discovery    *DiscoveryClient
	versionGuard *VersionGuard
	wopiHost     *WOPIHost
	now          func() time.Time
}

// NewPlugin validates manifest and configuration, then constructs the WOPI sidecar plugin.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded wopi manifest: %w", err)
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
	if strings.TrimSpace(cfg.WOPIListenAddr) == "" {
		cfg.WOPIListenAddr = defaultWOPIListenAddr
	}
	cfg.EngineKind = strings.ToLower(strings.TrimSpace(cfg.EngineKind))
	if cfg.EngineKind == "" {
		cfg.EngineKind = EngineKindCollabora
	}
	if cfg.EngineKind != EngineKindCollabora && cfg.EngineKind != EngineKindOnlyOffice {
		return nil, fmt.Errorf("unsupported engine_kind %q: must be %q or %q", cfg.EngineKind, EngineKindCollabora, EngineKindOnlyOffice)
	}
	if strings.TrimSpace(cfg.OnlyOfficeMinVersion) == "" {
		cfg.OnlyOfficeMinVersion = HardOnlyOfficeMinVersion
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = defaultSessionTTL
	}
	if cfg.LockTTL <= 0 {
		cfg.LockTTL = DefaultLockTTL
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	// Enforce 3-URL configuration validity up front.
	if _, err := parseStrictBaseURL(cfg.EnginePublicURL, "engine_public_url"); err != nil {
		return nil, err
	}
	if _, err := parseStrictBaseURL(cfg.EngineInternalURL, "engine_internal_url"); err != nil {
		return nil, err
	}
	if _, err := parseStrictBaseURL(cfg.WOPICallbackBaseURL, "wopi_callback_base_url"); err != nil {
		return nil, err
	}

	signer, err := NewTokenSigner(cfg.WOPITokenSecret, cfg.Now)
	if err != nil {
		return nil, err
	}

	if strings.TrimSpace(cfg.FDBaseInternalURL) == "" && strings.TrimSpace(cfg.Endpoint) != "" {
		cfg.FDBaseInternalURL = netsecutil.DeriveOriginFromEndpoint(cfg.Endpoint)
	}

	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return netsecutil.ErrVFSRedirectBlocked
			},
		}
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

	sessions := NewSessionStore(cfg.Now)
	locks := NewLockManager(cfg.LockTTL, cfg.Now)
	fileStates := NewFileStateStore()
	discovery := NewDiscoveryClient(hc, discoveryCacheTTL, cfg.Now)
	versionGuard := NewVersionGuard(hc, cfg.Now)

	wopiHost := NewWOPIHost(WOPIHostConfig{
		Signer:            signer,
		Sessions:          sessions,
		Locks:             locks,
		FileStates:        fileStates,
		HTTPClient:        hc,
		FDBaseInternalURL: cfg.FDBaseInternalURL,
		DefaultToken:      cfg.Token,
		EngineKind:        cfg.EngineKind,
		AllowEdit:         cfg.AllowEdit,
		MaxFileBytes:      maxWOPIFileBytes,
	})

	p := &Plugin{
		cfg:          cfg,
		manifest:     &mCopy,
		httpClient:   hc,
		signer:       signer,
		sessions:     sessions,
		locks:        locks,
		fileStates:   fileStates,
		discovery:    discovery,
		versionGuard: versionGuard,
		wopiHost:     wopiHost,
		now:          cfg.Now,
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
			"cap.office.wopi/v1",
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodHTTPInvoke,
			wireclient.MethodPluginHealth,
		},
	})

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   fmt.Sprintf("ext-office-wopi (%s) ready", p.cfg.EngineKind),
			CheckedAt: p.now().UTC(),
		}
	}).HandleTools(p.toolSpecs(), p.executeTool).
		HandleHTTP(p.handleWireHTTP)

	return p, nil
}

func (p *Plugin) toolSpecs() []extsdk.ToolSpec {
	return []extsdk.ToolSpec{
		{
			Name:           ToolOfficeWOPISession,
			Title:          "Create WOPI Office Session",
			Description:    "Resolves WOPI Discovery action URL with three-URL separation, enforces ONLYOFFICE >= 10.0.0 security guard, and mints a short-lived HMAC-SHA256 access_token for iframe POST launch.",
			PluginSlug:     p.cfg.Slug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"file_id", "filename", "user_id", "vfs_stream_url"},
				"properties": map[string]any{
					"file_id":        map[string]any{"type": "string"},
					"filename":       map[string]any{"type": "string"},
					"size":           map[string]any{"type": "integer"},
					"sha256":         map[string]any{"type": "string"},
					"user_id":        map[string]any{"type": "string"},
					"user_name":      map[string]any{"type": "string"},
					"mode":           map[string]any{"type": "string", "enum": []string{"view", "edit"}, "default": "view"},
					"vfs_stream_url": map[string]any{"type": "string"},
					"vfs_ticket":     map[string]any{"type": "string"},
					"plugin_token":   map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolOfficeWOPIStatus,
			Title:          "WOPI Engine Status & Diagnostics",
			Description:    "Checks WOPI Discovery availability, supported extensions, ONLYOFFICE >= 10.0.0 compliance, and active lock counts.",
			PluginSlug:     p.cfg.Slug,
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

// Run runs the ext/wire v2 sidecar session until ctx is canceled.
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

// WOPIHandler returns the standard MS-WOPI HTTP handler to be mounted on WOPIListenAddr.
func (p *Plugin) WOPIHandler() http.Handler { return p.wopiHost }

// ManifestV2 returns the validated embedded ManifestV2.
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 { return p.manifest }

// CheckEngineVersion runs the ONLYOFFICE >= 10.0.0 startup/runtime security probe.
func (p *Plugin) CheckEngineVersion(ctx context.Context) (VersionCheckResult, error) {
	return p.versionGuard.Verify(ctx, p.cfg.EngineKind, p.cfg.EngineInternalURL, p.cfg.OnlyOfficeMinVersion)
}

// Dispatch exposes direct ext/wire v2 JSON-RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

func (p *Plugin) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case ToolOfficeWOPISession:
		var in WOPISessionInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{
				Code:    wireclient.CodeInvalidParams,
				Message: scrubSecrets(err.Error(), p.cfg.WOPITokenSecret, p.cfg.Token),
			}
		}
		out, err := p.CreateSession(ctx, in)
		if err != nil {
			return &extsdk.ToolResult{
				Content: scrubSecrets(err.Error(), p.cfg.WOPITokenSecret, p.cfg.Token, in.PluginToken),
				IsError: true,
			}, nil
		}
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	case ToolOfficeWOPIStatus:
		out := p.Status(ctx)
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown tool %q", inv.ToolName),
		}
	}
}

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	cleanPath := "/" + strings.TrimLeft(strings.TrimSpace(req.Path), "/")
	switch {
	case cleanPath == "/healthz" && strings.EqualFold(req.Method, http.MethodGet):
		return wireclient.JSONResponse(http.StatusOK, p.Status(ctx)), nil
	case cleanPath == "/session" && strings.EqualFold(req.Method, http.MethodPost):
		var in WOPISessionInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid session payload"}), nil
		}
		if in.UserID == "" && req.Principal.UserID != "" {
			in.UserID = req.Principal.UserID
		}
		out, err := p.CreateSession(ctx, in)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, ErrOnlyOfficeVersionBlocked) {
				status = http.StatusPreconditionFailed
			}
			return wireclient.JSONResponse(status, map[string]string{
				"error": scrubSecrets(err.Error(), p.cfg.WOPITokenSecret, p.cfg.Token, in.PluginToken),
			}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, out), nil
	default:
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
	}
}

// CreateSession resolves WOPI Discovery, verifies ONLYOFFICE >= 10.0.0 if applicable,
// and returns the HTML POST form launch parameters without putting access_token in any URL.
func (p *Plugin) CreateSession(ctx context.Context, in WOPISessionInput) (*WOPISessionOutput, error) {
	in.FileID = strings.TrimSpace(in.FileID)
	in.Filename = strings.TrimSpace(in.Filename)
	in.UserID = strings.TrimSpace(in.UserID)
	in.VFSStreamURL = strings.TrimSpace(in.VFSStreamURL)
	in.VFSTicket = strings.TrimSpace(in.VFSTicket)
	in.Mode = strings.ToLower(strings.TrimSpace(in.Mode))

	if in.FileID == "" {
		return nil, errors.New("file_id is required")
	}
	if strings.Contains(in.FileID, "..") || strings.ContainsAny(in.FileID, "\x00\r\n") {
		return nil, errors.New("file_id contains forbidden characters")
	}
	if in.Filename == "" {
		return nil, errors.New("filename is required")
	}
	if in.UserID == "" {
		return nil, errors.New("user_id is required")
	}
	if in.VFSStreamURL == "" && in.VFSTicket == "" {
		return nil, errors.New("vfs_stream_url or vfs_ticket is required")
	}
	if in.VFSStreamURL != "" {
		u, err := p.wopiHost.vfsClient.ValidateURL(in.VFSStreamURL)
		if err != nil {
			return nil, fmt.Errorf("vfs_stream_url rejected: %w", err)
		}
		if in.VFSTicket == "" {
			in.VFSTicket = path.Base(strings.TrimRight(u.Path, "/"))
		}
	}

	ext, ok := isSupportedOfficeFilename(in.Filename)
	if !ok {
		return nil, fmt.Errorf("unsupported office file extension for %q", path.Base(in.Filename))
	}

	if in.Mode == "" {
		in.Mode = "view"
	}
	if in.Mode != "view" && in.Mode != "edit" {
		return nil, fmt.Errorf("invalid mode %q: expected \"view\" or \"edit\"", in.Mode)
	}
	if in.Mode == "edit" && !p.cfg.AllowEdit {
		return nil, errors.New("collaborative editing is disabled by configuration (allow_edit=false)")
	}
	canWrite := in.Mode == "edit" && p.cfg.AllowEdit

	// Enforce ONLYOFFICE >= 10.0.0 security guardrail before minting any session.
	if p.cfg.EngineKind == EngineKindOnlyOffice {
		if _, err := p.CheckEngineVersion(ctx); err != nil {
			return nil, err
		}
	}

	// Fetch/read WOPI Discovery XML via engine_internal_url.
	idx, err := p.discovery.Get(ctx, p.cfg.EngineInternalURL)
	if err != nil {
		return nil, fmt.Errorf("wopi discovery failed: %w", err)
	}
	rawURLSrc, err := idx.ResolveAction(ext, in.Mode)
	if err != nil {
		return nil, err
	}

	// Rewrite internal engine host -> engine_public_url and attach internal WOPISrc.
	actionURL, wopiSrc, engineOrigin, err := BuildPublicActionURL(
		rawURLSrc,
		p.cfg.EngineInternalURL,
		p.cfg.EnginePublicURL,
		p.cfg.WOPICallbackBaseURL,
		in.FileID,
	)
	if err != nil {
		return nil, err
	}

	// Mint HMAC-SHA256 access_token (never embedded in actionURL).
	version := strings.TrimSpace(in.SHA256)
	if version == "" {
		version = "1"
	}
	tokenStr, claims, err := p.signer.Sign(WOPITokenClaims{
		FileID:    in.FileID,
		FileName:  path.Base(in.Filename),
		Size:      in.Size,
		SHA256:    strings.TrimSpace(in.SHA256),
		Version:   version,
		UserID:    in.UserID,
		UserName:  strings.TrimSpace(in.UserName),
		CanWrite:  canWrite,
		VFSTicket: in.VFSTicket,
	}, p.cfg.SessionTTL)
	if err != nil {
		return nil, err
	}

	// Store sensitive stream target and plugin token strictly server-side.
	effPluginToken := strings.TrimSpace(in.PluginToken)
	if effPluginToken == "" {
		effPluginToken = p.cfg.Token
	}
	p.sessions.Put(claims.SessionID, ServerSession{
		VFSStreamURL: in.VFSStreamURL,
		PluginToken:  effPluginToken,
		ExpiresAt:    time.Unix(claims.ExpiresAt, 0).UTC(),
	})

	p.fileStates.SeedIfAbsent(in.FileID, FileMetaState{
		SHA256:  claims.SHA256,
		Version: claims.Version,
		Size:    in.Size,
	})

	return &WOPISessionOutput{
		ActionURL:      actionURL,
		AccessToken:    tokenStr,
		AccessTokenTTL: claims.ExpiresAt * 1000, // MS-WOPI expects Unix epoch milliseconds
		WOPISrc:        wopiSrc,
		EngineOrigin:   engineOrigin,
		EngineKind:     p.cfg.EngineKind,
		Mode:           in.Mode,
		CanWrite:       canWrite,
	}, nil
}

// Status checks Discovery XML reachability and ONLYOFFICE version compliance.
func (p *Plugin) Status(ctx context.Context) WOPIStatusOutput {
	out := WOPIStatusOutput{
		Healthy:             true,
		EngineKind:          p.cfg.EngineKind,
		EnginePublicURL:     p.cfg.EnginePublicURL,
		EngineInternalURL:   p.cfg.EngineInternalURL,
		WOPICallbackBaseURL: p.cfg.WOPICallbackBaseURL,
		AllowEdit:           p.cfg.AllowEdit,
		ActiveLocks:         p.locks.ActiveCount(),
	}

	verRes, verErr := p.CheckEngineVersion(ctx)
	out.VersionCheck = &verRes
	if verErr != nil {
		out.Healthy = false
		out.Error = scrubSecrets(verErr.Error(), p.cfg.WOPITokenSecret, p.cfg.Token)
		return out
	}

	idx, err := p.discovery.Get(ctx, p.cfg.EngineInternalURL)
	if err != nil {
		out.Healthy = false
		out.Error = scrubSecrets(err.Error(), p.cfg.WOPITokenSecret, p.cfg.Token)
		return out
	}
	out.SupportedExtensions = idx.SupportedExtensions()
	return out
}
