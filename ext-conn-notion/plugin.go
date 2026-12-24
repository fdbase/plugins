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
	"strings"
	"time"

	"github.com/realchendahuang/fdbase/server/pkg/extsdk"
	"github.com/realchendahuang/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultNotionSlug    = "ext-conn-notion"
	defaultNotionBaseURL = "https://api.notion.com"
	defaultNotionVersion = "2022-06-28"
	maxNotionRespBytes   = 4 << 20
	maxNotionBlockDepth  = 4
)

// Config configures the Notion Pages & Databases Tier C sidecar connector.
type Config struct {
	Slug              string
	Version           string
	Transport         string
	Endpoint          string
	SocketPath        string
	Token             string
	BaseURL           string
	HeartbeatInterval time.Duration
	HTTPClient        *http.Client
	AllowCustomBase   bool
}

// Connector implements cap.kb.connector/v1 for Notion Pages & Databases over ext/wire v2.
type Connector struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client
}

// NewConnector builds a configured Notion connector sidecar.
func NewConnector(cfg Config) (*Connector, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded notion manifest: %w", err)
	}
	if err := extsdk.ValidateConnectorManifest(m); err != nil {
		return nil, fmt.Errorf("validate notion connector manifest: %w", err)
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
		cfg.BaseURL = defaultNotionBaseURL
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
			Message:   "notion connector ready",
			CheckedAt: time.Now().UTC(),
		}
	}).HandleTools(extsdk.ConnectorToolSpecs(cfg.Slug), c.executeTool).
		HandleSearch("ext:"+cfg.Slug, c.handleSearch).
		HandleResource([]string{"ext:" + cfg.Slug}, c.handleResolve)

	return c, nil
}

func (c *Connector) Run(ctx context.Context) error  { return c.client.Run(ctx) }
func (c *Connector) Ready() <-chan struct{}         { return c.client.Ready() }
func (c *Connector) ManifestV2() *extsdk.ManifestV2 { return c.manifest }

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

func (c *Connector) resolveBaseURL() (string, error) {
	base := strings.TrimRight(strings.TrimSpace(c.cfg.BaseURL), "/")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", fmt.Errorf("invalid notion base URL %q", base)
	}
	if !c.cfg.AllowCustomBase && !extsdk.MatchEgressHost(u.Hostname(), c.manifest.Permissions.EgressDomains) {
		return "", fmt.Errorf("notion base URL host %q violates egressDomains", u.Hostname())
	}
	return base, nil
}

func notionVersion(cfg map[string]any) string {
	if v, ok := cfg["notion_version"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return defaultNotionVersion
}

func (c *Connector) probeHealth(ctx context.Context, in extsdk.ConnectorHealthProbeInput) extsdk.ConnectorHealthProbeOutput {
	now := time.Now().UTC()
	baseURL, err := c.resolveBaseURL()
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{OK: false, Status: extsdk.ConnectorStatusError, Message: err.Error(), CheckedAt: now}
	}
	token := strings.TrimSpace(in.Secrets["integration_token"])
	if token == "" {
		return extsdk.ConnectorHealthProbeOutput{
			OK:             false,
			Status:         extsdk.ConnectorStatusReauthRequired,
			ReauthRequired: true,
			Message:        "notion integration_token is missing",
			CheckedAt:      now,
		}
	}

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/users/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Notion-Version", notionVersion(in.Config))
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{OK: false, Status: extsdk.ConnectorStatusError, Message: err.Error(), CheckedAt: now}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return extsdk.ConnectorHealthProbeOutput{
			OK:             false,
			Status:         extsdk.ConnectorStatusReauthRequired,
			ReauthRequired: true,
			Message:        fmt.Sprintf("notion token rejected (HTTP %d)", resp.StatusCode),
			CheckedAt:      now,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return extsdk.ConnectorHealthProbeOutput{
			OK:        false,
			Status:    extsdk.ConnectorStatusError,
			Message:   fmt.Sprintf("notion health probe HTTP %d", resp.StatusCode),
			CheckedAt: now,
		}
	}
	return extsdk.ConnectorHealthProbeOutput{
		OK:                 true,
		Status:             extsdk.ConnectorStatusReady,
		RateLimitRemaining: 90,
		Message:            "notion integration token valid",
		CheckedAt:          now,
	}
}

type notionRichText struct {
	PlainText string `json:"plain_text"`
}

type notionBlock struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	HasChildren bool   `json:"has_children"`
	Paragraph   *struct {
		RichText []notionRichText `json:"rich_text"`
	} `json:"paragraph,omitempty"`
	Heading1 *struct {
		RichText []notionRichText `json:"rich_text"`
	} `json:"heading_1,omitempty"`
	Heading2 *struct {
		RichText []notionRichText `json:"rich_text"`
	} `json:"heading_2,omitempty"`
	Heading3 *struct {
		RichText []notionRichText `json:"rich_text"`
	} `json:"heading_3,omitempty"`
	BulletedListItem *struct {
		RichText []notionRichText `json:"rich_text"`
	} `json:"bulleted_list_item,omitempty"`
	Code *struct {
		Language string           `json:"language"`
		RichText []notionRichText `json:"rich_text"`
	} `json:"code,omitempty"`
	File *struct {
		Name string `json:"name"`
		File *struct {
			URL string `json:"url"`
		} `json:"file,omitempty"`
		External *struct {
			URL string `json:"url"`
		} `json:"external,omitempty"`
	} `json:"file,omitempty"`
}

type notionSearchItem struct {
	ID             string `json:"id"`
	Object         string `json:"object"` // "page" | "database"
	URL            string `json:"url"`
	Archived       bool   `json:"archived"`
	InTrash        bool   `json:"in_trash"`
	LastEditedTime string `json:"last_edited_time"`
	LastEditedBy   *struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	} `json:"last_edited_by,omitempty"`
	SharedEmails []string `json:"shared_emails,omitempty"`
	Properties   map[string]struct {
		Type  string           `json:"type"`
		Title []notionRichText `json:"title,omitempty"`
	} `json:"properties,omitempty"`
	Title []notionRichText `json:"title,omitempty"`
}

func (c *Connector) syncDelta(ctx context.Context, in extsdk.ConnectorSyncDeltaInput) (*extsdk.ConnectorSyncDeltaOutput, error) {
	baseURL, err := c.resolveBaseURL()
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(in.Secrets["integration_token"])
	if token == "" {
		return nil, errors.New("notion integration_token is required")
	}
	nVer := notionVersion(in.Config)

	pageSize := in.Limit
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 50
	}
	reqPayload := map[string]any{
		"page_size": pageSize,
		"sort": map[string]string{
			"direction": "descending",
			"timestamp": "last_edited_time",
		},
	}
	if strings.TrimSpace(in.Cursor) != "" {
		reqPayload["start_cursor"] = strings.TrimSpace(in.Cursor)
	}
	body, _ := json.Marshal(reqPayload)

	var searchResp struct {
		Results    []notionSearchItem `json:"results"`
		NextCursor string             `json:"next_cursor"`
		HasMore    bool               `json:"has_more"`
	}
	if err := c.doJSON(ctx, http.MethodPost, baseURL+"/v1/search", token, nVer, body, &searchResp); err != nil {
		return nil, err
	}

	out := &extsdk.ConnectorSyncDeltaOutput{
		Items:      make([]extsdk.ExternalDocDelta, 0, len(searchResp.Results)),
		NextCursor: searchResp.NextCursor,
		HasMore:    searchResp.HasMore,
	}

	for _, item := range searchResp.Results {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if item.Archived || item.InTrash {
			out.DeletedExternalIDs = append(out.DeletedExternalIDs, id)
			continue
		}

		title := extractNotionTitle(item)
		var mdBuf strings.Builder
		var attachments []extsdk.ConnectorAttachmentRef
		if err := c.renderBlockTree(ctx, baseURL, token, nVer, id, 0, &mdBuf, &attachments); err != nil {
			return nil, err
		}

		var aclPrincipals []string
		for _, em := range item.SharedEmails {
			if e := strings.ToLower(strings.TrimSpace(em)); e != "" {
				aclPrincipals = append(aclPrincipals, extsdk.PrincipalPrefixEmail+e)
			}
		}
		if item.LastEditedBy != nil {
			if em := strings.ToLower(strings.TrimSpace(item.LastEditedBy.Email)); em != "" {
				aclPrincipals = append(aclPrincipals, extsdk.PrincipalPrefixEmail+em)
			} else if strings.TrimSpace(item.LastEditedBy.ID) != "" {
				aclPrincipals = append(aclPrincipals, extsdk.PrincipalPrefixExtUser+"notion:"+strings.TrimSpace(item.LastEditedBy.ID))
			}
		}

		updatedAt := time.Now().UTC()
		if parsed, err := time.Parse(time.RFC3339, item.LastEditedTime); err == nil {
			updatedAt = parsed
		}

		out.Items = append(out.Items, extsdk.ExternalDocDelta{
			ExternalID:      id,
			ExternalRev:     item.LastEditedTime,
			Title:           title,
			RelPath:         sanitizeNotionPath(title, id),
			ExternalURL:     item.URL,
			ContentMarkdown: strings.TrimSpace(mdBuf.String()),
			MimeType:        "text/markdown",
			Attachments:     attachments,
			ACLPrincipals:   aclPrincipals,
			Metadata: map[string]any{
				"notion_object": item.Object,
				"root_ref":      in.RootRef,
			},
			UpdatedAt: updatedAt,
		})
	}
	return out, nil
}

func (c *Connector) renderBlockTree(
	ctx context.Context,
	baseURL, token, nVer, blockID string,
	depth int,
	md *strings.Builder,
	attachments *[]extsdk.ConnectorAttachmentRef,
) error {
	if depth >= maxNotionBlockDepth {
		return nil
	}
	cursor := ""
	for page := 0; page < 10; page++ {
		u := fmt.Sprintf("%s/v1/blocks/%s/children?page_size=100", baseURL, url.PathEscape(blockID))
		if cursor != "" {
			u += "&start_cursor=" + url.QueryEscape(cursor)
		}
		var resp struct {
			Results    []notionBlock `json:"results"`
			NextCursor string        `json:"next_cursor"`
			HasMore    bool          `json:"has_more"`
		}
		if err := c.doJSON(ctx, http.MethodGet, u, token, nVer, nil, &resp); err != nil {
			return err
		}
		indent := strings.Repeat("  ", depth)
		for _, blk := range resp.Results {
			switch blk.Type {
			case "heading_1":
				if blk.Heading1 != nil {
					md.WriteString("# " + joinRichText(blk.Heading1.RichText) + "\n\n")
				}
			case "heading_2":
				if blk.Heading2 != nil {
					md.WriteString("## " + joinRichText(blk.Heading2.RichText) + "\n\n")
				}
			case "heading_3":
				if blk.Heading3 != nil {
					md.WriteString("### " + joinRichText(blk.Heading3.RichText) + "\n\n")
				}
			case "paragraph":
				if blk.Paragraph != nil {
					if txt := joinRichText(blk.Paragraph.RichText); txt != "" {
						md.WriteString(indent + txt + "\n\n")
					}
				}
			case "bulleted_list_item":
				if blk.BulletedListItem != nil {
					md.WriteString(indent + "- " + joinRichText(blk.BulletedListItem.RichText) + "\n")
				}
			case "code":
				if blk.Code != nil {
					md.WriteString("```" + blk.Code.Language + "\n" + joinRichText(blk.Code.RichText) + "\n```\n\n")
				}
			case "file":
				if blk.File != nil {
					var fURL string
					if blk.File.File != nil {
						fURL = blk.File.File.URL
					} else if blk.File.External != nil {
						fURL = blk.File.External.URL
					}
					if strings.TrimSpace(fURL) != "" {
						*attachments = append(*attachments, extsdk.ConnectorAttachmentRef{
							StreamURL: fURL,
							Filename:  blk.File.Name,
						})
					}
				}
			}
			if blk.HasChildren && blk.ID != "" {
				if err := c.renderBlockTree(ctx, baseURL, token, nVer, blk.ID, depth+1, md, attachments); err != nil {
					return err
				}
			}
		}
		if !resp.HasMore || resp.NextCursor == "" {
			break
		}
		cursor = resp.NextCursor
	}
	return nil
}

func (c *Connector) resolveACL(in extsdk.ConnectorResolveACLInput) *extsdk.ConnectorResolveACLOutput {
	mappings := make([]extsdk.ExternalACLSubjectMapping, 0, len(in.ExternalPrincipals))
	for _, raw := range in.ExternalPrincipals {
		p := strings.TrimSpace(raw)
		if strings.HasPrefix(p, extsdk.PrincipalPrefixExtUser+"notion:") {
			extID := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtUser+"notion:")
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "user",
				Provider:          "plugin:" + c.cfg.Slug,
				ExternalID:        extID,
			})
		} else if strings.HasPrefix(p, extsdk.PrincipalPrefixEmail) {
			em := strings.ToLower(strings.TrimPrefix(p, extsdk.PrincipalPrefixEmail))
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "user",
				Provider:          "plugin:" + c.cfg.Slug,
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

func (c *Connector) doJSON(ctx context.Context, method, targetURL, token, nVer string, body []byte, dst any) error {
	var r io.Reader
	if len(body) > 0 {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, r)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Notion-Version", nVer)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxNotionRespBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("notion api HTTP %d", resp.StatusCode)
	}
	return json.Unmarshal(raw, dst)
}

func joinRichText(items []notionRichText) string {
	var b strings.Builder
	for _, it := range items {
		b.WriteString(it.PlainText)
	}
	return b.String()
}

func extractNotionTitle(item notionSearchItem) string {
	if len(item.Title) > 0 {
		if t := strings.TrimSpace(joinRichText(item.Title)); t != "" {
			return t
		}
	}
	for _, prop := range item.Properties {
		if prop.Type == "title" && len(prop.Title) > 0 {
			if t := strings.TrimSpace(joinRichText(prop.Title)); t != "" {
				return t
			}
		}
	}
	return item.ID
}

func sanitizeNotionPath(title, fallback string) string {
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
