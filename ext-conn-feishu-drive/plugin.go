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
	"mime"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/netsecutil"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultFeishuDriveSlug    = "ext-conn-feishu-drive"
	defaultFeishuDriveBaseURL = "https://open.feishu.cn"
	maxFeishuRespBytes        = 4 << 20
	maxFeishuInlineTextBytes  = 512 << 10
	maxFeishuTokenCacheSize   = 64
	maxFeishuConcurrentFetch  = 6
	maxFolderQueue            = 5000
)

type cachedFeishuToken struct {
	token   string
	expires time.Time
}

// Config configures the Feishu Drive (cloud space) KB connector sidecar.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	BaseURL           string
	FDBaseInternalURL string
	VFSUploadURL      string
	VFSHTTPClient     *http.Client
	MaxMediaSizeBytes int64
	HeartbeatInterval time.Duration
	HTTPClient        *http.Client
	AllowCustomBase   bool // test seam for httptest loopback servers
	Now               func() time.Time
}

// Connector implements cap.kb.connector/v1 for Feishu / Lark Drive over ext/wire v2.
type Connector struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client
	vfsClient  *netsecutil.VFSStreamClient

	tokenMu    sync.Mutex
	tokenCache map[string]cachedFeishuToken
}

// NewConnector validates the embedded manifest and builds a Feishu Drive connector sidecar.
func NewConnector(cfg Config) (*Connector, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded feishu-drive manifest: %w", err)
	}
	if err := extsdk.ValidateConnectorManifest(m); err != nil {
		return nil, fmt.Errorf("validate feishu-drive connector manifest: %w", err)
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
		cfg.BaseURL = defaultFeishuDriveBaseURL
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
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

	vfsOrigin := strings.TrimSpace(cfg.FDBaseInternalURL)
	if vfsOrigin == "" && strings.TrimSpace(cfg.VFSUploadURL) != "" {
		vfsOrigin = netsecutil.DeriveOriginFromEndpoint(cfg.VFSUploadURL)
	}
	if vfsOrigin == "" && strings.TrimSpace(cfg.Endpoint) != "" {
		vfsOrigin = netsecutil.DeriveOriginFromEndpoint(cfg.Endpoint)
	}
	vfsClient := netsecutil.NewVFSStreamClient(vfsOrigin, cfg.Token, 0, cfg.VFSHTTPClient)

	c := &Connector{cfg: cfg, manifest: &mCopy, httpClient: hc, vfsClient: vfsClient}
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
			extsdk.CapabilityKBConnector,
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodSearchQuery,
			wireclient.MethodResourceResolve,
			wireclient.MethodPluginHealth,
		},
		SearchProvider:    "ext:" + cfg.Slug,
		ResourceProviders: []string{"ext:" + cfg.Slug},
	})
	c.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   "feishu-drive connector ready",
			CheckedAt: c.cfg.Now(),
		}
	}).HandleTools(extsdk.ConnectorToolSpecs(cfg.Slug), c.executeTool).
		HandleSearch("ext:"+cfg.Slug, c.handleSearch).
		HandleResource([]string{"ext:" + cfg.Slug}, c.handleResolve)
	return c, nil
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
		raw, _ := json.Marshal(c.probeHealth(ctx, in))
		return &extsdk.ToolResult{Data: raw}, nil

	case extsdk.ToolConnectorSyncDelta:
		var in extsdk.ConnectorSyncDeltaInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		if err := in.Validate(); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		out, err := c.syncDelta(ctx, in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), collectSecretValues(in.Secrets)...), IsError: true}, nil
		}
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	case extsdk.ToolConnectorResolveACL:
		var in extsdk.ConnectorResolveACLInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		raw, _ := json.Marshal(c.resolveACL(in))
		return &extsdk.ToolResult{Data: raw}, nil

	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeMethodNotFound, Message: fmt.Sprintf("unknown tool %q", inv.ToolName)}
	}
}

func resolveRootFolder(cfg map[string]any) string {
	if root, _ := cfg["root_folder_id"].(string); strings.TrimSpace(root) != "" {
		return strings.TrimSpace(root)
	}
	if root, _ := cfg["root_folder_token"].(string); strings.TrimSpace(root) != "" {
		return strings.TrimSpace(root)
	}
	return ""
}

func (c *Connector) resolveBaseURL(cfg map[string]any) (string, error) {
	base := c.cfg.BaseURL
	if raw, ok := cfg["api_base_url"].(string); ok && strings.TrimSpace(raw) != "" {
		base = strings.TrimSpace(raw)
	}
	return validateBaseURL(base, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains, "feishu api_base_url")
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

func (c *Connector) invalidateToken(baseURL string, cfg map[string]any, secrets map[string]string) {
	appID, _ := cfg["app_id"].(string)
	if strings.TrimSpace(appID) == "" {
		appID = secrets["app_id"]
	}
	key := feishuTokenCacheKey(baseURL, appID, strings.TrimSpace(secrets["app_secret"]))
	c.tokenMu.Lock()
	delete(c.tokenCache, key)
	c.tokenMu.Unlock()
}

func isFeishuTokenExpiredCode(code int) bool {
	return code == 99991663 || code == 99991661 || code == 99991668
}

func (c *Connector) fetchAccessToken(ctx context.Context, baseURL string, cfg map[string]any, secrets map[string]string, useCache bool) (feishuTokenResult, error) {
	// OAuth2 user_access_token takes precedence (user personal cloud space scope).
	if ut := strings.TrimSpace(secrets["user_access_token"]); ut != "" {
		return feishuTokenResult{Token: ut}, nil
	}
	appID, _ := cfg["app_id"].(string)
	if strings.TrimSpace(appID) == "" {
		appID = secrets["app_id"]
	}
	appID = strings.TrimSpace(appID)
	appSecret := strings.TrimSpace(secrets["app_secret"])
	if appID == "" || appSecret == "" {
		return feishuTokenResult{ReauthRequired: true}, errors.New("feishu app_id and app_secret are required")
	}

	now := c.cfg.Now()
	cacheKey := feishuTokenCacheKey(baseURL, appID, appSecret)
	if useCache {
		c.tokenMu.Lock()
		if cached, ok := c.tokenCache[cacheKey]; ok && now.Before(cached.expires) {
			c.tokenMu.Unlock()
			return feishuTokenResult{Token: cached.token}, nil
		}
		c.tokenMu.Unlock()
	}

	secretVals := collectSecretValues(secrets, appSecret)
	body, _ := json.Marshal(map[string]string{"app_id": appID, "app_secret": appSecret})
	makeReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/open-apis/auth/v3/tenant_access_token/internal", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	}

	var (
		resp *http.Response
		err  error
	)
	if useCache {
		resp, err = doWithRateLimitRetry(ctx, c.httpClient, makeReq, secretVals...)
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

	remaining, resetAt := parseRateLimitHeaders(resp.Header, now, 100)
	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return feishuTokenResult{RateLimited: true, RateLimitResetAt: resetAt}, errors.New("feishu token endpoint rate limited (HTTP 429)")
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

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
		parsed.Code == 10003 || parsed.Code == 10014 || parsed.Code == 99991663 || parsed.Code == 99991664 {
		return feishuTokenResult{ReauthRequired: true}, fmt.Errorf("feishu authentication failed (code=%d): %s", parsed.Code, safeMsg)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || parsed.Code != 0 || strings.TrimSpace(parsed.TenantAccessToken) == "" {
		return feishuTokenResult{}, fmt.Errorf("feishu token endpoint returned status=%d code=%d msg=%s", resp.StatusCode, parsed.Code, safeMsg)
	}

	ttl := time.Duration(parsed.Expire) * time.Second
	if ttl > 60*time.Second {
		ttl -= 60 * time.Second
	} else if ttl <= 0 {
		ttl = 5 * time.Minute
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
	c.tokenCache[cacheKey] = cachedFeishuToken{token: parsed.TenantAccessToken, expires: now.Add(ttl)}
	c.tokenMu.Unlock()

	return feishuTokenResult{Token: parsed.TenantAccessToken, RateLimitRemaining: remaining, RateLimitResetAt: resetAt}, nil
}

func (c *Connector) probeHealth(ctx context.Context, in extsdk.ConnectorHealthProbeInput) extsdk.ConnectorHealthProbeOutput {
	now := c.cfg.Now()
	secretVals := collectSecretValues(in.Secrets)

	baseURL, err := c.resolveBaseURL(in.Config)
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{OK: false, Status: extsdk.ConnectorStatusError, Message: scrubSecrets(err.Error(), secretVals...), CheckedAt: now}
	}
	tokRes, err := c.fetchAccessToken(ctx, baseURL, in.Config, in.Secrets, false)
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
	secretVals = append(secretVals, tokRes.Token)

	// Probe Drive reachability with a single-item listing.
	q := url.Values{}
	q.Set("page_size", "1")
	if root := resolveRootFolder(in.Config); root != "" {
		q.Set("folder_token", root)
	}
	var probe struct{}
	if status, pErr := c.getJSON(ctx, baseURL+"/open-apis/drive/v1/files?"+q.Encode(), tokRes.Token, &probe, secretVals...); pErr != nil {
		st := extsdk.ConnectorStatusError
		reauth := status == http.StatusUnauthorized || status == http.StatusForbidden
		if reauth {
			st = extsdk.ConnectorStatusReauthRequired
		}
		return extsdk.ConnectorHealthProbeOutput{
			OK:             false,
			Status:         st,
			ReauthRequired: reauth,
			Message:        scrubSecrets(pErr.Error(), secretVals...),
			CheckedAt:      now,
		}
	}
	return extsdk.ConnectorHealthProbeOutput{
		OK:                 true,
		Status:             extsdk.ConnectorStatusReady,
		RateLimitRemaining: tokRes.RateLimitRemaining,
		RateLimitResetAt:   tokRes.RateLimitResetAt,
		Message:            "feishu drive access valid",
		CheckedAt:          now,
	}
}

type driveFolder struct {
	T string `json:"t"` // folder token ("" = app root space)
	P string `json:"p"` // relative directory path
}

// driveCursor is the opaque, resumable breadth-first traversal state serialized into the sync cursor.
type driveCursor struct {
	W       int64         `json:"w"`            // watermark: only files modified after W are emitted
	NW      int64         `json:"nw,omitempty"` // max modified time observed in the current traversal
	Started bool          `json:"s,omitempty"`
	Act     bool          `json:"a,omitempty"`
	Cur     string        `json:"c,omitempty"`
	CurPath string        `json:"cp,omitempty"`
	PT      string        `json:"pt,omitempty"`
	Q       []driveFolder `json:"q,omitempty"`
	V       []string      `json:"v,omitempty"` // visited folder tokens to prevent duplicate/cyclic enqueue
}

func decodeDriveCursor(raw string) (driveCursor, error) {
	var st driveCursor
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return st, nil
	}
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return driveCursor{}, errors.New("invalid feishu drive sync cursor")
	}
	if st.W < 0 || st.NW < 0 || len(st.Q) > maxFolderQueue || len(st.V) > maxFolderQueue {
		return driveCursor{}, errors.New("invalid feishu drive sync cursor")
	}
	return st, nil
}

func (s driveCursor) encode() string {
	b, _ := json.Marshal(s)
	return string(b)
}

type feishuDriveFile struct {
	Token        string `json:"token"`
	Name         string `json:"name"`
	Type         string `json:"type"`
	ParentToken  string `json:"parent_token"`
	URL          string `json:"url"`
	ModifiedTime string `json:"modified_time"`
	CreatedTime  string `json:"created_time"`
	OwnerID      string `json:"owner_id"`
}

func (c *Connector) syncDelta(ctx context.Context, in extsdk.ConnectorSyncDeltaInput) (*extsdk.ConnectorSyncDeltaOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	secretVals := collectSecretValues(in.Secrets)

	baseURL, err := c.resolveBaseURL(in.Config)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	tokRes, err := c.fetchAccessToken(ctx, baseURL, in.Config, in.Secrets, true)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	token := tokRes.Token
	secretVals = append(secretVals, token)

	limit := in.Limit
	if limit <= 0 || limit > 50 {
		limit = 50
	}

	st, err := decodeDriveCursor(in.Cursor)
	if err != nil {
		return nil, err
	}
	if !st.Started {
		root := resolveRootFolder(in.Config)
		if root == "" && strings.TrimSpace(in.RootRef) != "" && in.RootRef != "root" {
			root = strings.TrimSpace(in.RootRef)
		}
		var visited []string
		if root != "" {
			visited = []string{root}
		}
		st = driveCursor{W: st.W, NW: st.W, Started: true, Q: []driveFolder{{T: root}}, V: visited}
	}
	if !st.Act {
		if len(st.Q) == 0 {
			return &extsdk.ConnectorSyncDeltaOutput{NextCursor: driveCursor{W: max(st.W, st.NW)}.encode()}, nil
		}
		next := st.Q[0]
		st.Q = st.Q[1:]
		st.Cur, st.CurPath, st.PT, st.Act = next.T, next.P, "", true
	}

	q := url.Values{}
	q.Set("page_size", strconv.Itoa(limit))
	q.Set("order_by", "EditedTime")
	q.Set("direction", "DESC")
	if st.Cur != "" {
		q.Set("folder_token", st.Cur)
	}
	if st.PT != "" {
		q.Set("page_token", st.PT)
	}
	listURL := baseURL + "/open-apis/drive/v1/files?" + q.Encode()

	var listResp struct {
		Data struct {
			Files         []feishuDriveFile `json:"files"`
			HasMore       bool              `json:"has_more"`
			NextPageToken string            `json:"next_page_token"`
		} `json:"data"`
	}
	status, err := c.getJSON(ctx, listURL, token, &listResp, secretVals...)
	if err != nil && status == http.StatusUnauthorized && strings.TrimSpace(in.Secrets["user_access_token"]) == "" {
		c.invalidateToken(baseURL, in.Config, in.Secrets)
		refreshed, rErr := c.fetchAccessToken(ctx, baseURL, in.Config, in.Secrets, false)
		if rErr != nil {
			return nil, errors.New(scrubSecrets(rErr.Error(), secretVals...))
		}
		token = refreshed.Token
		secretVals = append(secretVals, token)
		if _, retryErr := c.getJSON(ctx, listURL, token, &listResp, secretVals...); retryErr != nil {
			return nil, retryErr
		}
	} else if err != nil {
		return nil, err
	}

	out := &extsdk.ConnectorSyncDeltaOutput{Items: make([]extsdk.ExternalDocDelta, 0, len(listResp.Data.Files))}

	type activeFile struct {
		f   feishuDriveFile
		dir string
		mod int64
	}
	visitedSet := make(map[string]struct{}, len(st.V)+len(st.Q)+1)
	if st.Cur != "" {
		visitedSet[st.Cur] = struct{}{}
	}
	for _, vt := range st.V {
		visitedSet[vt] = struct{}{}
	}
	for _, qf := range st.Q {
		if qf.T != "" {
			visitedSet[qf.T] = struct{}{}
		}
	}

	var active []activeFile
	for _, f := range listResp.Data.Files {
		tok := strings.TrimSpace(f.Token)
		if tok == "" {
			continue
		}
		mod, _ := strconv.ParseInt(strings.TrimSpace(f.ModifiedTime), 10, 64)
		switch strings.ToLower(strings.TrimSpace(f.Type)) {
		case "folder":
			if _, seen := visitedSet[tok]; seen {
				continue
			}
			if len(st.Q) < maxFolderQueue && len(st.V) < maxFolderQueue {
				visitedSet[tok] = struct{}{}
				st.V = append(st.V, tok)
				seg := sanitizePathSegment(f.Name)
				if seg == "" {
					seg = sanitizePathSegment(tok)
				}
				st.Q = append(st.Q, driveFolder{T: tok, P: path.Join(st.CurPath, seg)})
			}
		case "shortcut":
			continue
		default:
			if mod > st.NW {
				st.NW = mod
			}
			if st.W > 0 && mod > 0 && mod <= st.W {
				continue
			}
			active = append(active, activeFile{f: f, dir: st.CurPath, mod: mod})
		}
	}

	if listResp.Data.HasMore && strings.TrimSpace(listResp.Data.NextPageToken) != "" && strings.TrimSpace(listResp.Data.NextPageToken) != st.PT {
		st.PT = strings.TrimSpace(listResp.Data.NextPageToken)
	} else {
		st.Act, st.PT = false, ""
	}
	if !st.Act && len(st.Q) == 0 {
		out.NextCursor = driveCursor{W: max(st.W, st.NW)}.encode()
		out.HasMore = false
	} else {
		out.NextCursor = st.encode()
		out.HasMore = true
	}

	if len(active) == 0 {
		return out, nil
	}

	syncACL := true
	if v, ok := in.Config["sync_acl"].(bool); ok {
		syncACL = v
	}

	results := make([]extsdk.ExternalDocDelta, len(active))
	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer cancelFetch()
	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
		sem      = make(chan struct{}, min(maxFeishuConcurrentFetch, len(active)))
	)
fetchLoop:
	for idx, af := range active {
		if fetchCtx.Err() != nil {
			break fetchLoop
		}
		select {
		case sem <- struct{}{}:
		case <-fetchCtx.Done():
			break fetchLoop
		}
		wg.Add(1)
		go func(i int, af activeFile) {
			defer wg.Done()
			defer func() { <-sem }()
			f := af.f
			ftype := strings.ToLower(strings.TrimSpace(f.Type))

			var aclPrincipals []string
			if syncACL {
				var aErr error
				aclPrincipals, aErr = c.fetchACLPrincipals(fetchCtx, baseURL, token, f.Token, ftype, secretVals...)
				if aErr != nil {
					errOnce.Do(func() { firstErr = aErr; cancelFetch() })
					return
				}
			}

			name := sanitizePathSegment(f.Name)
			if name == "" {
				name = sanitizePathSegment(f.Token)
			}
			if name == "" {
				name = "file"
			}
			mimeType := "application/octet-stream"
			var (
				attachments []extsdk.ConnectorAttachmentRef
				contentMD   string
			)
			switch ftype {
			case "file":
				if mt := mime.TypeByExtension(strings.ToLower(filepath.Ext(name))); mt != "" {
					mimeType = mt
				}
				rawStream := fmt.Sprintf("%s/open-apis/drive/v1/files/%s/download", baseURL, url.PathEscape(f.Token))
				if clean, ok := sanitizeAttachmentURL(rawStream, baseURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains); ok {
					if c.vfsClient != nil && c.vfsClient.PinnedOrigin() != "" {
						if ref, tErr := netsecutil.TransferAuthenticatedAttachment(
							fetchCtx,
							c.httpClient,
							c.vfsClient,
							rawStream,
							"Bearer "+token,
							nil,
							netsecutil.AttachmentUploadMeta{
								SpaceSlug: in.SpaceSlug,
								FileToken: f.Token,
								Filename:  name,
								MimeType:  mimeType,
								UploadURL: c.cfg.VFSUploadURL,
							},
							c.cfg.MaxMediaSizeBytes,
							secretVals...,
						); tErr == nil {
							attachments = append(attachments, *ref)
						} else {
							attachments = append(attachments, extsdk.ConnectorAttachmentRef{
								StreamURL: clean,
								Filename:  name,
								MimeType:  mimeType,
							})
						}
					} else {
						attachments = append(attachments, extsdk.ConnectorAttachmentRef{
							StreamURL: clean,
							Filename:  name,
							MimeType:  mimeType,
						})
					}
				}
			case "docx":
				mimeType = "text/markdown"
				if !strings.HasSuffix(strings.ToLower(name), ".md") {
					name += ".md"
				}
				if txt, tErr := c.fetchDocxText(fetchCtx, baseURL, token, f.Token, secretVals...); tErr == nil {
					contentMD = txt
				}
			}

			updatedAt := c.cfg.Now()
			if af.mod > 0 {
				updatedAt = time.Unix(af.mod, 0).UTC()
			}
			rev := "ts-" + strings.TrimSpace(f.ModifiedTime)
			if strings.TrimSpace(f.ModifiedTime) == "" {
				rev = "v1"
			}
			results[i] = extsdk.ExternalDocDelta{
				ExternalID:      f.Token,
				ExternalRev:     rev,
				Title:           f.Name,
				RelPath:         path.Join(af.dir, name),
				ExternalURL:     sanitizeExternalURL(f.URL, "", baseURL, c.cfg.AllowCustomBase),
				ContentMarkdown: contentMD,
				MimeType:        mimeType,
				Attachments:     attachments,
				ACLPrincipals:   aclPrincipals,
				Metadata: map[string]any{
					"source":       "feishu_drive",
					"feishu_type":  ftype,
					"parent_token": f.ParentToken,
					"owner_id":     f.OwnerID,
				},
				UpdatedAt: updatedAt,
			}
		}(idx, af)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out.Items = results
	return out, nil
}

func (c *Connector) fetchDocxText(ctx context.Context, baseURL, token, docID string, secrets ...string) (string, error) {
	u := fmt.Sprintf("%s/open-apis/docx/v1/documents/%s/raw_content", baseURL, url.PathEscape(docID))
	var resp struct {
		Data struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if _, err := c.getJSON(ctx, u, token, &resp, secrets...); err != nil {
		return "", err
	}
	if len(resp.Data.Content) > maxFeishuInlineTextBytes {
		return resp.Data.Content[:maxFeishuInlineTextBytes], nil
	}
	return resp.Data.Content, nil
}

func (c *Connector) fetchACLPrincipals(ctx context.Context, baseURL, token, fileToken, objType string, secrets ...string) ([]string, error) {
	if strings.TrimSpace(objType) == "" {
		objType = "file"
	}
	u := fmt.Sprintf("%s/open-apis/drive/v1/permissions/%s/members?type=%s", baseURL, url.PathEscape(fileToken), url.QueryEscape(objType))
	var resp struct {
		Data struct {
			Items []struct {
				MemberType string `json:"member_type"`
				MemberID   string `json:"member_id"`
			} `json:"items"`
		} `json:"data"`
	}
	if _, err := c.getJSON(ctx, u, token, &resp, secrets...); err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	out := make([]string, 0, len(resp.Data.Items))
	for _, m := range resp.Data.Items {
		id := strings.TrimSpace(m.MemberID)
		if id == "" {
			continue
		}
		var principal string
		switch strings.ToLower(strings.TrimSpace(m.MemberType)) {
		case "opendepartmentid", "open_department_id", "department":
			principal = extsdk.PrincipalPrefixExtDept + "feishu:" + id
		case "email":
			principal = extsdk.PrincipalPrefixEmail + strings.ToLower(id)
		case "openid", "userid", "unionid":
			principal = extsdk.PrincipalPrefixExtUser + "feishu:" + id
		default:
			continue
		}
		if _, dup := seen[principal]; dup {
			continue
		}
		seen[principal] = struct{}{}
		out = append(out, principal)
	}
	return out, nil
}

func (c *Connector) resolveACL(in extsdk.ConnectorResolveACLInput) *extsdk.ConnectorResolveACLOutput {
	tenantKey, _ := in.Config["tenant_key"].(string)
	tenantKey = strings.TrimSpace(tenantKey)
	mappings := make([]extsdk.ExternalACLSubjectMapping, 0, len(in.ExternalPrincipals))
	for _, raw := range in.ExternalPrincipals {
		p := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(p, extsdk.PrincipalPrefixExtUser+"feishu:"):
			if id := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtUser+"feishu:"); id != "" {
				mappings = append(mappings, extsdk.ExternalACLSubjectMapping{ExternalPrincipal: p, SubjectType: "user", Provider: "feishu", TenantKey: tenantKey, ExternalID: id})
			}
		case strings.HasPrefix(p, extsdk.PrincipalPrefixExtDept+"feishu:"):
			if id := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtDept+"feishu:"); id != "" {
				mappings = append(mappings, extsdk.ExternalACLSubjectMapping{ExternalPrincipal: p, SubjectType: "department", Provider: "feishu", TenantKey: tenantKey, ExternalID: id})
			}
		case strings.HasPrefix(p, extsdk.PrincipalPrefixEmail):
			if em := strings.ToLower(strings.TrimPrefix(p, extsdk.PrincipalPrefixEmail)); em != "" {
				mappings = append(mappings, extsdk.ExternalACLSubjectMapping{ExternalPrincipal: p, SubjectType: "user", Provider: "feishu", TenantKey: tenantKey, ExternalID: em, Email: em})
			}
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
		MimeType:  "application/octet-stream",
	}, nil
}

// getJSON performs an authenticated GET and validates the Feishu envelope `code`.
// Token-expiry codes are reported as HTTP 401 so callers can refresh and retry once.
func (c *Connector) getJSON(ctx context.Context, targetURL, bearerToken string, dst any, secrets ...string) (int, error) {
	allSecrets := append([]string{bearerToken}, secrets...)
	makeReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+bearerToken)
		return req, nil
	}
	resp, err := doWithRateLimitRetry(ctx, c.httpClient, makeReq, allSecrets...)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, errors.New("feishu openapi HTTP 429 rate limited")
	}
	raw, err := readBoundedBody(resp.Body, maxFeishuRespBytes)
	if err != nil {
		return resp.StatusCode, errors.New(scrubSecrets(err.Error(), allSecrets...))
	}
	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	_ = json.Unmarshal(raw, &env)
	if isFeishuTokenExpiredCode(env.Code) {
		return http.StatusUnauthorized, fmt.Errorf("feishu access token expired (code=%d)", env.Code)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("feishu openapi HTTP %d code=%d msg=%s", resp.StatusCode, env.Code, scrubSecrets(env.Msg, allSecrets...))
	}
	if env.Code != 0 {
		return resp.StatusCode, fmt.Errorf("feishu openapi error code=%d msg=%s", env.Code, scrubSecrets(env.Msg, allSecrets...))
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return resp.StatusCode, fmt.Errorf("decode feishu openapi response: %s", scrubSecrets(err.Error(), allSecrets...))
	}
	return resp.StatusCode, nil
}
