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
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultNotionSlug      = "ext-conn-notion"
	defaultNotionBaseURL   = "https://api.notion.com"
	defaultNotionVersion   = "2022-06-28"
	maxNotionRespBytes         = 4 << 20
	maxNotionBlockDepth        = 4
	maxNotionBlocksPerPage     = 1000
	maxNotionBlockPages        = 10
	maxNotionConcurrentPages   = 4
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

// Run starts the ext/wire v2 sidecar session and releases idle HTTP connections on exit.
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

func (c *Connector) resolveBaseURL() (string, error) {
	return validateBaseURL(c.cfg.BaseURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains, "notion base URL")
}

func notionVersion(cfg map[string]any) string {
	if v, ok := cfg["notion_version"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return defaultNotionVersion
}

func (c *Connector) probeHealth(ctx context.Context, in extsdk.ConnectorHealthProbeInput) extsdk.ConnectorHealthProbeOutput {
	now := time.Now().UTC()
	secretVals := collectSecretValues(in.Secrets)

	baseURL, err := c.resolveBaseURL()
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{OK: false, Status: extsdk.ConnectorStatusError, Message: scrubSecrets(err.Error(), secretVals...), CheckedAt: now}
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

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/users/me", nil)
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{OK: false, Status: extsdk.ConnectorStatusError, Message: scrubSecrets(err.Error(), secretVals...), CheckedAt: now}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Notion-Version", notionVersion(in.Config))
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{OK: false, Status: extsdk.ConnectorStatusError, Message: scrubSecrets(err.Error(), secretVals...), CheckedAt: now}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	remaining, resetAt := parseRateLimitHeaders(resp.Header, now, 90)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return extsdk.ConnectorHealthProbeOutput{
			OK:             false,
			Status:         extsdk.ConnectorStatusReauthRequired,
			ReauthRequired: true,
			Message:        fmt.Sprintf("notion token rejected (HTTP %d)", resp.StatusCode),
			CheckedAt:      now,
		}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return extsdk.ConnectorHealthProbeOutput{
			OK:                 false,
			Status:             extsdk.ConnectorStatusError,
			RateLimitRemaining: 0,
			RateLimitResetAt:   resetAt,
			Message:            "notion api rate limited (HTTP 429)",
			CheckedAt:          now,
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
		RateLimitRemaining: remaining,
		RateLimitResetAt:   resetAt,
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

type blockRenderState struct {
	visited     map[string]struct{}
	totalBlocks int
}

func (c *Connector) syncDelta(ctx context.Context, in extsdk.ConnectorSyncDeltaInput) (*extsdk.ConnectorSyncDeltaOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	secretVals := collectSecretValues(in.Secrets)

	baseURL, err := c.resolveBaseURL()
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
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
	prevCursor := strings.TrimSpace(in.Cursor)
	reqPayload := map[string]any{
		"page_size": pageSize,
		"sort": map[string]string{
			"direction": "descending",
			"timestamp": "last_edited_time",
		},
	}
	if prevCursor != "" {
		reqPayload["start_cursor"] = prevCursor
	}
	body, _ := json.Marshal(reqPayload)

	var searchResp struct {
		Results    []notionSearchItem `json:"results"`
		NextCursor string             `json:"next_cursor"`
		HasMore    bool               `json:"has_more"`
	}
	if err := c.doJSON(ctx, http.MethodPost, baseURL+"/v1/search", token, nVer, body, &searchResp, secretVals...); err != nil {
		return nil, err
	}

	nextCursor := strings.TrimSpace(searchResp.NextCursor)
	hasMore := searchResp.HasMore
	if hasMore && (nextCursor == "" || nextCursor == prevCursor) {
		hasMore = false
		nextCursor = ""
	}

	out := &extsdk.ConnectorSyncDeltaOutput{
		Items:      make([]extsdk.ExternalDocDelta, 0, len(searchResp.Results)),
		NextCursor: nextCursor,
		HasMore:    hasMore,
	}

	type activeItem struct {
		item notionSearchItem
		id   string
	}
	active := make([]activeItem, 0, len(searchResp.Results))
	for _, item := range searchResp.Results {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if item.Archived || item.InTrash {
			out.DeletedExternalIDs = append(out.DeletedExternalIDs, id)
			continue
		}
		active = append(active, activeItem{item: item, id: id})
	}
	if len(active) == 0 {
		return out, nil
	}

	results := make([]extsdk.ExternalDocDelta, len(active))
	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer cancelFetch()

	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
		sem      = make(chan struct{}, min(maxNotionConcurrentPages, len(active)))
	)

	for idx, ai := range active {
		if fetchCtx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-fetchCtx.Done():
			break
		}
		wg.Add(1)
		go func(i int, item notionSearchItem, id string) {
			defer wg.Done()
			defer func() { <-sem }()

			title := extractNotionTitle(item)
			var mdBuf strings.Builder
			var attachments []extsdk.ConnectorAttachmentRef
			state := &blockRenderState{visited: map[string]struct{}{id: {}}}
			if rErr := c.renderBlockTree(fetchCtx, baseURL, token, nVer, id, 0, state, &mdBuf, &attachments, secretVals...); rErr != nil {
				errOnce.Do(func() { firstErr = rErr; cancelFetch() })
				return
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
			if parsed, pErr := time.Parse(time.RFC3339, item.LastEditedTime); pErr == nil {
				updatedAt = parsed
			}

			extURL := sanitizeExternalURL(item.URL, "", baseURL, c.cfg.AllowCustomBase)

			results[i] = extsdk.ExternalDocDelta{
				ExternalID:      id,
				ExternalRev:     item.LastEditedTime,
				Title:           title,
				RelPath:         sanitizeNotionPath(title, id),
				ExternalURL:     extURL,
				ContentMarkdown: strings.TrimSpace(mdBuf.String()),
				MimeType:        "text/markdown",
				Attachments:     attachments,
				ACLPrincipals:   aclPrincipals,
				Metadata: map[string]any{
					"notion_object": item.Object,
					"root_ref":      in.RootRef,
				},
				UpdatedAt: updatedAt,
			}
		}(idx, ai.item, ai.id)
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

func (c *Connector) renderBlockTree(
	ctx context.Context,
	baseURL, token, nVer, blockID string,
	depth int,
	state *blockRenderState,
	md *strings.Builder,
	attachments *[]extsdk.ConnectorAttachmentRef,
	secrets ...string,
) error {
	if depth >= maxNotionBlockDepth || state.totalBlocks >= maxNotionBlocksPerPage || md.Len() >= maxNotionRespBytes {
		return nil
	}
	cursor := ""
	for page := 0; page < maxNotionBlockPages; page++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		u := fmt.Sprintf("%s/v1/blocks/%s/children?page_size=100", baseURL, url.PathEscape(blockID))
		if cursor != "" {
			u += "&start_cursor=" + url.QueryEscape(cursor)
		}
		var resp struct {
			Results    []notionBlock `json:"results"`
			NextCursor string        `json:"next_cursor"`
			HasMore    bool          `json:"has_more"`
		}
		if err := c.doJSON(ctx, http.MethodGet, u, token, nVer, nil, &resp, secrets...); err != nil {
			return err
		}
		indent := strings.Repeat("  ", depth)
		for _, blk := range resp.Results {
			if err := ctx.Err(); err != nil {
				return err
			}
			if state.totalBlocks >= maxNotionBlocksPerPage || md.Len() >= maxNotionRespBytes {
				return nil
			}
			state.totalBlocks++

			switch blk.Type {
			case "heading_1":
				if blk.Heading1 != nil {
					md.WriteString("# ")
					writeRichText(md, blk.Heading1.RichText)
					md.WriteString("\n\n")
				}
			case "heading_2":
				if blk.Heading2 != nil {
					md.WriteString("## ")
					writeRichText(md, blk.Heading2.RichText)
					md.WriteString("\n\n")
				}
			case "heading_3":
				if blk.Heading3 != nil {
					md.WriteString("### ")
					writeRichText(md, blk.Heading3.RichText)
					md.WriteString("\n\n")
				}
			case "paragraph":
				if blk.Paragraph != nil && hasRichText(blk.Paragraph.RichText) {
					md.WriteString(indent)
					writeRichText(md, blk.Paragraph.RichText)
					md.WriteString("\n\n")
				}
			case "bulleted_list_item":
				if blk.BulletedListItem != nil {
					md.WriteString(indent)
					md.WriteString("- ")
					writeRichText(md, blk.BulletedListItem.RichText)
					md.WriteByte('\n')
				}
			case "code":
				if blk.Code != nil {
					md.WriteString("```")
					md.WriteString(blk.Code.Language)
					md.WriteByte('\n')
					writeRichText(md, blk.Code.RichText)
					md.WriteString("\n```\n\n")
				}
			case "file":
				if blk.File != nil {
					var fURL string
					if blk.File.File != nil {
						fURL = blk.File.File.URL
					} else if blk.File.External != nil {
						fURL = blk.File.External.URL
					}
					if cleanURL, ok := sanitizeAttachmentURL(fURL, baseURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains); ok {
						*attachments = append(*attachments, extsdk.ConnectorAttachmentRef{
							StreamURL: cleanURL,
							Filename:  sanitizeAttachmentFilename(blk.File.Name),
						})
					}
				}
			}
			if blk.HasChildren && blk.ID != "" {
				if _, seen := state.visited[blk.ID]; !seen {
					state.visited[blk.ID] = struct{}{}
					if err := c.renderBlockTree(ctx, baseURL, token, nVer, blk.ID, depth+1, state, md, attachments, secrets...); err != nil {
						return err
					}
				}
			}
		}
		nextCur := strings.TrimSpace(resp.NextCursor)
		if !resp.HasMore || nextCur == "" || nextCur == cursor {
			break
		}
		cursor = nextCur
	}
	return nil
}

func (c *Connector) resolveACL(in extsdk.ConnectorResolveACLInput) *extsdk.ConnectorResolveACLOutput {
	mappings := make([]extsdk.ExternalACLSubjectMapping, 0, len(in.ExternalPrincipals))
	for _, raw := range in.ExternalPrincipals {
		p := strings.TrimSpace(raw)
		if strings.HasPrefix(p, extsdk.PrincipalPrefixExtUser+"notion:") {
			extID := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtUser+"notion:")
			if extID == "" {
				continue
			}
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "user",
				Provider:          "plugin:" + c.cfg.Slug,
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

func (c *Connector) doJSON(ctx context.Context, method, targetURL, token, nVer string, body []byte, dst any, secrets ...string) error {
	allSecrets := append([]string{token}, secrets...)
	makeReq := func() (*http.Request, error) {
		var r io.Reader
		if len(body) > 0 {
			r = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, targetURL, r)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Notion-Version", nVer)
		if len(body) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}
		return req, nil
	}
	resp, err := doWithRateLimitRetry(ctx, c.httpClient, makeReq, allSecrets...)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return errors.New("notion api HTTP 429 rate limited")
	}

	raw, err := readBoundedBody(resp.Body, maxNotionRespBytes)
	if err != nil {
		return errors.New(scrubSecrets(err.Error(), allSecrets...))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("notion api HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("decode notion api response: %s", scrubSecrets(err.Error(), allSecrets...))
	}
	return nil
}

func hasRichText(items []notionRichText) bool {
	for _, it := range items {
		if it.PlainText != "" {
			return true
		}
	}
	return false
}

func writeRichText(b *strings.Builder, items []notionRichText) {
	for _, it := range items {
		b.WriteString(it.PlainText)
	}
}

func joinRichText(items []notionRichText) string {
	if len(items) == 0 {
		return ""
	}
	if len(items) == 1 {
		return items[0].PlainText
	}
	var b strings.Builder
	writeRichText(&b, items)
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
	clean := sanitizePathSegment(title)
	if clean == "" {
		clean = sanitizePathSegment(fallback)
	}
	if clean == "" {
		clean = "page"
	}
	return clean + ".md"
}
