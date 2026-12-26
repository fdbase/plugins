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
	"github.com/fdbase/plugins/internal/netsecutil"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultNotionSlug      = "ext-conn-notion"
	defaultNotionBaseURL   = "https://api.notion.com"
	defaultNotionVersion   = "2022-06-28"
	maxNotionRespBytes       = 4 << 20
	maxNotionBlockDepth      = 8
	maxNotionBlocksPerPage   = 1000
	maxNotionBlockPages      = 10
	maxNotionConcurrentPages = 4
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
	FDBaseInternalURL string
	VFSUploadURL      string
	VFSHTTPClient     *http.Client
	MaxMediaSizeBytes int64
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
	vfsClient  *netsecutil.VFSStreamClient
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

	tools := append(extsdk.ConnectorToolSpecs(cfg.Slug), notionImportZipToolSpec(cfg.Slug))
	c.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   "notion connector ready",
			CheckedAt: time.Now().UTC(),
		}
	}).HandleTools(tools, c.executeTool).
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

	case ToolNotionImportZip:
		var in NotionImportZipInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		out, err := importNotionZipFromInput(in)
		if err != nil {
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error()), IsError: true}, nil
		}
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
	Type        string `json:"type,omitempty"`
	PlainText   string `json:"plain_text"`
	Href        string `json:"href,omitempty"`
	Annotations *struct {
		Bold          bool   `json:"bold,omitempty"`
		Italic        bool   `json:"italic,omitempty"`
		Strikethrough bool   `json:"strikethrough,omitempty"`
		Underline     bool   `json:"underline,omitempty"`
		Code          bool   `json:"code,omitempty"`
		Color         string `json:"color,omitempty"`
	} `json:"annotations,omitempty"`
	Equation *struct {
		Expression string `json:"expression"`
	} `json:"equation,omitempty"`
	Text *struct {
		Content string `json:"content"`
		Link    *struct {
			URL string `json:"url"`
		} `json:"link,omitempty"`
	} `json:"text,omitempty"`
}

type notionIcon struct {
	Type  string `json:"type,omitempty"`
	Emoji string `json:"emoji,omitempty"`
}

type notionFilePayload struct {
	Name    string           `json:"name,omitempty"`
	Caption []notionRichText `json:"caption,omitempty"`
	File    *struct {
		URL string `json:"url"`
	} `json:"file,omitempty"`
	External *struct {
		URL string `json:"url"`
	} `json:"external,omitempty"`
}

type notionHeadingPayload struct {
	RichText     []notionRichText `json:"rich_text"`
	IsToggleable bool             `json:"is_toggleable,omitempty"`
}

type notionBlock struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	HasChildren bool   `json:"has_children"`
	Paragraph   *struct {
		RichText []notionRichText `json:"rich_text"`
	} `json:"paragraph,omitempty"`
	Heading1         *notionHeadingPayload `json:"heading_1,omitempty"`
	Heading2         *notionHeadingPayload `json:"heading_2,omitempty"`
	Heading3         *notionHeadingPayload `json:"heading_3,omitempty"`
	BulletedListItem *struct {
		RichText []notionRichText `json:"rich_text"`
	} `json:"bulleted_list_item,omitempty"`
	NumberedListItem *struct {
		RichText []notionRichText `json:"rich_text"`
	} `json:"numbered_list_item,omitempty"`
	ToDo *struct {
		RichText []notionRichText `json:"rich_text"`
		Checked  bool             `json:"checked"`
	} `json:"to_do,omitempty"`
	Toggle *struct {
		RichText []notionRichText `json:"rich_text"`
	} `json:"toggle,omitempty"`
	Callout *struct {
		RichText []notionRichText `json:"rich_text"`
		Icon     *notionIcon      `json:"icon,omitempty"`
		Color    string           `json:"color,omitempty"`
	} `json:"callout,omitempty"`
	Quote *struct {
		RichText []notionRichText `json:"rich_text"`
	} `json:"quote,omitempty"`
	Code *struct {
		Language string           `json:"language"`
		RichText []notionRichText `json:"rich_text"`
		Caption  []notionRichText `json:"caption,omitempty"`
	} `json:"code,omitempty"`
	Equation *struct {
		Expression string `json:"expression"`
	} `json:"equation,omitempty"`
	Divider *struct{} `json:"divider,omitempty"`
	Table   *struct {
		TableWidth      int  `json:"table_width"`
		HasColumnHeader bool `json:"has_column_header"`
		HasRowHeader    bool `json:"has_row_header"`
	} `json:"table,omitempty"`
	TableRow *struct {
		Cells [][]notionRichText `json:"cells"`
	} `json:"table_row,omitempty"`
	ColumnList    *struct{} `json:"column_list,omitempty"`
	Column        *struct{} `json:"column,omitempty"`
	ChildDatabase *struct {
		Title string `json:"title"`
	} `json:"child_database,omitempty"`
	ChildPage *struct {
		Title string `json:"title"`
	} `json:"child_page,omitempty"`
	Bookmark *struct {
		URL     string           `json:"url"`
		Caption []notionRichText `json:"caption,omitempty"`
	} `json:"bookmark,omitempty"`
	Embed *struct {
		URL     string           `json:"url"`
		Caption []notionRichText `json:"caption,omitempty"`
	} `json:"embed,omitempty"`
	LinkPreview *struct {
		URL string `json:"url"`
	} `json:"link_preview,omitempty"`
	SyncedBlock *struct {
		SyncedFrom *struct {
			BlockID string `json:"block_id"`
		} `json:"synced_from,omitempty"`
	} `json:"synced_block,omitempty"`
	Image *notionFilePayload `json:"image,omitempty"`
	File  *notionFilePayload `json:"file,omitempty"`
	PDF   *notionFilePayload `json:"pdf,omitempty"`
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
	spaceSlug   string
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
			state := &blockRenderState{
				visited:   map[string]struct{}{id: {}},
				spaceSlug: sanitizeNotionSpaceSlug(in.SpaceSlug),
			}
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

func (c *Connector) fetchBlockChildren(
	ctx context.Context,
	baseURL, token, nVer, blockID string,
	state *blockRenderState,
	secrets ...string,
) ([]notionBlock, error) {
	var all []notionBlock
	cursor := ""
	for page := 0; page < maxNotionBlockPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if state.totalBlocks >= maxNotionBlocksPerPage {
			return all, nil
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
			return nil, err
		}
		all = append(all, resp.Results...)
		nextCur := strings.TrimSpace(resp.NextCursor)
		if !resp.HasMore || nextCur == "" || nextCur == cursor {
			break
		}
		cursor = nextCur
	}
	return all, nil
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
	blocks, err := c.fetchBlockChildren(ctx, baseURL, token, nVer, blockID, state, secrets...)
	if err != nil {
		return err
	}
	indent := strings.Repeat("  ", depth)
	numberedIdx := 0

	for _, blk := range blocks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if state.totalBlocks >= maxNotionBlocksPerPage || md.Len() >= maxNotionRespBytes {
			return nil
		}
		state.totalBlocks++

		if blk.Type == "numbered_list_item" {
			numberedIdx++
		} else {
			numberedIdx = 0
		}

		handledChildren := false

		switch blk.Type {
		case "heading_1", "heading_2", "heading_3":
			var hp *notionHeadingPayload
			level := 1
			switch blk.Type {
			case "heading_1":
				hp, level = blk.Heading1, 1
			case "heading_2":
				hp, level = blk.Heading2, 2
			case "heading_3":
				hp, level = blk.Heading3, 3
			}
			if hp != nil {
				if hp.IsToggleable && blk.HasChildren && blk.ID != "" {
					handledChildren = true
					summary := escapeNotionDirectiveAttr(joinPlainRichText(hp.RichText))
					if summary == "" {
						summary = "Details"
					}
					var childBuf strings.Builder
					if err := c.renderChildBlockInto(ctx, baseURL, token, nVer, blk.ID, depth+1, state, &childBuf, attachments, secrets...); err != nil {
						return err
					}
					inner := strings.TrimSpace(childBuf.String())
					if inner == "" {
						fmt.Fprintf(md, ":::toggle{summary=%q open=\"false\"}\n:::\n\n", summary)
					} else {
						fmt.Fprintf(md, ":::toggle{summary=%q open=\"false\"}\n%s\n:::\n\n", summary, inner)
					}
				} else {
					md.WriteString(strings.Repeat("#", level) + " ")
					writeRichText(md, hp.RichText)
					md.WriteString("\n\n")
				}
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

		case "numbered_list_item":
			if blk.NumberedListItem != nil {
				fmt.Fprintf(md, "%s%d. ", indent, numberedIdx)
				writeRichText(md, blk.NumberedListItem.RichText)
				md.WriteByte('\n')
			}

		case "to_do":
			if blk.ToDo != nil {
				md.WriteString(indent)
				if blk.ToDo.Checked {
					md.WriteString("- [x] ")
				} else {
					md.WriteString("- [ ] ")
				}
				writeRichText(md, blk.ToDo.RichText)
				md.WriteByte('\n')
			}

		case "toggle":
			handledChildren = true
			summary := ""
			if blk.Toggle != nil {
				summary = escapeNotionDirectiveAttr(joinPlainRichText(blk.Toggle.RichText))
			}
			if summary == "" {
				summary = "Details"
			}
			var childBuf strings.Builder
			if blk.HasChildren && blk.ID != "" {
				if err := c.renderChildBlockInto(ctx, baseURL, token, nVer, blk.ID, depth+1, state, &childBuf, attachments, secrets...); err != nil {
					return err
				}
			}
			inner := strings.TrimSpace(childBuf.String())
			if inner == "" {
				fmt.Fprintf(md, ":::toggle{summary=%q open=\"false\"}\n:::\n\n", summary)
			} else {
				fmt.Fprintf(md, ":::toggle{summary=%q open=\"false\"}\n%s\n:::\n\n", summary, inner)
			}

		case "callout":
			handledChildren = true
			tone := "note"
			icon := ""
			var bodyParts []string
			if blk.Callout != nil {
				tone = notionCalloutTone(blk.Callout.Color)
				if blk.Callout.Icon != nil && blk.Callout.Icon.Emoji != "" {
					icon = escapeNotionDirectiveAttr(blk.Callout.Icon.Emoji)
				}
				if hasRichText(blk.Callout.RichText) {
					var tb strings.Builder
					writeRichText(&tb, blk.Callout.RichText)
					if t := strings.TrimSpace(tb.String()); t != "" {
						bodyParts = append(bodyParts, t)
					}
				}
			}
			if blk.HasChildren && blk.ID != "" {
				var childBuf strings.Builder
				if err := c.renderChildBlockInto(ctx, baseURL, token, nVer, blk.ID, depth+1, state, &childBuf, attachments, secrets...); err != nil {
					return err
				}
				if inner := strings.TrimSpace(childBuf.String()); inner != "" {
					bodyParts = append(bodyParts, inner)
				}
			}
			attrs := []string{fmt.Sprintf(`tone=%q`, tone)}
			if icon != "" {
				attrs = append(attrs, fmt.Sprintf(`icon=%q`, icon))
			}
			if len(bodyParts) == 0 {
				fmt.Fprintf(md, ":::callout{%s}\n:::\n\n", strings.Join(attrs, " "))
			} else {
				fmt.Fprintf(md, ":::callout{%s}\n%s\n:::\n\n", strings.Join(attrs, " "), strings.Join(bodyParts, "\n\n"))
			}

		case "quote":
			handledChildren = true
			var qLines []string
			if blk.Quote != nil && hasRichText(blk.Quote.RichText) {
				var tb strings.Builder
				writeRichText(&tb, blk.Quote.RichText)
				for _, ln := range strings.Split(strings.TrimSpace(tb.String()), "\n") {
					qLines = append(qLines, "> "+ln)
				}
			}
			if blk.HasChildren && blk.ID != "" {
				var childBuf strings.Builder
				if err := c.renderChildBlockInto(ctx, baseURL, token, nVer, blk.ID, depth+1, state, &childBuf, attachments, secrets...); err != nil {
					return err
				}
				if inner := strings.TrimSpace(childBuf.String()); inner != "" {
					for _, ln := range strings.Split(inner, "\n") {
						if strings.TrimSpace(ln) == "" {
							qLines = append(qLines, ">")
						} else {
							qLines = append(qLines, "> "+ln)
						}
					}
				}
			}
			if len(qLines) > 0 {
				md.WriteString(strings.Join(qLines, "\n"))
				md.WriteString("\n\n")
			}

		case "code":
			if blk.Code != nil {
				codeText := joinPlainRichText(blk.Code.RichText)
				fence := chooseNotionCodeFence(codeText)
				lang := sanitizeNotionCodeLang(blk.Code.Language)
				md.WriteString(fence)
				md.WriteString(lang)
				md.WriteByte('\n')
				md.WriteString(strings.TrimRight(codeText, "\n"))
				md.WriteByte('\n')
				md.WriteString(fence)
				md.WriteString("\n\n")
			}

		case "equation":
			if blk.Equation != nil {
				expr := strings.TrimSpace(blk.Equation.Expression)
				if expr != "" {
					md.WriteString("$$\n")
					md.WriteString(expr)
					md.WriteString("\n$$\n\n")
				}
			}

		case "divider":
			md.WriteString("---\n\n")

		case "table":
			handledChildren = true
			if blk.HasChildren && blk.ID != "" {
				if err := c.renderNotionTable(ctx, baseURL, token, nVer, blk, depth+1, state, md, secrets...); err != nil {
					return err
				}
			}

		case "table_row":
			if blk.TableRow != nil && len(blk.TableRow.Cells) > 0 {
				cells := make([]string, len(blk.TableRow.Cells))
				for i, cRT := range blk.TableRow.Cells {
					var cb strings.Builder
					writeRichText(&cb, cRT)
					cells[i] = formatNotionTableCell(cb.String())
				}
				md.WriteString("| " + strings.Join(cells, " | ") + " |\n")
			}

		case "column_list":
			handledChildren = true
			if blk.HasChildren && blk.ID != "" {
				if err := c.renderNotionColumns(ctx, baseURL, token, nVer, blk.ID, depth+1, state, md, attachments, secrets...); err != nil {
					return err
				}
			}

		case "column":
			handledChildren = true
			var colBuf strings.Builder
			if blk.HasChildren && blk.ID != "" {
				if err := c.renderChildBlockInto(ctx, baseURL, token, nVer, blk.ID, depth+1, state, &colBuf, attachments, secrets...); err != nil {
					return err
				}
			}
			inner := strings.TrimSpace(colBuf.String())
			if inner == "" {
				md.WriteString("::::column\n::::\n")
			} else {
				md.WriteString("::::column\n" + inner + "\n::::\n")
			}

		case "child_database":
			handledChildren = true
			title := "Database"
			if blk.ChildDatabase != nil && strings.TrimSpace(blk.ChildDatabase.Title) != "" {
				title = strings.TrimSpace(blk.ChildDatabase.Title)
			}
			dbID := sanitizeNotionFdbResourceID(blk.ID)
			if dbID == "" {
				dbID = "database"
			}
			space := state.spaceSlug
			if space == "" {
				space = "workspace"
			}
			uri := fmt.Sprintf("fdb://%s/ext:%s/database/%s", space, defaultNotionSlug, dbID)
			fmt.Fprintf(md, ":::embed{uri=%q}\n> [Notion Database: %s]\n:::\n\n", uri, escapeNotionBracket(title))

		case "child_page":
			handledChildren = true
			title := "Subpage"
			if blk.ChildPage != nil && strings.TrimSpace(blk.ChildPage.Title) != "" {
				title = strings.TrimSpace(blk.ChildPage.Title)
			}
			pgID := sanitizeNotionFdbResourceID(blk.ID)
			if pgID == "" {
				pgID = "page"
			}
			space := state.spaceSlug
			if space == "" {
				space = "workspace"
			}
			uri := fmt.Sprintf("fdb://%s/ext:%s/page/%s", space, defaultNotionSlug, pgID)
			fmt.Fprintf(md, "[%s](%s)\n\n", escapeNotionBracket(title), uri)

		case "bookmark":
			if blk.Bookmark != nil {
				c.writeLinkBlock(md, blk.Bookmark.URL, joinPlainRichText(blk.Bookmark.Caption), "Bookmark", baseURL)
			}

		case "embed":
			if blk.Embed != nil {
				c.writeLinkBlock(md, blk.Embed.URL, joinPlainRichText(blk.Embed.Caption), "Embed", baseURL)
			}

		case "link_preview":
			if blk.LinkPreview != nil {
				c.writeLinkBlock(md, blk.LinkPreview.URL, "", "Link", baseURL)
			}

		case "image":
			if blk.Image != nil {
				fURL := extractNotionFileURL(blk.Image)
				alt := strings.TrimSpace(joinPlainRichText(blk.Image.Caption))
				if alt == "" {
					alt = sanitizeAttachmentFilename(blk.Image.Name)
				}
				if alt == "" {
					alt = "image"
				}
				if downloadURL, displayURL, ok := sanitizeAttachmentURLWithDisplay(fURL, baseURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains); ok {
					fname := sanitizeAttachmentFilename(blk.Image.Name)
					if fname == "" {
						fname = sanitizePathSegment(blk.ID) + ".png"
					}
					attRef := c.resolveNotionAttachmentRef(ctx, state.spaceSlug, blk.ID, downloadURL, fname, "image/*", baseURL, token, secrets...)
					*attachments = append(*attachments, attRef)
					linkTarget := displayURL
					if attRef.URI != "" {
						linkTarget = attRef.URI
					}
					fmt.Fprintf(md, "![%s](%s)\n\n", escapeNotionBracket(alt), linkTarget)
				} else if cleanExt := sanitizeExternalURL(fURL, "", baseURL, c.cfg.AllowCustomBase); cleanExt != "" {
					fmt.Fprintf(md, "![%s](%s)\n\n", escapeNotionBracket(alt), cleanExt)
				}
			}

		case "file", "pdf":
			payload := blk.File
			if payload == nil {
				payload = blk.PDF
			}
			if payload != nil {
				fURL := extractNotionFileURL(payload)
				if downloadURL, _, ok := sanitizeAttachmentURLWithDisplay(fURL, baseURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains); ok {
					fname := sanitizeAttachmentFilename(payload.Name)
					if fname == "" {
						fname = sanitizeAttachmentFilename(joinPlainRichText(payload.Caption))
					}
					attRef := c.resolveNotionAttachmentRef(ctx, state.spaceSlug, blk.ID, downloadURL, fname, "", baseURL, token, secrets...)
					*attachments = append(*attachments, attRef)
				}
			}
		}

		if !handledChildren && blk.HasChildren && blk.ID != "" {
			if _, seen := state.visited[blk.ID]; !seen {
				state.visited[blk.ID] = struct{}{}
				if err := c.renderBlockTree(ctx, baseURL, token, nVer, blk.ID, depth+1, state, md, attachments, secrets...); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (c *Connector) renderChildBlockInto(
	ctx context.Context,
	baseURL, token, nVer, blockID string,
	depth int,
	state *blockRenderState,
	out *strings.Builder,
	attachments *[]extsdk.ConnectorAttachmentRef,
	secrets ...string,
) error {
	if _, seen := state.visited[blockID]; seen {
		return nil
	}
	state.visited[blockID] = struct{}{}
	return c.renderBlockTree(ctx, baseURL, token, nVer, blockID, depth, state, out, attachments, secrets...)
}

func (c *Connector) renderNotionTable(
	ctx context.Context,
	baseURL, token, nVer string,
	tableBlk notionBlock,
	depth int,
	state *blockRenderState,
	md *strings.Builder,
	secrets ...string,
) error {
	if depth >= maxNotionBlockDepth {
		return nil
	}
	if _, seen := state.visited[tableBlk.ID]; seen {
		return nil
	}
	state.visited[tableBlk.ID] = struct{}{}

	children, err := c.fetchBlockChildren(ctx, baseURL, token, nVer, tableBlk.ID, state, secrets...)
	if err != nil {
		return err
	}

	var rows [][]string
	maxCols := 0
	if tableBlk.Table != nil && tableBlk.Table.TableWidth > 0 {
		maxCols = tableBlk.Table.TableWidth
	}
	for _, ch := range children {
		if state.totalBlocks >= maxNotionBlocksPerPage {
			break
		}
		state.totalBlocks++
		if ch.Type != "table_row" || ch.TableRow == nil {
			continue
		}
		row := make([]string, len(ch.TableRow.Cells))
		for i, cellRT := range ch.TableRow.Cells {
			var cb strings.Builder
			writeRichText(&cb, cellRT)
			row[i] = formatNotionTableCell(cb.String())
		}
		if len(row) > maxCols {
			maxCols = len(row)
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 || maxCols == 0 {
		return nil
	}

	padRow := func(r []string) []string {
		if len(r) >= maxCols {
			return r[:maxCols]
		}
		out := make([]string, maxCols)
		copy(out, r)
		return out
	}
	sep := make([]string, maxCols)
	for i := range sep {
		sep[i] = "---"
	}

	hasHeader := true
	if tableBlk.Table != nil {
		hasHeader = tableBlk.Table.HasColumnHeader
	}
	if hasHeader {
		md.WriteString("| " + strings.Join(padRow(rows[0]), " | ") + " |\n")
		md.WriteString("| " + strings.Join(sep, " | ") + " |\n")
		for _, r := range rows[1:] {
			md.WriteString("| " + strings.Join(padRow(r), " | ") + " |\n")
		}
	} else {
		empty := make([]string, maxCols)
		md.WriteString("| " + strings.Join(empty, " | ") + " |\n")
		md.WriteString("| " + strings.Join(sep, " | ") + " |\n")
		for _, r := range rows {
			md.WriteString("| " + strings.Join(padRow(r), " | ") + " |\n")
		}
	}
	md.WriteByte('\n')
	return nil
}

func (c *Connector) renderNotionColumns(
	ctx context.Context,
	baseURL, token, nVer, colListID string,
	depth int,
	state *blockRenderState,
	md *strings.Builder,
	attachments *[]extsdk.ConnectorAttachmentRef,
	secrets ...string,
) error {
	if depth >= maxNotionBlockDepth {
		return nil
	}
	if _, seen := state.visited[colListID]; seen {
		return nil
	}
	state.visited[colListID] = struct{}{}

	cols, err := c.fetchBlockChildren(ctx, baseURL, token, nVer, colListID, state, secrets...)
	if err != nil {
		return err
	}
	var colParts []string
	for _, col := range cols {
		if state.totalBlocks >= maxNotionBlocksPerPage {
			break
		}
		state.totalBlocks++
		if col.Type != "column" {
			continue
		}
		var colBuf strings.Builder
		if col.HasChildren && col.ID != "" {
			if err := c.renderChildBlockInto(ctx, baseURL, token, nVer, col.ID, depth+1, state, &colBuf, attachments, secrets...); err != nil {
				return err
			}
		}
		inner := strings.TrimSpace(colBuf.String())
		if inner == "" {
			colParts = append(colParts, "::::column\n::::")
		} else {
			colParts = append(colParts, "::::column\n"+inner+"\n::::")
		}
	}
	if len(colParts) == 0 {
		return nil
	}
	md.WriteString(":::columns\n")
	md.WriteString(strings.Join(colParts, "\n"))
	md.WriteString("\n:::\n\n")
	return nil
}

func (c *Connector) writeLinkBlock(md *strings.Builder, rawURL, caption, fallbackLabel, baseURL string) {
	cleanURL := sanitizeExternalURL(rawURL, "", baseURL, c.cfg.AllowCustomBase)
	if cleanURL == "" {
		return
	}
	label := strings.TrimSpace(caption)
	if label == "" {
		label = cleanURL
	}
	if fallbackLabel != "" && label == cleanURL {
		fmt.Fprintf(md, "[%s: %s](%s)\n\n", fallbackLabel, escapeNotionBracket(label), cleanURL)
		return
	}
	fmt.Fprintf(md, "[%s](%s)\n\n", escapeNotionBracket(label), cleanURL)
}

func extractNotionFileURL(p *notionFilePayload) string {
	if p == nil {
		return ""
	}
	if p.File != nil && p.File.URL != "" {
		return p.File.URL
	}
	if p.External != nil && p.External.URL != "" {
		return p.External.URL
	}
	return ""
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
		if it.PlainText != "" || (it.Equation != nil && strings.TrimSpace(it.Equation.Expression) != "") {
			return true
		}
	}
	return false
}

func writeRichText(b *strings.Builder, items []notionRichText) {
	for _, it := range items {
		if it.Type == "equation" || (it.Equation != nil && strings.TrimSpace(it.Equation.Expression) != "") {
			expr := ""
			if it.Equation != nil {
				expr = strings.TrimSpace(it.Equation.Expression)
			}
			if expr == "" {
				expr = strings.TrimSpace(it.PlainText)
			}
			if expr != "" {
				b.WriteByte('$')
				b.WriteString(expr)
				b.WriteByte('$')
			}
			continue
		}
		text := it.PlainText
		if text == "" && it.Text != nil {
			text = it.Text.Content
		}
		if text == "" {
			continue
		}
		ann := it.Annotations
		leadWS := ""
		trailWS := ""
		core := text
		if ann != nil && !ann.Code && (ann.Bold || ann.Italic || ann.Strikethrough) {
			trimmedLeft := strings.TrimLeft(core, " \t")
			leadWS = core[:len(core)-len(trimmedLeft)]
			trimmedBoth := strings.TrimRight(trimmedLeft, " \t")
			trailWS = trimmedLeft[len(trimmedBoth):]
			core = trimmedBoth
			if core == "" {
				b.WriteString(text)
				continue
			}
		}
		if ann != nil {
			if ann.Code {
				core = wrapNotionInlineCode(core)
			} else {
				if ann.Strikethrough {
					core = "~~" + core + "~~"
				}
				if ann.Italic {
					core = "*" + core + "*"
				}
				if ann.Bold {
					core = "**" + core + "**"
				}
			}
		}
		href := strings.TrimSpace(it.Href)
		if href == "" && it.Text != nil && it.Text.Link != nil {
			href = strings.TrimSpace(it.Text.Link.URL)
		}
		if href != "" {
			if safeURL, ok := sanitizeNotionInlineURL(href); ok {
				core = "[" + core + "](" + safeURL + ")"
			}
		}
		b.WriteString(leadWS)
		b.WriteString(core)
		b.WriteString(trailWS)
	}
}

func joinPlainRichText(items []notionRichText) string {
	if len(items) == 0 {
		return ""
	}
	if len(items) == 1 {
		if items[0].PlainText != "" {
			return items[0].PlainText
		}
		if items[0].Equation != nil {
			return items[0].Equation.Expression
		}
		if items[0].Text != nil {
			return items[0].Text.Content
		}
		return ""
	}
	var b strings.Builder
	for _, it := range items {
		if it.PlainText != "" {
			b.WriteString(it.PlainText)
		} else if it.Equation != nil {
			b.WriteString(it.Equation.Expression)
		} else if it.Text != nil {
			b.WriteString(it.Text.Content)
		}
	}
	return b.String()
}

func joinRichText(items []notionRichText) string {
	return joinPlainRichText(items)
}

func wrapNotionInlineCode(s string) string {
	if !strings.ContainsRune(s, '`') {
		return "`" + s + "`"
	}
	maxRun := 0
	cur := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			cur++
			if cur > maxRun {
				maxRun = cur
			}
		} else {
			cur = 0
		}
	}
	ticks := strings.Repeat("`", maxRun+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		return ticks + " " + s + " " + ticks
	}
	return ticks + s + ticks
}

func sanitizeNotionInlineURL(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "data:") ||
		strings.HasPrefix(lower, "file:") ||
		strings.HasPrefix(lower, "vbscript:") ||
		strings.HasPrefix(s, "//") {
		return "", false
	}
	if strings.HasPrefix(s, "#") {
		return s, true
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Hostname() == "" || isForbiddenHost(u.Hostname()) {
			return "", false
		}
		return scrubURLCredentials(u), true
	case "mailto", "fdb":
		return s, true
	default:
		return "", false
	}
}

func notionCalloutTone(color string) string {
	c := strings.ToLower(strings.TrimSpace(color))
	c = strings.TrimSuffix(c, "_background")
	switch c {
	case "red", "pink":
		return "danger"
	case "yellow", "orange":
		return "warning"
	case "green":
		return "tip"
	case "blue":
		return "info"
	default:
		return "note"
	}
}

func chooseNotionCodeFence(code string) string {
	maxTicks := 2
	cur := 0
	for i := 0; i < len(code); i++ {
		if code[i] == '`' {
			cur++
			if cur > maxTicks {
				maxTicks = cur
			}
		} else {
			cur = 0
		}
	}
	return strings.Repeat("`", maxTicks+1)
}

func sanitizeNotionCodeLang(lang string) string {
	clean := strings.ToLower(strings.TrimSpace(lang))
	if clean == "plain text" {
		return "plaintext"
	}
	var b strings.Builder
	for i := 0; i < len(clean); i++ {
		c := clean[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '+' || c == '#' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func formatNotionTableCell(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "|", `\|`)
	lines := strings.Split(s, "\n")
	clean := make([]string, 0, len(lines))
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t != "" {
			clean = append(clean, t)
		}
	}
	return strings.Join(clean, "<br>")
}

func escapeNotionDirectiveAttr(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, `"`, `'`)
	return strings.TrimSpace(s)
}

func escapeNotionBracket(s string) string {
	r := strings.NewReplacer("[", `\[`, "]", `\]`, "\r", " ", "\n", " ")
	return strings.TrimSpace(r.Replace(s))
}

func sanitizeNotionSpaceSlug(space string) string {
	s := strings.ToLower(strings.TrimSpace(space))
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}
	out := strings.TrimLeft(b.String(), "-_")
	if len(out) > 64 {
		out = out[:64]
	}
	if out == "" {
		return "workspace"
	}
	return out
}

func sanitizeNotionFdbResourceID(raw string) string {
	s := strings.TrimSpace(raw)
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		}
	}
	out := strings.Trim(b.String(), ".")
	for strings.Contains(out, "..") {
		out = strings.ReplaceAll(out, "..", "-")
	}
	return out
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

// resolveNotionAttachmentRef transfers a Notion attachment into the pinned FDBase VFS/CAS endpoint
// when configured, returning an fdb:// URI with SHA-256 and byte size. Otherwise it returns the
// validated StreamURL with AWS S3 pre-signed auth parameters preserved so S3 downloads succeed.
func (c *Connector) resolveNotionAttachmentRef(
	ctx context.Context,
	spaceSlug, blockID, downloadURL, filename, mimeType, baseURL, token string,
	secrets ...string,
) extsdk.ConnectorAttachmentRef {
	if c.vfsClient != nil && c.vfsClient.PinnedOrigin() != "" {
		authHeader := ""
		// Only attach Notion Bearer token when downloading from the Notion API host itself;
		// AWS S3 pre-signed URLs reject requests carrying a foreign Authorization header.
		if baseU, err := url.Parse(baseURL); err == nil {
			if targetU, err2 := url.Parse(downloadURL); err2 == nil && strings.EqualFold(baseU.Host, targetU.Host) && token != "" {
				authHeader = "Bearer " + token
			}
		}
		if ref, err := netsecutil.TransferAuthenticatedAttachment(
			ctx,
			c.httpClient,
			c.vfsClient,
			downloadURL,
			authHeader,
			nil,
			netsecutil.AttachmentUploadMeta{
				SpaceSlug: spaceSlug,
				FileToken: blockID,
				Filename:  filename,
				MimeType:  mimeType,
				UploadURL: c.cfg.VFSUploadURL,
			},
			c.cfg.MaxMediaSizeBytes,
			secrets...,
		); err == nil {
			return *ref
		}
	}
	return extsdk.ConnectorAttachmentRef{
		StreamURL: downloadURL,
		Filename:  filename,
		MimeType:  mimeType,
	}
}
