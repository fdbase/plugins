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
	"net/url"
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
	defaultFeishuSlug         = "ext-conn-feishu-docs"
	defaultFeishuBaseURL      = "https://open.feishu.cn"
	maxFeishuRespBytes        = 4 << 20
	maxFeishuTokenCacheSize   = 64
	maxFeishuConcurrentFetches = 6
)

type cachedFeishuToken struct {
	token   string
	expires time.Time
}

// Config configures the Feishu Docs & Wiki Tier C sidecar connector.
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
}

// Connector implements cap.kb.connector/v1 for Feishu/Lark Docs & Wiki over ext/wire v2.
type Connector struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client
	vfsClient  *netsecutil.VFSStreamClient

	tokenMu    sync.Mutex
	tokenCache map[string]cachedFeishuToken
}

// NewConnector builds a configured Feishu Docs & Wiki connector sidecar.
func NewConnector(cfg Config) (*Connector, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded feishu manifest: %w", err)
	}
	if err := extsdk.ValidateConnectorManifest(m); err != nil {
		return nil, fmt.Errorf("validate feishu connector manifest: %w", err)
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
			Message:   "feishu-docs connector ready",
			CheckedAt: time.Now().UTC(),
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

func (c *Connector) fetchTenantAccessToken(ctx context.Context, baseURL string, cfg map[string]any, secrets map[string]string, retryOn429 bool) (feishuTokenResult, error) {
	appID, _ := cfg["app_id"].(string)
	if strings.TrimSpace(appID) == "" {
		appID = secrets["app_id"]
	}
	appID = strings.TrimSpace(appID)
	appSecret := strings.TrimSpace(secrets["app_secret"])
	if appID == "" || appSecret == "" {
		return feishuTokenResult{ReauthRequired: true}, errors.New("feishu app_id and app_secret are required")
	}

	// Reuse cached tenant token for syncDelta (retryOn429 == true); probeHealth always verifies live credentials.
	cacheKey := ""
	if retryOn429 {
		cacheKey = feishuTokenCacheKey(baseURL, appID, appSecret)
		now := time.Now().UTC()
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
	if retryOn429 {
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

	now := time.Now().UTC()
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

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
		parsed.Code == 10003 || parsed.Code == 10014 || parsed.Code == 99991663 || parsed.Code == 99991664 {
		return feishuTokenResult{ReauthRequired: true}, fmt.Errorf("feishu authentication failed (code=%d): %s", parsed.Code, safeMsg)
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
		c.tokenCache[cacheKey] = cachedFeishuToken{
			token:   parsed.TenantAccessToken,
			expires: now.Add(ttl),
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
	now := time.Now().UTC()
	secretVals := collectSecretValues(in.Secrets)

	baseURL, err := c.resolveBaseURL(in.Config)
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{
			OK:        false,
			Status:    extsdk.ConnectorStatusError,
			Message:   scrubSecrets(err.Error(), secretVals...),
			CheckedAt: now,
		}
	}
	tokRes, err := c.fetchTenantAccessToken(ctx, baseURL, in.Config, in.Secrets, false)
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
		Message:            "feishu tenant token valid",
		CheckedAt:          now,
	}
}

type feishuWikiNode struct {
	NodeToken  string `json:"node_token"`
	ObjToken   string `json:"obj_token"`
	ObjType    string `json:"obj_type"`
	Title      string `json:"title"`
	RelPath    string `json:"rel_path"`
	URL        string `json:"url"`
	Rev        string `json:"rev"`
	Deleted    bool   `json:"deleted"`
	UpdatedAt  string `json:"updated_at"`
	MediaFiles []struct {
		FileToken string `json:"file_token"`
		Name      string `json:"name"`
		MimeType  string `json:"mime_type"`
		SizeBytes int64  `json:"size_bytes"`
		StreamURL string `json:"stream_url"`
	} `json:"media_files"`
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
	tokRes, err := c.fetchTenantAccessToken(ctx, baseURL, in.Config, in.Secrets, true)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	token := tokRes.Token
	secretVals = append(secretVals, token)

	limit := in.Limit
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	prevCursor := strings.TrimSpace(in.Cursor)
	q := url.Values{}
	q.Set("page_size", strconv.Itoa(limit))
	if prevCursor != "" {
		q.Set("page_token", prevCursor)
	}

	nodesURL := fmt.Sprintf("%s/open-apis/wiki/v2/spaces/%s/nodes?%s", baseURL, url.PathEscape(in.RootRef), q.Encode())
	var nodesResp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Items     []feishuWikiNode `json:"items"`
			PageToken string           `json:"page_token"`
			HasMore   bool             `json:"has_more"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, nodesURL, token, &nodesResp, secretVals...); err != nil {
		return nil, err
	}
	if nodesResp.Code != 0 {
		return nil, fmt.Errorf("feishu wiki nodes error code=%d: %s", nodesResp.Code, scrubSecrets(nodesResp.Msg, secretVals...))
	}

	nextCursor := strings.TrimSpace(nodesResp.Data.PageToken)
	hasMore := nodesResp.Data.HasMore
	if hasMore && (nextCursor == "" || nextCursor == prevCursor) {
		hasMore = false
		nextCursor = ""
	}

	out := &extsdk.ConnectorSyncDeltaOutput{
		Items:      make([]extsdk.ExternalDocDelta, 0, len(nodesResp.Data.Items)),
		NextCursor: nextCursor,
		HasMore:    hasMore,
	}

	type activeNode struct {
		node  feishuWikiNode
		docID string
	}
	activeNodes := make([]activeNode, 0, len(nodesResp.Data.Items))
	for _, node := range nodesResp.Data.Items {
		docID := strings.TrimSpace(node.ObjToken)
		if docID == "" {
			docID = strings.TrimSpace(node.NodeToken)
		}
		if docID == "" {
			continue
		}
		if node.Deleted {
			out.DeletedExternalIDs = append(out.DeletedExternalIDs, docID)
			continue
		}
		activeNodes = append(activeNodes, activeNode{node: node, docID: docID})
	}

	if len(activeNodes) == 0 {
		return out, nil
	}

	results := make([]extsdk.ExternalDocDelta, len(activeNodes))
	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer cancelFetch()

	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
		sem      = make(chan struct{}, min(maxFeishuConcurrentFetches, len(activeNodes)))
	)

	for idx, an := range activeNodes {
		if fetchCtx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-fetchCtx.Done():
			break
		}
		wg.Add(1)
		go func(i int, node feishuWikiNode, docID string) {
			defer wg.Done()
			defer func() { <-sem }()

			renderRes, fErr := c.fetchDocContent(fetchCtx, baseURL, token, docID, in.SpaceSlug, secretVals...)
			if fErr != nil {
				errOnce.Do(func() { firstErr = fErr; cancelFetch() })
				return
			}
			aclPrincipals, aErr := c.fetchDocACLPrincipals(fetchCtx, baseURL, token, docID, node.ObjType, secretVals...)
			if aErr != nil {
				errOnce.Do(func() { firstErr = aErr; cancelFetch() })
				return
			}

			var attachments []extsdk.ConnectorAttachmentRef
			seenAttURL := make(map[string]struct{})
			for _, mf := range node.MediaFiles {
				streamURL := strings.TrimSpace(mf.StreamURL)
				if streamURL == "" && mf.FileToken != "" {
					streamURL = fmt.Sprintf("%s/open-apis/drive/v1/medias/%s/download", baseURL, url.PathEscape(mf.FileToken))
				}
				cleanURL, ok := sanitizeAttachmentURL(streamURL, baseURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains)
				if !ok {
					continue
				}
				if _, dup := seenAttURL[cleanURL]; dup {
					continue
				}
				seenAttURL[cleanURL] = struct{}{}
				sizeBytes := mf.SizeBytes
				if sizeBytes < 0 {
					sizeBytes = 0
				}
				fname := sanitizeAttachmentFilename(mf.Name)
				if c.vfsClient != nil && c.vfsClient.PinnedOrigin() != "" {
					if ref, tErr := netsecutil.TransferAuthenticatedAttachment(
						fetchCtx,
						c.httpClient,
						c.vfsClient,
						cleanURL,
						"Bearer "+token,
						nil,
						netsecutil.AttachmentUploadMeta{
							SpaceSlug: in.SpaceSlug,
							FileToken: mf.FileToken,
							Filename:  fname,
							MimeType:  mf.MimeType,
							UploadURL: c.cfg.VFSUploadURL,
						},
						c.cfg.MaxMediaSizeBytes,
						secretVals...,
					); tErr == nil {
						attachments = append(attachments, *ref)
						continue
					}
				}
				attachments = append(attachments, extsdk.ConnectorAttachmentRef{
					StreamURL: cleanURL,
					Filename:  fname,
					MimeType:  mf.MimeType,
					SizeBytes: sizeBytes,
				})
			}
			for _, att := range renderRes.Attachments {
				if _, dup := seenAttURL[att.StreamURL]; dup {
					continue
				}
				seenAttURL[att.StreamURL] = struct{}{}
				if att.URI == "" && att.StreamURL != "" && c.vfsClient != nil && c.vfsClient.PinnedOrigin() != "" {
					if ref, tErr := netsecutil.TransferAuthenticatedAttachment(
						fetchCtx,
						c.httpClient,
						c.vfsClient,
						att.StreamURL,
						"Bearer "+token,
						nil,
						netsecutil.AttachmentUploadMeta{
							SpaceSlug: in.SpaceSlug,
							FileToken: docID,
							Filename:  att.Filename,
							MimeType:  att.MimeType,
							UploadURL: c.cfg.VFSUploadURL,
						},
						c.cfg.MaxMediaSizeBytes,
						secretVals...,
					); tErr == nil {
						attachments = append(attachments, *ref)
						continue
					}
				}
				attachments = append(attachments, att)
			}

			relPath := strings.TrimSpace(node.RelPath)
			if relPath == "" || strings.Contains(relPath, "..") || strings.ContainsRune(relPath, '\\') || strings.ContainsRune(relPath, 0) {
				relPath = sanitizeDocPath(node.Title, docID)
			}
			fallbackURL := ""
			if strings.TrimSpace(node.NodeToken) != "" {
				fallbackURL = baseURL + "/wiki/" + url.PathEscape(node.NodeToken)
			}
			extURL := sanitizeExternalURL(node.URL, fallbackURL, baseURL, c.cfg.AllowCustomBase)

			updatedAt := time.Now().UTC()
			if parsed, pErr := time.Parse(time.RFC3339, node.UpdatedAt); pErr == nil {
				updatedAt = parsed
			}

			meta := map[string]any{
				"node_token": node.NodeToken,
				"obj_type":   node.ObjType,
				"source":     "feishu_wiki",
			}
			if renderRes.Fallback != "" {
				meta["fallback"] = renderRes.Fallback
				meta["render_mode"] = renderRes.Fallback
			} else {
				meta["render_mode"] = "blocks"
				meta["block_count"] = renderRes.BlockCount
				if renderRes.Truncated {
					meta["truncated"] = true
				}
				if len(renderRes.Assets) > 0 {
					meta["assets"] = renderRes.Assets
				}
			}

			results[i] = extsdk.ExternalDocDelta{
				ExternalID:      docID,
				ExternalRev:     node.Rev,
				Title:           node.Title,
				RelPath:         relPath,
				ExternalURL:     extURL,
				ContentMarkdown: renderRes.Markdown,
				MimeType:        "text/markdown",
				Attachments:     attachments,
				ACLPrincipals:   aclPrincipals,
				Metadata:        meta,
				UpdatedAt:       updatedAt,
			}
		}(idx, an.node, an.docID)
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

var errFeishuBlocksUnsupported = errors.New("feishu docx blocks unsupported")

type feishuHTTPStatusError struct {
	StatusCode int
}

func (e *feishuHTTPStatusError) Error() string {
	return fmt.Sprintf("feishu openapi HTTP %d", e.StatusCode)
}

func isFeishuBlocksFallbackHTTP(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound,
		http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

func (c *Connector) fetchDocContent(ctx context.Context, baseURL, token, docID, spaceSlug string, secrets ...string) (feishuRenderResult, error) {
	blocks, truncated, err := c.fetchDocBlocks(ctx, baseURL, token, docID, secrets...)
	if err == nil && len(blocks) > 0 {
		res := renderFeishuBlocks(blocks, spaceSlug, baseURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains)
		res.Truncated = truncated
		return res, nil
	}
	if err != nil && !errors.Is(err, errFeishuBlocksUnsupported) {
		return feishuRenderResult{}, err
	}
	rawMD, rawErr := c.fetchDocMarkdown(ctx, baseURL, token, docID, secrets...)
	if rawErr != nil {
		return feishuRenderResult{}, rawErr
	}
	return feishuRenderResult{
		Markdown: rawMD,
		Fallback: "raw_content",
	}, nil
}

func (c *Connector) fetchDocBlocks(ctx context.Context, baseURL, token, docID string, secrets ...string) ([]feishuDocBlock, bool, error) {
	var all []feishuDocBlock
	pageToken := ""
	truncated := false

	for page := 0; page < maxFeishuBlockPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		q := url.Values{}
		q.Set("page_size", strconv.Itoa(feishuBlocksPageSize))
		if pageToken != "" {
			q.Set("page_token", pageToken)
		}
		u := fmt.Sprintf("%s/open-apis/docx/v1/documents/%s/blocks?%s", baseURL, url.PathEscape(docID), q.Encode())
		var resp struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				Items     []feishuDocBlock `json:"items"`
				PageToken string           `json:"page_token"`
				HasMore   bool             `json:"has_more"`
			} `json:"data"`
		}
		if err := c.getJSON(ctx, u, token, &resp, secrets...); err != nil {
			var statusErr *feishuHTTPStatusError
			if errors.As(err, &statusErr) && isFeishuBlocksFallbackHTTP(statusErr.StatusCode) {
				return nil, false, errFeishuBlocksUnsupported
			}
			return nil, false, err
		}
		if resp.Code != 0 {
			// Tenant permission missing for docx blocks or legacy doc format: allow graceful fallback to /raw_content.
			return nil, false, fmt.Errorf("%w (code=%d: %s)", errFeishuBlocksUnsupported, resp.Code, scrubSecrets(resp.Msg, secrets...))
		}
		for _, item := range resp.Data.Items {
			if len(all) >= maxFeishuBlocksPerDoc {
				truncated = true
				return all, truncated, nil
			}
			all = append(all, item)
		}
		nextTok := strings.TrimSpace(resp.Data.PageToken)
		if !resp.Data.HasMore || nextTok == "" || nextTok == pageToken {
			return all, truncated, nil
		}
		pageToken = nextTok
	}
	truncated = true
	return all, truncated, nil
}

func (c *Connector) fetchDocMarkdown(ctx context.Context, baseURL, token, docID string, secrets ...string) (string, error) {
	u := fmt.Sprintf("%s/open-apis/docx/v1/documents/%s/raw_content", baseURL, url.PathEscape(docID))
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, u, token, &resp, secrets...); err != nil {
		return "", err
	}
	if resp.Code != 0 {
		return "", fmt.Errorf("feishu doc content error code=%d: %s", resp.Code, scrubSecrets(resp.Msg, secrets...))
	}
	return resp.Data.Content, nil
}

func (c *Connector) fetchDocACLPrincipals(ctx context.Context, baseURL, token, docID, objType string, secrets ...string) ([]string, error) {
	if strings.TrimSpace(objType) == "" {
		objType = "docx"
	}
	u := fmt.Sprintf("%s/open-apis/drive/v1/permissions/%s/members?type=%s", baseURL, url.PathEscape(docID), url.QueryEscape(objType))
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Items []struct {
				MemberType string `json:"member_type"` // "openid" | "userid" | "opendepartmentid" | "email"
				MemberID   string `json:"member_id"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, u, token, &resp, secrets...); err != nil {
		return nil, err
	}
	if resp.Code != 0 {
		return nil, fmt.Errorf("feishu doc permissions error code=%d: %s", resp.Code, scrubSecrets(resp.Msg, secrets...))
	}
	out := make([]string, 0, len(resp.Data.Items))
	for _, m := range resp.Data.Items {
		id := strings.TrimSpace(m.MemberID)
		if id == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(m.MemberType)) {
		case "opendepartmentid", "open_department_id", "department":
			out = append(out, extsdk.PrincipalPrefixExtDept+"feishu:"+id)
		case "email":
			out = append(out, extsdk.PrincipalPrefixEmail+strings.ToLower(id))
		default:
			out = append(out, extsdk.PrincipalPrefixExtUser+"feishu:"+id)
		}
	}
	return out, nil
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
		MimeType:  "text/markdown",
	}, nil
}

func (c *Connector) getJSON(ctx context.Context, targetURL, bearerToken string, dst any, secrets ...string) error {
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
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return errors.New("feishu openapi HTTP 429 rate limited")
	}

	raw, err := readBoundedBody(resp.Body, maxFeishuRespBytes)
	if err != nil {
		return errors.New(scrubSecrets(err.Error(), allSecrets...))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &feishuHTTPStatusError{StatusCode: resp.StatusCode}
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("decode feishu openapi response: %s", scrubSecrets(err.Error(), allSecrets...))
	}
	return nil
}

func sanitizeDocPath(title, fallback string) string {
	clean := sanitizePathSegment(title)
	if clean == "" {
		clean = sanitizePathSegment(fallback)
	}
	if clean == "" {
		clean = "doc"
	}
	return clean + ".md"
}
