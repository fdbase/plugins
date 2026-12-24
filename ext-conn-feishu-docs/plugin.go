package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/realchendahuang/fdbase/server/pkg/extsdk"
	"github.com/realchendahuang/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultFeishuSlug    = "ext-conn-feishu-docs"
	defaultFeishuBaseURL = "https://open.feishu.cn"
	maxFeishuRespBytes   = 4 << 20
)

// Config configures the Feishu Docs & Wiki Tier C sidecar connector.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	BaseURL           string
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
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second, CheckRedirect: rejectCrossOriginRedirect}
	} else if hc.CheckRedirect == nil {
		cp := *hc
		cp.CheckRedirect = rejectCrossOriginRedirect
		hc = &cp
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

	c := &Connector{
		cfg:        cfg,
		manifest:   &mCopy,
		httpClient: hc,
	}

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

// Run starts the ext/wire v2 sidecar session.
func (c *Connector) Run(ctx context.Context) error { return c.client.Run(ctx) }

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
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
			}
		}
		out := c.probeHealth(ctx, in)
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	case extsdk.ToolConnectorSyncDelta:
		var in extsdk.ConnectorSyncDeltaInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
		}
		if err := in.Validate(); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
		}
		out, err := c.syncDelta(ctx, in)
		if err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	case extsdk.ToolConnectorResolveACL:
		var in extsdk.ConnectorResolveACLInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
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
	base = strings.TrimRight(base, "/")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", fmt.Errorf("invalid feishu api_base_url %q", base)
	}
	if !c.cfg.AllowCustomBase && !extsdk.MatchEgressHost(u.Hostname(), c.manifest.Permissions.EgressDomains) {
		return "", fmt.Errorf("feishu api_base_url host %q violates egressDomains %v", u.Hostname(), c.manifest.Permissions.EgressDomains)
	}
	return base, nil
}

func (c *Connector) fetchTenantAccessToken(ctx context.Context, baseURL string, cfg map[string]any, secrets map[string]string) (token string, reauth bool, err error) {
	appID, _ := cfg["app_id"].(string)
	if strings.TrimSpace(appID) == "" {
		appID = secrets["app_id"]
	}
	appSecret := strings.TrimSpace(secrets["app_secret"])
	if strings.TrimSpace(appID) == "" || appSecret == "" {
		return "", true, errors.New("feishu app_id and app_secret are required")
	}

	body, _ := json.Marshal(map[string]string{
		"app_id":     strings.TrimSpace(appID),
		"app_secret": appSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/open-apis/auth/v3/tenant_access_token/internal", bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxFeishuRespBytes))
	var parsed struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
	}
	_ = json.Unmarshal(raw, &parsed)
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
		parsed.Code == 10003 || parsed.Code == 10014 || parsed.Code == 99991663 || parsed.Code == 99991664 {
		return "", true, fmt.Errorf("feishu authentication failed (code=%d): %s", parsed.Code, parsed.Msg)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || parsed.Code != 0 || strings.TrimSpace(parsed.TenantAccessToken) == "" {
		return "", false, fmt.Errorf("feishu token endpoint returned status=%d code=%d msg=%s", resp.StatusCode, parsed.Code, parsed.Msg)
	}
	return parsed.TenantAccessToken, false, nil
}

func (c *Connector) probeHealth(ctx context.Context, in extsdk.ConnectorHealthProbeInput) extsdk.ConnectorHealthProbeOutput {
	now := time.Now().UTC()
	baseURL, err := c.resolveBaseURL(in.Config)
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{
			OK:        false,
			Status:    extsdk.ConnectorStatusError,
			Message:   err.Error(),
			CheckedAt: now,
		}
	}
	_, reauth, err := c.fetchTenantAccessToken(ctx, baseURL, in.Config, in.Secrets)
	if err != nil {
		st := extsdk.ConnectorStatusError
		if reauth {
			st = extsdk.ConnectorStatusReauthRequired
		}
		return extsdk.ConnectorHealthProbeOutput{
			OK:             false,
			Status:         st,
			ReauthRequired: reauth,
			Message:        err.Error(),
			CheckedAt:      now,
		}
	}
	return extsdk.ConnectorHealthProbeOutput{
		OK:                 true,
		Status:             extsdk.ConnectorStatusReady,
		RateLimitRemaining: 100,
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
	baseURL, err := c.resolveBaseURL(in.Config)
	if err != nil {
		return nil, err
	}
	token, _, err := c.fetchTenantAccessToken(ctx, baseURL, in.Config, in.Secrets)
	if err != nil {
		return nil, err
	}

	limit := in.Limit
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	q := url.Values{}
	q.Set("page_size", strconv.Itoa(limit))
	if strings.TrimSpace(in.Cursor) != "" {
		q.Set("page_token", strings.TrimSpace(in.Cursor))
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
	if err := c.getJSON(ctx, nodesURL, token, &nodesResp); err != nil {
		return nil, err
	}
	if nodesResp.Code != 0 {
		return nil, fmt.Errorf("feishu wiki nodes error code=%d: %s", nodesResp.Code, nodesResp.Msg)
	}

	out := &extsdk.ConnectorSyncDeltaOutput{
		Items:      make([]extsdk.ExternalDocDelta, 0, len(nodesResp.Data.Items)),
		NextCursor: nodesResp.Data.PageToken,
		HasMore:    nodesResp.Data.HasMore,
	}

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

		contentMD, err := c.fetchDocMarkdown(ctx, baseURL, token, docID)
		if err != nil {
			return nil, err
		}
		aclPrincipals, err := c.fetchDocACLPrincipals(ctx, baseURL, token, docID, node.ObjType)
		if err != nil {
			return nil, err
		}

		var attachments []extsdk.ConnectorAttachmentRef
		for _, mf := range node.MediaFiles {
			streamURL := strings.TrimSpace(mf.StreamURL)
			if streamURL == "" && mf.FileToken != "" {
				streamURL = fmt.Sprintf("%s/open-apis/drive/v1/medias/%s/download", baseURL, url.PathEscape(mf.FileToken))
			}
			if streamURL == "" {
				continue
			}
			attachments = append(attachments, extsdk.ConnectorAttachmentRef{
				StreamURL: streamURL,
				Filename:  mf.Name,
				MimeType:  mf.MimeType,
				SizeBytes: mf.SizeBytes,
			})
		}

		relPath := strings.TrimSpace(node.RelPath)
		if relPath == "" {
			relPath = sanitizeDocPath(node.Title, docID)
		}
		extURL := strings.TrimSpace(node.URL)
		if extURL == "" {
			extURL = baseURL + "/wiki/" + url.PathEscape(node.NodeToken)
		}
		updatedAt := time.Now().UTC()
		if parsed, err := time.Parse(time.RFC3339, node.UpdatedAt); err == nil {
			updatedAt = parsed
		}

		out.Items = append(out.Items, extsdk.ExternalDocDelta{
			ExternalID:      docID,
			ExternalRev:     node.Rev,
			Title:           node.Title,
			RelPath:         relPath,
			ExternalURL:     extURL,
			ContentMarkdown: contentMD,
			MimeType:        "text/markdown",
			Attachments:     attachments,
			ACLPrincipals:   aclPrincipals,
			Metadata: map[string]any{
				"node_token": node.NodeToken,
				"obj_type":   node.ObjType,
				"source":     "feishu_wiki",
			},
			UpdatedAt: updatedAt,
		})
	}
	return out, nil
}

func (c *Connector) fetchDocMarkdown(ctx context.Context, baseURL, token, docID string) (string, error) {
	u := fmt.Sprintf("%s/open-apis/docx/v1/documents/%s/raw_content", baseURL, url.PathEscape(docID))
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, u, token, &resp); err != nil {
		return "", err
	}
	return resp.Data.Content, nil
}

func (c *Connector) fetchDocACLPrincipals(ctx context.Context, baseURL, token, docID, objType string) ([]string, error) {
	if strings.TrimSpace(objType) == "" {
		objType = "docx"
	}
	u := fmt.Sprintf("%s/open-apis/drive/v1/permissions/%s/members?type=%s", baseURL, url.PathEscape(docID), url.QueryEscape(objType))
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Items []struct {
				MemberType string `json:"member_type"` // "openid" | "userid" | "opendepartmentid" | "email"
				MemberID   string `json:"member_id"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, u, token, &resp); err != nil {
		return nil, err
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
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "user",
				Provider:          "feishu",
				TenantKey:         tenantKey,
				ExternalID:        extID,
			})
		} else if strings.HasPrefix(p, extsdk.PrincipalPrefixExtDept+"feishu:") {
			extID := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtDept+"feishu:")
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "department",
				Provider:          "feishu",
				TenantKey:         tenantKey,
				ExternalID:        extID,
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

func (c *Connector) getJSON(ctx context.Context, targetURL, bearerToken string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+bearerToken)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFeishuRespBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("feishu openapi HTTP %d", resp.StatusCode)
	}
	return json.Unmarshal(raw, dst)
}

func sanitizeDocPath(title, fallback string) string {
	clean := strings.TrimSpace(title)
	clean = strings.ReplaceAll(clean, "/", "-")
	clean = strings.ReplaceAll(clean, "\\", "-")
	clean = strings.ReplaceAll(clean, "..", "-")
	if clean == "" {
		clean = fallback
	}
	return clean + ".md"
}

func rejectCrossOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return fmt.Errorf("stopped after %d redirects", len(via))
	}
	if len(via) > 0 && via[0].URL != nil && req.URL != nil {
		if !strings.EqualFold(via[0].URL.Scheme, req.URL.Scheme) || !strings.EqualFold(via[0].URL.Host, req.URL.Host) {
			return fmt.Errorf("refusing cross-origin redirect from %s to %s", via[0].URL.Host, req.URL.Host)
		}
	}
	return nil
}
