package main

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/netsecutil"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultM365Slug           = "ext-conn-m365"
	defaultM365GraphBaseURL   = "https://graph.microsoft.com"
	defaultM365AuthBaseURL    = "https://login.microsoftonline.com"
	defaultM365OAuthScope     = "https://graph.microsoft.com/.default"
	maxM365RespBytes          = 4 << 20
	maxM365InlineTextBytes    = 512 << 10
	maxM365TokenCacheSize     = 64
	maxM365ConcurrentFetches  = 6
)

type cachedM365Token struct {
	token   string
	expires time.Time
}

// Config configures the Microsoft 365 OneDrive / SharePoint KB connector sidecar.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	GraphBaseURL      string
	AuthBaseURL       string
	FDBaseInternalURL string
	VFSUploadURL      string
	VFSHTTPClient     *http.Client
	MaxMediaSizeBytes int64
	HeartbeatInterval time.Duration
	HTTPClient        *http.Client
	AllowCustomBase   bool // test seam for httptest loopback servers
	Now               func() time.Time
}

// Connector implements cap.kb.connector/v1 for Microsoft 365 OneDrive & SharePoint over ext/wire v2.
type Connector struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client
	vfsClient  *netsecutil.VFSStreamClient

	tokenMu    sync.Mutex
	tokenCache map[string]cachedM365Token
}

// NewConnector builds a configured Microsoft 365 KB connector sidecar.
func NewConnector(cfg Config) (*Connector, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded m365 manifest: %w", err)
	}
	if err := extsdk.ValidateConnectorManifest(m); err != nil {
		return nil, fmt.Errorf("validate m365 connector manifest: %w", err)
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
	if strings.TrimSpace(cfg.GraphBaseURL) == "" {
		cfg.GraphBaseURL = defaultM365GraphBaseURL
	}
	if strings.TrimSpace(cfg.AuthBaseURL) == "" {
		cfg.AuthBaseURL = defaultM365AuthBaseURL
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

	c := &Connector{
		cfg:        cfg,
		manifest:   &mCopy,
		httpClient: hc,
		vfsClient:  vfsClient,
	}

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
			Message:   "m365 connector ready",
			CheckedAt: c.cfg.Now(),
		}
	}).HandleTools(extsdk.ConnectorToolSpecs(cfg.Slug), c.executeTool).
		HandleSearch("ext:"+cfg.Slug, c.handleSearch).
		HandleResource([]string{"ext:" + cfg.Slug}, c.handleResolve)

	return c, nil
}

// Run starts the ext/wire v2 sidecar session and cleans up idle HTTP connections on exit.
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
		out, err := c.syncDelta(ctx, in)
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

	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeMethodNotFound, Message: fmt.Sprintf("unknown tool %q", inv.ToolName)}
	}
}

func (c *Connector) resolveGraphAndAuthURLs() (string, string, error) {
	graphURL, err := validateBaseURL(c.cfg.GraphBaseURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains, "m365 graph_base_url")
	if err != nil {
		return "", "", err
	}
	authURL, err := validateBaseURL(c.cfg.AuthBaseURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains, "m365 auth_base_url")
	if err != nil {
		return "", "", err
	}
	return graphURL, authURL, nil
}

type m365TokenResult struct {
	Token              string
	ReauthRequired     bool
	RateLimited        bool
	RateLimitRemaining int
	RateLimitResetAt   *time.Time
}

func m365TokenCacheKey(authBaseURL, tenantID, clientID, clientSecret string) string {
	h := sha256.Sum256([]byte(clientSecret))
	return authBaseURL + "\x00" + tenantID + "\x00" + clientID + "\x00" + hex.EncodeToString(h[:])
}

func extractM365Creds(cfg map[string]any, secrets map[string]string) (tenantID, clientID, clientSecret string) {
	tenantID, _ = cfg["tenant_id"].(string)
	if strings.TrimSpace(tenantID) == "" {
		tenantID = secrets["tenant_id"]
	}
	clientID, _ = cfg["client_id"].(string)
	if strings.TrimSpace(clientID) == "" {
		clientID = secrets["client_id"]
	}
	clientSecret = strings.TrimSpace(secrets["client_secret"])
	return strings.TrimSpace(tenantID), strings.TrimSpace(clientID), clientSecret
}

func (c *Connector) invalidateToken(authBaseURL string, cfg map[string]any, secrets map[string]string) {
	tenantID, clientID, clientSecret := extractM365Creds(cfg, secrets)
	if tenantID == "" || clientID == "" || clientSecret == "" {
		return
	}
	cacheKey := m365TokenCacheKey(authBaseURL, tenantID, clientID, clientSecret)
	c.tokenMu.Lock()
	delete(c.tokenCache, cacheKey)
	c.tokenMu.Unlock()
}

func (c *Connector) fetchOAuthToken(ctx context.Context, authBaseURL string, cfg map[string]any, secrets map[string]string, useCache bool) (m365TokenResult, error) {
	tenantID, clientID, clientSecret := extractM365Creds(cfg, secrets)
	if tenantID == "" || clientID == "" || clientSecret == "" {
		return m365TokenResult{ReauthRequired: true}, errors.New("m365 tenant_id, client_id, and client_secret are required")
	}
	if strings.ContainsAny(tenantID, "/\\?#@ ") {
		return m365TokenResult{ReauthRequired: true}, errors.New("invalid m365 tenant_id")
	}

	now := c.cfg.Now()
	cacheKey := m365TokenCacheKey(authBaseURL, tenantID, clientID, clientSecret)
	if useCache {
		c.tokenMu.Lock()
		if cached, ok := c.tokenCache[cacheKey]; ok && now.Before(cached.expires) {
			c.tokenMu.Unlock()
			return m365TokenResult{Token: cached.token}, nil
		}
		c.tokenMu.Unlock()
	}

	secretVals := collectSecretValues(secrets, clientSecret)
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("scope", defaultM365OAuthScope)
	encodedForm := form.Encode()

	tokenURL := fmt.Sprintf("%s/%s/oauth2/v2.0/token", authBaseURL, url.PathEscape(tenantID))
	makeReq := func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(encodedForm))
		if reqErr != nil {
			return nil, reqErr
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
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
		return m365TokenResult{}, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	defer resp.Body.Close()

	remaining, resetAt := parseRateLimitHeaders(resp.Header, now, 100)
	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return m365TokenResult{
			RateLimited:        true,
			RateLimitRemaining: 0,
			RateLimitResetAt:   resetAt,
		}, errors.New("m365 token endpoint rate limited (HTTP 429)")
	}

	raw, readErr := readBoundedBody(resp.Body, maxM365RespBytes)
	if readErr != nil {
		return m365TokenResult{}, errors.New(scrubSecrets(readErr.Error(), secretVals...))
	}

	var parsed struct {
		AccessToken      string `json:"access_token"`
		TokenType        string `json:"token_type"`
		ExpiresIn        int64  `json:"expires_in"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	_ = json.Unmarshal(raw, &parsed)
	if parsed.AccessToken != "" {
		secretVals = append(secretVals, parsed.AccessToken)
	}
	safeDesc := scrubSecrets(parsed.ErrorDescription, secretVals...)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
		parsed.Error == "invalid_client" || parsed.Error == "unauthorized_client" || parsed.Error == "invalid_grant" {
		return m365TokenResult{ReauthRequired: true}, fmt.Errorf("m365 authentication failed (%s): %s", parsed.Error, safeDesc)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || strings.TrimSpace(parsed.AccessToken) == "" {
		return m365TokenResult{}, fmt.Errorf("m365 token endpoint returned status=%d error=%s: %s", resp.StatusCode, parsed.Error, safeDesc)
	}

	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl > 60*time.Second {
		ttl -= 60 * time.Second
	} else if ttl <= 0 {
		ttl = 5 * time.Minute
	}

	c.tokenMu.Lock()
	if c.tokenCache == nil {
		c.tokenCache = make(map[string]cachedM365Token)
	}
	if len(c.tokenCache) >= maxM365TokenCacheSize {
		for k, v := range c.tokenCache {
			if !now.Before(v.expires) {
				delete(c.tokenCache, k)
			}
		}
		if len(c.tokenCache) >= maxM365TokenCacheSize {
			clear(c.tokenCache)
		}
	}
	c.tokenCache[cacheKey] = cachedM365Token{
		token:   parsed.AccessToken,
		expires: now.Add(ttl),
	}
	c.tokenMu.Unlock()

	return m365TokenResult{
		Token:              parsed.AccessToken,
		RateLimitRemaining: remaining,
		RateLimitResetAt:   resetAt,
	}, nil
}

func (c *Connector) probeHealth(ctx context.Context, in extsdk.ConnectorHealthProbeInput) extsdk.ConnectorHealthProbeOutput {
	now := c.cfg.Now()
	secretVals := collectSecretValues(in.Secrets)

	graphURL, authURL, err := c.resolveGraphAndAuthURLs()
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{
			OK:        false,
			Status:    extsdk.ConnectorStatusError,
			Message:   scrubSecrets(err.Error(), secretVals...),
			CheckedAt: now,
		}
	}

	tokRes, err := c.fetchOAuthToken(ctx, authURL, in.Config, in.Secrets, false)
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

	// Optionally verify drive_id or site_id reachability when provided.
	if driveID, _ := in.Config["drive_id"].(string); strings.TrimSpace(driveID) != "" {
		var drv struct {
			ID string `json:"id"`
		}
		u := fmt.Sprintf("%s/v1.0/drives/%s?$select=id,name", graphURL, url.PathEscape(strings.TrimSpace(driveID)))
		if _, gErr := c.getJSON(ctx, u, tokRes.Token, &drv, secretVals...); gErr != nil {
			return extsdk.ConnectorHealthProbeOutput{
				OK:        false,
				Status:    extsdk.ConnectorStatusError,
				Message:   scrubSecrets(gErr.Error(), secretVals...),
				CheckedAt: now,
			}
		}
	}

	return extsdk.ConnectorHealthProbeOutput{
		OK:                 true,
		Status:             extsdk.ConnectorStatusReady,
		RateLimitRemaining: tokRes.RateLimitRemaining,
		RateLimitResetAt:   tokRes.RateLimitResetAt,
		WebhookActive:      false,
		Message:            "microsoft graph oauth2 token valid",
		CheckedAt:          now,
	}
}

type graphDriveItem struct {
	ID                   string `json:"id"`
	Name                 string `json:"name"`
	Size                 int64  `json:"size"`
	ETag                 string `json:"eTag"`
	CTag                 string `json:"cTag"`
	WebURL               string `json:"webUrl"`
	LastModifiedDateTime string `json:"lastModifiedDateTime"`
	Deleted              *struct {
		State string `json:"state"`
	} `json:"deleted"`
	Folder *struct {
		ChildCount int `json:"childCount"`
	} `json:"folder"`
	File *struct {
		MimeType string `json:"mimeType"`
		Hashes   struct {
			SHA256Hash   string `json:"sha256Hash"`
			QuickXorHash string `json:"quickXorHash"`
		} `json:"hashes"`
	} `json:"file"`
	ParentReference struct {
		DriveID string `json:"driveId"`
		Path    string `json:"path"`
	} `json:"parentReference"`
}

type graphDeltaResponse struct {
	Value     []graphDriveItem `json:"value"`
	NextLink  string           `json:"@odata.nextLink"`
	DeltaLink string           `json:"@odata.deltaLink"`
}

type graphIdentity struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Email       string `json:"email"`
}

type graphIdentitySet struct {
	User      *graphIdentity `json:"user"`
	Group     *graphIdentity `json:"group"`
	SiteUser  *graphIdentity `json:"siteUser"`
	SiteGroup *graphIdentity `json:"siteGroup"`
}

type graphPermission struct {
	ID                   string             `json:"id"`
	Roles                []string           `json:"roles"`
	GrantedTo            *graphIdentitySet  `json:"grantedTo"`
	GrantedToV2          *graphIdentitySet  `json:"grantedToV2"`
	GrantedToIdentities  []graphIdentitySet `json:"grantedToIdentities"`
	GrantedToIdentitiesV2 []graphIdentitySet `json:"grantedToIdentitiesV2"`
	Link                 *struct {
		Scope string `json:"scope"` // "organization" | "anonymous" | "users"
		Type  string `json:"type"`
	} `json:"link"`
}

func (c *Connector) resolveDriveID(ctx context.Context, graphURL, token string, in extsdk.ConnectorSyncDeltaInput, secrets ...string) (string, error) {
	if raw, ok := in.Config["drive_id"].(string); ok && strings.TrimSpace(raw) != "" {
		return strings.TrimSpace(raw), nil
	}
	if siteID, ok := in.Config["site_id"].(string); ok && strings.TrimSpace(siteID) != "" {
		var drv struct {
			ID string `json:"id"`
		}
		u := fmt.Sprintf("%s/v1.0/sites/%s/drive?$select=id", graphURL, url.PathEscape(strings.TrimSpace(siteID)))
		if _, err := c.getJSON(ctx, u, token, &drv, secrets...); err != nil {
			return "", fmt.Errorf("resolve SharePoint site default drive: %w", err)
		}
		if strings.TrimSpace(drv.ID) == "" {
			return "", errors.New("SharePoint site drive response missing id")
		}
		return strings.TrimSpace(drv.ID), nil
	}
	if strings.TrimSpace(in.RootRef) != "" {
		return strings.TrimSpace(in.RootRef), nil
	}
	return "", errors.New("drive_id, site_id, or root_ref is required")
}

func buildDeltaEndpoint(graphURL, driveID, rootPath string, limit int, opaqueToken string) string {
	cleanPath := strings.Trim(strings.TrimSpace(rootPath), "/")
	var base string
	if cleanPath != "" {
		segs := strings.Split(cleanPath, "/")
		escaped := make([]string, 0, len(segs))
		for _, seg := range segs {
			if seg != "" && seg != "." && seg != ".." {
				escaped = append(escaped, url.PathEscape(seg))
			}
		}
		if len(escaped) > 0 {
			base = fmt.Sprintf("%s/v1.0/drives/%s/root:/%s:/delta", graphURL, url.PathEscape(driveID), strings.Join(escaped, "/"))
		}
	}
	if base == "" {
		base = fmt.Sprintf("%s/v1.0/drives/%s/root/delta", graphURL, url.PathEscape(driveID))
	}
	q := url.Values{}
	if limit > 0 {
		q.Set("$top", strconv.Itoa(limit))
	}
	if opaqueToken != "" {
		q.Set("token", opaqueToken)
	}
	if enc := q.Encode(); enc != "" {
		return base + "?" + enc
	}
	return base
}

func (c *Connector) syncDelta(ctx context.Context, in extsdk.ConnectorSyncDeltaInput) (*extsdk.ConnectorSyncDeltaOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	secretVals := collectSecretValues(in.Secrets)

	graphURL, authURL, err := c.resolveGraphAndAuthURLs()
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}

	tokRes, err := c.fetchOAuthToken(ctx, authURL, in.Config, in.Secrets, true)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	token := tokRes.Token
	secretVals = append(secretVals, token)

	driveID, err := c.resolveDriveID(ctx, graphURL, token, in, secretVals...)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}

	limit := in.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	prevCursor := strings.TrimSpace(in.Cursor)
	rootPath, _ := in.Config["root_path"].(string)

	var deltaURL string
	if prevCursor == "" {
		deltaURL = buildDeltaEndpoint(graphURL, driveID, rootPath, limit, "")
	} else if strings.HasPrefix(strings.ToLower(prevCursor), "http://") || strings.HasPrefix(strings.ToLower(prevCursor), "https://") {
		deltaURL, err = validateGraphCursorURL(prevCursor, graphURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains)
		if err != nil {
			return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
		}
	} else {
		deltaURL = buildDeltaEndpoint(graphURL, driveID, rootPath, limit, prevCursor)
	}

	var deltaResp graphDeltaResponse
	status, err := c.getJSON(ctx, deltaURL, token, &deltaResp, secretVals...)
	if err != nil && status == http.StatusUnauthorized {
		// Auto-refresh expired or revoked token once.
		c.invalidateToken(authURL, in.Config, in.Secrets)
		refreshed, rErr := c.fetchOAuthToken(ctx, authURL, in.Config, in.Secrets, false)
		if rErr != nil {
			return nil, errors.New(scrubSecrets(rErr.Error(), secretVals...))
		}
		token = refreshed.Token
		secretVals = append(secretVals, token)
		if _, retryErr := c.getJSON(ctx, deltaURL, token, &deltaResp, secretVals...); retryErr != nil {
			return nil, retryErr
		}
	} else if err != nil {
		return nil, err
	}

	nextCursor := ""
	hasMore := false
	if nl := strings.TrimSpace(deltaResp.NextLink); nl != "" {
		if validNL, vErr := validateGraphCursorURL(nl, graphURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains); vErr == nil {
			nextCursor = validNL
			hasMore = true
		}
	} else if dl := strings.TrimSpace(deltaResp.DeltaLink); dl != "" {
		if validDL, vErr := validateGraphCursorURL(dl, graphURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains); vErr == nil {
			nextCursor = validDL
			hasMore = false
		}
	}
	if hasMore && (nextCursor == "" || nextCursor == prevCursor) {
		hasMore = false
		nextCursor = ""
	}

	out := &extsdk.ConnectorSyncDeltaOutput{
		Items:      make([]extsdk.ExternalDocDelta, 0, len(deltaResp.Value)),
		NextCursor: nextCursor,
		HasMore:    hasMore,
	}

	activeItems := make([]graphDriveItem, 0, len(deltaResp.Value))
	for _, item := range deltaResp.Value {
		itemID := strings.TrimSpace(item.ID)
		if itemID == "" {
			continue
		}
		if item.Deleted != nil {
			out.DeletedExternalIDs = append(out.DeletedExternalIDs, itemID)
			continue
		}
		// Skip structural folders; index only files.
		if item.Folder != nil && item.File == nil {
			continue
		}
		activeItems = append(activeItems, item)
	}

	if len(activeItems) == 0 {
		return out, nil
	}

	syncACL := true
	if v, ok := in.Config["sync_acl"].(bool); ok {
		syncACL = v
	}
	tenantID, _, _ := extractM365Creds(in.Config, in.Secrets)

	results := make([]extsdk.ExternalDocDelta, len(activeItems))
	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer cancelFetch()

	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
		sem      = make(chan struct{}, min(maxM365ConcurrentFetches, len(activeItems)))
	)

	for idx, item := range activeItems {
		if fetchCtx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-fetchCtx.Done():
			break
		}
		wg.Add(1)
		go func(i int, it graphDriveItem) {
			defer wg.Done()
			defer func() { <-sem }()

			itemDriveID := strings.TrimSpace(it.ParentReference.DriveID)
			if itemDriveID == "" {
				itemDriveID = driveID
			}

			var aclPrincipals []string
			if syncACL {
				var aErr error
				aclPrincipals, aErr = c.fetchItemACLPrincipals(fetchCtx, graphURL, token, itemDriveID, it.ID, tenantID, secretVals...)
				if aErr != nil {
					errOnce.Do(func() { firstErr = aErr; cancelFetch() })
					return
				}
			}

			mimeType := "application/octet-stream"
			if it.File != nil && strings.TrimSpace(it.File.MimeType) != "" {
				mimeType = strings.TrimSpace(it.File.MimeType)
			}

			// Download authenticated attachment with M365 Bearer token and upload via HostVFSMediaSink / CAS
			// whenever FDBaseInternalURL / VFSUploadURL is configured, avoiding unauthenticated Bearer-only StreamURLs.
			rawStreamURL := fmt.Sprintf("%s/v1.0/drives/%s/items/%s/content", graphURL, url.PathEscape(itemDriveID), url.PathEscape(it.ID))
			var attachments []extsdk.ConnectorAttachmentRef
			if cleanStreamURL, ok := sanitizeAttachmentURL(rawStreamURL, graphURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains); ok {
				sizeBytes := it.Size
				if sizeBytes < 0 {
					sizeBytes = 0
				}
				fname := sanitizeAttachmentFilename(it.Name)
				if c.vfsClient != nil && c.vfsClient.PinnedOrigin() != "" {
					if ref, tErr := netsecutil.TransferAuthenticatedAttachment(
						fetchCtx,
						c.httpClient,
						c.vfsClient,
						rawStreamURL,
						"Bearer "+token,
						nil,
						netsecutil.AttachmentUploadMeta{
							SpaceSlug: in.SpaceSlug,
							FileToken: it.ID,
							Filename:  fname,
							MimeType:  mimeType,
							ETag:      strings.TrimSpace(it.ETag),
							UploadURL: c.cfg.VFSUploadURL,
						},
						c.cfg.MaxMediaSizeBytes,
						secretVals...,
					); tErr == nil {
						attachments = append(attachments, *ref)
					} else {
						attachments = append(attachments, extsdk.ConnectorAttachmentRef{
							StreamURL: cleanStreamURL,
							Filename:  fname,
							MimeType:  mimeType,
							SizeBytes: sizeBytes,
						})
					}
				} else {
					attachments = append(attachments, extsdk.ConnectorAttachmentRef{
						StreamURL: cleanStreamURL,
						Filename:  fname,
						MimeType:  mimeType,
						SizeBytes: sizeBytes,
					})
				}
			}

			contentMD := ""
			if isInlineTextFile(it.Name, mimeType) && it.Size >= 0 && it.Size <= maxM365InlineTextBytes {
				if textContent, tErr := c.fetchInlineTextContent(fetchCtx, rawStreamURL, token, secretVals...); tErr == nil {
					contentMD = textContent
				}
			}

			relPath := buildDriveRelPath(it.ParentReference.Path, it.Name, it.ID)
			extURL := sanitizeExternalURL(it.WebURL, "", graphURL, c.cfg.AllowCustomBase)

			rev := strings.TrimSpace(it.ETag)
			if rev == "" {
				rev = strings.TrimSpace(it.CTag)
			}
			if rev == "" && it.File != nil {
				rev = strings.TrimSpace(it.File.Hashes.SHA256Hash)
			}

			updatedAt := c.cfg.Now()
			if parsed, pErr := time.Parse(time.RFC3339, it.LastModifiedDateTime); pErr == nil {
				updatedAt = parsed
			}

			meta := map[string]any{
				"drive_id": itemDriveID,
				"source":   "m365_graph",
			}
			if it.File != nil && it.File.Hashes.SHA256Hash != "" {
				meta["sha256"] = strings.ToLower(strings.TrimSpace(it.File.Hashes.SHA256Hash))
			}

			results[i] = extsdk.ExternalDocDelta{
				ExternalID:      it.ID,
				ExternalRev:     rev,
				Title:           it.Name,
				RelPath:         relPath,
				ExternalURL:     extURL,
				ContentMarkdown: contentMD,
				MimeType:        mimeType,
				Attachments:     attachments,
				ACLPrincipals:   aclPrincipals,
				Metadata:        meta,
				UpdatedAt:       updatedAt,
			}
		}(idx, item)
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

func isInlineTextFile(filename, mimeType string) bool {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	if ext == ".md" || ext == ".markdown" || ext == ".txt" {
		return true
	}
	mt := strings.ToLower(strings.TrimSpace(mimeType))
	return strings.HasPrefix(mt, "text/markdown") || strings.HasPrefix(mt, "text/plain")
}

func (c *Connector) fetchInlineTextContent(ctx context.Context, contentURL, bearerToken string, secrets ...string) (string, error) {
	allSecrets := append([]string{bearerToken}, secrets...)
	makeReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, contentURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+bearerToken)
		return req, nil
	}
	resp, err := doWithRateLimitRetry(ctx, c.httpClient, makeReq, allSecrets...)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("m365 content stream HTTP %d", resp.StatusCode)
	}
	raw, err := readBoundedBody(resp.Body, maxM365InlineTextBytes)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(raw) {
		return "", errors.New("content is not valid UTF-8")
	}
	return string(raw), nil
}

func (c *Connector) fetchItemACLPrincipals(ctx context.Context, graphURL, token, driveID, itemID, tenantID string, secrets ...string) ([]string, error) {
	u := fmt.Sprintf("%s/v1.0/drives/%s/items/%s/permissions", graphURL, url.PathEscape(driveID), url.PathEscape(itemID))
	var resp struct {
		Value []graphPermission `json:"value"`
	}
	if _, err := c.getJSON(ctx, u, token, &resp, secrets...); err != nil {
		return nil, err
	}

	seen := make(map[string]struct{})
	out := make([]string, 0, len(resp.Value))
	addPrincipal := func(p string) {
		if p == "" {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	collectIdentitySet := func(set *graphIdentitySet) {
		if set == nil {
			return
		}
		for _, usr := range []*graphIdentity{set.User, set.SiteUser} {
			if usr == nil {
				continue
			}
			if id := strings.TrimSpace(usr.ID); id != "" {
				addPrincipal(extsdk.PrincipalPrefixExtUser + "m365:" + id)
			}
			if em := strings.ToLower(strings.TrimSpace(usr.Email)); em != "" {
				addPrincipal(extsdk.PrincipalPrefixEmail + em)
			}
		}
		for _, grp := range []*graphIdentity{set.Group, set.SiteGroup} {
			if grp == nil {
				continue
			}
			if id := strings.TrimSpace(grp.ID); id != "" {
				addPrincipal(extsdk.PrincipalPrefixExtDept + "m365:" + id)
			}
		}
	}

	for _, perm := range resp.Value {
		collectIdentitySet(perm.GrantedToV2)
		collectIdentitySet(perm.GrantedTo)
		for i := range perm.GrantedToIdentitiesV2 {
			collectIdentitySet(&perm.GrantedToIdentitiesV2[i])
		}
		for i := range perm.GrantedToIdentities {
			collectIdentitySet(&perm.GrantedToIdentities[i])
		}
		if perm.Link != nil && strings.EqualFold(strings.TrimSpace(perm.Link.Scope), "organization") && tenantID != "" {
			addPrincipal(extsdk.PrincipalPrefixOrg + tenantID)
		}
	}
	return out, nil
}

func (c *Connector) resolveACL(in extsdk.ConnectorResolveACLInput) *extsdk.ConnectorResolveACLOutput {
	tenantID, _ := in.Config["tenant_id"].(string)
	tenantID = strings.TrimSpace(tenantID)

	mappings := make([]extsdk.ExternalACLSubjectMapping, 0, len(in.ExternalPrincipals))
	for _, raw := range in.ExternalPrincipals {
		p := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(p, extsdk.PrincipalPrefixExtUser+"m365:"):
			extID := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtUser+"m365:")
			if extID == "" {
				continue
			}
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "user",
				Provider:          "m365",
				TenantKey:         tenantID,
				ExternalID:        extID,
			})

		case strings.HasPrefix(p, extsdk.PrincipalPrefixExtDept+"m365:"):
			extID := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtDept+"m365:")
			if extID == "" {
				continue
			}
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "department",
				Provider:          "m365",
				TenantKey:         tenantID,
				ExternalID:        extID,
			})

		case strings.HasPrefix(p, extsdk.PrincipalPrefixEmail):
			em := strings.ToLower(strings.TrimPrefix(p, extsdk.PrincipalPrefixEmail))
			if em == "" {
				continue
			}
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "user",
				Provider:          "m365",
				TenantKey:         tenantID,
				ExternalID:        em,
				Email:             em,
			})

		case strings.HasPrefix(p, extsdk.PrincipalPrefixOrg):
			orgID := strings.TrimPrefix(p, extsdk.PrincipalPrefixOrg)
			if orgID == "" {
				continue
			}
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "department",
				Provider:          "m365",
				TenantKey:         tenantID,
				ExternalID:        orgID,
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
		MimeType:  "application/octet-stream",
	}, nil
}

func (c *Connector) getJSON(ctx context.Context, targetURL, bearerToken string, dst any, secrets ...string) (int, error) {
	allSecrets := append([]string{bearerToken}, secrets...)
	makeReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+bearerToken)
		req.Header.Set("Accept", "application/json")
		return req, nil
	}
	resp, err := doWithRateLimitRetry(ctx, c.httpClient, makeReq, allSecrets...)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, errors.New("microsoft graph HTTP 429 rate limited")
	}

	raw, err := readBoundedBody(resp.Body, maxM365RespBytes)
	if err != nil {
		return resp.StatusCode, errors.New(scrubSecrets(err.Error(), allSecrets...))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("microsoft graph HTTP %d: %s", resp.StatusCode, scrubSecrets(string(raw), allSecrets...))
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return resp.StatusCode, fmt.Errorf("decode microsoft graph response: %s", scrubSecrets(err.Error(), allSecrets...))
	}
	return resp.StatusCode, nil
}

func buildDriveRelPath(parentPath, name, fallbackID string) string {
	cleanName := sanitizePathSegment(name)
	if cleanName == "" {
		cleanName = sanitizePathSegment(fallbackID)
	}
	if cleanName == "" {
		cleanName = "file"
	}

	// Graph parentReference.path looks like "/drives/{drive-id}/root:/Engineering/Specs".
	sub := ""
	if idx := strings.Index(parentPath, "root:"); idx >= 0 {
		sub = strings.Trim(parentPath[idx+len("root:"):], "/")
	}
	if sub == "" {
		return cleanName
	}
	parts := strings.Split(sub, "/")
	safeParts := make([]string, 0, len(parts)+1)
	for _, p := range parts {
		if seg := sanitizePathSegment(p); seg != "" && seg != "." && seg != ".." {
			safeParts = append(safeParts, seg)
		}
	}
	safeParts = append(safeParts, cleanName)
	return path.Join(safeParts...)
}
