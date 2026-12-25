package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultBitableSlug      = "ext-conn-feishu-bitable"
	defaultFeishuBaseURL    = "https://open.feishu.cn"
	maxFeishuRespBytes      = 8 << 20
	maxFeishuTokenCacheSize = 64
)

type cachedFeishuToken struct {
	token   string
	expires time.Time
}

// Config configures the Feishu Bitable Tier C sidecar connector.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	BaseURL           string
	HeartbeatInterval time.Duration
	MaxMediaSizeBytes int64
	MediaSink         MediaTransferSink
	HTTPClient        *http.Client
	AllowCustomBase   bool // test seam for httptest loopback servers

	// Optional test/tuning overrides for deterministic unit tests.
	DataQPS       float64
	MetaQPS       float64
	MediaQPS      float64
	AntiLoopTTL   time.Duration
	NowFunc       func() time.Time
	SleepFunc     func(ctx context.Context, d time.Duration) error
	OnRetryNotice func(attempt int, wait time.Duration, reason string)
}

// Connector implements cap.kb.connector/v1 plus Bitable schema discovery, incremental sync,
// real-time CDC anti-loop handling, and HITL-approved batch writeback over ext/wire v2.
type Connector struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client

	dataLimiter  *tokenBucket
	metaLimiter  *tokenBucket
	mediaLimiter *tokenBucket
	mediaSem     chan struct{}
	retryPolicy  rateLimitPolicy
	loopGuard    *antiLoopCache

	tokenMu    sync.Mutex
	tokenCache map[string]cachedFeishuToken

	mediaMu    sync.Mutex
	mediaDedup map[string]cachedMediaEntry

	idemMu    sync.Mutex
	idemCache map[string]extsdk.WritebackResponse
}

// NewConnector builds a configured Feishu Bitable connector sidecar.
func NewConnector(cfg Config) (*Connector, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded feishu-bitable manifest: %w", err)
	}
	if err := extsdk.ValidateConnectorManifest(m); err != nil {
		return nil, fmt.Errorf("validate feishu-bitable connector manifest: %w", err)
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
	if strings.TrimSpace(cfg.BaseURL) == "" {
		cfg.BaseURL = defaultFeishuBaseURL
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.MaxMediaSizeBytes <= 0 {
		cfg.MaxMediaSizeBytes = defaultMaxMediaSizeBytes
	}
	if cfg.NowFunc == nil {
		cfg.NowFunc = func() time.Time { return time.Now().UTC() }
	}
	dataQPS := cfg.DataQPS
	if dataQPS <= 0 {
		dataQPS = defaultDataQPS
	}
	metaQPS := cfg.MetaQPS
	if metaQPS <= 0 {
		metaQPS = defaultMetaQPS
	}
	mediaQPS := cfg.MediaQPS
	if mediaQPS <= 0 {
		mediaQPS = defaultMediaQPS
	}

	hc := newHardenedHTTPClient(cfg.AllowCustomBase, m.Permissions.EgressDomains, cfg.HTTPClient)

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

	pol := defaultRateLimitPolicy()
	pol.nowFn = cfg.NowFunc
	if cfg.SleepFunc != nil {
		pol.sleepFn = cfg.SleepFunc
	}
	if cfg.OnRetryNotice != nil {
		pol.onRetryNotice = cfg.OnRetryNotice
	}

	c := &Connector{
		cfg:          cfg,
		manifest:     &mCopy,
		httpClient:   hc,
		dataLimiter:  newTokenBucket(dataQPS, int(dataQPS), cfg.NowFunc),
		metaLimiter:  newTokenBucket(metaQPS, int(metaQPS), cfg.NowFunc),
		mediaLimiter: newTokenBucket(mediaQPS, int(mediaQPS), cfg.NowFunc),
		mediaSem:     make(chan struct{}, maxConcurrentMediaDownloads),
		retryPolicy:  pol,
		loopGuard:    newAntiLoopCache(cfg.AntiLoopTTL, cfg.NowFunc),
		tokenCache:   make(map[string]cachedFeishuToken),
		mediaDedup:   make(map[string]cachedMediaEntry),
		idemCache:    make(map[string]extsdk.WritebackResponse),
	}

	toolSpecs := append([]extsdk.ToolSpec{}, extsdk.ConnectorToolSpecs(cfg.Slug)...)
	toolSpecs = append(toolSpecs, bitableToolSpecs(cfg.Slug)...)

	c.client = wireclient.New(wireclient.Config{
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
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodSearchQuery,
			wireclient.MethodResourceResolve,
			wireclient.MethodPluginHealth,
			wireclient.MethodConnectorSyncBatch,
			wireclient.MethodConnectorWriteback,
			MethodConnectorDiscoverSchema,
			MethodProcessCDCEvt,
		},
		SearchProvider:    "ext:" + cfg.Slug,
		ResourceProviders: []string{"ext:" + cfg.Slug},
	})

	c.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   "feishu-bitable connector ready",
			CheckedAt: c.now().UTC(),
		}
	}).HandleTools(toolSpecs, c.executeTool).
		HandleConnectorSyncBatch(c.handleSyncBatch).
		HandleConnectorWriteback(c.handleWriteback).
		HandleMethod(MethodConnectorDiscoverSchema, c.handleDiscoverSchemaRPC).
		HandleMethod(MethodProcessCDCEvt, c.handleProcessCDCEventRPC).
		HandleSearch("ext:"+cfg.Slug, c.handleSearch).
		HandleResource([]string{"ext:" + cfg.Slug}, c.handleResolve)

	return c, nil
}

func bitableToolSpecs(slug string) []extsdk.ToolSpec {
	return []extsdk.ToolSpec{
		{
			Name:           MethodConnectorDiscoverSchema,
			Title:          "Discover Feishu Bitable Schema",
			Description:    "Resolve a Feishu/Lark Bitable or Wiki URL and normalize all table fields, options, colors, relations, and read-only flags.",
			PluginSlug:     slug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
		},
		{
			Name:           wireclient.MethodConnectorSyncBatch,
			Title:          "Sync Feishu Bitable Batch",
			Description:    "Incrementally pull normalized records from Feishu Bitable with watermark cursor, full lineage, and bounded media transfer.",
			PluginSlug:     slug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
		},
		{
			Name:           wireclient.MethodConnectorWriteback,
			Title:          "Write Back to Feishu Bitable",
			Description:    "Execute HITL-approved batch writeback to Feishu Bitable with checksum conflict detection, read-only field stripping, and 30s anti-loop protection.",
			PluginSlug:     slug,
			RiskLevel:      extsdk.RiskL2,
			ReadOnly:       false,
			RequiredScopes: []string{"tables:write"},
		},
		{
			Name:           MethodProcessCDCEvt,
			Title:          "Process Feishu Bitable CDC Event",
			Description:    "Parse drive.file.bitable_record_changed_v1 webhook/WS events, batch_get updated records, and suppress 30s anti-loop echoes.",
			PluginSlug:     slug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
		},
	}
}

func (c *Connector) now() time.Time {
	if c.cfg.NowFunc != nil {
		return c.cfg.NowFunc()
	}
	return time.Now().UTC()
}

// Run starts the ext/wire v2 sidecar session and releases idle connections on exit.
func (c *Connector) Run(ctx context.Context) error {
	defer c.Close()
	err := c.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close releases idle outbound HTTP connections.
func (c *Connector) Close() {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

// Ready returns a channel closed once plugin.register succeeds.
func (c *Connector) Ready() <-chan struct{} { return c.client.Ready() }

// ManifestV2 returns the validated ManifestV2 for this connector.
func (c *Connector) ManifestV2() *extsdk.ManifestV2 { return c.manifest }

// Dispatch exposes direct wire v2 RPC dispatch for deterministic unit tests.
func (c *Connector) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return c.client.Dispatch(ctx, method, params)
}

func (c *Connector) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case extsdk.ToolConnectorHealthProbe:
		var in extsdk.ConnectorHealthProbeInput
		if len(inv.Arguments) > 0 {
			if err := json.Unmarshal(inv.Arguments, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
			}
		}
		out := c.probeHealth(ctx, in)
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	case extsdk.ToolConnectorSyncDelta:
		var in extsdk.ConnectorSyncDeltaInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		if err := in.Validate(); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		out, err := c.syncDeltaBridge(ctx, in)
		if err != nil {
			secrets := collectSecretValues(in.Secrets)
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), secrets...), IsError: true}, nil
		}
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	case extsdk.ToolConnectorResolveACL:
		var in extsdk.ConnectorResolveACLInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		out := c.resolveACL(in)
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	case MethodConnectorDiscoverSchema:
		var in DiscoverSchemaRequest
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		out, err := c.discoverSchema(ctx, in)
		if err != nil {
			secrets := collectSecretValues(mergeSecretsFromConfig(in.Config, in.Secrets))
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), secrets...), IsError: true}, nil
		}
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	case wireclient.MethodConnectorSyncBatch:
		var in extsdk.SyncBatchRequest
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		out, err := c.handleSyncBatch(ctx, inv.Principal, in)
		if err != nil {
			secrets := collectSecretValues(mergeSecretsFromConfig(in.Config, nil))
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), secrets...), IsError: true}, nil
		}
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	case wireclient.MethodConnectorWriteback:
		var in extsdk.WritebackRequest
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		out, err := c.handleWriteback(ctx, inv.Principal, in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error()), IsError: true}, nil
		}
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	case MethodProcessCDCEvt:
		var in ProcessCDCEventInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		out, err := c.ProcessRecordChangedEvent(ctx, in)
		if err != nil {
			secrets := collectSecretValues(mergeSecretsFromConfig(in.Config, in.Secrets))
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), secrets...), IsError: true}, nil
		}
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeMethodNotFound, Message: fmt.Sprintf("unknown tool %q", inv.ToolName)}
	}
}

func (c *Connector) resolveBaseURL(cfg map[string]any) (string, error) {
	base := c.cfg.BaseURL
	if cfg != nil {
		if raw, ok := cfg["api_base_url"].(string); ok && strings.TrimSpace(raw) != "" {
			base = strings.TrimSpace(raw)
		}
	}
	return validateBaseURL(base, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains, "feishu api_base_url")
}

func mergeSecretsFromConfig(cfg map[string]any, explicit map[string]string) map[string]string {
	out := make(map[string]string, len(explicit)+2)
	if cfg != nil {
		if nested, ok := cfg["secrets"].(map[string]any); ok {
			for k, v := range nested {
				if s, okStr := v.(string); okStr && strings.TrimSpace(s) != "" {
					out[k] = strings.TrimSpace(s)
				}
			}
		}
		if nestedStr, ok := cfg["secrets"].(map[string]string); ok {
			for k, v := range nestedStr {
				if strings.TrimSpace(v) != "" {
					out[k] = strings.TrimSpace(v)
				}
			}
		}
		if s, ok := cfg["app_secret"].(string); ok && strings.TrimSpace(s) != "" {
			out["app_secret"] = strings.TrimSpace(s)
		}
		if id, ok := cfg["app_id"].(string); ok && strings.TrimSpace(id) != "" {
			out["app_id"] = strings.TrimSpace(id)
		}
	}
	for k, v := range explicit {
		if strings.TrimSpace(v) != "" {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

type feishuTokenResult struct {
	Token              string
	ReauthRequired     bool
	RateLimited        bool
	RateLimitRemaining int
	RateLimitResetAt   *time.Time
}

func feishuTokenCacheKey(baseURL, appID, appSecret string) string {
	h := sha256.Sum256([]byte(appSecret))
	return baseURL + "\x00" + strings.TrimSpace(appID) + "\x00" + hex.EncodeToString(h[:])
}

func isFeishuReauthCode(code int) bool {
	return code == 10003 || code == 10014 || code == 99991663 || code == 99991664
}

func (c *Connector) fetchTenantAccessToken(ctx context.Context, baseURL string, cfg map[string]any, secrets map[string]string, useCacheAndRetry bool) (feishuTokenResult, error) {
	var appID string
	if cfg != nil {
		appID, _ = cfg["app_id"].(string)
	}
	if strings.TrimSpace(appID) == "" && secrets != nil {
		appID = secrets["app_id"]
	}
	appID = strings.TrimSpace(appID)
	appSecret := ""
	if secrets != nil {
		appSecret = strings.TrimSpace(secrets["app_secret"])
	}
	if appSecret == "" && cfg != nil {
		if s, ok := cfg["app_secret"].(string); ok {
			appSecret = strings.TrimSpace(s)
		}
	}
	if appID == "" || appSecret == "" {
		return feishuTokenResult{ReauthRequired: true}, errors.New("feishu app_id and app_secret are required")
	}

	cacheKey := ""
	if useCacheAndRetry {
		cacheKey = feishuTokenCacheKey(baseURL, appID, appSecret)
		now := c.now().UTC()
		c.tokenMu.Lock()
		if cached, ok := c.tokenCache[cacheKey]; ok && now.Before(cached.expires) {
			c.tokenMu.Unlock()
			return feishuTokenResult{Token: cached.token}, nil
		}
		c.tokenMu.Unlock()
	}

	secretVals := collectSecretValues(secrets, appSecret)
	body, err := json.Marshal(map[string]string{
		"app_id":     appID,
		"app_secret": appSecret,
	})
	if err != nil {
		return feishuTokenResult{}, errors.New("failed to encode feishu token request")
	}

	makeReq := func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/open-apis/auth/v3/tenant_access_token/internal", bytes.NewReader(body))
		if reqErr != nil {
			return nil, reqErr
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	}

	var resp *http.Response
	if useCacheAndRetry {
		resp, err = c.doFeishuStream(ctx, bucketMeta, makeReq, secretVals...)
	} else {
		var req *http.Request
		req, err = makeReq()
		if err == nil {
			resp, err = c.httpClient.Do(req)
		}
	}
	if err != nil {
		return feishuTokenResult{}, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	defer resp.Body.Close()

	now := c.now().UTC()
	remaining, resetAt := parseRateLimitHeaders(resp.Header, now, 100)

	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return feishuTokenResult{
			RateLimited:        true,
			RateLimitRemaining: 0,
			RateLimitResetAt:   resetAt,
		}, errors.New("feishu token endpoint rate limited (HTTP 429)")
	}

	raw, readErr := readBoundedBody(resp.Body, maxFeishuRespBytes)
	if readErr != nil {
		return feishuTokenResult{}, errors.New(scrubSecrets(readErr.Error(), secretVals...))
	}

	var parsed struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
		Expire            int64  `json:"expire"`
	}
	_ = json.Unmarshal(raw, &parsed)
	if parsed.TenantAccessToken != "" {
		secretVals = append(secretVals, parsed.TenantAccessToken)
	}
	safeMsg := scrubSecrets(parsed.Msg, secretVals...)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || isFeishuReauthCode(parsed.Code) {
		return feishuTokenResult{ReauthRequired: true}, fmt.Errorf("feishu authentication failed (code=%d): %s", parsed.Code, safeMsg)
	}
	if parsed.Code == feishuCodeRateLimited {
		return feishuTokenResult{
			RateLimited:        true,
			RateLimitRemaining: 0,
			RateLimitResetAt:   resetAt,
		}, fmt.Errorf("feishu token endpoint rate limited (code=%d): %s", parsed.Code, safeMsg)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || parsed.Code != 0 || strings.TrimSpace(parsed.TenantAccessToken) == "" {
		return feishuTokenResult{}, fmt.Errorf("feishu token endpoint returned status=%d code=%d msg=%s", resp.StatusCode, parsed.Code, safeMsg)
	}

	if cacheKey != "" {
		ttl := time.Duration(parsed.Expire) * time.Second
		if ttl > 60*time.Second {
			ttl -= 60 * time.Second
		} else if ttl <= 0 {
			ttl = 5 * time.Minute
		} else {
			ttl = 0
		}
		c.tokenMu.Lock()
		if c.tokenCache == nil {
			c.tokenCache = make(map[string]cachedFeishuToken)
		}
		if len(c.tokenCache) >= maxFeishuTokenCacheSize {
			for k, v := range c.tokenCache {
				if !now.Before(v.expires) {
					delete(c.tokenCache, k)
				}
			}
			if len(c.tokenCache) >= maxFeishuTokenCacheSize {
				clear(c.tokenCache)
			}
		}
		if ttl > 0 {
			c.tokenCache[cacheKey] = cachedFeishuToken{
				token:   parsed.TenantAccessToken,
				expires: now.Add(ttl),
			}
		}
		c.tokenMu.Unlock()
	}

	return feishuTokenResult{
		Token:              parsed.TenantAccessToken,
		RateLimitRemaining: remaining,
		RateLimitResetAt:   resetAt,
	}, nil
}

func (c *Connector) probeHealth(ctx context.Context, in extsdk.ConnectorHealthProbeInput) extsdk.ConnectorHealthProbeOutput {
	now := c.now().UTC()
	secrets := mergeSecretsFromConfig(in.Config, in.Secrets)
	secretVals := collectSecretValues(secrets)

	baseURL, err := c.resolveBaseURL(in.Config)
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{
			OK:        false,
			Status:    extsdk.ConnectorStatusError,
			Message:   scrubSecrets(err.Error(), secretVals...),
			CheckedAt: now,
		}
	}
	tokRes, err := c.fetchTenantAccessToken(ctx, baseURL, in.Config, secrets, false)
	if err != nil {
		st := extsdk.ConnectorStatusError
		if tokRes.ReauthRequired {
			st = extsdk.ConnectorStatusReauthRequired
		}
		return extsdk.ConnectorHealthProbeOutput{
			OK:                 false,
			Status:             st,
			ReauthRequired:     tokRes.ReauthRequired,
			RateLimitRemaining: tokRes.RateLimitRemaining,
			RateLimitResetAt:   tokRes.RateLimitResetAt,
			Message:            scrubSecrets(err.Error(), secretVals...),
			CheckedAt:          now,
		}
	}
	return extsdk.ConnectorHealthProbeOutput{
		OK:                 true,
		Status:             extsdk.ConnectorStatusReady,
		RateLimitRemaining: tokRes.RateLimitRemaining,
		RateLimitResetAt:   tokRes.RateLimitResetAt,
		WebhookActive:      true,
		Message:            "feishu bitable tenant token valid",
		CheckedAt:          now,
	}
}

// syncDeltaBridge adapts cap.kb.connector/v1 `connector.sync_delta` to `connector.sync_batch`
// so KB connector pipelines can also pull Bitable records seamlessly.
func (c *Connector) syncDeltaBridge(ctx context.Context, in extsdk.ConnectorSyncDeltaInput) (*extsdk.ConnectorSyncDeltaOutput, error) {
	cfg := make(map[string]any, len(in.Config)+1)
	for k, v := range in.Config {
		cfg[k] = v
	}
	if len(in.Secrets) > 0 {
		cfg["secrets"] = in.Secrets
	}
	sourceTable := strings.TrimSpace(in.RootRef)
	if idx := strings.IndexByte(sourceTable, ':'); idx > 0 {
		if _, exists := cfg["app_token"]; !exists {
			cfg["app_token"] = strings.TrimSpace(sourceTable[:idx])
		}
		sourceTable = strings.TrimSpace(sourceTable[idx+1:])
	}
	batchReq := extsdk.SyncBatchRequest{
		ConnectorID: in.BindingID,
		SpaceSlug:   in.SpaceSlug,
		SourceTable: sourceTable,
		SyncMode:    extsdk.SyncModeIncrementalCursor,
		BatchSize:   in.Limit,
		Config:      cfg,
	}
	if strings.TrimSpace(in.Cursor) != "" {
		batchReq.Cursor = &extsdk.SyncCursor{OpaqueToken: strings.TrimSpace(in.Cursor)}
	}
	res, err := c.handleSyncBatch(ctx, extsdk.Principal{}, batchReq)
	if err != nil {
		return nil, err
	}
	items := make([]extsdk.ExternalDocDelta, 0, len(res.Records))
	for _, r := range res.Records {
		bodyRaw, _ := json.Marshal(r.Data)
		items = append(items, extsdk.ExternalDocDelta{
			ExternalID:      r.SourcePK,
			ExternalRev:     r.Lineage.SourceChecksum,
			Title:           r.SourcePK,
			RelPath:         sanitizePathSegment(r.SourcePK) + ".json",
			ContentMarkdown: string(bodyRaw),
			MimeType:        "application/json",
			Metadata: map[string]any{
				"source_system":   r.Lineage.SourceSystem,
				"source_table":    r.Lineage.SourceTable,
				"source_checksum": r.Lineage.SourceChecksum,
			},
			UpdatedAt: r.Lineage.SyncedAt,
		})
	}
	nextCursor := ""
	if res.NextCursor != nil {
		if res.HasMore && res.NextCursor.OpaqueToken != "" {
			nextCursor = res.NextCursor.OpaqueToken
		} else {
			nextCursor = res.NextCursor.Value
		}
	}
	return &extsdk.ConnectorSyncDeltaOutput{
		Items:      items,
		NextCursor: nextCursor,
		HasMore:    res.HasMore,
	}, nil
}

func (c *Connector) resolveACL(in extsdk.ConnectorResolveACLInput) *extsdk.ConnectorResolveACLOutput {
	tenantKey, _ := in.Config["tenant_key"].(string)
	tenantKey = strings.TrimSpace(tenantKey)

	mappings := make([]extsdk.ExternalACLSubjectMapping, 0, len(in.ExternalPrincipals))
	for _, raw := range in.ExternalPrincipals {
		p := strings.TrimSpace(raw)
		if strings.HasPrefix(p, extsdk.PrincipalPrefixExtUser+"feishu:") {
			extID := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtUser+"feishu:")
			if extID == "" {
				continue
			}
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "user",
				Provider:          "feishu",
				TenantKey:         tenantKey,
				ExternalID:        extID,
			})
		} else if strings.HasPrefix(p, extsdk.PrincipalPrefixExtDept+"feishu:") {
			extID := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtDept+"feishu:")
			if extID == "" {
				continue
			}
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "department",
				Provider:          "feishu",
				TenantKey:         tenantKey,
				ExternalID:        extID,
			})
		} else if strings.HasPrefix(p, extsdk.PrincipalPrefixEmail) {
			em := strings.ToLower(strings.TrimPrefix(p, extsdk.PrincipalPrefixEmail))
			if em == "" {
				continue
			}
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "user",
				Provider:          "feishu",
				TenantKey:         tenantKey,
				ExternalID:        em,
				Email:             em,
			})
		}
	}
	return &extsdk.ConnectorResolveACLOutput{Mappings: mappings}
}

func (c *Connector) handleSearch(_ context.Context, _ extsdk.Principal, _ extsdk.SearchQuery) (*extsdk.SearchResponse, error) {
	return &extsdk.SearchResponse{Hits: []extsdk.SearchHit{}}, nil
}

func (c *Connector) handleResolve(_ context.Context, _ extsdk.Principal, rawURI string) (*extsdk.ResolvedResource, error) {
	parsed, err := extsdk.ParseURI(rawURI)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
	}
	return &extsdk.ResolvedResource{
		URI:       parsed.String(),
		Title:     parsed.ResourceID,
		Kind:      parsed.Kind,
		Provider:  parsed.Provider,
		SpaceSlug: parsed.Space,
		MimeType:  "application/json",
	}, nil
}
