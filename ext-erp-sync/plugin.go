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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const (
	ToolERPUpsertConnection = "erp.upsert_connection"
	ToolERPListConnections  = "erp.list_connections"
	ToolERPTestConnection   = "erp.test_connection"
	ToolERPSyncRun          = "erp.sync_run"
	ToolERPListRecords      = "erp.list_records"
	ToolERPResolveConflict  = "erp.resolve_conflict"

	maxHTTPBodyBytes = 4 << 20 // 4 MiB for CSV/structured payload batches
)

// Config configures the ext-erp-sync sidecar plugin.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "unix_socket" | "reverse_ws" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	DatabaseURL       string
	DevEphemeral      bool
	SecretBox         *appstorekit.SecretBox
	HeartbeatInterval time.Duration
	DefaultBatchLimit int
	DefaultTimeoutSec int
	DefaultCreds      map[string]ConnectionCredentials
	SecurityOptions   URLSecurityOptions
	Now               func() time.Time
	Store             ERPStore
	Dialer            func(ctx context.Context) (wireclient.Transport, error)
}

// Plugin serves the Kingdee/Yonyou/Database Sync tools, Tone UI SPA, and REST APIs over FDBase ext/wire v2.
type Plugin struct {
	cfg       Config
	manifest  *extsdk.ManifestV2
	client    *wireclient.Client
	store     ERPStore
	engine    *SyncEngine
	now       func() time.Time
	closeOnce sync.Once
}

// NewPlugin validates the embedded manifest, initializes the dual-mode store (PG17 app_erp_sync or memory),
// wires all 6 ERP sync tools, static SPA assets, and REST endpoints onto the ext/wire v2 client.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded ext-erp-sync manifest: %w", err)
	}
	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = m.Slug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = m.Version
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = string(extsdk.TransportUnixSocket)
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	store := cfg.Store
	if store == nil {
		if strings.TrimSpace(cfg.DatabaseURL) != "" {
			box := cfg.SecretBox
			if box == nil {
				var boxErr error
				box, boxErr = appstorekit.NewSecretBoxFromEnv(cfg.Token)
				if boxErr != nil {
					return nil, fmt.Errorf("init app_erp_sync secretbox (set %s or FDBASE_PLUGIN_TOKEN): %w", appstorekit.EnvSecretKey, boxErr)
				}
			}
			initCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			pgStore, err := NewPGStore(initCtx, cfg.DatabaseURL, box)
			if err != nil {
				return nil, fmt.Errorf("init app_erp_sync pg17 store: %s", ScrubSecrets(err.Error(), cfg.DatabaseURL, cfg.Token))
			}
			store = pgStore
		} else if cfg.DevEphemeral {
			store = NewMemStoreWithSecretBox(cfg.SecretBox)
		} else {
			return nil, appstorekit.ErrDatabaseURLRequired
		}
	}

	engine := NewSyncEngine(SyncEngineConfig{
		Store:          store,
		SecOpts:        cfg.SecurityOptions,
		DefaultBatch:   cfg.DefaultBatchLimit,
		DefaultTimeout: cfg.DefaultTimeoutSec,
		DefaultCreds:   cfg.DefaultCreds,
		Now:            cfg.Now,
	})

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

	p := &Plugin{
		cfg:      cfg,
		manifest: &mCopy,
		store:    store,
		engine:   engine,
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
			"cap.erp.sync/v1",
			"cap.wire.ontology_provider/v1",
			"http.assets",
			wireclient.MethodHTTPInvoke,
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodPluginHealth,
			wireclient.MethodRPCCancel,
			wireclient.MethodOntologyQuery,
			wireclient.MethodOntologyGet,
			wireclient.MethodOntologyMutate,
		},
		Reconnect: cfg.Dialer == nil,
		Dialer:    p.wrapDialer(cfg),
	})

	p.client.HandleHealth(func(ctx context.Context) extsdk.HealthStatus {
		sum, _ := p.store.Summary(ctx)
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   fmt.Sprintf("ext-erp-sync ready (%d connection(s), %d record(s))", sum.ConnectionsTotal, sum.RecordsTotal),
			CheckedAt: p.now().UTC(),
			Details: map[string]string{
				"slug":         p.cfg.Slug,
				"version":      p.cfg.Version,
				"schema":       AppERPSyncSchemaName,
				"storage_mode": p.store.StorageMode(),
				"connections":  strconv.Itoa(sum.ConnectionsTotal),
				"records":      strconv.Itoa(sum.RecordsTotal),
				"conflicts":    strconv.Itoa(sum.ConflictsOpen),
			},
		}
	}).HandleTools(ERPToolSpecs(cfg.Slug), p.executeTool).
		HandleHTTP(p.handleWireHTTP).
		HandleOntologyQuery(p.handleOntologyQuery).
		HandleOntologyGet(p.handleOntologyGet).
		HandleOntologyMutate(p.handleOntologyMutate)

	p.engine.SetWireClient(p.client)

	return p, nil
}

// ERPToolSpecs returns all 6 AI Agent ToolSpecs provided by ext-erp-sync.
func ERPToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = DefaultPluginSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolERPUpsertConnection,
			Title:          "Create or Update ERP/Database Connection",
			Description:    "Create or update a Kingdee K3Cloud, Yonyou YonSuite/U8, PostgreSQL read-only view, or MySQL/CSV bridge connection with strict SSRF, read-only SQL, and masked secret protection.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"name", "adapter_kind"},
				"properties": map[string]any{
					"connection_id":       map[string]any{"type": "string", "description": "Optional existing connection ID to update."},
					"name":                map[string]any{"type": "string", "description": "Display name for this ERP or database source."},
					"adapter_kind":        map[string]any{"type": "string", "enum": []string{AdapterKingdeeK3Cloud, AdapterYonyouYonSuite, AdapterPostgresReadOnly, AdapterMySQLCSVBridge, AdapterStructuredPayload}},
					"endpoint_url":        map[string]any{"type": "string", "description": "HTTPS endpoint for Kingdee/Yonyou WebAPI."},
					"database_label":      map[string]any{"type": "string", "description": "Display database or warehouse label (never put passwords here)."},
					"account_id":          map[string]any{"type": "string", "description": "Kingdee acctID or Yonyou tenant/org ID."},
					"username":            map[string]any{"type": "string", "description": "ERP API username or app key identifier."},
					"app_key":             map[string]any{"type": "string", "description": "ERP AppKey / AppID."},
					"app_secret":          map[string]any{"type": "string", "format": "password", "writeOnly": true},
					"password":            map[string]any{"type": "string", "format": "password", "writeOnly": true},
					"token":               map[string]any{"type": "string", "format": "password", "writeOnly": true},
					"dsn":                 map[string]any{"type": "string", "format": "password", "writeOnly": true},
					"secret_ref":          map[string]any{"type": "string", "description": "Optional external secret reference key."},
					"default_entity":      map[string]any{"type": "string", "enum": []string{EntityCustomers, EntityProducts, EntityInventory, EntityOrders, EntityReceivables, EntityInvoices}, "default": EntityCustomers},
					"source_view_or_form": map[string]any{"type": "string", "description": "Kingdee FormId, Yonyou entity, or validated PostgreSQL read-only view name."},
					"cursor_field":        map[string]any{"type": "string", "description": "Incremental watermark column/field (e.g. FModifyDate, pubts, updated_at)."},
					"field_mapping":       map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
					"rate_limit_rpm":      map[string]any{"type": "integer", "minimum": 1, "maximum": 600, "default": 60},
					"timeout_seconds":     map[string]any{"type": "integer", "minimum": 5, "maximum": 120, "default": 30},
				},
			},
		},
		{
			Name:           ToolERPListConnections,
			Title:          "List ERP/Database Connections",
			Description:    "List configured ERP and read-only database connections, cursor watermarks, and masked secret status.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:           ToolERPTestConnection,
			Title:          "Test ERP/Database Connection",
			Description:    "Run read-only SSRF, SQL identifier, and authentication reachability checks on a configured connection.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"connection_id"},
				"properties": map[string]any{
					"connection_id": map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolERPSyncRun,
			Title:          "Run Incremental ERP/Database Sync",
			Description:    "Execute incremental cursor sync or mandatory zero-mutation dry-run reconciliation preview with exact integer-cent normalization, SHA-256 deduplication, and conflict detection.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"connection_id"},
				"properties": map[string]any{
					"connection_id":   map[string]any{"type": "string"},
					"entity_type":     map[string]any{"type": "string", "enum": []string{EntityCustomers, EntityProducts, EntityInventory, EntityOrders, EntityReceivables, EntityInvoices}},
					"dry_run":         map[string]any{"type": "boolean", "default": true, "description": "Preview exact created/updated/unchanged/conflict/error diffs with zero database mutation."},
					"cursor_override": map[string]any{"type": "string"},
					"reset_cursor":    map[string]any{"type": "boolean", "default": false},
					"batch_limit":     map[string]any{"type": "integer", "minimum": 1, "maximum": 2000, "default": 200},
					"conflict_policy": map[string]any{"type": "string", "enum": []string{"auto", "flag_all_updates"}, "default": "auto"},
					"rows":            map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					"csv_data":        map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:           ToolERPListRecords,
			Title:          "List Synced ERP Records & Conflicts",
			Description:    "List synced ERP/database master data and financial records filtered by connection, entity type, conflict state, or keyword.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"connection_id":  map[string]any{"type": "string"},
					"entity_type":    map[string]any{"type": "string", "enum": []string{EntityCustomers, EntityProducts, EntityInventory, EntityOrders, EntityReceivables, EntityInvoices}},
					"conflict_state": map[string]any{"type": "string", "enum": []string{ConflictNone, ConflictPending}},
					"q":              map[string]any{"type": "string"},
					"limit":          map[string]any{"type": "integer", "minimum": 1, "maximum": 500, "default": 200},
				},
			},
		},
		{
			Name:           ToolERPResolveConflict,
			Title:          "Resolve Sync Conflict",
			Description:    "Resolve a detected checksum or version conflict on a synced record using keep_source, keep_local, or skip.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"record_id", "resolution"},
				"properties": map[string]any{
					"record_id":  map[string]any{"type": "string"},
					"resolution": map[string]any{"type": "string", "enum": []string{ResolutionKeepSource, ResolutionKeepLocal, ResolutionSkip}},
					"note":       map[string]any{"type": "string"},
				},
			},
		},
	}
}

// Run starts the ext/wire v2 sidecar session until ctx is canceled.
func (p *Plugin) Run(ctx context.Context) error {
	defer p.Close()
	err := p.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close releases resources held by the wire client and backing PG17 / memory store.
func (p *Plugin) Close() {
	p.closeOnce.Do(func() {
		if p.client != nil {
			_ = p.client.Close()
		}
		if p.store != nil {
			p.store.Close()
		}
	})
}

func (p *Plugin) Ready() <-chan struct{}         { return p.client.Ready() }
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 { return p.manifest }
func (p *Plugin) StorageMode() string            { return p.store.StorageMode() }
func (p *Plugin) Engine() *SyncEngine            { return p.engine }
func (p *Plugin) Store() ERPStore                { return p.store }

// Dispatch exposes direct ext/wire v2 JSON-RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

func (p *Plugin) scrub(msg string) string {
	return ScrubSecrets(msg, p.cfg.DatabaseURL, p.cfg.Token)
}

func (p *Plugin) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	principal := inv.Principal
	if extsdk.IsPublicChannelVisibility(inv.ConversationVisibility) && !principal.IsPublicChannelPrincipal() {
		principal = extsdk.DerivePublicChannelPrincipal(principal, inv.SpaceSlug, nil)
	}
	isWriteTool := inv.ToolName == ToolERPUpsertConnection || inv.ToolName == ToolERPSyncRun || inv.ToolName == ToolERPResolveConflict
	if err := checkAuth(principal, isWriteTool); err != nil {
		return &extsdk.ToolResult{IsError: true, Content: p.scrub(err.Error())}, nil
	}
	tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if err != nil {
		return &extsdk.ToolResult{IsError: true, Content: p.scrub(err.Error())}, nil
	}
	ctx = tenantCtx
	actor := strings.TrimSpace(principal.UserID)
	switch inv.ToolName {
	case ToolERPUpsertConnection:
		var in UpsertConnectionInput
		if err := decodeToolInput(inv.Arguments, &in); err != nil {
			return nil, err
		}
		in.CreatedBy = actor
		conn, err := p.engine.UpsertConnection(ctx, in)
		if err != nil {
			return nil, errors.New(p.scrub(err.Error()))
		}
		return okToolResult(conn)

	case ToolERPListConnections:
		conns, err := p.store.ListConnections(ctx)
		if err != nil {
			return nil, errors.New(p.scrub(err.Error()))
		}
		sum, _ := p.store.Summary(ctx)
		return okToolResult(map[string]any{
			"connections": conns,
			"count":       len(conns),
			"summary":     sum,
		})

	case ToolERPTestConnection:
		var in struct {
			ConnectionID string `json:"connection_id"`
		}
		if err := decodeToolInput(inv.Arguments, &in); err != nil {
			return nil, err
		}
		res, err := p.engine.TestConnection(ctx, in.ConnectionID)
		if err != nil {
			// Return structured test result with OK=false when connection check fails.
			if res.ConnectionID != "" {
				return okToolResult(res)
			}
			return nil, errors.New(p.scrub(err.Error()))
		}
		return okToolResult(res)

	case ToolERPSyncRun:
		var in SyncRunInput
		if err := decodeToolInput(inv.Arguments, &in); err != nil {
			return nil, err
		}
		in.TriggeredBy = actor
		report, err := p.engine.RunSync(ctx, in)
		if err != nil {
			return nil, errors.New(p.scrub(err.Error()))
		}
		return okToolResult(report)

	case ToolERPListRecords:
		var filter ListRecordsFilter
		if err := decodeToolInput(inv.Arguments, &filter); err != nil {
			return nil, err
		}
		recs, err := p.store.ListRecords(ctx, filter)
		if err != nil {
			return nil, errors.New(p.scrub(err.Error()))
		}
		return okToolResult(map[string]any{
			"records": recs,
			"count":   len(recs),
		})

	case ToolERPResolveConflict:
		var in ResolveConflictInput
		if err := decodeToolInput(inv.Arguments, &in); err != nil {
			return nil, err
		}
		in.ResolvedBy = actor
		rec, err := p.engine.ResolveConflict(ctx, in)
		if err != nil {
			return nil, errors.New(p.scrub(err.Error()))
		}
		return okToolResult(rec)

	default:
		return nil, fmt.Errorf("unknown tool %q", inv.ToolName)
	}
}

func decodeToolInput(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func okToolResult(v any) (*extsdk.ToolResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &extsdk.ToolResult{
		Content: string(b),
		Data:    b,
	}, nil
}

// --- HTTP / Embedded Static Assets Dispatch ---

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	rawPath := strings.TrimSpace(req.Path)
	if idx := strings.IndexByte(rawPath, '?'); idx >= 0 {
		if req.Query == "" {
			req.Query = rawPath[idx+1:]
		}
		rawPath = rawPath[:idx]
	}

	// 1. Embedded Tone UI SPA assets: /apps/ext-erp-sync and /apps/ext-erp-sync/*
	if rawPath == "/apps/ext-erp-sync" || strings.HasPrefix(rawPath, "/apps/ext-erp-sync/") {
		return p.serveStaticAsset(method, rawPath), nil
	}

	// 2. Strip host route prefix if present.
	apiPath := rawPath
	for _, prefix := range []string{"/api/v1/ext/routes/ext-erp-sync", "/api/v1/ext/ext-erp-sync"} {
		if apiPath == prefix {
			apiPath = "/"
			break
		}
		if strings.HasPrefix(apiPath, prefix+"/") {
			apiPath = strings.TrimPrefix(apiPath, prefix)
			break
		}
	}

	// 3. Healthcheck (unauthenticated for host supervisor probe).
	if apiPath == "/healthz" && (method == http.MethodGet || method == http.MethodHead) {
		sum, _ := p.store.Summary(ctx)
		return jsonHTTPResult(http.StatusOK, map[string]any{
			"status":       "ok",
			"slug":         p.cfg.Slug,
			"version":      p.cfg.Version,
			"schema":       AppERPSyncSchemaName,
			"storage_mode": p.store.StorageMode(),
			"summary":      sum,
		}), nil
	}

	// 4. All business REST endpoints require authenticated internal principal (zero channel_public).
	if apiPath == "/mobile/summary" {
		if method != http.MethodGet {
			return jsonHTTPResult(http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"}), nil
		}
		qVals, _ := url.ParseQuery(req.Query)
		return p.handleMobileSummary(ctx, req.Principal, qVals), nil
	}
	if err := checkAuth(req.Principal, isWriteMethod(method, apiPath)); err != nil {
		return p.errorHTTPResult(err), nil
	}
	tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
	if err != nil {
		return p.errorHTTPResult(err), nil
	}
	ctx = tenantCtx

	queryVals, _ := url.ParseQuery(req.Query)
	segs := splitPathSegments(apiPath)
	actor := strings.TrimSpace(req.Principal.UserID)

	switch {
	case len(segs) == 1 && segs[0] == "presets" && method == http.MethodGet:
		return jsonHTTPResult(http.StatusOK, map[string]any{
			"presets": BuiltinMappingPresets(),
		}), nil

	case len(segs) == 1 && segs[0] == "connections" && method == http.MethodGet:
		conns, err := p.store.ListConnections(ctx)
		if err != nil {
			return p.errorHTTPResult(err), nil
		}
		sum, _ := p.store.Summary(ctx)
		return jsonHTTPResult(http.StatusOK, map[string]any{
			"connections": conns,
			"count":       len(conns),
			"summary":     sum,
		}), nil

	case len(segs) == 1 && segs[0] == "connections" && method == http.MethodPost:
		var in UpsertConnectionInput
		if err := decodeHTTPJSON(req.Body, &in); err != nil {
			return p.errorHTTPResult(err), nil
		}
		in.CreatedBy = actor
		conn, err := p.engine.UpsertConnection(ctx, in)
		if err != nil {
			return p.errorHTTPResult(err), nil
		}
		return jsonHTTPResult(http.StatusCreated, conn), nil

	case len(segs) == 2 && segs[0] == "connections" && method == http.MethodGet:
		conn, _, err := p.store.GetConnection(ctx, segs[1])
		if err != nil {
			return p.errorHTTPResult(err), nil
		}
		return jsonHTTPResult(http.StatusOK, conn), nil

	case len(segs) == 2 && segs[0] == "connections" && method == http.MethodDelete:
		existingConn, _, _ := p.store.GetConnection(ctx, segs[1])
		if err := p.store.DeleteConnection(ctx, segs[1]); err != nil {
			return p.errorHTTPResult(err), nil
		}
		if existingConn != nil {
			p.engine.deleteCredentialsFromHostVault(ctx, existingConn.ConnectionID, existingConn.SecretRef)
		}
		return jsonHTTPResult(http.StatusOK, map[string]any{"deleted": true, "connection_id": segs[1]}), nil

	case len(segs) == 3 && segs[0] == "connections" && segs[2] == "test" && method == http.MethodPost:
		res, err := p.engine.TestConnection(ctx, segs[1])
		if err != nil {
			if res.ConnectionID != "" {
				return jsonHTTPResult(http.StatusOK, res), nil
			}
			return p.errorHTTPResult(err), nil
		}
		return jsonHTTPResult(http.StatusOK, res), nil

	case len(segs) == 2 && segs[0] == "sync" && segs[1] == "run" && method == http.MethodPost:
		var in SyncRunInput
		if err := decodeHTTPJSON(req.Body, &in); err != nil {
			return p.errorHTTPResult(err), nil
		}
		in.TriggeredBy = actor
		report, err := p.engine.RunSync(ctx, in)
		if err != nil {
			return p.errorHTTPResult(err), nil
		}
		return jsonHTTPResult(http.StatusOK, report), nil

	case len(segs) == 1 && segs[0] == "runs" && method == http.MethodGet:
		limit, _ := strconv.Atoi(queryVals.Get("limit"))
		runs, err := p.store.ListSyncRuns(ctx, strings.TrimSpace(queryVals.Get("connection_id")), limit)
		if err != nil {
			return p.errorHTTPResult(err), nil
		}
		return jsonHTTPResult(http.StatusOK, map[string]any{
			"runs":  runs,
			"count": len(runs),
		}), nil

	case len(segs) == 2 && segs[0] == "runs" && method == http.MethodGet:
		run, err := p.store.GetSyncRun(ctx, segs[1])
		if err != nil {
			return p.errorHTTPResult(err), nil
		}
		return jsonHTTPResult(http.StatusOK, run), nil

	case len(segs) == 1 && segs[0] == "records" && method == http.MethodGet:
		limit, _ := strconv.Atoi(queryVals.Get("limit"))
		recs, err := p.store.ListRecords(ctx, ListRecordsFilter{
			ConnectionID:  strings.TrimSpace(queryVals.Get("connection_id")),
			EntityType:    strings.TrimSpace(queryVals.Get("entity_type")),
			ConflictState: strings.TrimSpace(queryVals.Get("conflict_state")),
			Query:         strings.TrimSpace(queryVals.Get("q")),
			Limit:         limit,
		})
		if err != nil {
			return p.errorHTTPResult(err), nil
		}
		sum, _ := p.store.Summary(ctx)
		return jsonHTTPResult(http.StatusOK, map[string]any{
			"records": recs,
			"count":   len(recs),
			"summary": sum,
		}), nil

	case len(segs) == 3 && segs[0] == "records" && segs[2] == "resolve" && method == http.MethodPost:
		var body struct {
			Resolution string `json:"resolution"`
			Note       string `json:"note"`
		}
		if err := decodeHTTPJSON(req.Body, &body); err != nil {
			return p.errorHTTPResult(err), nil
		}
		rec, err := p.engine.ResolveConflict(ctx, ResolveConflictInput{
			RecordID:   segs[1],
			Resolution: body.Resolution,
			Note:       body.Note,
			ResolvedBy: actor,
		})
		if err != nil {
			return p.errorHTTPResult(err), nil
		}
		return jsonHTTPResult(http.StatusOK, rec), nil

	default:
		return jsonHTTPResult(http.StatusNotFound, map[string]any{
			"error": map[string]any{"code": "NOT_FOUND", "message": "route not found"},
		}), nil
	}
}

func (p *Plugin) serveStaticAsset(method, rawPath string) wireclient.HTTPInvokeResult {
	if method != http.MethodGet && method != http.MethodHead {
		return jsonHTTPResult(http.StatusMethodNotAllowed, map[string]any{
			"error": map[string]any{"code": "METHOD_NOT_ALLOWED", "message": "only GET and HEAD are allowed"},
		})
	}
	data, mime, ok := ReadEmbeddedWebAsset(rawPath)
	if !ok {
		return jsonHTTPResult(http.StatusNotFound, map[string]any{
			"error": map[string]any{"code": "NOT_FOUND", "message": "asset not found"},
		})
	}
	cc := "public, max-age=300"
	if strings.HasPrefix(mime, "text/html") {
		cc = "no-cache"
	}
	hdrs := map[string]string{
		"Cache-Control":          cc,
		"X-Content-Type-Options": "nosniff",
	}
	if method == http.MethodHead {
		return transparentTextResponse(http.StatusOK, mime, "", hdrs)
	}
	if strings.HasPrefix(mime, "text/") || mime == "image/svg+xml" || mime == "application/json" {
		return transparentTextResponse(http.StatusOK, mime, string(data), hdrs)
	}
	return transparentBytesResponse(http.StatusOK, mime, data, hdrs)
}

func isWriteMethod(method, apiPath string) bool {
	if method == http.MethodGet || method == http.MethodHead {
		return false
	}
	// POST /connections/{id}/test is read-only.
	if method == http.MethodPost && strings.HasSuffix(apiPath, "/test") {
		return false
	}
	return true
}

func checkAuth(pr extsdk.Principal, requireWrite bool) error {
	if requireWrite {
		return appstorekit.RequireAdminAccess(pr)
	}
	if strings.TrimSpace(pr.UserID) == "" {
		return ErrUnauthorized
	}
	role := strings.ToLower(strings.TrimSpace(pr.Role))
	if pr.IsPublicChannelPrincipal() || role == "channel_public" || role == "guest" {
		return fmt.Errorf("%w: public channel principals cannot access ERP sync endpoints", ErrForbidden)
	}
	return appstorekit.RequireReadAccess(pr)
}

func decodeHTTPJSON(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		return fmt.Errorf("%w: request body is empty", ErrInvalidInput)
	}
	if len(raw) > maxHTTPBodyBytes {
		return fmt.Errorf("%w: request body exceeds %d bytes", ErrInvalidInput, maxHTTPBodyBytes)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("%w: invalid JSON payload", ErrInvalidInput)
	}
	return nil
}

func jsonHTTPResult(status int, payload any) wireclient.HTTPInvokeResult {
	b, _ := json.Marshal(payload)
	return wireclient.HTTPInvokeResult{
		StatusCode: status,
		Headers: map[string]string{
			"Content-Type":           "application/json",
			"X-Content-Type-Options": "nosniff",
		},
		Body: b,
	}
}

func (p *Plugin) errorHTTPResult(err error) wireclient.HTTPInvokeResult {
	status := http.StatusInternalServerError
	code := "INTERNAL_ERROR"
	switch {
	case errors.Is(err, ErrUnauthorized), errors.Is(err, appstorekit.ErrUnauthenticated):
		status = http.StatusUnauthorized
		code = "UNAUTHORIZED"
	case errors.Is(err, ErrForbidden), errors.Is(err, appstorekit.ErrForbidden), errors.Is(err, appstorekit.ErrPublicChannelWriteDenied):
		status = http.StatusForbidden
		code = "FORBIDDEN"
	case errors.Is(err, appstorekit.ErrMissingTenantScope):
		status = http.StatusBadRequest
		code = "MISSING_TENANT_SCOPE"
	case errors.Is(err, ErrNotFound):
		status = http.StatusNotFound
		code = "NOT_FOUND"
	case errors.Is(err, ErrSecurityBlocked):
		status = http.StatusForbidden
		code = "SECURITY_BLOCKED"
	case errors.Is(err, ErrSQLUnsafe):
		status = http.StatusBadRequest
		code = "SQL_UNSAFE"
	case errors.Is(err, ErrConflict):
		status = http.StatusConflict
		code = "CONFLICT"
	case errors.Is(err, ErrInvalidInput):
		status = http.StatusBadRequest
		code = "INVALID_INPUT"
	}
	return jsonHTTPResult(status, map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": p.scrub(err.Error()),
		},
	})
}

// Handler returns a standalone net/http.Handler for local smoke serving and integration testing.
func (p *Plugin) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rawBody json.RawMessage
		if r.Body != nil {
			defer r.Body.Close()
			b, err := io.ReadAll(io.LimitReader(r.Body, maxHTTPBodyBytes+1))
			if err == nil && len(b) > 0 {
				rawBody = b
			}
		}
		hdrs := make(map[string]string, len(r.Header))
		for k, vals := range r.Header {
			if len(vals) > 0 {
				hdrs[k] = vals[0]
			}
		}
		pr := extsdk.Principal{
			UserID: strings.TrimSpace(r.Header.Get("X-FDBase-User-ID")),
			OrgID:  strings.TrimSpace(r.Header.Get("X-FDBase-Org-ID")),
			Role:   strings.TrimSpace(r.Header.Get("X-FDBase-Role")),
		}
		res, err := p.handleWireHTTP(r.Context(), wireclient.HTTPInvokeParams{
			Principal: pr,
			Method:    r.Method,
			Path:      r.URL.Path,
			Query:     r.URL.RawQuery,
			Headers:   hdrs,
			Body:      rawBody,
		})
		if err != nil {
			res = p.errorHTTPResult(err)
		}
		mode := res.Headers[internalTransparentHeader]
		for k, v := range res.Headers {
			if k == internalTransparentHeader {
				continue
			}
			w.Header().Set(k, v)
		}
		w.WriteHeader(res.StatusCode)
		if r.Method == http.MethodHead {
			return
		}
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
