package main

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/netsecutil"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultConfluenceSlug = "ext-conn-confluence"
	maxConfluenceBytes    = 4 << 20
)

// Config configures the Confluence Cloud / Data Center Tier C sidecar connector.
type Config struct {
	Slug              string
	Version           string
	Transport         string
	Endpoint          string
	SocketPath        string
	Token             string
	BaseURL           string
	HeartbeatInterval time.Duration
	FDBaseInternalURL string
	VFSUploadURL      string
	VFSHTTPClient     *http.Client
	MaxMediaSizeBytes int64
	HTTPClient        *http.Client
	AllowCustomBase   bool
}

// Connector implements cap.kb.connector/v1 for Confluence Cloud & Data Center over ext/wire v2.
type Connector struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client
	vfsClient  *netsecutil.VFSStreamClient
}

// NewConnector builds a configured Confluence connector sidecar.
func NewConnector(cfg Config) (*Connector, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded confluence manifest: %w", err)
	}
	if err := extsdk.ValidateConnectorManifest(m); err != nil {
		return nil, fmt.Errorf("validate confluence connector manifest: %w", err)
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
			Message:   "confluence connector ready",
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

func (c *Connector) resolveBaseURL(cfg map[string]any) (string, error) {
	base := strings.TrimSpace(c.cfg.BaseURL)
	if raw, ok := cfg["base_url"].(string); ok && strings.TrimSpace(raw) != "" {
		base = strings.TrimSpace(raw)
	}
	return validateBaseURL(base, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains, "confluence base_url")
}

func confluenceAuthHeader(cfg map[string]any, secrets map[string]string) (string, error) {
	token := strings.TrimSpace(secrets["api_token"])
	if token == "" {
		return "", errors.New("confluence api_token is required")
	}
	mode, _ := cfg["deployment_mode"].(string)
	if strings.EqualFold(strings.TrimSpace(mode), "datacenter") {
		return "Bearer " + token, nil
	}
	email, _ := cfg["auth_email"].(string)
	email = strings.TrimSpace(email)
	if email == "" {
		return "Bearer " + token, nil
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(email+":"+token)), nil
}

func (c *Connector) probeHealth(ctx context.Context, in extsdk.ConnectorHealthProbeInput) extsdk.ConnectorHealthProbeOutput {
	now := time.Now().UTC()
	secretVals := collectSecretValues(in.Secrets)

	baseURL, err := c.resolveBaseURL(in.Config)
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{OK: false, Status: extsdk.ConnectorStatusError, Message: scrubSecrets(err.Error(), secretVals...), CheckedAt: now}
	}
	authHdr, err := confluenceAuthHeader(in.Config, in.Secrets)
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{
			OK:             false,
			Status:         extsdk.ConnectorStatusReauthRequired,
			ReauthRequired: true,
			Message:        scrubSecrets(err.Error(), secretVals...),
			CheckedAt:      now,
		}
	}
	secretVals = append(secretVals, authHdr)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/rest/api/user/current", nil)
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{OK: false, Status: extsdk.ConnectorStatusError, Message: scrubSecrets(err.Error(), secretVals...), CheckedAt: now}
	}
	req.Header.Set("Authorization", authHdr)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{OK: false, Status: extsdk.ConnectorStatusError, Message: scrubSecrets(err.Error(), secretVals...), CheckedAt: now}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	remaining, resetAt := parseRateLimitHeaders(resp.Header, now, 100)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return extsdk.ConnectorHealthProbeOutput{
			OK:             false,
			Status:         extsdk.ConnectorStatusReauthRequired,
			ReauthRequired: true,
			Message:        fmt.Sprintf("confluence credentials rejected (HTTP %d)", resp.StatusCode),
			CheckedAt:      now,
		}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return extsdk.ConnectorHealthProbeOutput{
			OK:                 false,
			Status:             extsdk.ConnectorStatusError,
			RateLimitRemaining: 0,
			RateLimitResetAt:   resetAt,
			Message:            "confluence api rate limited (HTTP 429)",
			CheckedAt:          now,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return extsdk.ConnectorHealthProbeOutput{
			OK:        false,
			Status:    extsdk.ConnectorStatusError,
			Message:   fmt.Sprintf("confluence health probe HTTP %d", resp.StatusCode),
			CheckedAt: now,
		}
	}
	return extsdk.ConnectorHealthProbeOutput{
		OK:                 true,
		Status:             extsdk.ConnectorStatusReady,
		RateLimitRemaining: remaining,
		RateLimitResetAt:   resetAt,
		Message:            "confluence credentials valid",
		CheckedAt:          now,
	}
}

type confluenceContent struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Status string `json:"status"` // "current" | "trashed" | "historical"
	Title  string `json:"title"`
	Links  struct {
		WebUI string `json:"webui"`
	} `json:"_links"`
	Version struct {
		Number int    `json:"number"`
		When   string `json:"when"`
	} `json:"version"`
	Body struct {
		Storage struct {
			Value string `json:"value"`
		} `json:"storage"`
	} `json:"body"`
	Restrictions struct {
		Read struct {
			Restrictions struct {
				User struct {
					Results []struct {
						AccountID string `json:"accountId"`
						Username  string `json:"username"`
						Email     string `json:"email"`
					} `json:"results"`
				} `json:"user"`
				Group struct {
					Results []struct {
						ID   string `json:"id"`
						Name string `json:"name"`
					} `json:"results"`
				} `json:"group"`
			} `json:"restrictions"`
		} `json:"read"`
	} `json:"restrictions"`
	Children struct {
		Attachment struct {
			Results []struct {
				ID       string `json:"id"`
				Title    string `json:"title"`
				Metadata struct {
					MediaType string `json:"mediaType"`
				} `json:"metadata"`
				Extensions struct {
					FileSize int64 `json:"fileSize"`
				} `json:"extensions"`
				Links struct {
					Download string `json:"download"`
				} `json:"_links"`
			} `json:"results"`
		} `json:"attachment"`
	} `json:"children"`
}

func sanitizeCQLValue(raw string) string {
	s := strings.TrimSpace(raw)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\'' || r == '\\' {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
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
	authHdr, err := confluenceAuthHeader(in.Config, in.Secrets)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	secretVals = append(secretVals, authHdr)

	limit := in.Limit
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	// Build incremental CQL query using strictly sanitized space key and cursor timestamp.
	spaceKey := sanitizeCQLValue(in.RootRef)
	if spaceKey == "" {
		return nil, errors.New("confluence space root_ref is invalid after sanitization")
	}
	prevCursor := sanitizeCQLValue(in.Cursor)
	cql := fmt.Sprintf(`space = "%s" AND type = page`, spaceKey)
	if prevCursor != "" {
		cql += fmt.Sprintf(` AND lastModified >= "%s"`, prevCursor)
	}
	cql += " ORDER BY lastModified ASC"

	q := url.Values{}
	q.Set("cql", cql)
	q.Set("limit", strconv.Itoa(limit))
	q.Set("expand", "body.storage,version,restrictions.read.restrictions.user,restrictions.read.restrictions.group,children.attachment")

	reqURL := baseURL + "/rest/api/content/search?" + q.Encode()
	var searchResp struct {
		Results []confluenceContent `json:"results"`
		Size    int                 `json:"size"`
		Limit   int                 `json:"limit"`
		Links   struct {
			Next string `json:"next"`
		} `json:"_links"`
	}
	if err := c.getJSON(ctx, reqURL, authHdr, &searchResp, secretVals...); err != nil {
		return nil, err
	}

	out := &extsdk.ConnectorSyncDeltaOutput{
		Items:   make([]extsdk.ExternalDocDelta, 0, len(searchResp.Results)),
		HasMore: strings.TrimSpace(searchResp.Links.Next) != "",
	}

	var latestCursor string
	for _, page := range searchResp.Results {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id := strings.TrimSpace(page.ID)
		if id == "" {
			continue
		}
		if strings.EqualFold(page.Status, "trashed") || strings.EqualFold(page.Status, "deleted") {
			out.DeletedExternalIDs = append(out.DeletedExternalIDs, id)
			continue
		}

		md := XHTMLStorageToMarkdown(page.Body.Storage.Value)
		var aclPrincipals []string
		for _, u := range page.Restrictions.Read.Restrictions.User.Results {
			if em := strings.ToLower(strings.TrimSpace(u.Email)); em != "" {
				aclPrincipals = append(aclPrincipals, extsdk.PrincipalPrefixEmail+em)
			}
			uid := strings.TrimSpace(u.AccountID)
			if uid == "" {
				uid = strings.TrimSpace(u.Username)
			}
			if uid != "" {
				aclPrincipals = append(aclPrincipals, extsdk.PrincipalPrefixExtUser+"confluence:"+uid)
			}
		}
		for _, g := range page.Restrictions.Read.Restrictions.Group.Results {
			gid := strings.TrimSpace(g.Name)
			if gid == "" {
				gid = strings.TrimSpace(g.ID)
			}
			if gid != "" {
				aclPrincipals = append(aclPrincipals, extsdk.PrincipalPrefixExtDept+"confluence:"+gid)
			}
		}

		var attachments []extsdk.ConnectorAttachmentRef
		for _, att := range page.Children.Attachment.Results {
			cleanURL, ok := sanitizeAttachmentURL(att.Links.Download, baseURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains)
			if !ok {
				continue
			}
			sizeBytes := att.Extensions.FileSize
			if sizeBytes < 0 {
				sizeBytes = 0
			}
			fname := sanitizeAttachmentFilename(att.Title)
			if c.vfsClient != nil && c.vfsClient.PinnedOrigin() != "" {
				if ref, tErr := netsecutil.TransferAuthenticatedAttachment(
					ctx,
					c.httpClient,
					c.vfsClient,
					cleanURL,
					authHdr,
					nil,
					netsecutil.AttachmentUploadMeta{
						SpaceSlug: in.SpaceSlug,
						FileToken: id + "-" + fname,
						Filename:  fname,
						MimeType:  att.Metadata.MediaType,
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
				MimeType:  att.Metadata.MediaType,
				SizeBytes: sizeBytes,
			})
		}

		extURL := sanitizeExternalURL(page.Links.WebUI, baseURL, baseURL, c.cfg.AllowCustomBase)
		updatedAt := time.Now().UTC()
		if parsed, err := time.Parse(time.RFC3339, page.Version.When); err == nil {
			updatedAt = parsed
			latestCursor = parsed.UTC().Format("2006-01-02 15:04")
		}

		out.Items = append(out.Items, extsdk.ExternalDocDelta{
			ExternalID:      id,
			ExternalRev:     strconv.Itoa(page.Version.Number),
			Title:           page.Title,
			RelPath:         sanitizeConfluencePath(spaceKey, page.Title, id),
			ExternalURL:     extURL,
			ContentMarkdown: md,
			MimeType:        "text/markdown",
			Attachments:     attachments,
			ACLPrincipals:   aclPrincipals,
			Metadata: map[string]any{
				"space_key": spaceKey,
				"source":    "confluence",
			},
			UpdatedAt: updatedAt,
		})
	}
	if latestCursor != "" {
		out.NextCursor = latestCursor
	}
	if out.HasMore && (out.NextCursor == "" || out.NextCursor == prevCursor) {
		out.HasMore = false
	}
	return out, nil
}

func (c *Connector) resolveACL(in extsdk.ConnectorResolveACLInput) *extsdk.ConnectorResolveACLOutput {
	mappings := make([]extsdk.ExternalACLSubjectMapping, 0, len(in.ExternalPrincipals))
	for _, raw := range in.ExternalPrincipals {
		p := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(p, extsdk.PrincipalPrefixExtUser+"confluence:"):
			extID := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtUser+"confluence:")
			if extID == "" {
				continue
			}
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "user",
				Provider:          "plugin:" + c.cfg.Slug,
				ExternalID:        extID,
			})
		case strings.HasPrefix(p, extsdk.PrincipalPrefixExtDept+"confluence:"):
			extID := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtDept+"confluence:")
			if extID == "" {
				continue
			}
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "department",
				Provider:          "plugin:" + c.cfg.Slug,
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

func (c *Connector) getJSON(ctx context.Context, targetURL, authHeader string, dst any, secrets ...string) error {
	allSecrets := append([]string{authHeader}, secrets...)
	makeReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", authHeader)
		req.Header.Set("Accept", "application/json")
		return req, nil
	}
	resp, err := doWithRateLimitRetry(ctx, c.httpClient, makeReq, allSecrets...)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return errors.New("confluence api HTTP 429 rate limited")
	}

	raw, err := readBoundedBody(resp.Body, maxConfluenceBytes)
	if err != nil {
		return errors.New(scrubSecrets(err.Error(), allSecrets...))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("confluence api HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("decode confluence api response: %s", scrubSecrets(err.Error(), allSecrets...))
	}
	return nil
}

var (
	reCodeMacro = regexp.MustCompile(`(?is)<ac:structured-macro[^>]*ac:name="code"[^>]*>.*?<ac:plain-text-body><!\[CDATA\[(.*?)\]\]></ac:plain-text-body>.*?</ac:structured-macro>`)
	reH1        = regexp.MustCompile(`(?is)<h1[^>]*>(.*?)</h1>`)
	reH2        = regexp.MustCompile(`(?is)<h2[^>]*>(.*?)</h2>`)
	reH3        = regexp.MustCompile(`(?is)<h3[^>]*>(.*?)</h3>`)
	reLI        = regexp.MustCompile(`(?is)<li[^>]*>(.*?)</li>`)
	reP         = regexp.MustCompile(`(?is)<p[^>]*>(.*?)</p>`)
	reStrong    = regexp.MustCompile(`(?is)<(?:strong|b)[^>]*>(.*?)</(?:strong|b)>`)
	reCode      = regexp.MustCompile(`(?is)<code[^>]*>(.*?)</code>`)
	reLink      = regexp.MustCompile(`(?is)<a[^>]*href="([^"]+)"[^>]*>(.*?)</a>`)
	reTags      = regexp.MustCompile(`(?s)<[^>]+>`)
	reMultiNL   = regexp.MustCompile(`\n{3,}`)
)

// XHTMLStorageToMarkdown converts Confluence XHTML Storage Format into clean Markdown.
func XHTMLStorageToMarkdown(raw string) string {
	s := raw
	if strings.IndexByte(s, '<') >= 0 {
		if containsFoldASCII(s, "structured-macro") {
			s = reCodeMacro.ReplaceAllString(s, "\n```\n$1\n```\n")
		}
		if containsFoldASCII(s, "<h1") {
			s = reH1.ReplaceAllString(s, "\n# $1\n\n")
		}
		if containsFoldASCII(s, "<h2") {
			s = reH2.ReplaceAllString(s, "\n## $1\n\n")
		}
		if containsFoldASCII(s, "<h3") {
			s = reH3.ReplaceAllString(s, "\n### $1\n\n")
		}
		if containsFoldASCII(s, "href=") {
			s = reLink.ReplaceAllString(s, "[$2]($1)")
		}
		if containsFoldASCII(s, "<strong") || containsFoldASCII(s, "<b") {
			s = reStrong.ReplaceAllString(s, "**$1**")
		}
		if containsFoldASCII(s, "<code") {
			s = reCode.ReplaceAllString(s, "`$1`")
		}
		if containsFoldASCII(s, "<li") {
			s = reLI.ReplaceAllString(s, "- $1\n")
		}
		if containsFoldASCII(s, "<p") {
			s = reP.ReplaceAllString(s, "$1\n\n")
		}
		if strings.IndexByte(s, '<') >= 0 {
			s = reTags.ReplaceAllString(s, "")
		}
	}
	if strings.IndexByte(s, '&') >= 0 {
		s = html.UnescapeString(s)
	}
	if strings.Contains(s, "\n\n\n") {
		s = reMultiNL.ReplaceAllString(s, "\n\n")
	}
	return strings.TrimSpace(s)
}

func sanitizeConfluencePath(spaceKey, title, fallback string) string {
	cleanSpace := sanitizePathSegment(spaceKey)
	cleanTitle := sanitizePathSegment(title)
	if cleanTitle == "" {
		cleanTitle = sanitizePathSegment(fallback)
	}
	if cleanTitle == "" {
		cleanTitle = "page"
	}
	if cleanSpace != "" {
		return cleanSpace + "/" + cleanTitle + ".md"
	}
	return cleanTitle + ".md"
}
