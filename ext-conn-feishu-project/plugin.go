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
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultFeishuProjectSlug    = "ext-conn-feishu-project"
	defaultFeishuProjectBaseURL = "https://project.feishu.cn"
	capDataConnectorV1          = "cap.data.connector/v1"
	maxPluginTokenCacheSize     = 64
	tokenRefreshSkew            = 60 * time.Second
	defaultPageSize             = 50
	maxPageSize                 = 200
	defaultCursorLookbackMs     = int64(5000)
)

type feishuProjectOpaqueCursor struct {
	PageNum int   `json:"page"`
	SinceMS int64 `json:"since_ms,omitempty"`
	MaxMS   int64 `json:"max_ms,omitempty"`
}

func encodeFeishuOpaqueCursor(c feishuProjectOpaqueCursor) string {
	raw, err := json.Marshal(c)
	if err != nil {
		return "page:" + strconv.Itoa(c.PageNum)
	}
	return string(raw)
}

func decodeFeishuOpaqueCursor(raw string) (feishuProjectOpaqueCursor, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return feishuProjectOpaqueCursor{}, false
	}
	if strings.HasPrefix(trimmed, "{") {
		var parsed feishuProjectOpaqueCursor
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil && parsed.PageNum > 0 {
			return parsed, true
		}
	}
	if n, err := strconv.Atoi(strings.TrimPrefix(trimmed, "page:")); err == nil && n > 0 {
		return feishuProjectOpaqueCursor{PageNum: n}, false
	}
	return feishuProjectOpaqueCursor{}, false
}

type cachedPluginToken struct {
	token   string
	expires time.Time
}

// Config configures the Feishu Project (Meego) Tier C sidecar connector.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	BaseURL           string
	PluginID          string
	UserKey           string
	ProjectKey        string
	HeartbeatInterval time.Duration
	HTTPClient        *http.Client
	AllowCustomBase   bool // unit-test seam for httptest loopback servers only
	NowFunc           func() time.Time
	AntiLoopTTL       time.Duration
}

// Connector implements cap.data.connector/v1 for Feishu Project (Meego) over ext/wire v2.
type Connector struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client

	tokenMu    sync.Mutex
	tokenCache map[string]cachedPluginToken

	loopGuard *antiLoopGuard
	idemCache *writebackIdemCache
}

// NewConnector builds a configured Feishu Project bidirectional data connector sidecar.
func NewConnector(cfg Config) (*Connector, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded feishu-project manifest: %w", err)
	}
	if !m.HasCapability(capDataConnectorV1) {
		return nil, fmt.Errorf("feishu-project manifest missing required capability %q", capDataConnectorV1)
	}
	if len(m.Permissions.EgressDomains) == 0 {
		return nil, errors.New("feishu-project manifest must declare permissions.egressDomains")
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
		cfg.BaseURL = defaultFeishuProjectBaseURL
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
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

	c := &Connector{
		cfg:        cfg,
		manifest:   &mCopy,
		httpClient: hc,
		tokenCache: make(map[string]cachedPluginToken),
	}
	c.loopGuard = newAntiLoopGuard(cfg.AntiLoopTTL, c.now)
	c.idemCache = newWritebackIdemCache(defaultWritebackIdemTTL, c.now)

	c.client = wireclient.New(wireclient.Config{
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
			capDataConnectorV1,
			wireclient.MethodConnectorSyncBatch,
			wireclient.MethodConnectorWriteback,
			wireclient.MethodConnectorIngestWebhook,
			wireclient.MethodPluginHealth,
			wireclient.MethodRPCCancel,
		},
	})

	c.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   "feishu-project connector ready",
			CheckedAt: c.now(),
		}
	}).HandleConnectorSyncBatch(c.handleSyncBatch).
		HandleConnectorWriteback(c.handleWriteback).
		HandleConnectorIngestWebhook(c.handleIngestWebhook)

	return c, nil
}

func (c *Connector) now() time.Time {
	if c.cfg.NowFunc != nil {
		return c.cfg.NowFunc().UTC()
	}
	return time.Now().UTC()
}

// Run starts the ext/wire v2 sidecar session and clears in-memory tokens on exit.
func (c *Connector) Run(ctx context.Context) error {
	defer c.Close()
	err := c.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close clears all cached in-memory plugin_tokens and releases idle HTTP connections.
func (c *Connector) Close() {
	c.tokenMu.Lock()
	for k := range c.tokenCache {
		c.tokenCache[k] = cachedPluginToken{}
		delete(c.tokenCache, k)
	}
	c.tokenMu.Unlock()
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Connector) Ready() <-chan struct{}         { return c.client.Ready() }
func (c *Connector) ManifestV2() *extsdk.ManifestV2 { return c.manifest }

func (c *Connector) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return c.client.Dispatch(ctx, method, params)
}

func (c *Connector) resolveBaseURL(cfg map[string]any) (string, error) {
	base := strings.TrimSpace(c.cfg.BaseURL)
	if raw := stringFromConfig(cfg, "api_base_url"); raw != "" {
		base = raw
	}
	return validateBaseURL(base, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains, "feishu-project api_base_url")
}

func pluginTokenCacheKey(baseURL, pluginID, pluginSecret string) string {
	h := sha256.Sum256([]byte(pluginSecret))
	return baseURL + "\x00" + strings.TrimSpace(pluginID) + "\x00" + hex.EncodeToString(h[:])
}

// acquirePluginToken exchanges (or reuses cached in-memory) Feishu Project plugin_token via
// POST /open_api/authen/plugin_token. Tokens are refreshed proactively before expiry and NEVER persisted.
func (c *Connector) acquirePluginToken(
	ctx context.Context,
	baseURL string,
	cfg map[string]any,
	secrets map[string]string,
	forceRefresh bool,
) (string, error) {
	pluginID := firstNonEmpty(stringFromConfig(cfg, "plugin_id"), secrets["plugin_id"], c.cfg.PluginID)
	pluginSecret := strings.TrimSpace(secrets["plugin_secret"])
	if pluginID == "" || pluginSecret == "" {
		return "", errors.New("feishu-project plugin_id and plugin_secret are required")
	}

	cacheKey := pluginTokenCacheKey(baseURL, pluginID, pluginSecret)
	now := c.now()
	if !forceRefresh {
		c.tokenMu.Lock()
		if cached, ok := c.tokenCache[cacheKey]; ok && now.Before(cached.expires) {
			tok := cached.token
			c.tokenMu.Unlock()
			return tok, nil
		}
		c.tokenMu.Unlock()
	}

	reqBody, _ := json.Marshal(map[string]any{
		"plugin_id":     pluginID,
		"plugin_secret": pluginSecret,
		"type":          0,
	})
	endpoint := baseURL + "/open_api/authen/plugin_token"
	resp, err := doWithRateLimitRetry(ctx, c.httpClient, func() (*http.Request, error) {
		r, rErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
		if rErr != nil {
			return nil, rErr
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		return r, nil
	}, secrets, pluginSecret)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := readBoundedBody(resp.Body, maxFeishuRespBytes)
	if err != nil {
		return "", errors.New(scrubSecrets(err.Error(), secrets, pluginSecret))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("feishu-project plugin_token exchange failed (%d): %s", resp.StatusCode, scrubSecrets(string(body), secrets, pluginSecret))
	}

	var parsed struct {
		Error struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		} `json:"error"`
		Data struct {
			Token      string `json:"token"`
			ExpireTime int64  `json:"expire_time"` // seconds
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode feishu-project plugin_token response: %s", scrubSecrets(err.Error(), secrets, pluginSecret))
	}
	if parsed.Error.Code != 0 {
		return "", fmt.Errorf("feishu-project plugin_token error (%d): %s", parsed.Error.Code, scrubSecrets(parsed.Error.Msg, secrets, pluginSecret))
	}
	tok := strings.TrimSpace(parsed.Data.Token)
	if tok == "" {
		return "", errors.New("feishu-project plugin_token response missing token")
	}

	ttl := time.Duration(parsed.Data.ExpireTime) * time.Second
	if ttl <= 0 {
		ttl = 7200 * time.Second
	}
	refreshTTL := ttl - tokenRefreshSkew
	if refreshTTL < 10*time.Second {
		refreshTTL = ttl / 2
	}

	c.tokenMu.Lock()
	if len(c.tokenCache) >= maxPluginTokenCacheSize {
		for k, entry := range c.tokenCache {
			if !now.Before(entry.expires) {
				delete(c.tokenCache, k)
			}
		}
		if len(c.tokenCache) >= maxPluginTokenCacheSize {
			for k := range c.tokenCache {
				delete(c.tokenCache, k)
				break
			}
		}
	}
	c.tokenCache[cacheKey] = cachedPluginToken{
		token:   tok,
		expires: now.Add(refreshTTL),
	}
	c.tokenMu.Unlock()

	return tok, nil
}

func (c *Connector) doFeishuAPI(
	ctx context.Context,
	method, endpoint string,
	payload any,
	baseURL string,
	cfg map[string]any,
	secrets map[string]string,
) ([]byte, int, error) {
	var rawReq []byte
	if payload != nil {
		var err error
		rawReq, err = json.Marshal(payload)
		if err != nil {
			return nil, 0, errors.New("failed to encode request payload")
		}
	}
	userKey := firstNonEmpty(stringFromConfig(cfg, "user_key"), c.cfg.UserKey)

	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.acquirePluginToken(ctx, baseURL, cfg, secrets, attempt > 0)
		if err != nil {
			return nil, 0, err
		}
		resp, err := doWithRateLimitRetry(ctx, c.httpClient, func() (*http.Request, error) {
			var bodyReader *bytes.Reader
			if rawReq != nil {
				bodyReader = bytes.NewReader(rawReq)
			} else {
				bodyReader = bytes.NewReader(nil)
			}
			r, rErr := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
			if rErr != nil {
				return nil, rErr
			}
			r.Header.Set("X-PLUGIN-TOKEN", tok)
			if userKey != "" {
				r.Header.Set("X-USER-KEY", userKey)
			}
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json")
			return r, nil
		}, secrets, tok)
		if err != nil {
			return nil, 0, err
		}
		body, rErr := readBoundedBody(resp.Body, maxFeishuRespBytes)
		_ = resp.Body.Close()
		if rErr != nil {
			return nil, resp.StatusCode, errors.New(scrubSecrets(rErr.Error(), secrets, tok))
		}
		// Retry once with refreshed plugin_token on HTTP 401 or Meego token-expired error code (10211/10212).
		if attempt == 0 && (resp.StatusCode == http.StatusUnauthorized || isTokenExpiredBody(body)) {
			continue
		}
		return body, resp.StatusCode, nil
	}
	return nil, 0, errors.New("feishu-project API call failed after token refresh")
}

func isTokenExpiredBody(body []byte) bool {
	var probe struct {
		ErrCode int `json:"err_code"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return false
	}
	return probe.ErrCode == 10211 || probe.ErrCode == 10212
}

func (c *Connector) handleSyncBatch(
	ctx context.Context,
	_ extsdk.Principal,
	req extsdk.SyncBatchRequest,
) (*extsdk.SyncBatchResponse, error) {
	secrets := extsdk.CloneSecrets(req.Secrets)
	defer func() {
		extsdk.ClearSecrets(req.Secrets)
		extsdk.ClearSecrets(secrets)
	}()

	baseURL, err := c.resolveBaseURL(req.Config)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secrets))
	}
	projectKey := firstNonEmpty(stringFromConfig(req.Config, "project_key"), c.cfg.ProjectKey)
	if projectKey == "" {
		return nil, errors.New("feishu-project project_key is required")
	}

	pageSize := req.BatchSize
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}
	pageNum := 1
	var (
		baseWatermarkRaw string
		baseWatermarkMS  int64
		pinnedSinceMS    int64
		maxUpdatedMS     int64
	)
	if req.Cursor != nil {
		if req.SyncMode != extsdk.SyncModeFullRefresh && strings.TrimSpace(req.Cursor.Value) != "" {
			baseWatermarkRaw = strings.TrimSpace(req.Cursor.Value)
			if ts, ok := parseWebhookTimestamp(baseWatermarkRaw); ok {
				baseWatermarkMS = ts.UnixMilli()
			}
		}
		pageCursor, structured := decodeFeishuOpaqueCursor(req.Cursor.OpaqueToken)
		if pageCursor.PageNum > 0 {
			pageNum = pageCursor.PageNum
			if structured {
				pinnedSinceMS = pageCursor.SinceMS
			} else {
				pinnedSinceMS = baseWatermarkMS
			}
			maxUpdatedMS = baseWatermarkMS
			if pageCursor.MaxMS > maxUpdatedMS {
				maxUpdatedMS = pageCursor.MaxMS
			}
		} else {
			maxUpdatedMS = baseWatermarkMS
			if baseWatermarkMS > 0 {
				pinnedSinceMS = baseWatermarkMS - defaultCursorLookbackMs
				if pinnedSinceMS < 1 {
					pinnedSinceMS = 1
				}
			}
		}
	}

	types := stringSliceFromConfig(req.Config, "work_item_types")
	if len(types) == 0 {
		types = []string{"story", "issue", "task"}
	}

	filterBody := map[string]any{
		"work_item_type_keys": types,
		"page_num":            pageNum,
		"page_size":           pageSize,
	}
	if pinnedSinceMS > 0 {
		filterBody["updated_at"] = map[string]any{
			"start": pinnedSinceMS,
		}
	}

	endpoint := fmt.Sprintf("%s/open_api/%s/work_item/filter", baseURL, url.PathEscape(projectKey))
	body, statusCode, err := c.doFeishuAPI(ctx, http.MethodPost, endpoint, filterBody, baseURL, req.Config, secrets)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secrets))
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("feishu-project work_item/filter failed (%d): %s", statusCode, scrubSecrets(string(body), secrets))
	}

	var resp feishuFilterResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("decode feishu-project filter response: %s", scrubSecrets(err.Error(), secrets))
	}
	if resp.ErrCode != 0 {
		return nil, fmt.Errorf("feishu-project API error (%d): %s", resp.ErrCode, scrubSecrets(resp.ErrMsg, secrets))
	}

	now := c.now()
	sourceTable := firstNonEmpty(req.SourceTable, defaultFeishuProjectSourceTable)
	records := make([]extsdk.ProjectedRecord, 0, len(resp.Data))
	deletedCount := 0

	for _, item := range resp.Data {
		if item.ProjectKey == "" {
			item.ProjectKey = projectKey
		}
		rec := mapFeishuWorkItemToProjectedRecord(item, baseURL, sourceTable, now, req.Config, item.Deleted)
		if rec.Deleted {
			deletedCount++
		}
		records = append(records, rec)
		if item.UpdatedAt > maxUpdatedMS {
			maxUpdatedMS = item.UpdatedAt
		}
	}

	hasMore := false
	nextOpaque := ""
	if resp.Pagination.Total > 0 && pageNum*pageSize < resp.Pagination.Total {
		hasMore = true
		nextOpaque = encodeFeishuOpaqueCursor(feishuProjectOpaqueCursor{
			PageNum: pageNum + 1,
			SinceMS: pinnedSinceMS,
			MaxMS:   maxUpdatedMS,
		})
	}

	nextCursorVal := ""
	if hasMore {
		nextCursorVal = baseWatermarkRaw
	} else if maxUpdatedMS > 0 {
		nextCursorVal = time.UnixMilli(maxUpdatedMS).UTC().Format(time.RFC3339)
	}

	return &extsdk.SyncBatchResponse{
		Records: records,
		NextCursor: &extsdk.SyncCursor{
			Column:      "updated_at",
			Value:       nextCursorVal,
			OpaqueToken: nextOpaque,
			UpdatedAt:   now,
		},
		HasMore: hasMore,
		Stats: &extsdk.SyncBatchStats{
			Fetched: len(records),
			Deleted: deletedCount,
		},
	}, nil
}

func (c *Connector) handleIngestWebhook(
	_ context.Context,
	_ extsdk.Principal,
	req extsdk.IngestWebhookRequest,
) (*extsdk.IngestWebhookResponse, error) {
	secrets := extsdk.CloneSecrets(req.Secrets)
	defer func() {
		extsdk.ClearSecrets(req.Secrets)
		extsdk.ClearSecrets(secrets)
	}()

	encryptKey := strings.TrimSpace(secrets["webhook_encrypt_key"])
	if ok, reason := verifyFeishuProjectWebhook(req.Headers, req.Timestamp, req.RawBody, encryptKey, c.now()); !ok {
		return &extsdk.IngestWebhookResponse{
			Verified: false,
			Rejected: true,
			Reason:   reason,
		}, nil
	}

	var env feishuWebhookEnvelope
	if err := json.Unmarshal(req.RawBody, &env); err != nil {
		return &extsdk.IngestWebhookResponse{
			Verified: false,
			Rejected: true,
			Reason:   "malformed Feishu Project webhook JSON payload",
		}, nil
	}

	if verifyTok := strings.TrimSpace(secrets["webhook_verification_token"]); verifyTok != "" {
		payloadTok := env.Token
		if env.Header != nil && strings.TrimSpace(env.Header.Token) != "" {
			payloadTok = env.Header.Token
		}
		if !constantTimeEqualString(strings.TrimSpace(payloadTok), verifyTok) {
			return &extsdk.IngestWebhookResponse{
				Verified: false,
				Rejected: true,
				Reason:   "invalid Feishu Project webhook verification token",
			}, nil
		}
	}

	eventType := env.EventType
	deliveryID := req.DeliveryID
	if env.Header != nil {
		eventType = firstNonEmpty(env.Header.EventType, eventType)
		deliveryID = firstNonEmpty(deliveryID, env.Header.EventID)
	}
	deliveryID = firstNonEmpty(deliveryID, headerValueCI(req.Headers, "X-Lark-Request-Id"), headerValueCI(req.Headers, "X-Meego-Event-Id"))

	if env.Event == nil {
		return &extsdk.IngestWebhookResponse{
			Verified:   true,
			DeliveryID: deliveryID,
			EventType:  eventType,
			Ignored:    true,
			Reason:     "webhook missing event payload",
		}, nil
	}

	switch eventType {
	case "work_item.created", "work_item.updated", "work_item.deleted",
		"work_item.node.changed", "work_item.state.changed",
		"work_item.comment.created", "work_item.comment.updated":
	default:
		return &extsdk.IngestWebhookResponse{
			Verified:   true,
			DeliveryID: deliveryID,
			EventType:  eventType,
			Ignored:    true,
			Reason:     "unsupported Feishu Project webhook event ignored",
		}, nil
	}

	var item feishuWorkItem
	if env.Event.WorkItem != nil {
		item = *env.Event.WorkItem
	} else if env.Event.WorkItemID > 0 {
		item = feishuWorkItem{
			ID:              env.Event.WorkItemID,
			ProjectKey:      env.Event.ProjectKey,
			WorkItemTypeKey: env.Event.WorkItemTypeKey,
		}
	}
	if item.ID <= 0 {
		return &extsdk.IngestWebhookResponse{
			Verified:   true,
			DeliveryID: deliveryID,
			EventType:  eventType,
			Ignored:    true,
			Reason:     "webhook missing work_item_id",
		}, nil
	}
	if item.ProjectKey == "" {
		item.ProjectKey = env.Event.ProjectKey
	}
	if item.WorkItemTypeKey == "" {
		item.WorkItemTypeKey = env.Event.WorkItemTypeKey
	}
	if env.Event.Node != nil && len(item.CurrentNodes) == 0 {
		item.CurrentNodes = []feishuWorkflowNodeRef{*env.Event.Node}
	}

	// TTL + writable-field SHA-256 anti-loop echo suppression (replaces permanent origin tag blackhole).
	if (eventType == "work_item.comment.created" || eventType == "work_item.comment.updated") && env.Event.Comment != nil {
		if c.isFeishuCommentEcho(env.Event.Comment, item.ID) {
			return &extsdk.IngestWebhookResponse{
				Verified:   true,
				DeliveryID: deliveryID,
				EventType:  eventType,
				Ignored:    true,
				Reason:     "suppressed echo matching recent FDBase writeback (TTL)",
			}, nil
		}
	} else if eventType != "work_item.deleted" && !item.Deleted {
		if c.isFeishuWorkItemEcho(item) {
			return &extsdk.IngestWebhookResponse{
				Verified:   true,
				DeliveryID: deliveryID,
				EventType:  eventType,
				Ignored:    true,
				Reason:     "suppressed echo matching recent FDBase writeback (TTL)",
			}, nil
		}
	}

	baseURL, _ := c.resolveBaseURL(req.Config)
	now := c.now()
	sourceTable := firstNonEmpty(req.SourceTable, defaultFeishuProjectSourceTable)
	deleted := eventType == "work_item.deleted" || item.Deleted
	rec := mapFeishuWorkItemToProjectedRecord(item, baseURL, sourceTable, now, req.Config, deleted)

	if env.Event.Comment != nil {
		identityMap := stringMapFromConfig(req.Config, "identity_map")
		rec.Data["last_comment"] = map[string]any{
			"id":         strings.TrimSpace(env.Event.Comment.ID),
			"body_md":    strings.TrimSpace(env.Event.Comment.Content),
			"author_id":  mapFeishuUserIdentity(env.Event.Comment.CreatedBy, identityMap),
			"created_at": formatMillisISO(env.Event.Comment.CreatedAt),
		}
		rec.Lineage.SourceChecksum = computeRecordChecksum(rec.Data, rec.Deleted)
	}

	return &extsdk.IngestWebhookResponse{
		Verified:   true,
		DeliveryID: deliveryID,
		EventType:  eventType,
		Records:    []extsdk.ProjectedRecord{rec},
	}, nil
}

func (c *Connector) recordFeishuWorkItemWriteback(item feishuWorkItem) {
	if c.loopGuard == nil || item.ID <= 0 {
		return
	}
	h := computeFeishuWorkItemLoopHash(item)
	c.loopGuard.Record("work_item:"+strconv.FormatInt(item.ID, 10), h)
}

func (c *Connector) isFeishuWorkItemEcho(item feishuWorkItem) bool {
	if c.loopGuard == nil || item.ID <= 0 {
		return false
	}
	h := computeFeishuWorkItemLoopHash(item)
	return c.loopGuard.IsSuppressed("work_item:"+strconv.FormatInt(item.ID, 10), h)
}

func (c *Connector) recordFeishuCommentWriteback(commentID string, workItemID int64, content string) {
	if c.loopGuard == nil {
		return
	}
	h := computeFeishuCommentLoopHash(content)
	if cid := strings.TrimSpace(commentID); cid != "" {
		c.loopGuard.Record("comment:"+cid, h)
	}
	if workItemID > 0 {
		c.loopGuard.Record("comment_item:"+strconv.FormatInt(workItemID, 10), h)
	}
}

func (c *Connector) isFeishuCommentEcho(comment *feishuComment, workItemID int64) bool {
	if c.loopGuard == nil || comment == nil {
		return false
	}
	h := computeFeishuCommentLoopHash(comment.Content)
	if cid := strings.TrimSpace(comment.ID); cid != "" && c.loopGuard.IsSuppressed("comment:"+cid, h) {
		return true
	}
	if workItemID > 0 && c.loopGuard.IsSuppressed("comment_item:"+strconv.FormatInt(workItemID, 10), h) {
		return true
	}
	return false
}

func writebackIdempotencyKey(req extsdk.WritebackRequest) string {
	if req.Payload != nil {
		if k, ok := req.Payload["idempotency_key"].(string); ok && strings.TrimSpace(k) != "" {
			return strings.TrimSpace(k)
		}
	}
	return strings.TrimSpace(req.RequestID)
}

func (c *Connector) handleWriteback(
	ctx context.Context,
	_ extsdk.Principal,
	req extsdk.WritebackRequest,
) (*extsdk.WritebackResponse, error) {
	secrets := extsdk.CloneSecrets(req.Secrets)
	defer func() {
		extsdk.ClearSecrets(req.Secrets)
		extsdk.ClearSecrets(secrets)
	}()

	reqID := strings.TrimSpace(req.RequestID)
	approvalID := strings.TrimSpace(req.ApprovalID)
	if reqID == "" || approvalID == "" {
		return &extsdk.WritebackResponse{
			RequestID:   reqID,
			Status:      extsdk.WritebackStatusFailed,
			OriginTag:   req.OriginTag,
			ErrorCode:   "APPROVAL_REQUIRED",
			Message:     "writeback rejected: non-empty approval_id and request_id are mandatory (HITL approval required)",
			Retryable:   false,
			CompletedAt: c.now(),
		}, nil
	}

	idemKey := writebackIdempotencyKey(req)
	if prev, ok := c.idemCache.Get(idemKey); ok {
		cp := prev
		cp.RequestID = reqID
		return &cp, nil
	}

	cfg := extractWritebackConfig(req.Payload)
	baseURL, err := c.resolveBaseURL(cfg)
	if err != nil {
		return failedWriteback(req, "INVALID_CONFIG", scrubSecrets(err.Error(), secrets), false), nil
	}

	var resp *extsdk.WritebackResponse
	switch strings.TrimSpace(req.Operation) {
	case "create_work_item":
		resp = c.wbCreateWorkItem(ctx, baseURL, cfg, req, secrets)
	case "update_work_item":
		resp = c.wbUpdateWorkItem(ctx, baseURL, cfg, req, secrets)
	case "transition_node":
		resp = c.wbTransitionNode(ctx, baseURL, cfg, req, secrets)
	case "add_comment":
		resp = c.wbAddComment(ctx, baseURL, cfg, req, secrets)
	default:
		return failedWriteback(req, "UNSUPPORTED_OPERATION", fmt.Sprintf("unsupported feishu-project writeback operation %q", req.Operation), false), nil
	}
	if resp != nil && resp.Status == extsdk.WritebackStatusSucceeded {
		c.idemCache.Put(idemKey, *resp)
	}
	return resp, nil
}

func extractWritebackConfig(payload map[string]any) map[string]any {
	out := make(map[string]any)
	if payload == nil {
		return out
	}
	if sub, ok := payload["config"].(map[string]any); ok {
		for k, v := range sub {
			out[k] = v
		}
	}
	for _, k := range []string{"api_base_url", "plugin_id", "user_key", "project_key", "status_mappings", "identity_map"} {
		if v, exists := payload[k]; exists {
			out[k] = v
		}
	}
	return out
}

func (c *Connector) fetchWorkItem(
	ctx context.Context,
	baseURL, projectKey, workItemTypeKey string,
	workItemID int64,
	cfg map[string]any,
	secrets map[string]string,
) (*feishuWorkItem, int, error) {
	endpoint := fmt.Sprintf("%s/open_api/%s/work_item/%s/query", baseURL, url.PathEscape(projectKey), url.PathEscape(workItemTypeKey))
	body, statusCode, err := c.doFeishuAPI(ctx, http.MethodPost, endpoint, map[string]any{
		"work_item_ids": []int64{workItemID},
	}, baseURL, cfg, secrets)
	if err != nil {
		return nil, statusCode, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, statusCode, fmt.Errorf("feishu-project query work_item failed (%d): %s", statusCode, scrubSecrets(string(body), secrets))
	}
	var resp struct {
		ErrCode int              `json:"err_code"`
		ErrMsg  string           `json:"err_msg"`
		Data    []feishuWorkItem `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, statusCode, fmt.Errorf("decode work_item query: %s", scrubSecrets(err.Error(), secrets))
	}
	if resp.ErrCode != 0 {
		return nil, statusCode, fmt.Errorf("feishu-project query error (%d): %s", resp.ErrCode, scrubSecrets(resp.ErrMsg, secrets))
	}
	if len(resp.Data) == 0 {
		return nil, http.StatusNotFound, fmt.Errorf("work_item %d not found", workItemID)
	}
	item := resp.Data[0]
	if item.ProjectKey == "" {
		item.ProjectKey = projectKey
	}
	if item.WorkItemTypeKey == "" {
		item.WorkItemTypeKey = workItemTypeKey
	}
	return &item, statusCode, nil
}

func (c *Connector) checkOptimisticETag(
	ctx context.Context,
	baseURL, projectKey, workItemTypeKey string,
	workItemID int64,
	cfg map[string]any,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) (*feishuWorkItem, *extsdk.WritebackResponse) {
	wantETag := firstNonEmpty(req.IfMatchETag, payloadString(req.Payload, "if_match_etag"), payloadString(req.Payload, "expected_etag"))
	cur, statusCode, err := c.fetchWorkItem(ctx, baseURL, projectKey, workItemTypeKey, workItemID, cfg, secrets)
	if err != nil {
		if wantETag != "" {
			return nil, failedWriteback(req, "FETCH_FAILED", scrubSecrets(err.Error(), secrets), statusCode >= 500 || statusCode == http.StatusTooManyRequests)
		}
		return nil, nil
	}
	if wantETag != "" {
		curETag := computeFeishuETag(*cur)
		if curETag != wantETag {
			return cur, &extsdk.WritebackResponse{
				RequestID:   req.RequestID,
				Status:      extsdk.WritebackStatusFailed,
				ExternalRef: strconv.FormatInt(cur.ID, 10),
				NewETag:     curETag,
				OriginTag:   req.OriginTag,
				ErrorCode:   "CONFLICT_STALE_ETAG",
				Message:     fmt.Sprintf("stale source_etag: expected %q, current remote is %q", wantETag, curETag),
				Retryable:   false,
				CompletedAt: c.now(),
			}
		}
	}
	return cur, nil
}

func (c *Connector) wbCreateWorkItem(
	ctx context.Context,
	baseURL string,
	cfg map[string]any,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) *extsdk.WritebackResponse {
	projectKey := firstNonEmpty(payloadString(req.Payload, "project_key"), stringFromConfig(cfg, "project_key"), c.cfg.ProjectKey)
	workItemTypeKey := firstNonEmpty(payloadString(req.Payload, "work_item_type_key"), "story")
	name := firstNonEmpty(payloadString(req.Payload, "name"), payloadString(req.Payload, "title"))
	if projectKey == "" || name == "" {
		return failedWriteback(req, "INVALID_PARAMS", "create_work_item requires project_key and name/title", false)
	}

	fieldPairs := buildFeishuFieldValuePairs(req.Payload)
	reqBody := map[string]any{
		"work_item_type_key": workItemTypeKey,
		"name":               name,
		"field_value_pairs":  fieldPairs,
	}
	if tplID := payloadInt64(req.Payload, "template_id"); tplID > 0 {
		reqBody["template_id"] = tplID
	}

	endpoint := fmt.Sprintf("%s/open_api/%s/work_item/create", baseURL, url.PathEscape(projectKey))
	body, statusCode, err := c.doFeishuAPI(ctx, http.MethodPost, endpoint, reqBody, baseURL, cfg, secrets)
	if err != nil {
		return failedWriteback(req, "UPSTREAM_ERROR", scrubSecrets(err.Error(), secrets), true)
	}
	if statusCode < 200 || statusCode >= 300 {
		return failedWriteback(req, "UPSTREAM_REJECTED", fmt.Sprintf("create_work_item failed (%d): %s", statusCode, scrubSecrets(string(body), secrets)), statusCode >= 500 || statusCode == http.StatusTooManyRequests)
	}

	var created struct {
		ErrCode int    `json:"err_code"`
		ErrMsg  string `json:"err_msg"`
		Data    int64  `json:"data"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		return failedWriteback(req, "DECODE_ERROR", scrubSecrets(err.Error(), secrets), false)
	}
	if created.ErrCode != 0 {
		return failedWriteback(req, "UPSTREAM_REJECTED", fmt.Sprintf("feishu-project create error (%d): %s", created.ErrCode, scrubSecrets(created.ErrMsg, secrets)), false)
	}

	now := c.now()
	ref := strconv.FormatInt(created.Data, 10)
	newETag := ""
	var updatedData map[string]any
	if fresh, _, fErr := c.fetchWorkItem(ctx, baseURL, projectKey, workItemTypeKey, created.Data, cfg, secrets); fErr == nil && fresh != nil {
		c.recordFeishuWorkItemWriteback(*fresh)
		rec := mapFeishuWorkItemToProjectedRecord(*fresh, baseURL, defaultFeishuProjectSourceTable, now, cfg, false)
		newETag = rec.Lineage.SourceETag
		updatedData = rec.Data
	}

	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: ref,
		NewETag:     newETag,
		OriginTag:   req.OriginTag,
		Result: map[string]any{
			"source_pk":          ref,
			"work_item_id":       created.Data,
			"work_item_type_key": workItemTypeKey,
			"source_etag":        newETag,
		},
		UpdatedData: updatedData,
		CompletedAt: now,
	}
}

func (c *Connector) wbUpdateWorkItem(
	ctx context.Context,
	baseURL string,
	cfg map[string]any,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) *extsdk.WritebackResponse {
	projectKey := firstNonEmpty(payloadString(req.Payload, "project_key"), stringFromConfig(cfg, "project_key"), c.cfg.ProjectKey)
	workItemTypeKey := firstNonEmpty(payloadString(req.Payload, "work_item_type_key"), "story")
	workItemID := resolveWorkItemID(req.Payload)
	if projectKey == "" || workItemID <= 0 {
		return failedWriteback(req, "INVALID_PARAMS", "update_work_item requires project_key and source_pk/work_item_id", false)
	}

	if _, conflictResp := c.checkOptimisticETag(ctx, baseURL, projectKey, workItemTypeKey, workItemID, cfg, req, secrets); conflictResp != nil {
		return conflictResp
	}

	updateFields := buildFeishuFieldValuePairs(req.Payload)
	if name := firstNonEmpty(payloadString(req.Payload, "name"), payloadString(req.Payload, "title")); name != "" {
		updateFields = append(updateFields, map[string]any{
			"field_key":   "name",
			"field_value": name,
		})
	}
	if len(updateFields) == 0 {
		return failedWriteback(req, "INVALID_PARAMS", "update_work_item requires at least one field to update", false)
	}

	endpoint := fmt.Sprintf("%s/open_api/%s/work_item/%s/%d", baseURL, url.PathEscape(projectKey), url.PathEscape(workItemTypeKey), workItemID)
	body, statusCode, err := c.doFeishuAPI(ctx, http.MethodPut, endpoint, map[string]any{
		"update_fields": updateFields,
	}, baseURL, cfg, secrets)
	if err != nil {
		return failedWriteback(req, "UPSTREAM_ERROR", scrubSecrets(err.Error(), secrets), true)
	}
	if statusCode < 200 || statusCode >= 300 {
		return failedWriteback(req, "UPSTREAM_REJECTED", fmt.Sprintf("update_work_item failed (%d): %s", statusCode, scrubSecrets(string(body), secrets)), statusCode >= 500 || statusCode == http.StatusTooManyRequests)
	}
	var apiResp struct {
		ErrCode int    `json:"err_code"`
		ErrMsg  string `json:"err_msg"`
	}
	if err := json.Unmarshal(body, &apiResp); err == nil && apiResp.ErrCode != 0 {
		return failedWriteback(req, "UPSTREAM_REJECTED", fmt.Sprintf("feishu-project update error (%d): %s", apiResp.ErrCode, scrubSecrets(apiResp.ErrMsg, secrets)), false)
	}

	now := c.now()
	fresh, statusCode, err := c.fetchWorkItem(ctx, baseURL, projectKey, workItemTypeKey, workItemID, cfg, secrets)
	if err != nil {
		return failedWriteback(req, "FETCH_AFTER_WRITE_FAILED", scrubSecrets(err.Error(), secrets), statusCode >= 500)
	}
	c.recordFeishuWorkItemWriteback(*fresh)
	rec := mapFeishuWorkItemToProjectedRecord(*fresh, baseURL, defaultFeishuProjectSourceTable, now, cfg, false)
	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: rec.SourcePK,
		NewETag:     rec.Lineage.SourceETag,
		OriginTag:   req.OriginTag,
		Result: map[string]any{
			"source_pk":   rec.SourcePK,
			"source_etag": rec.Lineage.SourceETag,
		},
		UpdatedData: rec.Data,
		CompletedAt: now,
	}
}

// wbTransitionNode probes the work item's live workflow graph BEFORE performing any node transition.
// Illegal node transitions are strictly rejected with INVALID_NODE_TRANSITION (zero mutation calls).
func (c *Connector) wbTransitionNode(
	ctx context.Context,
	baseURL string,
	cfg map[string]any,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) *extsdk.WritebackResponse {
	projectKey := firstNonEmpty(payloadString(req.Payload, "project_key"), stringFromConfig(cfg, "project_key"), c.cfg.ProjectKey)
	workItemTypeKey := firstNonEmpty(payloadString(req.Payload, "work_item_type_key"), "story")
	workItemID := resolveWorkItemID(req.Payload)
	if projectKey == "" || workItemID <= 0 {
		return failedWriteback(req, "INVALID_PARAMS", "transition_node requires project_key and source_pk/work_item_id", false)
	}

	targetNodeID := payloadString(req.Payload, "target_node_id")
	targetStateKey := firstNonEmpty(payloadString(req.Payload, "target_state_key"), payloadString(req.Payload, "target_status"))
	targetStatusCat := firstNonEmpty(payloadString(req.Payload, "target_status_category"), payloadString(req.Payload, "status_category"))
	if targetNodeID == "" && targetStateKey == "" && targetStatusCat == "" {
		return failedWriteback(req, "INVALID_PARAMS", "transition_node requires target_node_id, target_state_key, or target_status_category", false)
	}

	curItem, conflictResp := c.checkOptimisticETag(ctx, baseURL, projectKey, workItemTypeKey, workItemID, cfg, req, secrets)
	if conflictResp != nil {
		return conflictResp
	}

	// Step 1: Mandatory workflow node & allowed transitions probe.
	wfEndpoint := fmt.Sprintf("%s/open_api/%s/work_item/%s/%d/workflow/query", baseURL, url.PathEscape(projectKey), url.PathEscape(workItemTypeKey), workItemID)
	wfBody, statusCode, err := c.doFeishuAPI(ctx, http.MethodPost, wfEndpoint, map[string]any{
		"flow_type": 0,
	}, baseURL, cfg, secrets)
	if err != nil {
		return failedWriteback(req, "WORKFLOW_PROBE_ERROR", scrubSecrets(err.Error(), secrets), true)
	}
	if statusCode < 200 || statusCode >= 300 {
		return failedWriteback(req, "WORKFLOW_PROBE_REJECTED", fmt.Sprintf("workflow/query failed (%d): %s", statusCode, scrubSecrets(string(wfBody), secrets)), statusCode >= 500 || statusCode == http.StatusTooManyRequests)
	}
	var wfResp feishuWorkflowResponse
	if err := json.Unmarshal(wfBody, &wfResp); err != nil {
		return failedWriteback(req, "DECODE_ERROR", scrubSecrets(err.Error(), secrets), false)
	}
	if wfResp.ErrCode != 0 {
		return failedWriteback(req, "WORKFLOW_PROBE_REJECTED", fmt.Sprintf("feishu-project workflow error (%d): %s", wfResp.ErrCode, scrubSecrets(wfResp.ErrMsg, secrets)), false)
	}

	currentStateKey := ""
	if curItem != nil && curItem.WorkItemStatus != nil {
		currentStateKey = curItem.WorkItemStatus.StateKey
	}
	customStatusMap := stringMapFromConfig(cfg, "status_mappings")
	matched, allowed := selectFeishuNodeTransition(&wfResp.Data, currentStateKey, targetNodeID, targetStateKey, targetStatusCat, customStatusMap)
	if matched == nil {
		resp := failedWriteback(
			req,
			"INVALID_NODE_TRANSITION",
			fmt.Sprintf("illegal Feishu Project node transition to (node=%q state=%q category=%q); allowed next states: [%s]", targetNodeID, targetStateKey, targetStatusCat, strings.Join(allowed, ", ")),
			false,
		)
		resp.Result = map[string]any{"allowed_transitions": allowed}
		return resp
	}

	// Step 2: Execute verified workflow state transition.
	execBody := map[string]any{
		"target_state_key": matched.StateKey,
		"node_id":          matched.NodeID,
	}
	if matched.TransitionID > 0 {
		execBody["transition_id"] = matched.TransitionID
	}
	execEndpoint := fmt.Sprintf("%s/open_api/%s/workflow/%s/%d/node/state_change", baseURL, url.PathEscape(projectKey), url.PathEscape(workItemTypeKey), workItemID)
	body, statusCode, err := c.doFeishuAPI(ctx, http.MethodPost, execEndpoint, execBody, baseURL, cfg, secrets)
	if err != nil {
		return failedWriteback(req, "UPSTREAM_ERROR", scrubSecrets(err.Error(), secrets), true)
	}
	if statusCode < 200 || statusCode >= 300 {
		return failedWriteback(req, "UPSTREAM_REJECTED", fmt.Sprintf("node state_change failed (%d): %s", statusCode, scrubSecrets(string(body), secrets)), statusCode >= 500 || statusCode == http.StatusTooManyRequests)
	}
	var execAPI struct {
		ErrCode int    `json:"err_code"`
		ErrMsg  string `json:"err_msg"`
	}
	if err := json.Unmarshal(body, &execAPI); err == nil && execAPI.ErrCode != 0 {
		return failedWriteback(req, "UPSTREAM_REJECTED", fmt.Sprintf("feishu-project transition error (%d): %s", execAPI.ErrCode, scrubSecrets(execAPI.ErrMsg, secrets)), false)
	}

	now := c.now()
	fresh, statusCode, err := c.fetchWorkItem(ctx, baseURL, projectKey, workItemTypeKey, workItemID, cfg, secrets)
	if err != nil {
		return failedWriteback(req, "FETCH_AFTER_WRITE_FAILED", scrubSecrets(err.Error(), secrets), statusCode >= 500)
	}
	c.recordFeishuWorkItemWriteback(*fresh)
	rec := mapFeishuWorkItemToProjectedRecord(*fresh, baseURL, defaultFeishuProjectSourceTable, now, cfg, false)
	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: rec.SourcePK,
		NewETag:     rec.Lineage.SourceETag,
		OriginTag:   req.OriginTag,
		Result: map[string]any{
			"source_pk":        rec.SourcePK,
			"target_node_id":   matched.NodeID,
			"target_state_key": matched.StateKey,
			"target_node_name": matched.NodeName,
			"source_etag":      rec.Lineage.SourceETag,
		},
		UpdatedData: rec.Data,
		CompletedAt: now,
	}
}

func (c *Connector) wbAddComment(
	ctx context.Context,
	baseURL string,
	cfg map[string]any,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) *extsdk.WritebackResponse {
	projectKey := firstNonEmpty(payloadString(req.Payload, "project_key"), stringFromConfig(cfg, "project_key"), c.cfg.ProjectKey)
	workItemTypeKey := firstNonEmpty(payloadString(req.Payload, "work_item_type_key"), "story")
	workItemID := resolveWorkItemID(req.Payload)
	text := firstNonEmpty(payloadString(req.Payload, "content"), payloadString(req.Payload, "body"), payloadString(req.Payload, "body_md"), payloadString(req.Payload, "comment"))
	if projectKey == "" || workItemID <= 0 || text == "" {
		return failedWriteback(req, "INVALID_PARAMS", "add_comment requires project_key, source_pk/work_item_id, and content/body", false)
	}

	endpoint := fmt.Sprintf("%s/open_api/%s/work_item/%s/%d/comment/create", baseURL, url.PathEscape(projectKey), url.PathEscape(workItemTypeKey), workItemID)
	body, statusCode, err := c.doFeishuAPI(ctx, http.MethodPost, endpoint, map[string]any{
		"content": text,
	}, baseURL, cfg, secrets)
	if err != nil {
		return failedWriteback(req, "UPSTREAM_ERROR", scrubSecrets(err.Error(), secrets), true)
	}
	if statusCode < 200 || statusCode >= 300 {
		return failedWriteback(req, "UPSTREAM_REJECTED", fmt.Sprintf("add_comment failed (%d): %s", statusCode, scrubSecrets(string(body), secrets)), statusCode >= 500 || statusCode == http.StatusTooManyRequests)
	}

	var resp struct {
		ErrCode int    `json:"err_code"`
		ErrMsg  string `json:"err_msg"`
		Data    any    `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err == nil && resp.ErrCode != 0 {
		return failedWriteback(req, "UPSTREAM_REJECTED", fmt.Sprintf("feishu-project comment error (%d): %s", resp.ErrCode, scrubSecrets(resp.ErrMsg, secrets)), false)
	}

	commentID := extractFeishuScalar(resp.Data)
	now := c.now()
	c.recordFeishuCommentWriteback(commentID, workItemID, text)
	newETag := ""
	if fresh, _, fErr := c.fetchWorkItem(ctx, baseURL, projectKey, workItemTypeKey, workItemID, cfg, secrets); fErr == nil && fresh != nil {
		newETag = computeFeishuETag(*fresh)
	}

	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: firstNonEmpty(commentID, strconv.FormatInt(workItemID, 10)),
		NewETag:     newETag,
		OriginTag:   req.OriginTag,
		Result: map[string]any{
			"comment_id":   commentID,
			"work_item_id": workItemID,
			"source_etag":  newETag,
		},
		CompletedAt: now,
	}
}

func buildFeishuFieldValuePairs(payload map[string]any) []map[string]any {
	pairs := make([]map[string]any, 0)
	if desc := firstNonEmpty(payloadString(payload, "description"), payloadString(payload, "description_md")); desc != "" {
		pairs = append(pairs, map[string]any{
			"field_key":   "description",
			"field_value": desc,
		})
	}
	if prio := firstNonEmpty(payloadString(payload, "priority"), payloadString(payload, "target_priority")); prio != "" {
		pairs = append(pairs, map[string]any{
			"field_key":   "priority",
			"field_value": map[string]any{"value": mapCanonicalPriorityToFeishu(prio)},
		})
	}
	if owner := firstNonEmpty(payloadString(payload, "owner_user_key"), payloadString(payload, "assignee_user_key")); owner != "" {
		pairs = append(pairs, map[string]any{
			"field_key":   "owner",
			"field_value": []string{owner},
		})
	}
	if extra, ok := payload["custom_fields"].(map[string]any); ok {
		for k, v := range extra {
			if strings.TrimSpace(k) != "" {
				pairs = append(pairs, map[string]any{
					"field_key":   k,
					"field_value": v,
				})
			}
		}
	}
	return pairs
}

func resolveWorkItemID(payload map[string]any) int64 {
	if id := payloadInt64(payload, "work_item_id"); id > 0 {
		return id
	}
	if raw := payloadString(payload, "source_pk"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func payloadString(payload map[string]any, key string) string {
	if payload == nil {
		return ""
	}
	if v, ok := payload[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func payloadInt64(payload map[string]any, key string) int64 {
	if payload == nil {
		return 0
	}
	switch v := payload[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			return n
		}
	}
	return 0
}

func failedWriteback(req extsdk.WritebackRequest, code, msg string, retryable bool) *extsdk.WritebackResponse {
	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusFailed,
		OriginTag:   req.OriginTag,
		ErrorCode:   code,
		Message:     msg,
		Retryable:   retryable,
		CompletedAt: time.Now().UTC(),
	}
}
