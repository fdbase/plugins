package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/ext-tencent-meeting/adapters"
	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
	"github.com/fdbase/plugins/ext-tencent-meeting/security"
	"github.com/fdbase/plugins/ext-tencent-meeting/sink"
	"github.com/fdbase/plugins/ext-tencent-meeting/store"
	"github.com/fdbase/plugins/internal/appstorekit"
)

//go:embed web/*
var embeddedWebFS embed.FS

//go:embed fdbase-extension.json
var embeddedManifest []byte

//go:embed migrations/*.sql
var embeddedMigrationsFS embed.FS

//go:embed companion/userscript/fdbase-tencent-meeting.user.js
var embeddedUserscript []byte

const (
	defaultPluginSlug             = "ext-tencent-meeting"
	defaultPluginVersion          = "0.2.0"
	defaultAPIBaseURL             = "http://127.0.0.1:8080"
	staticAppPrefix               = "/apps/ext-tencent-meeting"
	routeAPIPrefix                = "/api/v1/ext/routes/ext-tencent-meeting"
	internalTransparentHdr        = "X-ExtWemeet-Wire-Body"
	internalMethodConnectorInvoke = "_wemeet.connector_invoke"
	maxDirectFileIngestBytes      = 4 << 20 // 4 MiB http.invoke cap

	// ToolConnectorIngestWebhook is the unified FDBase webhook gateway RPC/tool method (fdbase PR #238+).
	// Handled both via direct Wire v2 RPC method and point-to-point tool.invoke interception (NEVER in tool.list).
	ToolConnectorIngestWebhook = wireclient.MethodConnectorIngestWebhook

	// MaxWebAssetsGzipBytes enforces the hard <= 35 KiB gzip budget for embedded web assets.
	MaxWebAssetsGzipBytes = 35 * 1024

	// Read-only wemeet.* tool names exposed in tool.list (NEVER expose connector.* in tool.list).
	ToolWemeetListMeetings   = "wemeet.list_meetings"
	ToolWemeetGetMeeting     = "wemeet.get_meeting"
	ToolWemeetSearchMeetings = "wemeet.search_meetings"
	ToolWemeetSyncStatus     = "wemeet.sync_status"
)

// WebAssetInfo describes one embedded static asset file.
type WebAssetInfo struct {
	Path        string
	ContentType string
	RawBytes    int
	GzipBytes   int
}

func inferWebMIME(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json"
	default:
		return "application/octet-stream"
	}
}

// ReadEmbeddedWebAsset safely loads a static web asset under `web/` for `/apps/ext-tencent-meeting/*`.
func ReadEmbeddedWebAsset(relPath string) ([]byte, string, bool) {
	trimmed := strings.TrimSpace(relPath)
	if strings.ContainsAny(trimmed, "\\\x00\r\n") ||
		strings.Contains(trimmed, "..") ||
		strings.Contains(strings.ToLower(trimmed), "%00") {
		return nil, "", false
	}
	trimmed = strings.TrimPrefix(trimmed, staticAppPrefix)
	trimmed = strings.TrimPrefix(trimmed, "/")
	if trimmed == "" {
		trimmed = "index.html"
	}
	clean := path.Clean(trimmed)
	if clean == "." || strings.HasPrefix(clean, "..") || strings.Contains(clean, "/") {
		return nil, "", false
	}
	data, err := fs.ReadFile(embeddedWebFS, "web/"+clean)
	if err != nil {
		return nil, "", false
	}
	return data, inferWebMIME(clean), true
}

// MeasureEmbeddedWebAssets computes raw and best-compression gzip sizes across all embedded web files.
func MeasureEmbeddedWebAssets() ([]WebAssetInfo, int, error) {
	entries, err := fs.ReadDir(embeddedWebFS, "web")
	if err != nil {
		return nil, 0, err
	}
	infos := make([]WebAssetInfo, 0, len(entries))
	totalGzip := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := fs.ReadFile(embeddedWebFS, "web/"+e.Name())
		if err != nil {
			return nil, 0, err
		}
		var gz bytes.Buffer
		w, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
		_, _ = w.Write(raw)
		_ = w.Close()
		totalGzip += gz.Len()
		infos = append(infos, WebAssetInfo{
			Path:        "web/" + e.Name(),
			ContentType: inferWebMIME(e.Name()),
			RawBytes:    len(raw),
			GzipBytes:   gz.Len(),
		})
	}
	return infos, totalGzip, nil
}

// LoadMigrations reads all embedded SQL migrations in deterministic lexical order.
func LoadMigrations() ([]string, error) {
	entries, err := fs.ReadDir(embeddedMigrationsFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	sqls := make([]string, 0, len(names))
	for _, name := range names {
		raw, err := fs.ReadFile(embeddedMigrationsFS, "migrations/"+name)
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", name, err)
		}
		sqls = append(sqls, string(raw))
	}
	return sqls, nil
}

// RuntimeConfig holds non-secret plugin configuration.
type RuntimeConfig struct {
	AuthMode                       string `json:"auth_mode"`
	AppID                          string `json:"app_id"`
	SdkID                          string `json:"sdk_id"`
	TargetSpaceSlug                string `json:"target_space_slug"`
	EnableVFSMarkdownMirror        bool   `json:"enable_vfs_markdown_mirror"`
	EnableMeetingsCenterSink       bool   `json:"enable_meetings_center_sink"`
	AllowDownloadDisabledCompanion bool   `json:"allow_download_disabled_companion"`
	WebhookEndpointHint            string `json:"webhook_endpoint_hint,omitempty"`
}

// RuntimeSecrets holds write-only secrets kept strictly in memory (never stored in DB, never echoed).
type RuntimeSecrets struct {
	SecretID       string
	SecretKey      string
	WebhookToken   string
	EncodingAESKey string
	STSToken       string
	FDBasePAT      string
}

type uploadExtraMeta struct {
	Title          string
	ContentType    string
	ForceOverwrite bool
}

// PluginConfig configures the ext-tencent-meeting sidecar.
type PluginConfig struct {
	Slug               string
	Version            string
	Transport          string
	Endpoint           string
	SocketPath         string
	Token              string
	DatabaseURL        string
	StorePath          string
	APIBaseURL         string
	AllowInternalHosts []string
	EnterpriseBaseURL  string
	WebhookAddr        string
	HeartbeatInterval  time.Duration

	InitialConfig  *RuntimeConfig
	InitialSecrets *RuntimeSecrets

	// Test/injection seams
	Store       store.Store
	TmeetRunner adapters.TmeetCommandRunner
	HTTPClient  *http.Client
	Dialer      func(ctx context.Context) (wireclient.Transport, error)
}

// Plugin wires all 5 ingestion channels, dual sinks, isolated storage, Tone UI workbench,
// and optional standalone webhook server over FDBase ext/wire v2.
type Plugin struct {
	cfg            PluginConfig
	manifest       *extsdk.ManifestV2
	client         *wireclient.Client
	store          store.Store
	kbConnector    *sink.KBConnector
	vfsMirror      *sink.VFSMirror
	meetingsSink   *sink.MeetingsSink
	tmeetClient    *adapters.TmeetClient
	audioSlimmer   *adapters.AudioSlimmer
	allowedDomains []string
	internalHosts  []string

	mu             sync.RWMutex
	rtCfg          RuntimeConfig
	secrets        RuntimeSecrets
	entClient      *adapters.EnterpriseClient
	webhookHandler *adapters.WebhookHandler
	uploadMeta     map[string]uploadExtraMeta
	wssActive      bool
	lastSyncAt     *time.Time

	closeOnce sync.Once
}

// NewPlugin validates the embedded manifest, initializes storage, adapters, sinks, and Wire v2 handlers.
func NewPlugin(cfg PluginConfig) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded manifest: %w", err)
	}
	if err := extsdk.ValidateConnectorManifest(m); err != nil {
		return nil, fmt.Errorf("validate connector manifest: %w", err)
	}

	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = m.Slug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = firstNonEmpty(m.Version, defaultPluginVersion)
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = string(extsdk.TransportReverseWS)
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if strings.TrimSpace(cfg.APIBaseURL) == "" {
		cfg.APIBaseURL = defaultAPIBaseURL
	}

	// Build internal host allowlist (FDBase API host + any caller-configured internal hosts).
	internalHosts := append([]string(nil), cfg.AllowInternalHosts...)
	if u, err := url.Parse(strings.TrimSpace(cfg.APIBaseURL)); err == nil && u.Hostname() != "" {
		internalHosts = append(internalHosts, u.Hostname())
	}
	if cfg.EnterpriseBaseURL != "" {
		if u, err := url.Parse(strings.TrimSpace(cfg.EnterpriseBaseURL)); err == nil && u.Hostname() != "" {
			if security.IsForbiddenHost(u.Hostname()) {
				internalHosts = append(internalHosts, u.Hostname())
			}
		}
	}

	st := cfg.Store
	if st == nil {
		migrations, err := LoadMigrations()
		if err != nil {
			return nil, err
		}
		initCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		st, err = store.Open(initCtx, cfg.DatabaseURL, cfg.StorePath, migrations...)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("open store: %w", err)
		}
	}

	vfsMirror, err := sink.NewVFSMirror(sink.VFSMirrorConfig{
		APIBaseURL:         cfg.APIBaseURL,
		HTTPClient:         cfg.HTTPClient,
		AllowInternalHosts: internalHosts,
	})
	if err != nil {
		return nil, fmt.Errorf("init vfs mirror: %w", err)
	}

	meetingsSink, err := sink.NewMeetingsSink(sink.MeetingsSinkConfig{
		APIBaseURL:         cfg.APIBaseURL,
		HTTPClient:         cfg.HTTPClient,
		AllowInternalHosts: internalHosts,
	})
	if err != nil {
		return nil, fmt.Errorf("init meetings sink: %w", err)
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

	defaultWebhookHint := "/api/v1/webhooks/connectors/{token}"
	if strings.TrimSpace(cfg.WebhookAddr) != "" {
		defaultWebhookHint = "/webhooks/ext-tencent-meeting/wemeet"
	}
	rtCfg := RuntimeConfig{
		AuthMode:                 "manual_only",
		EnableVFSMarkdownMirror:  true,
		EnableMeetingsCenterSink: true,
		WebhookEndpointHint:      defaultWebhookHint,
	}
	if cfg.InitialConfig != nil {
		rtCfg = *cfg.InitialConfig
		if rtCfg.AuthMode == "" {
			rtCfg.AuthMode = "manual_only"
		}
		if rtCfg.WebhookEndpointHint == "" {
			rtCfg.WebhookEndpointHint = defaultWebhookHint
		}
	}
	var rtSec RuntimeSecrets
	if cfg.InitialSecrets != nil {
		rtSec = *cfg.InitialSecrets
	}

	allowedDomains := append([]string(nil), m.Permissions.EgressDomains...)
	if len(allowedDomains) == 0 {
		allowedDomains = append([]string(nil), security.DefaultEgressDomains...)
	}

	p := &Plugin{
		cfg:            cfg,
		manifest:       &mCopy,
		store:          st,
		vfsMirror:      vfsMirror,
		meetingsSink:   meetingsSink,
		tmeetClient:    adapters.NewTmeetClient(adapters.TmeetConfig{Runner: cfg.TmeetRunner}, st),
		audioSlimmer:   adapters.NewAudioSlimmer(),
		allowedDomains: allowedDomains,
		internalHosts:  internalHosts,
		rtCfg:          rtCfg,
		secrets:        rtSec,
		uploadMeta:     make(map[string]uploadExtraMeta),
	}

	// Restore persisted non-secret config from store if present.
	p.loadPersistedConfig(context.Background())
	p.rebuildEnterpriseLocked()

	p.kbConnector = sink.NewKBConnector(sink.KBConnectorConfig{
		Store:              st,
		PluginSlug:         cfg.Slug,
		AllowedDomains:     allowedDomains,
		AllowInternalHosts: internalHosts,
		WebhookActive:      true,
	})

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
			extsdk.CapabilityKBConnector,
			"http.assets",
			wireclient.MethodHTTPInvoke,
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodSearchQuery,
			wireclient.MethodResourceResolve,
			wireclient.MethodPluginHealth,
			wireclient.MethodRPCCancel,
			ToolConnectorIngestWebhook,
		},
		SearchProvider:    "ext:" + cfg.Slug,
		ResourceProviders: []string{"ext:" + cfg.Slug},
		Reconnect:         cfg.Dialer == nil,
		Dialer:            p.wrapDialer(cfg),
	})

	// Register ONLY wemeet.* tools in tool.list (NEVER register connector.sync_delta / resolve_acl /
	// health_probe / ingest_webhook in tool.list to prevent hub.go global tool collision across connectors!).
	// Point-to-point connector.* tool.invoke calls are transparently routed via rewriteIncomingConnectorToolFrame
	// (on live Wire v2 transports) and Plugin.Dispatch to internalMethodConnectorInvoke.
	// Direct Wire v2 RPC `connector.ingest_webhook` (fdbase PR #238 unified webhook gateway) is also registered.
	p.client.HandleHealth(p.handleHealth).
		HandleTools(WemeetToolSpecs(cfg.Slug), p.executeWemeetTool).
		HandleSearch("ext:"+cfg.Slug, p.kbConnector.HandleSearch).
		HandleResource([]string{"ext:" + cfg.Slug}, p.kbConnector.HandleResolve).
		HandleHTTP(p.handleWireHTTP).
		HandleMethod(ToolConnectorIngestWebhook, p.handleConnectorIngestWebhookRPC).
		HandleMethod(internalMethodConnectorInvoke, p.handleRawToolInvoke)

	return p, nil
}

// WemeetToolSpecs returns ONLY wemeet.* read-only tools for tool.list (zero connector.* collision).
func WemeetToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = defaultPluginSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolWemeetListMeetings,
			Title:          "List Imported Tencent Meetings",
			Description:    "List imported Tencent Meeting records with quality rank, timestamps, and FDBase Knowledge Base / Meetings Center links.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"space_slug": map[string]any{"type": "string"},
					"limit":      map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
					"cursor":     map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolWemeetGetMeeting,
			Title:          "Get Tencent Meeting Details",
			Description:    "Retrieve a normalized Tencent Meeting summary and untrusted-fenced transcript Markdown by import ID or external alias.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":             map[string]any{"type": "string"},
					"record_file_id": map[string]any{"type": "string"},
					"sharing_id":     map[string]any{"type": "string"},
					"space_slug":     map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolWemeetSearchMeetings,
			Title:          "Search Imported Tencent Meetings",
			Description:    "Search imported Tencent Meeting titles, AI summaries, speakers, and transcript segments.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"query"},
				"properties": map[string]any{
					"query":      map[string]any{"type": "string"},
					"space_slug": map[string]any{"type": "string"},
					"limit":      map[string]any{"type": "integer", "minimum": 1, "maximum": 50},
				},
			},
		},
		{
			Name:           ToolWemeetSyncStatus,
			Title:          "Get Tencent Meeting Sync Status",
			Description:    "Inspect current sync mode, 500246 quota circuit breaker status, ffmpeg availability, and recent sync timestamps.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"space_slug": map[string]any{"type": "string"}},
			},
		},
	}
}

// StorageMode returns the active storage backend ("pg17", "json", or "memory").
func (p *Plugin) StorageMode() string {
	return p.store.Mode()
}

// ManifestV2 returns the validated ManifestV2 for this plugin.
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 {
	return p.manifest
}

// Ready returns a channel closed once plugin.register succeeds.
func (p *Plugin) Ready() <-chan struct{} {
	return p.client.Ready()
}

// Dispatch exposes direct Wire v2 RPC dispatch for deterministic unit tests,
// mirroring live transport routing for point-to-point connector.* invocations.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	if (method == wireclient.MethodToolInvoke || method == wireclient.MethodToolCall) && isConnectorToolInvokeParams(params) {
		return p.client.Dispatch(ctx, internalMethodConnectorInvoke, params)
	}
	return p.client.Dispatch(ctx, method, params)
}

// Close releases store resources.
func (p *Plugin) Close() {
	p.closeOnce.Do(func() {
		if p.store != nil {
			p.store.Close()
		}
	})
}

// WebhookMux returns the standalone HTTP handler serving `/webhook/wemeet` and `/healthz`.
func (p *Plugin) WebhookMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"healthy":      true,
			"plugin":       p.cfg.Slug,
			"version":      p.cfg.Version,
			"storage_mode": p.store.Mode(),
		})
	})
	mux.HandleFunc("/webhook/wemeet", func(w http.ResponseWriter, r *http.Request) {
		p.mu.RLock()
		wh := p.webhookHandler
		p.mu.RUnlock()
		if wh == nil {
			http.Error(w, "webhook not configured", http.StatusServiceUnavailable)
			return
		}
		wh.ServeHTTP(w, r)
	})
	return mux
}

// Run starts the ext/wire v2 sidecar session and optional standalone webhook HTTP listener.
func (p *Plugin) Run(ctx context.Context) error {
	defer p.Close()

	var webhookSrv *http.Server
	if addr := strings.TrimSpace(p.cfg.WebhookAddr); addr != "" {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("listen webhook addr %s: %w", addr, err)
		}
		webhookSrv = &http.Server{
			Handler:           p.WebhookMux(),
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       10 * time.Second,
			WriteTimeout:      10 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
		go func() {
			slog.Info("ext-tencent-meeting webhook listener started", "addr", ln.Addr().String())
			if err := webhookSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("webhook server exited with error", "error", p.scrub(err.Error()))
			}
		}()
		go func() {
			<-ctx.Done()
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = webhookSrv.Shutdown(shutCtx)
		}()
	}

	err := p.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func (p *Plugin) handleHealth(_ context.Context) extsdk.HealthStatus {
	return extsdk.HealthStatus{
		Healthy:   true,
		State:     "ready",
		Message:   "ext-tencent-meeting ready",
		CheckedAt: time.Now().UTC(),
		Details: map[string]string{
			"slug":         p.cfg.Slug,
			"version":      p.cfg.Version,
			"schema":       store.SchemaName,
			"storage_mode": p.store.Mode(),
		},
	}
}

// handleRawToolInvoke intercepts connector.* point-to-point without exposing connector.* in tool.list.
func (p *Plugin) handleRawToolInvoke(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	var inv extsdk.ToolInvocation
	if err := json.Unmarshal(params, &inv); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "invalid tool invocation params"}
	}
	// Support legacy tool.call payloads that pass "name" or "tool" instead of "tool_name".
	if strings.TrimSpace(inv.ToolName) == "" {
		var alias struct {
			Name string `json:"name"`
			Tool string `json:"tool"`
		}
		_ = json.Unmarshal(params, &alias)
		if strings.TrimSpace(alias.Name) != "" {
			inv.ToolName = strings.TrimSpace(alias.Name)
		} else if strings.TrimSpace(alias.Tool) != "" {
			inv.ToolName = strings.TrimSpace(alias.Tool)
		}
	}

	var (
		res *extsdk.ToolResult
		err error
	)
	switch inv.ToolName {
	case extsdk.ToolConnectorHealthProbe, extsdk.ToolConnectorSyncDelta, extsdk.ToolConnectorResolveACL:
		res, err = p.kbConnector.HandleToolInvoke(ctx, inv)
	case ToolConnectorIngestWebhook:
		res, err = p.handleConnectorIngestWebhookTool(ctx, inv)
	default:
		res, err = p.executeWemeetTool(ctx, inv)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(res)
}

// ingestWebhookRequest matches fdbase PR #238's extsdk.IngestWebhookRequest JSON contract
// (plus an optional `body` alias for direct tool.invoke callers) without requiring a go.mod replace.
type ingestWebhookRequest struct {
	ConnectorID string            `json:"connector_id,omitempty"`
	SpaceSlug   string            `json:"space_slug,omitempty"`
	SourceTable string            `json:"source_table,omitempty"`
	Method      string            `json:"method,omitempty"`
	Query       map[string]string `json:"query,omitempty"`
	DeliveryID  string            `json:"delivery_id,omitempty"`
	Timestamp   string            `json:"timestamp,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	RawBody     []byte            `json:"raw_body,omitempty"`
	Body        json.RawMessage   `json:"body,omitempty"`
	Config      map[string]any    `json:"config,omitempty"`
	Secrets     map[string]string `json:"secrets,omitempty"`
}

// ingestWebhookResponse matches fdbase PR #238's extsdk.IngestWebhookResponse JSON contract.
type ingestWebhookResponse struct {
	Verified            bool                     `json:"verified"`
	Rejected            bool                     `json:"rejected,omitempty"`
	Reason              string                   `json:"reason,omitempty"`
	DeliveryID          string                   `json:"delivery_id,omitempty"`
	EventType           string                   `json:"event_type,omitempty"`
	OriginTag           string                   `json:"origin_tag,omitempty"`
	Ignored             bool                     `json:"ignored,omitempty"`
	Records             []extsdk.ProjectedRecord `json:"records,omitempty"`
	ChallengePlaintext  string                   `json:"challenge_plaintext,omitempty"`
	ResponseContentType string                   `json:"response_content_type,omitempty"`
	ResponseBody        string                   `json:"response_body,omitempty"`
}

func decodeIngestWebhookParams(raw json.RawMessage) (ingestWebhookRequest, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return ingestWebhookRequest{}, errors.New("empty connector.ingest_webhook params")
	}
	// Support canonical Wire v2 wrapper `{"principal":..., "request":{...}}` AND flat IngestWebhookRequest JSON.
	var wrapper struct {
		Request json.RawMessage `json:"request"`
	}
	target := raw
	if err := json.Unmarshal(raw, &wrapper); err == nil && len(bytes.TrimSpace(wrapper.Request)) > 0 && string(bytes.TrimSpace(wrapper.Request)) != "null" {
		target = wrapper.Request
	}
	var req ingestWebhookRequest
	if err := json.Unmarshal(target, &req); err != nil {
		return ingestWebhookRequest{}, fmt.Errorf("invalid connector.ingest_webhook payload: %w", err)
	}
	return req, nil
}

func resolveWebhookRawBody(req ingestWebhookRequest) []byte {
	if len(req.RawBody) > 0 {
		return req.RawBody
	}
	trimmed := bytes.TrimSpace(req.Body)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return trimmed
	}
	var asStr string
	if err := json.Unmarshal(trimmed, &asStr); err == nil {
		sTrim := strings.TrimSpace(asStr)
		if strings.HasPrefix(sTrim, "{") || strings.HasPrefix(sTrim, "[") {
			return []byte(sTrim)
		}
		if decoded, err := base64.StdEncoding.DecodeString(sTrim); err == nil && len(bytes.TrimSpace(decoded)) > 0 {
			return decoded
		}
		return []byte(asStr)
	}
	return trimmed
}

func (p *Plugin) handleConnectorIngestWebhookRPC(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	req, err := decodeIngestWebhookParams(params)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: p.scrub(err.Error())}
	}
	resp := p.processIngestWebhook(ctx, req)
	return json.Marshal(resp)
}

func (p *Plugin) handleConnectorIngestWebhookTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	req, err := decodeIngestWebhookParams(inv.Arguments)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: p.scrub(err.Error())}
	}
	resp := p.processIngestWebhook(ctx, req)
	raw, err := json.Marshal(resp)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: "marshal connector.ingest_webhook response failed"}
	}
	if resp.Rejected || !resp.Verified {
		return &extsdk.ToolResult{
			Content: firstNonEmpty(resp.Reason, "webhook verification failed"),
			Data:    raw,
			IsError: true,
		}, nil
	}
	return &extsdk.ToolResult{Data: raw}, nil
}

func (p *Plugin) processIngestWebhook(ctx context.Context, req ingestWebhookRequest) *ingestWebhookResponse {
	transientSecrets := extsdk.CloneSecrets(req.Secrets)
	defer func() {
		extsdk.ClearSecrets(req.Secrets)
		extsdk.ClearSecrets(transientSecrets)
	}()

	p.mu.RLock()
	wh := p.webhookHandler
	memTok := p.secrets.WebhookToken
	memAES := p.secrets.EncodingAESKey
	memAppID := p.rtCfg.AppID
	p.mu.RUnlock()

	token := firstNonEmpty(
		transientSecrets["webhook_token"],
		transientSecrets["token"],
		transientSecrets["webhook_secret"],
		memTok,
	)
	aesKey := firstNonEmpty(
		transientSecrets["encoding_aes_key"],
		transientSecrets["aes_key"],
		memAES,
	)
	scrubExtra := func(msg string) string {
		return security.ScrubSecrets(p.scrub(msg), token, aesKey)
	}

	if wh == nil {
		wh = adapters.NewWebhookHandler(adapters.WebhookConfig{
			Token:          token,
			EncodingAESKey: aesKey,
			AppID:          memAppID,
		}, p.store, p.handleWebhookEventAsync)
	}

	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		if strings.TrimSpace(req.Query["check_str"]) != "" {
			method = http.MethodGet
		} else {
			method = http.MethodPost
		}
	}

	switch method {
	case http.MethodGet:
		decoded, err := wh.ProcessChallenge(req.Query, req.Headers, req.Timestamp, token)
		if err != nil {
			return &ingestWebhookResponse{
				Verified: false,
				Rejected: true,
				Reason:   scrubExtra(err.Error()),
			}
		}
		return &ingestWebhookResponse{
			Verified:            true,
			DeliveryID:          strings.TrimSpace(req.DeliveryID),
			EventType:           "url_verification",
			Ignored:             true,
			ChallengePlaintext:  decoded,
			ResponseContentType: "text/plain",
			ResponseBody:        decoded,
		}

	case http.MethodPost:
		rawBody := resolveWebhookRawBody(req)
		pushRes, err := wh.ProcessEventPush(ctx, req.Query, req.Headers, req.Timestamp, rawBody, token, aesKey)
		if err != nil {
			return &ingestWebhookResponse{
				Verified: false,
				Rejected: true,
				Reason:   scrubExtra(err.Error()),
			}
		}
		return &ingestWebhookResponse{
			Verified:            true,
			DeliveryID:          firstNonEmpty(pushRes.TraceID, req.DeliveryID),
			EventType:           pushRes.Event,
			Ignored:             true,
			ResponseContentType: "text/plain",
			ResponseBody:        pushRes.AckBody,
		}

	default:
		return &ingestWebhookResponse{
			Verified: false,
			Rejected: true,
			Reason:   fmt.Sprintf("unsupported webhook method %q", method),
		}
	}
}

func (p *Plugin) executeWemeetTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case ToolWemeetListMeetings:
		var args struct {
			SpaceSlug string `json:"space_slug"`
			Limit     int    `json:"limit"`
			Cursor    string `json:"cursor"`
		}
		if len(inv.Arguments) > 0 {
			_ = json.Unmarshal(inv.Arguments, &args)
		}
		space := firstNonEmpty(args.SpaceSlug, inv.SpaceSlug)
		recs, nextCursor, err := p.store.ListMeetingImports(ctx, store.ListMeetingsFilter{
			SpaceSlug: space,
			Limit:     args.Limit,
			Cursor:    args.Cursor,
		})
		if err != nil {
			return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
		}
		items := make([]map[string]any, 0, len(recs))
		for _, r := range recs {
			items = append(items, p.meetingSummaryView(r))
		}
		raw, _ := json.Marshal(map[string]any{
			"meetings":    items,
			"total":       len(items),
			"next_cursor": nextCursor,
		})
		return &extsdk.ToolResult{Data: raw}, nil

	case ToolWemeetGetMeeting:
		var args struct {
			ID           string `json:"id"`
			RecordFileID string `json:"record_file_id"`
			SharingID    string `json:"sharing_id"`
			SpaceSlug    string `json:"space_slug"`
		}
		if len(inv.Arguments) > 0 {
			_ = json.Unmarshal(inv.Arguments, &args)
		}
		var (
			rec *store.MeetingImportRecord
			err error
		)
		if strings.TrimSpace(args.ID) != "" {
			rec, err = p.store.GetMeetingImport(ctx, args.ID)
		} else {
			space := firstNonEmpty(args.SpaceSlug, inv.SpaceSlug)
			rec, err = p.store.FindMeetingByAlias(ctx, space, "", args.RecordFileID, args.SharingID)
		}
		if err != nil {
			return &extsdk.ToolResult{Content: "meeting not found", IsError: true}, nil
		}
		md := normalizer.RenderMarkdown(&rec.Payload)
		raw, _ := json.Marshal(map[string]any{
			"meeting":  p.meetingSummaryView(*rec),
			"markdown": md,
		})
		return &extsdk.ToolResult{Content: md, Data: raw}, nil

	case ToolWemeetSearchMeetings:
		var args struct {
			Query     string `json:"query"`
			SpaceSlug string `json:"space_slug"`
			Limit     int    `json:"limit"`
		}
		if err := json.Unmarshal(inv.Arguments, &args); err != nil || strings.TrimSpace(args.Query) == "" {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "query is required"}
		}
		space := firstNonEmpty(args.SpaceSlug, inv.SpaceSlug)
		recs, _, err := p.store.ListMeetingImports(ctx, store.ListMeetingsFilter{
			SpaceSlug: space,
			Query:     args.Query,
			Limit:     args.Limit,
		})
		if err != nil {
			return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
		}
		items := make([]map[string]any, 0, len(recs))
		for _, r := range recs {
			items = append(items, p.meetingSummaryView(r))
		}
		raw, _ := json.Marshal(map[string]any{"query": args.Query, "meetings": items, "total": len(items)})
		return &extsdk.ToolResult{Data: raw}, nil

	case ToolWemeetSyncStatus:
		var args struct {
			SpaceSlug string `json:"space_slug"`
		}
		if len(inv.Arguments) > 0 {
			_ = json.Unmarshal(inv.Arguments, &args)
		}
		st := p.buildSyncStatus(ctx, firstNonEmpty(args.SpaceSlug, inv.SpaceSlug))
		raw, _ := json.Marshal(st)
		return &extsdk.ToolResult{Data: raw}, nil

	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeMethodNotFound, Message: fmt.Sprintf("unknown tool %q", inv.ToolName)}
	}
}

// --- Transparent HTTP Transport Adapter (rewrites internalTransparentHdr into body_text/body_base64 on wire) ---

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

func (t *transparentHTTPTransport) ReadFrame(ctx context.Context) ([]byte, error) {
	payload, err := t.Transport.ReadFrame(ctx)
	if err != nil {
		return nil, err
	}
	return rewriteIncomingConnectorToolFrame(payload), nil
}

func (t *transparentHTTPTransport) WriteFrame(ctx context.Context, payload []byte) error {
	return t.Transport.WriteFrame(ctx, rewriteTransparentHTTPFrame(payload))
}

func isConnectorToolName(name string) bool {
	switch strings.TrimSpace(name) {
	case extsdk.ToolConnectorHealthProbe, extsdk.ToolConnectorSyncDelta, extsdk.ToolConnectorResolveACL, ToolConnectorIngestWebhook:
		return true
	default:
		return false
	}
}

func isConnectorToolInvokeParams(params json.RawMessage) bool {
	if len(params) == 0 {
		return false
	}
	var peek struct {
		ToolName string `json:"tool_name"`
		Name     string `json:"name"`
		Tool     string `json:"tool"`
	}
	if err := json.Unmarshal(params, &peek); err != nil {
		return false
	}
	return isConnectorToolName(firstNonEmpty(peek.ToolName, peek.Name, peek.Tool))
}

func rewriteIncomingConnectorToolFrame(payload []byte) []byte {
	if !bytes.Contains(payload, []byte("connector.")) {
		return payload
	}
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(payload, &frame); err != nil {
		return payload
	}
	var method string
	if err := json.Unmarshal(frame["method"], &method); err != nil {
		return payload
	}
	if method != wireclient.MethodToolInvoke && method != wireclient.MethodToolCall {
		return payload
	}
	if !isConnectorToolInvokeParams(frame["params"]) {
		return payload
	}
	rewrittenMethod, _ := json.Marshal(internalMethodConnectorInvoke)
	frame["method"] = rewrittenMethod
	out, err := json.Marshal(frame)
	if err != nil {
		return payload
	}
	return out
}

func rewriteTransparentHTTPFrame(payload []byte) []byte {
	if !strings.Contains(string(payload), internalTransparentHdr) {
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
	mode := res.Headers[internalTransparentHdr]
	if mode != "text" && mode != "base64" {
		return payload
	}
	var strVal string
	if err := json.Unmarshal(res.Body, &strVal); err != nil {
		return payload
	}
	hdrs := make(map[string]string, len(res.Headers))
	for k, v := range res.Headers {
		if k == internalTransparentHdr {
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
		"Content-Type":         contentType,
		internalTransparentHdr: "text",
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
		"Content-Type":         contentType,
		internalTransparentHdr: "base64",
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

// --- HTTP Invoke Router (`/apps/ext-tencent-meeting/*` + `/api/v1/ext/routes/ext-tencent-meeting/*`) ---

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}

	// 1. Static read-only embedded Tone UI assets at /apps/ext-tencent-meeting/*
	if rawPath == staticAppPrefix || strings.HasPrefix(rawPath, staticAppPrefix+"/") {
		if method != http.MethodGet && method != http.MethodHead {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		data, ct, ok := ReadEmbeddedWebAsset(rawPath)
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "asset not found"}), nil
		}
		cc := "public, max-age=300"
		if strings.HasPrefix(ct, "text/html") {
			cc = "no-cache"
		}
		if strings.HasPrefix(ct, "text/") || ct == "image/svg+xml" || ct == "application/json" {
			return transparentTextResponse(http.StatusOK, ct, string(data), map[string]string{"Cache-Control": cc}), nil
		}
		return transparentBytesResponse(http.StatusOK, ct, data, map[string]string{"Cache-Control": cc}), nil
	}

	// 2. Normalize API path (host strips /api/v1/ext/routes/ext-tencent-meeting; accept both + optional /api prefix).
	cleanPath := strings.TrimPrefix(rawPath, routeAPIPrefix)
	cleanPath = "/" + strings.TrimLeft(cleanPath, "/")
	if strings.HasPrefix(cleanPath, "/api/") {
		cleanPath = strings.TrimPrefix(cleanPath, "/api")
	}
	cleanPath = strings.TrimRight(cleanPath, "/")
	if cleanPath == "" {
		cleanPath = "/"
	}
	q, _ := url.ParseQuery(req.Query)
	if cleanPath == "/healthz" && method == http.MethodGet {
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":      true,
			"state":        "ready",
			"plugin":       p.cfg.Slug,
			"version":      p.cfg.Version,
			"schema":       store.SchemaName,
			"storage_mode": p.store.Mode(),
		}), nil
	}
	if cleanPath == "/companion/userscript.js" && method == http.MethodGet {
		return transparentTextResponse(http.StatusOK, "text/javascript; charset=utf-8", string(embeddedUserscript), map[string]string{
			"Cache-Control":       "no-cache",
			"Content-Disposition": `attachment; filename="fdbase-tencent-meeting.user.js"`,
		}), nil
	}

	if err := appstorekit.RequireReadAccess(req.Principal); err != nil {
		return wireclient.JSONResponse(http.StatusUnauthorized, map[string]string{"error": "authentication required"}), nil
	}
	tenantScope := appstorekit.ExtractTenant(req.Principal)
	if !tenantScope.IsEmpty() {
		ctx = appstorekit.WithTenant(extsdk.WithPrincipal(ctx, req.Principal), tenantScope)
	} else {
		ctx = extsdk.WithPrincipal(ctx, req.Principal)
	}

	switch {
	case cleanPath == "/mobile/summary" && method == http.MethodGet:
		return p.handleMobileSummary(ctx, req.Principal, q), nil

	case cleanPath == "/config" && method == http.MethodGet:
		return wireclient.JSONResponse(http.StatusOK, p.getConfigResponse()), nil

	case (cleanPath == "/config" && (method == http.MethodPut || method == http.MethodPost)):
		if err := appstorekit.RequireAdminAccess(req.Principal); err != nil {
			code := http.StatusForbidden
			if errors.Is(err, appstorekit.ErrUnauthenticated) {
				code = http.StatusUnauthorized
			}
			return wireclient.JSONResponse(code, map[string]string{"error": err.Error()}), nil
		}
		return p.handleUpdateConfig(ctx, req.Body), nil

	case cleanPath == "/meetings" && method == http.MethodGet:
		if tenantScope.IsEmpty() {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": "missing tenant org_id or space_id"}), nil
		}
		reqSpace := strings.TrimSpace(q.Get("space_slug"))
		if reqSpace != "" && reqSpace != tenantScope.SpaceID {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": "cross-space access forbidden"}), nil
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		recs, nextCursor, err := p.store.ListMeetingImports(ctx, store.ListMeetingsFilter{
			OrgID:     tenantScope.OrgID,
			SpaceID:   tenantScope.SpaceID,
			SpaceSlug: tenantScope.SpaceID,
			Cursor:    q.Get("cursor"),
			Limit:     limit,
			Query:     q.Get("q"),
		})
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": p.scrub(err.Error())}), nil
		}
		items := make([]map[string]any, 0, len(recs))
		for _, r := range recs {
			items = append(items, p.meetingSummaryView(r))
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"meetings":    items,
			"total":       len(items),
			"next_cursor": nextCursor,
		}), nil

	case cleanPath == "/ingest/file" && method == http.MethodPost:
		if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": err.Error()}), nil
		}
		return p.handleIngestFile(ctx, req.Body), nil

	case cleanPath == "/ingest/upload/init" && method == http.MethodPost:
		if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": err.Error()}), nil
		}
		return p.handleUploadInit(ctx, req.Body), nil

	case cleanPath == "/ingest/upload/chunk" && method == http.MethodPost:
		if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": err.Error()}), nil
		}
		return p.handleUploadChunk(ctx, req.Body), nil

	case cleanPath == "/ingest/upload/complete" && method == http.MethodPost:
		if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": err.Error()}), nil
		}
		return p.handleUploadComplete(ctx, req.Body), nil

	case cleanPath == "/ingest/browser" && method == http.MethodPost:
		if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": err.Error()}), nil
		}
		return p.handleIngestBrowser(ctx, req.Body), nil

	case cleanPath == "/ingest/share-url" && method == http.MethodPost:
		if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": err.Error()}), nil
		}
		return p.handleIngestShareURL(ctx, req.Body), nil

	case cleanPath == "/sync/trigger" && method == http.MethodPost:
		if err := appstorekit.RequireWriteAccess(req.Principal); err != nil {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": err.Error()}), nil
		}
		return p.handleSyncTrigger(ctx, req.Body), nil

	case cleanPath == "/sync/status" && method == http.MethodGet:
		if tenantScope.IsEmpty() {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": "missing tenant org_id or space_id"}), nil
		}
		return wireclient.JSONResponse(http.StatusOK, p.buildSyncStatus(ctx, tenantScope.SpaceID)), nil

	default:
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
	}
}

func (p *Plugin) getConfigResponse() map[string]any {
	p.mu.RLock()
	cfg := p.rtCfg
	sec := p.secrets
	p.mu.RUnlock()

	secFlags := map[string]bool{
		"secret_id":        strings.TrimSpace(sec.SecretID) != "",
		"secret_key":       strings.TrimSpace(sec.SecretKey) != "",
		"webhook_token":    strings.TrimSpace(sec.WebhookToken) != "",
		"encoding_aes_key": strings.TrimSpace(sec.EncodingAESKey) != "",
		"sts_token":        strings.TrimSpace(sec.STSToken) != "",
		"fdbase_pat":       strings.TrimSpace(sec.FDBasePAT) != "",
	}
	return map[string]any{
		"auth_mode":                         cfg.AuthMode,
		"app_id":                            cfg.AppID,
		"sdk_id":                            cfg.SdkID,
		"target_space_slug":                 cfg.TargetSpaceSlug,
		"enable_vfs_markdown_mirror":        cfg.EnableVFSMarkdownMirror,
		"enable_meetings_center_sink":       cfg.EnableMeetingsCenterSink,
		"allow_download_disabled_companion": cfg.AllowDownloadDisabledCompanion,
		"webhook_endpoint_hint":             cfg.WebhookEndpointHint,
		"secrets_configured":                secFlags,
		"secret_id_configured":              secFlags["secret_id"],
		"secret_key_configured":             secFlags["secret_key"],
		"webhook_token_configured":          secFlags["webhook_token"],
		"encoding_aes_key_configured":       secFlags["encoding_aes_key"],
		"sts_token_configured":              secFlags["sts_token"],
		"fdbase_pat_configured":             secFlags["fdbase_pat"],
	}
}

func (p *Plugin) handleUpdateConfig(ctx context.Context, body []byte) wireclient.HTTPInvokeResult {
	var in struct {
		AuthMode                       *string `json:"auth_mode"`
		AppID                          *string `json:"app_id"`
		SdkID                          *string `json:"sdk_id"`
		TargetSpaceSlug                *string `json:"target_space_slug"`
		EnableVFSMarkdownMirror        *bool   `json:"enable_vfs_markdown_mirror"`
		EnableMeetingsCenterSink       *bool   `json:"enable_meetings_center_sink"`
		AllowDownloadDisabledCompanion *bool   `json:"allow_download_disabled_companion"`
		// Write-only secrets (kept only in memory; never persisted to DB, never echoed back)
		SecretID       *string `json:"secret_id"`
		SecretKey      *string `json:"secret_key"`
		WebhookToken   *string `json:"webhook_token"`
		EncodingAESKey *string `json:"encoding_aes_key"`
		STSToken       *string `json:"sts_token"`
		FDBasePAT      *string `json:"fdbase_pat"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid config payload"})
	}

	p.mu.Lock()
	if in.AuthMode != nil {
		switch strings.TrimSpace(*in.AuthMode) {
		case "enterprise_aksk", "tmeet_cli", "manual_only":
			p.rtCfg.AuthMode = strings.TrimSpace(*in.AuthMode)
		default:
			p.mu.Unlock()
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid auth_mode"})
		}
	}
	if in.AppID != nil {
		p.rtCfg.AppID = strings.TrimSpace(*in.AppID)
	}
	if in.SdkID != nil {
		p.rtCfg.SdkID = strings.TrimSpace(*in.SdkID)
	}
	if in.TargetSpaceSlug != nil {
		p.rtCfg.TargetSpaceSlug = strings.TrimSpace(*in.TargetSpaceSlug)
	}
	if in.EnableVFSMarkdownMirror != nil {
		p.rtCfg.EnableVFSMarkdownMirror = *in.EnableVFSMarkdownMirror
	}
	if in.EnableMeetingsCenterSink != nil {
		p.rtCfg.EnableMeetingsCenterSink = *in.EnableMeetingsCenterSink
	}
	if in.AllowDownloadDisabledCompanion != nil {
		p.rtCfg.AllowDownloadDisabledCompanion = *in.AllowDownloadDisabledCompanion
	}
	if in.SecretID != nil && strings.TrimSpace(*in.SecretID) != "" {
		p.secrets.SecretID = strings.TrimSpace(*in.SecretID)
	}
	if in.SecretKey != nil && strings.TrimSpace(*in.SecretKey) != "" {
		p.secrets.SecretKey = strings.TrimSpace(*in.SecretKey)
	}
	if in.WebhookToken != nil && strings.TrimSpace(*in.WebhookToken) != "" {
		p.secrets.WebhookToken = strings.TrimSpace(*in.WebhookToken)
	}
	if in.EncodingAESKey != nil && strings.TrimSpace(*in.EncodingAESKey) != "" {
		p.secrets.EncodingAESKey = strings.TrimSpace(*in.EncodingAESKey)
	}
	if in.STSToken != nil && strings.TrimSpace(*in.STSToken) != "" {
		p.secrets.STSToken = strings.TrimSpace(*in.STSToken)
	}
	if in.FDBasePAT != nil && strings.TrimSpace(*in.FDBasePAT) != "" {
		p.secrets.FDBasePAT = strings.TrimSpace(*in.FDBasePAT)
	}
	p.rebuildEnterpriseLocked()
	cfgSnap := p.rtCfg
	p.mu.Unlock()

	space := firstNonEmpty(cfgSnap.TargetSpaceSlug, "default")
	_, _ = p.store.UpsertSyncBinding(ctx, store.SyncBinding{
		SpaceSlug: space,
		AuthMode:  cfgSnap.AuthMode,
		Status:    "active",
		ConfigMeta: map[string]any{
			"app_id":                            cfgSnap.AppID,
			"sdk_id":                            cfgSnap.SdkID,
			"target_space_slug":                 cfgSnap.TargetSpaceSlug,
			"enable_vfs_markdown_mirror":        cfgSnap.EnableVFSMarkdownMirror,
			"enable_meetings_center_sink":       cfgSnap.EnableMeetingsCenterSink,
			"allow_download_disabled_companion": cfgSnap.AllowDownloadDisabledCompanion,
		},
	})

	return wireclient.JSONResponse(http.StatusOK, p.getConfigResponse())
}

func (p *Plugin) handleIngestFile(ctx context.Context, body []byte) wireclient.HTTPInvokeResult {
	if len(body) > maxDirectFileIngestBytes {
		return wireclient.JSONResponse(http.StatusRequestEntityTooLarge, map[string]string{
			"error": "request exceeds 4 MiB limit; use /ingest/upload/init chunked upload",
		})
	}
	var in struct {
		Filename        string `json:"filename"`
		ContentBase64   string `json:"content_base64"`
		ContentType     string `json:"content_type"`
		SpaceSlug       string `json:"space_slug"`
		Title           string `json:"title"`
		ForceOverwrite  bool   `json:"force_overwrite"`
		ConsentAck      bool   `json:"consent_ack"`
		ConsentMode     string `json:"consent_mode"`
		RetentionPolicy string `json:"retention_policy"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid file ingest payload"})
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(in.ContentBase64))
	if err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid content_base64"})
	}
	consent := normalizer.ConsentMeta{
		ConsentAck:      in.ConsentAck,
		ConsentMode:     in.ConsentMode,
		RetentionPolicy: firstNonEmpty(in.RetentionPolicy, normalizer.RetentionKeep),
	}
	return p.processUploadedBytes(ctx, in.Filename, in.ContentType, in.SpaceSlug, in.Title, in.ForceOverwrite, consent, data)
}

func (p *Plugin) handleUploadInit(ctx context.Context, body []byte) wireclient.HTTPInvokeResult {
	var in struct {
		Filename        string `json:"filename"`
		TotalSize       int64  `json:"total_size"`
		TotalChunks     int    `json:"total_chunks"`
		ContentType     string `json:"content_type"`
		SpaceSlug       string `json:"space_slug"`
		Title           string `json:"title"`
		ForceOverwrite  bool   `json:"force_overwrite"`
		ConsentAck      bool   `json:"consent_ack"`
		ConsentMode     string `json:"consent_mode"`
		RetentionPolicy string `json:"retention_policy"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid upload init payload"})
	}
	isAudio := isAudioFilename(in.Filename)
	consent := normalizer.ConsentMeta{
		ConsentAck:      in.ConsentAck,
		ConsentMode:     in.ConsentMode,
		RetentionPolicy: firstNonEmpty(in.RetentionPolicy, normalizer.RetentionKeep),
	}
	if err := normalizer.ValidateConsent(consent, isAudio); err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	space := p.resolveSpaceSlug(in.SpaceSlug)
	sess, err := p.store.InitUploadSession(ctx, space, in.Filename, in.TotalChunks, in.TotalSize, consent)
	if err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": p.scrub(err.Error())})
	}
	p.mu.Lock()
	p.uploadMeta[sess.ID] = uploadExtraMeta{
		Title:          strings.TrimSpace(in.Title),
		ContentType:    strings.TrimSpace(in.ContentType),
		ForceOverwrite: in.ForceOverwrite,
	}
	p.mu.Unlock()
	return wireclient.JSONResponse(http.StatusCreated, map[string]any{
		"upload_id":    sess.ID,
		"total_chunks": sess.TotalChunks,
		"space_slug":   sess.SpaceSlug,
	})
}

func (p *Plugin) handleUploadChunk(ctx context.Context, body []byte) wireclient.HTTPInvokeResult {
	var in struct {
		UploadID   string `json:"upload_id"`
		ChunkIndex int    `json:"chunk_index"`
		DataBase64 string `json:"data_base64"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid upload chunk payload"})
	}
	chunk, err := base64.StdEncoding.DecodeString(strings.TrimSpace(in.DataBase64))
	if err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid data_base64"})
	}
	sess, err := p.store.PutUploadChunk(ctx, in.UploadID, in.ChunkIndex, chunk)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		return wireclient.JSONResponse(status, map[string]string{"error": p.scrub(err.Error())})
	}
	return wireclient.JSONResponse(http.StatusOK, map[string]any{
		"upload_id":      sess.ID,
		"chunk_index":    in.ChunkIndex,
		"received_count": len(sess.Received),
		"total_chunks":   sess.TotalChunks,
	})
}

func (p *Plugin) handleUploadComplete(ctx context.Context, body []byte) wireclient.HTTPInvokeResult {
	var in struct {
		UploadID string `json:"upload_id"`
	}
	if err := json.Unmarshal(body, &in); err != nil || strings.TrimSpace(in.UploadID) == "" {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "upload_id is required"})
	}
	sess, data, err := p.store.CompleteUploadSession(ctx, in.UploadID)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		return wireclient.JSONResponse(status, map[string]string{"error": p.scrub(err.Error())})
	}
	p.mu.Lock()
	meta := p.uploadMeta[sess.ID]
	delete(p.uploadMeta, sess.ID)
	p.mu.Unlock()
	return p.processUploadedBytes(ctx, sess.Filename, meta.ContentType, sess.SpaceSlug, meta.Title, meta.ForceOverwrite, sess.Consent, data)
}

func (p *Plugin) processUploadedBytes(ctx context.Context, filename, contentType, spaceSlug, titleOverride string, force bool, consent normalizer.ConsentMeta, data []byte) wireclient.HTTPInvokeResult {
	isAudio := isAudioFilename(filename)
	if err := normalizer.ValidateConsent(consent, isAudio); err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	space := p.resolveSpaceSlug(spaceSlug)

	var payload *normalizer.CanonicalMeetingPayload
	if isAudio {
		title := firstNonEmpty(titleOverride, strings.TrimSuffix(path.Base(filename), path.Ext(filename)), "Uploaded Meeting Audio")
		payload = &normalizer.CanonicalMeetingPayload{
			SpaceSlug:     space,
			SourceChannel: normalizer.ChannelFileImport,
			QualityRank:   normalizer.QualityDualTrackAudio,
			Title:         title,
			StartedAt:     time.Now().UTC(),
			MediaRefs: []normalizer.MediaRef{{
				Kind:      "audio",
				Name:      filename,
				MIMEType:  firstNonEmpty(contentType, "audio/mp4"),
				SizeBytes: int64(len(data)),
			}},
			ConsentMeta: consent,
			SourcePerms: normalizer.SourcePermissions{DownloadAllowed: true, AccessLevel: "private"},
		}
		if err := normalizer.NormalizePayload(payload, space); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": p.scrub(err.Error())})
		}
	} else {
		parsed, err := adapters.ParseMeetingFile(data, adapters.FileParseOptions{
			Filename:      filename,
			ContentType:   contentType,
			SpaceSlug:     space,
			TitleOverride: titleOverride,
			ConsentMeta:   consent,
		})
		if err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": p.scrub(err.Error())})
		}
		payload = parsed
	}

	return p.ingestCanonicalHTTP(ctx, space, *payload, force, isAudio)
}

func (p *Plugin) handleIngestBrowser(ctx context.Context, body []byte) wireclient.HTTPInvokeResult {
	p.mu.RLock()
	allowDisabled := p.rtCfg.AllowDownloadDisabledCompanion
	defaultSpace := p.rtCfg.TargetSpaceSlug
	p.mu.RUnlock()

	payload, err := adapters.ParseAndValidateBrowserIngest(body, adapters.BrowserIngestOptions{
		SpaceSlug:                      firstNonEmpty(defaultSpace, "default"),
		AllowDownloadDisabledCompanion: allowDisabled,
	})
	if err != nil {
		var ingErr *adapters.IngestError
		if errors.As(err, &ingErr) && ingErr.StatusCode > 0 {
			return wireclient.JSONResponse(ingErr.StatusCode, map[string]any{
				"error": ingErr.Message,
				"code":  ingErr.Code,
				"field": ingErr.Field,
			})
		}
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": p.scrub(err.Error())})
	}
	space := p.resolveSpaceSlug(payload.SpaceSlug)
	return p.ingestCanonicalHTTP(ctx, space, *payload, false, false)
}

func (p *Plugin) handleIngestShareURL(ctx context.Context, body []byte) wireclient.HTTPInvokeResult {
	var in struct {
		ShareURL        string `json:"share_url"`
		Passcode        string `json:"passcode"`
		SpaceSlug       string `json:"space_slug"`
		ConsentAck      bool   `json:"consent_ack"`
		ConsentMode     string `json:"consent_mode"`
		RetentionPolicy string `json:"retention_policy"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid share_url payload"})
	}
	consent := normalizer.ConsentMeta{
		ConsentAck:      in.ConsentAck,
		ConsentMode:     in.ConsentMode,
		RetentionPolicy: firstNonEmpty(in.RetentionPolicy, normalizer.RetentionKeep),
	}
	if err := normalizer.ValidateConsent(consent, false); err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	space := p.resolveSpaceSlug(in.SpaceSlug)
	if err := p.tmeetClient.CheckAvailable(ctx); err != nil {
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"status":  "companion_required",
			"message": "未检测到已授权的 tmeet CLI，请在浏览器打开分享链接后使用伴侣一键推送到 FDBase。",
		})
	}
	payload, err := p.tmeetClient.ImportShareURL(ctx, space, in.ShareURL, in.Passcode, consent)
	if err != nil {
		if errors.Is(err, adapters.ErrTmeetQuotaBlocked) {
			return wireclient.JSONResponse(http.StatusTooManyRequests, map[string]any{
				"error": p.scrub(err.Error()),
				"code":  adapters.TmeetQuotaErrorCode,
			})
		}
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": p.scrub(err.Error())})
	}
	return p.ingestCanonicalHTTP(ctx, space, payload, false, false)
}

func (p *Plugin) handleSyncTrigger(ctx context.Context, body []byte) wireclient.HTTPInvokeResult {
	var in struct {
		Mode      string `json:"mode"`
		CheckOnly bool   `json:"check_only"`
		SpaceSlug string `json:"space_slug"`
	}
	if len(body) > 0 {
		_ = json.Unmarshal(body, &in)
	}
	p.mu.RLock()
	cfg := p.rtCfg
	ent := p.entClient
	p.mu.RUnlock()

	mode := firstNonEmpty(in.Mode, cfg.AuthMode, "manual_only")
	space := p.resolveSpaceSlug(in.SpaceSlug)

	switch mode {
	case "enterprise_aksk":
		if ent == nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{
				"error": "enterprise_aksk credentials (app_id, secret_id, secret_key) are not configured",
			})
		}
		if in.CheckOnly {
			if err := ent.HealthCheck(ctx); err != nil {
				return wireclient.JSONResponse(http.StatusBadGateway, map[string]string{"error": p.scrub(err.Error())})
			}
			return wireclient.JSONResponse(http.StatusOK, map[string]any{
				"ok":      true,
				"mode":    mode,
				"message": "企业版 OpenAPI 连通性自检通过",
			})
		}
		now := time.Now().UTC()
		recs, err := ent.ListRecords(ctx, now.Add(-7*24*time.Hour), now, adapters.ListRecordsOptions{})
		if err != nil {
			return wireclient.JSONResponse(http.StatusBadGateway, map[string]string{"error": p.scrub(err.Error())})
		}
		synced := 0
		for _, r := range recs {
			payload, err := ent.FetchMeetingCanonical(ctx, space, r, adapters.OperatorOptions{
				Consent: normalizer.ConsentMeta{
					ConsentAck:      true,
					ConsentMode:     normalizer.ConsentModeAnnouncedNotice,
					RetentionPolicy: normalizer.RetentionKeep,
				},
			})
			if err != nil {
				continue
			}
			if _, err := p.ingestCanonical(ctx, space, payload, false, false); err == nil {
				synced++
			}
		}
		p.mu.Lock()
		p.lastSyncAt = &now
		p.mu.Unlock()
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"ok":           true,
			"mode":         mode,
			"synced_count": synced,
			"message":      fmt.Sprintf("企业版补偿同步完成，处理 %d 条云录制", synced),
		})

	case "tmeet_cli":
		if err := p.tmeetClient.CheckAvailable(ctx); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "tmeet CLI 未安装或不可用"})
		}
		if blocked, until := p.tmeetClient.QuotaStatus(ctx, space); blocked {
			return wireclient.JSONResponse(http.StatusTooManyRequests, map[string]any{
				"error":               fmt.Sprintf("500246 配额熔断保护中，解除时间 %s", until.UTC().Format(time.RFC3339)),
				"code":                adapters.TmeetQuotaErrorCode,
				"quota_blocked_until": until.UTC().Format(time.RFC3339),
			})
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"ok":      true,
			"mode":    mode,
			"message": "tmeet CLI 就绪（个人版采用 WSS 事件驱动 + 手动分享链导入，不执行轮询）",
		})

	default:
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"ok":      true,
			"mode":    "manual_only",
			"message": "当前处于仅手动导入模式，可通过文件上传或浏览器伴侣导入",
		})
	}
}

func (p *Plugin) buildSyncStatus(ctx context.Context, spaceSlug string) map[string]any {
	p.mu.RLock()
	cfg := p.rtCfg
	sec := p.secrets
	wssActive := p.wssActive
	lastSync := p.lastSyncAt
	p.mu.RUnlock()

	space := p.resolveSpaceSlug(spaceSlug)
	tmeetInstalled := p.tmeetClient.CheckAvailable(ctx) == nil
	_, ffmpegErr := adapters.DetectFFmpeg()
	blocked, blockedUntil := p.tmeetClient.QuotaStatus(ctx, space)
	if !blocked {
		if b, err := p.store.GetSyncBinding(ctx, space); err == nil && b.QuotaBlockedUntil != nil && b.QuotaBlockedUntil.After(time.Now().UTC()) {
			blocked = true
			blockedUntil = *b.QuotaBlockedUntil
		}
	}

	out := map[string]any{
		"auth_mode":            cfg.AuthMode,
		"space_slug":           space,
		"tmeet_installed":      tmeetInstalled,
		"tmeet_logged_in":      tmeetInstalled && !blocked,
		"wss_active":           wssActive,
		"enterprise_ready":     strings.TrimSpace(cfg.AppID) != "" && strings.TrimSpace(sec.SecretID) != "" && strings.TrimSpace(sec.SecretKey) != "",
		"desktop_watch_status": "standby",
		"ffmpeg_available":     ffmpegErr == nil,
		"webhook_endpoint":     cfg.WebhookEndpointHint,
	}
	if blocked && !blockedUntil.IsZero() {
		out["quota_blocked_until"] = blockedUntil.UTC().Format(time.RFC3339)
	}
	if lastSync != nil {
		out["last_sync_at"] = lastSync.UTC().Format(time.RFC3339)
	}
	return out
}

type ingestOutcome struct {
	Record       store.MeetingImportRecord
	Action       string
	Upgraded     bool
	VFSRelPath   string
	FDBMeetingID string
	SinkWarnings []string
}

func (p *Plugin) ingestCanonical(ctx context.Context, spaceSlug string, payload normalizer.CanonicalMeetingPayload, force bool, isAudio bool) (*ingestOutcome, error) {
	space := p.resolveSpaceSlug(spaceSlug)
	res, err := p.store.UpsertMeetingImport(ctx, space, payload, force)
	if err != nil {
		return nil, err
	}
	out := &ingestOutcome{
		Record:       res.Record,
		Action:       res.Action,
		Upgraded:     res.Action == "upgraded",
		VFSRelPath:   res.Record.VFSRelPath,
		FDBMeetingID: res.Record.FDBMeetingID,
	}

	p.mu.RLock()
	cfg := p.rtCfg
	pat := p.secrets.FDBasePAT
	p.mu.RUnlock()

	var (
		newVFSPath   string
		newVFSSHA    string
		newMeetingID string
	)
	if cfg.EnableVFSMarkdownMirror && strings.TrimSpace(pat) != "" {
		mRes, mErr := p.vfsMirror.Mirror(ctx, &res.Record.Payload, sink.VFSMirrorOptions{
			Enabled:         true,
			SpaceSlug:       space,
			FDBasePAT:       pat,
			RelPath:         res.Record.VFSRelPath,
			ExpectedSHA256:  res.Record.VFSSHA256,
			RetryOnConflict: true,
		})
		if mErr != nil {
			out.SinkWarnings = append(out.SinkWarnings, "vfs_mirror: "+p.scrub(mErr.Error()))
		} else if mRes != nil && !mRes.Skipped {
			newVFSPath = mRes.RelPath
			newVFSSHA = mRes.SHA256
			out.VFSRelPath = mRes.RelPath
		}
	}

	if cfg.EnableMeetingsCenterSink && strings.TrimSpace(pat) != "" {
		src := sink.MeetingSourceTencentMeeting
		if res.Record.Payload.SourceChannel == normalizer.ChannelFileImport {
			src = sink.MeetingSourceUpload
		}
		ingRes, ingErr := p.meetingsSink.Ingest(ctx, &res.Record.Payload, sink.MeetingsIngestOptions{
			Enabled:          true,
			SpaceSlug:        space,
			FDBasePAT:        pat,
			Source:           src,
			TranscriptMDPath: out.VFSRelPath,
			IsAudioCapture:   isAudio,
		})
		if ingErr != nil {
			out.SinkWarnings = append(out.SinkWarnings, "meetings_sink: "+p.scrub(ingErr.Error()))
		} else if ingRes != nil && !ingRes.Skipped && ingRes.Meeting != nil {
			newMeetingID = ingRes.Meeting.ID
			out.FDBMeetingID = ingRes.Meeting.ID
		}
	}

	if newVFSPath != "" || newVFSSHA != "" || newMeetingID != "" {
		_ = p.store.UpdateMeetingSinkState(ctx, res.Record.ID, newVFSPath, newVFSSHA, newMeetingID)
		if updated, err := p.store.GetMeetingImport(ctx, res.Record.ID); err == nil {
			out.Record = *updated
		}
	}
	return out, nil
}

func (p *Plugin) ingestCanonicalHTTP(ctx context.Context, spaceSlug string, payload normalizer.CanonicalMeetingPayload, force bool, isAudio bool) wireclient.HTTPInvokeResult {
	out, err := p.ingestCanonical(ctx, spaceSlug, payload, force, isAudio)
	if err != nil {
		if errors.Is(err, normalizer.ErrDowngradeBlocked) {
			return wireclient.JSONResponse(http.StatusConflict, map[string]any{
				"error": err.Error(),
				"code":  "DOWNGRADE_BLOCKED",
			})
		}
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": p.scrub(err.Error())})
	}
	return wireclient.JSONResponse(http.StatusOK, map[string]any{
		"meeting":        p.meetingSummaryView(out.Record),
		"action":         out.Action,
		"upgraded":       out.Upgraded,
		"vfs_rel_path":   out.VFSRelPath,
		"fdb_meeting_id": out.FDBMeetingID,
		"sink_warnings":  out.SinkWarnings,
	})
}

func (p *Plugin) meetingSummaryView(r store.MeetingImportRecord) map[string]any {
	kbURI := fmt.Sprintf("fdb://%s/ext:%s/doc/%s", r.SpaceSlug, p.cfg.Slug, r.ID)
	if r.VFSRelPath != "" {
		kbURI = fmt.Sprintf("fdb://%s/file/%s", r.SpaceSlug, strings.TrimLeft(r.VFSRelPath, "/"))
	}
	meetingURI := ""
	if r.FDBMeetingID != "" {
		meetingURI = fmt.Sprintf("fdb://%s/ext:meetings/meeting/%s", r.SpaceSlug, r.FDBMeetingID)
	}
	return map[string]any{
		"id":             r.ID,
		"space_slug":     r.SpaceSlug,
		"canonical_key":  r.CanonicalKey,
		"record_file_id": r.RecordFileID,
		"sharing_id":     r.SharingID,
		"title":          r.Payload.Title,
		"source_channel": r.Payload.SourceChannel,
		"quality_rank":   r.QualityRank,
		"started_at":     r.Payload.StartedAt,
		"duration_ms":    r.Payload.DurationMS,
		"segment_count":  len(r.Payload.Segments),
		"vfs_rel_path":   r.VFSRelPath,
		"fdb_meeting_id": r.FDBMeetingID,
		"kb_uri":         kbURI,
		"meeting_uri":    meetingURI,
		"upgradable":     r.QualityRank < normalizer.QualityOfficialAPI,
		"updated_at":     r.UpdatedAt,
	}
}

func (p *Plugin) handleWebhookEventAsync(ctx context.Context, env adapters.WebhookEnvelope) error {
	p.mu.RLock()
	ent := p.entClient
	space := firstNonEmpty(p.rtCfg.TargetSpaceSlug, "default")
	p.mu.RUnlock()
	if ent == nil {
		return nil
	}
	for _, pl := range env.Payload {
		for _, rf := range pl.RecordingFiles {
			if strings.TrimSpace(rf.RecordFileID) == "" {
				continue
			}
			rec := adapters.EnterpriseRecordSummary{
				RecordFileID:    rf.RecordFileID,
				MeetingRecordID: rf.MeetingRecordID,
				ViewAddress:     rf.ViewAddress,
				SharingID:       rf.SharingID,
			}
			if pl.MeetingInfo != nil {
				rec.MeetingID = pl.MeetingInfo.MeetingID
				rec.MeetingCode = pl.MeetingInfo.MeetingCode
				rec.Subject = pl.MeetingInfo.Subject
				if pl.MeetingInfo.StartTime > 0 {
					rec.StartTime = time.Unix(pl.MeetingInfo.StartTime, 0).UTC()
				}
			}
			canonical, err := ent.FetchMeetingCanonical(ctx, space, rec, adapters.OperatorOptions{
				Consent: normalizer.ConsentMeta{
					ConsentAck:      true,
					ConsentMode:     normalizer.ConsentModeAnnouncedNotice,
					RetentionPolicy: normalizer.RetentionKeep,
				},
			})
			if err != nil {
				return err
			}
			if _, err := p.ingestCanonical(ctx, space, canonical, false, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *Plugin) rebuildEnterpriseLocked() {
	if strings.TrimSpace(p.rtCfg.AppID) != "" &&
		strings.TrimSpace(p.secrets.SecretID) != "" &&
		strings.TrimSpace(p.secrets.SecretKey) != "" {
		ent, err := adapters.NewEnterpriseClient(adapters.EnterpriseConfig{
			BaseURL:            p.cfg.EnterpriseBaseURL,
			AppID:              p.rtCfg.AppID,
			SdkID:              p.rtCfg.SdkID,
			SecretID:           p.secrets.SecretID,
			SecretKey:          p.secrets.SecretKey,
			STSToken:           p.secrets.STSToken,
			AllowedDomains:     p.allowedDomains,
			AllowInternalHosts: p.internalHosts,
			HTTPClient:         p.cfg.HTTPClient,
		})
		if err == nil {
			p.entClient = ent
		}
	} else {
		p.entClient = nil
	}

	if strings.TrimSpace(p.secrets.WebhookToken) != "" && strings.TrimSpace(p.secrets.EncodingAESKey) != "" {
		p.webhookHandler = adapters.NewWebhookHandler(adapters.WebhookConfig{
			Token:          p.secrets.WebhookToken,
			EncodingAESKey: p.secrets.EncodingAESKey,
			AppID:          p.rtCfg.AppID,
		}, p.store, p.handleWebhookEventAsync)
	} else {
		p.webhookHandler = nil
	}
}

func (p *Plugin) loadPersistedConfig(ctx context.Context) {
	bindings, err := p.store.ListSyncBindings(ctx)
	if err != nil || len(bindings) == 0 {
		return
	}
	b := bindings[0]
	if b.AuthMode != "" {
		p.rtCfg.AuthMode = b.AuthMode
	}
	if b.SpaceSlug != "" && b.SpaceSlug != "default" {
		p.rtCfg.TargetSpaceSlug = b.SpaceSlug
	}
	if v, ok := b.ConfigMeta["app_id"].(string); ok {
		p.rtCfg.AppID = v
	}
	if v, ok := b.ConfigMeta["sdk_id"].(string); ok {
		p.rtCfg.SdkID = v
	}
	if v, ok := b.ConfigMeta["target_space_slug"].(string); ok && v != "" {
		p.rtCfg.TargetSpaceSlug = v
	}
	if v, ok := b.ConfigMeta["enable_vfs_markdown_mirror"].(bool); ok {
		p.rtCfg.EnableVFSMarkdownMirror = v
	}
	if v, ok := b.ConfigMeta["enable_meetings_center_sink"].(bool); ok {
		p.rtCfg.EnableMeetingsCenterSink = v
	}
	if v, ok := b.ConfigMeta["allow_download_disabled_companion"].(bool); ok {
		p.rtCfg.AllowDownloadDisabledCompanion = v
	}
}

func (p *Plugin) resolveSpaceSlug(reqSpace string) string {
	p.mu.RLock()
	defSpace := p.rtCfg.TargetSpaceSlug
	p.mu.RUnlock()
	return firstNonEmpty(reqSpace, defSpace, "default")
}

func (p *Plugin) scrub(msg string) string {
	p.mu.RLock()
	sec := p.secrets
	p.mu.RUnlock()
	return security.ScrubSecrets(
		msg,
		p.cfg.Token,
		p.cfg.DatabaseURL,
		sec.SecretID,
		sec.SecretKey,
		sec.WebhookToken,
		sec.EncodingAESKey,
		sec.STSToken,
		sec.FDBasePAT,
	)
}

func isAudioFilename(name string) bool {
	ext := strings.ToLower(path.Ext(strings.TrimSpace(name)))
	return ext == ".mp4" || ext == ".m4a" || ext == ".wav" || ext == ".ogg" || ext == ".mp3"
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
