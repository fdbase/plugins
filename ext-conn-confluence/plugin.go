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

	"github.com/realchendahuang/fdbase/server/pkg/extsdk"
	"github.com/realchendahuang/fdbase/server/pkg/extsdk/wireclient"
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
	HTTPClient        *http.Client
	AllowCustomBase   bool
}

// Connector implements cap.kb.connector/v1 for Confluence Cloud & Data Center over ext/wire v2.
type Connector struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client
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
			Message:   "confluence connector ready",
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

func (c *Connector) resolveBaseURL(cfg map[string]any) (string, error) {
	base := strings.TrimSpace(c.cfg.BaseURL)
	if raw, ok := cfg["base_url"].(string); ok && strings.TrimSpace(raw) != "" {
		base = strings.TrimSpace(raw)
	}
	base = strings.TrimRight(base, "/")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", fmt.Errorf("invalid confluence base_url %q", base)
	}
	if !c.cfg.AllowCustomBase && !extsdk.MatchEgressHost(u.Hostname(), c.manifest.Permissions.EgressDomains) {
		return "", fmt.Errorf("confluence base_url host %q violates egressDomains", u.Hostname())
	}
	return base, nil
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
	baseURL, err := c.resolveBaseURL(in.Config)
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{OK: false, Status: extsdk.ConnectorStatusError, Message: err.Error(), CheckedAt: now}
	}
	authHdr, err := confluenceAuthHeader(in.Config, in.Secrets)
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{
			OK:             false,
			Status:         extsdk.ConnectorStatusReauthRequired,
			ReauthRequired: true,
			Message:        err.Error(),
			CheckedAt:      now,
		}
	}

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/rest/api/user/current", nil)
	req.Header.Set("Authorization", authHdr)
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
			Message:        fmt.Sprintf("confluence credentials rejected (HTTP %d)", resp.StatusCode),
			CheckedAt:      now,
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
		RateLimitRemaining: 100,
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

func (c *Connector) syncDelta(ctx context.Context, in extsdk.ConnectorSyncDeltaInput) (*extsdk.ConnectorSyncDeltaOutput, error) {
	baseURL, err := c.resolveBaseURL(in.Config)
	if err != nil {
		return nil, err
	}
	authHdr, err := confluenceAuthHeader(in.Config, in.Secrets)
	if err != nil {
		return nil, err
	}

	limit := in.Limit
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	// Build incremental CQL query using cursor timestamp ("YYYY-MM-DD HH:MM") or start offset.
	spaceKey := strings.ReplaceAll(strings.TrimSpace(in.RootRef), `"`, "")
	cql := fmt.Sprintf(`space = "%s" AND type = page`, spaceKey)
	if cur := strings.TrimSpace(in.Cursor); cur != "" {
		safeCur := strings.ReplaceAll(cur, `"`, "")
		cql += fmt.Sprintf(` AND lastModified >= "%s"`, safeCur)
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
	if err := c.getJSON(ctx, reqURL, authHdr, &searchResp); err != nil {
		return nil, err
	}

	out := &extsdk.ConnectorSyncDeltaOutput{
		Items:   make([]extsdk.ExternalDocDelta, 0, len(searchResp.Results)),
		HasMore: strings.TrimSpace(searchResp.Links.Next) != "",
	}

	var latestCursor string
	for _, page := range searchResp.Results {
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
			dl := strings.TrimSpace(att.Links.Download)
			if dl == "" {
				continue
			}
			streamURL := dl
			if strings.HasPrefix(dl, "/") {
				streamURL = baseURL + dl
			}
			attachments = append(attachments, extsdk.ConnectorAttachmentRef{
				StreamURL: streamURL,
				Filename:  att.Title,
				MimeType:  att.Metadata.MediaType,
				SizeBytes: att.Extensions.FileSize,
			})
		}

		extURL := baseURL
		if strings.TrimSpace(page.Links.WebUI) != "" {
			extURL = baseURL + page.Links.WebUI
		}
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
	return out, nil
}

func (c *Connector) resolveACL(in extsdk.ConnectorResolveACLInput) *extsdk.ConnectorResolveACLOutput {
	mappings := make([]extsdk.ExternalACLSubjectMapping, 0, len(in.ExternalPrincipals))
	for _, raw := range in.ExternalPrincipals {
		p := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(p, extsdk.PrincipalPrefixExtUser+"confluence:"):
			extID := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtUser+"confluence:")
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "user",
				Provider:          "plugin:" + c.cfg.Slug,
				ExternalID:        extID,
			})
		case strings.HasPrefix(p, extsdk.PrincipalPrefixExtDept+"confluence:"):
			extID := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtDept+"confluence:")
			mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
				ExternalPrincipal: p,
				SubjectType:       "department",
				Provider:          "plugin:" + c.cfg.Slug,
				ExternalID:        extID,
			})
		case strings.HasPrefix(p, extsdk.PrincipalPrefixEmail):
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

func (c *Connector) getJSON(ctx context.Context, targetURL, authHeader string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxConfluenceBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("confluence api HTTP %d", resp.StatusCode)
	}
	return json.Unmarshal(raw, dst)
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
	s = reCodeMacro.ReplaceAllString(s, "\n```\n$1\n```\n")
	s = reH1.ReplaceAllString(s, "\n# $1\n\n")
	s = reH2.ReplaceAllString(s, "\n## $1\n\n")
	s = reH3.ReplaceAllString(s, "\n### $1\n\n")
	s = reLink.ReplaceAllString(s, "[$2]($1)")
	s = reStrong.ReplaceAllString(s, "**$1**")
	s = reCode.ReplaceAllString(s, "`$1`")
	s = reLI.ReplaceAllString(s, "- $1\n")
	s = reP.ReplaceAllString(s, "$1\n\n")
	s = reTags.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = reMultiNL.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func sanitizeConfluencePath(spaceKey, title, fallback string) string {
	clean := strings.TrimSpace(title)
	clean = strings.ReplaceAll(clean, "/", "-")
	clean = strings.ReplaceAll(clean, "\\", "-")
	clean = strings.ReplaceAll(clean, "..", "-")
	if clean == "" {
		clean = fallback
	}
	if spaceKey != "" {
		return spaceKey + "/" + clean + ".md"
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
