package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultJiraSlug       = "ext-conn-jira"
	capDataConnectorV1    = "cap.data.connector/v1"
	defaultJiraPageSize   = 50
	maxJiraPageSize       = 100
	defaultCursorLookback = 5 * time.Second
)

type jiraOpaqueCursor struct {
	NextPageToken string `json:"next_page_token,omitempty"`
	StartAt       int    `json:"start_at,omitempty"`
	UseStartAt    bool   `json:"use_start_at,omitempty"`
	Since         string `json:"since,omitempty"`
	Max           string `json:"max,omitempty"`
}

func encodeJiraOpaqueCursor(c jiraOpaqueCursor) string {
	raw, err := json.Marshal(c)
	if err != nil {
		if c.NextPageToken != "" {
			return c.NextPageToken
		}
		return "startAt:" + strconv.Itoa(c.StartAt)
	}
	return string(raw)
}

func decodeJiraOpaqueCursor(raw string) (jiraOpaqueCursor, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return jiraOpaqueCursor{}, false
	}
	if strings.HasPrefix(trimmed, "{") {
		var parsed jiraOpaqueCursor
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil && (strings.TrimSpace(parsed.NextPageToken) != "" || parsed.UseStartAt) {
			parsed.NextPageToken = strings.TrimSpace(parsed.NextPageToken)
			parsed.Since = strings.TrimSpace(parsed.Since)
			parsed.Max = strings.TrimSpace(parsed.Max)
			return parsed, true
		}
	}
	if strings.HasPrefix(trimmed, "startAt:") {
		if n, err := strconv.Atoi(strings.TrimPrefix(trimmed, "startAt:")); err == nil && n >= 0 {
			return jiraOpaqueCursor{StartAt: n, UseStartAt: true}, false
		}
	}
	return jiraOpaqueCursor{NextPageToken: trimmed}, false
}

func applyJiraLookback(raw string, lookback time.Duration) string {
	s := strings.TrimSpace(raw)
	if s == "" || lookback <= 0 {
		return s
	}
	if parsed, ok := parseJiraTimestamp(s); ok {
		return parsed.UTC().Add(-lookback).Format(time.RFC3339)
	}
	return s
}

// Config configures the Jira Cloud & Data Center / JSM Tier C sidecar connector.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	BaseURL           string
	DeploymentMode    string // "cloud" | "datacenter"
	AuthEmail         string
	HeartbeatInterval time.Duration
	HTTPClient        *http.Client
	AllowCustomBase   bool     // unit-test seam for httptest loopback servers only
	PrivateHosts      []string // optional override for FDBASE_NETSEC_ALLOW_PRIVATE_HOSTS
	Now               func() time.Time
	AntiLoopTTL       time.Duration
}

// Connector implements cap.data.connector/v1 for Jira Cloud, Data Center, and JSM over ext/wire v2.
type Connector struct {
	cfg              Config
	manifest         *extsdk.ManifestV2
	client           *wireclient.Client
	httpClient       *http.Client
	privateAllowlist map[string]struct{}
	nowFn            func() time.Time
	loopGuard        *antiLoopGuard
	idemCache        *writebackIdemCache
}

// NewConnector builds a configured Jira bidirectional data connector sidecar.
func NewConnector(cfg Config) (*Connector, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded jira manifest: %w", err)
	}
	if !m.HasCapability(capDataConnectorV1) {
		return nil, fmt.Errorf("jira manifest missing required capability %q", capDataConnectorV1)
	}
	if len(m.Permissions.EgressDomains) == 0 {
		return nil, errors.New("jira manifest must declare permissions.egressDomains")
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

	privateAllowlist := loadPrivateHostAllowlist(cfg.PrivateHosts)
	hc := newHardenedHTTPClient(cfg.AllowCustomBase, m.Permissions.EgressDomains, privateAllowlist, cfg.HTTPClient)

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

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	c := &Connector{
		cfg:              cfg,
		manifest:         &mCopy,
		httpClient:       hc,
		privateAllowlist: privateAllowlist,
		nowFn:            nowFn,
		loopGuard:        newAntiLoopGuard(cfg.AntiLoopTTL, nowFn),
		idemCache:        newWritebackIdemCache(defaultWritebackIdemTTL, nowFn),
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
			Message:   "jira connector ready",
			CheckedAt: c.now(),
		}
	}).HandleConnectorSyncBatch(c.handleSyncBatch).
		HandleConnectorWriteback(c.handleWriteback).
		HandleConnectorIngestWebhook(c.handleIngestWebhook)

	return c, nil
}

func (c *Connector) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn().UTC()
	}
	return time.Now().UTC()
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

func (c *Connector) resolveBaseURL(cfg map[string]any) (string, error) {
	base := strings.TrimSpace(c.cfg.BaseURL)
	if cfg != nil {
		if raw, ok := cfg["base_url"].(string); ok && strings.TrimSpace(raw) != "" {
			base = strings.TrimSpace(raw)
		}
	}
	return validateBaseURL(base, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains, c.privateAllowlist, "jira base_url")
}

func (c *Connector) isCloudMode(cfg map[string]any) bool {
	mode := strings.TrimSpace(c.cfg.DeploymentMode)
	if cfg != nil {
		if raw, ok := cfg["deployment_mode"].(string); ok && strings.TrimSpace(raw) != "" {
			mode = strings.TrimSpace(raw)
		}
	}
	return !strings.EqualFold(mode, "datacenter")
}

func (c *Connector) apiPrefix(cfg map[string]any) string {
	if c.isCloudMode(cfg) {
		return "/rest/api/3"
	}
	return "/rest/api/2"
}

func (c *Connector) authHeader(cfg map[string]any, secrets map[string]string) (string, error) {
	token := strings.TrimSpace(secrets["api_token"])
	if token == "" {
		return "", errors.New("jira api_token is required")
	}
	if !c.isCloudMode(cfg) {
		return "Bearer " + token, nil
	}
	email := strings.TrimSpace(c.cfg.AuthEmail)
	if cfg != nil {
		if raw, ok := cfg["auth_email"].(string); ok && strings.TrimSpace(raw) != "" {
			email = strings.TrimSpace(raw)
		}
	}
	if email == "" {
		return "Bearer " + token, nil
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(email+":"+token)), nil
}

// buildJiraJQL constructs a deterministic incremental JQL query ordered by updated ASC.
func buildJiraJQL(cfg map[string]any, cursor *extsdk.SyncCursor) string {
	var clauses []string

	if keys := stringSliceFromConfig(cfg, "project_keys"); len(keys) > 0 {
		quoted := make([]string, 0, len(keys))
		for _, k := range keys {
			clean := strings.ReplaceAll(strings.TrimSpace(k), `"`, "")
			if clean != "" {
				quoted = append(quoted, `"`+clean+`"`)
			}
		}
		if len(quoted) > 0 {
			clauses = append(clauses, "project in ("+strings.Join(quoted, ", ")+")")
		}
	}

	if cfg != nil {
		if extra, ok := cfg["jql_filter"].(string); ok && strings.TrimSpace(extra) != "" {
			clauses = append(clauses, "("+strings.TrimSpace(extra)+")")
		}
	}

	if cursor != nil && strings.TrimSpace(cursor.Value) != "" {
		ts := strings.TrimSpace(cursor.Value)
		if parsed, ok := parseJiraTimestamp(ts); ok {
			// Jira JQL updated >= expects "YYYY/MM/DD HH:mm" or "YYYY-MM-DD HH:mm"
			ts = parsed.UTC().Format("2006-01-02 15:04")
		}
		ts = strings.ReplaceAll(ts, `"`, "")
		clauses = append(clauses, fmt.Sprintf(`updated >= "%s"`, ts))
	}

	if len(clauses) == 0 {
		return "ORDER BY updated ASC"
	}
	return strings.Join(clauses, " AND ") + " ORDER BY updated ASC"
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
	authHdr, err := c.authHeader(req.Config, secrets)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secrets))
	}

	limit := req.BatchSize
	if limit <= 0 {
		limit = defaultJiraPageSize
	}
	if limit > maxJiraPageSize {
		limit = maxJiraPageSize
	}

	var (
		baseWatermark  string
		pinnedSince    string
		maxUpdated     string
		maxUpdatedTime time.Time
		startAt        int
	)
	params := url.Values{}
	params.Set("maxResults", strconv.Itoa(limit))

	if req.Cursor != nil {
		if req.SyncMode != extsdk.SyncModeFullRefresh {
			baseWatermark = strings.TrimSpace(req.Cursor.Value)
		}
		pageCursor, structured := decodeJiraOpaqueCursor(req.Cursor.OpaqueToken)
		if pageCursor.NextPageToken != "" || pageCursor.UseStartAt {
			if structured {
				pinnedSince = pageCursor.Since
			} else {
				pinnedSince = baseWatermark
			}
			maxUpdated = baseWatermark
			if t, ok := parseJiraTimestamp(maxUpdated); ok {
				maxUpdatedTime = t
			}
			if pageCursor.Max != "" {
				if t, ok := parseJiraTimestamp(pageCursor.Max); ok && (maxUpdatedTime.IsZero() || t.After(maxUpdatedTime)) {
					maxUpdatedTime = t
					maxUpdated = t.UTC().Format(time.RFC3339)
				}
			}
			if pageCursor.NextPageToken != "" {
				params.Set("nextPageToken", pageCursor.NextPageToken)
			} else {
				startAt = pageCursor.StartAt
				params.Set("startAt", strconv.Itoa(startAt))
			}
		} else {
			maxUpdated = baseWatermark
			if t, ok := parseJiraTimestamp(maxUpdated); ok {
				maxUpdatedTime = t
			}
			if baseWatermark != "" {
				pinnedSince = applyJiraLookback(baseWatermark, defaultCursorLookback)
			}
			params.Set("startAt", "0")
		}
	} else {
		params.Set("startAt", "0")
	}

	var jqlCursor *extsdk.SyncCursor
	if pinnedSince != "" {
		jqlCursor = &extsdk.SyncCursor{Value: pinnedSince}
	}
	jql := buildJiraJQL(req.Config, jqlCursor)
	params.Set("jql", jql)

	endpoint := baseURL + c.apiPrefix(req.Config) + "/search?" + params.Encode()
	resp, err := doWithRateLimitRetry(ctx, c.httpClient, func() (*http.Request, error) {
		r, rErr := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if rErr != nil {
			return nil, rErr
		}
		r.Header.Set("Authorization", authHdr)
		r.Header.Set("Accept", "application/json")
		return r, nil
	}, secrets, authHdr)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := readBoundedBody(resp.Body, maxJiraRespBytes)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secrets, authHdr))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("jira search failed (%d): %s", resp.StatusCode, scrubSecrets(string(body), secrets, authHdr))
	}

	var searchResp jiraSearchResponse
	if err := json.Unmarshal(body, &searchResp); err != nil {
		return nil, fmt.Errorf("decode jira search response: %s", scrubSecrets(err.Error(), secrets, authHdr))
	}

	now := c.now()
	sourceTable := firstNonEmpty(req.SourceTable, defaultJiraSourceTable)
	records := make([]extsdk.ProjectedRecord, 0, len(searchResp.Issues))

	for _, issue := range searchResp.Issues {
		rec := mapJiraIssueToProjectedRecord(issue, baseURL, sourceTable, now, req.Config, false)
		records = append(records, rec)
		if t, ok := parseJiraTimestamp(issue.Fields.Updated); ok {
			if maxUpdatedTime.IsZero() || t.After(maxUpdatedTime) {
				maxUpdatedTime = t
				maxUpdated = t.UTC().Format(time.RFC3339)
			}
		}
	}

	hasMore := false
	nextOpaque := ""
	if strings.TrimSpace(searchResp.NextPageToken) != "" {
		hasMore = true
		nextOpaque = encodeJiraOpaqueCursor(jiraOpaqueCursor{
			NextPageToken: strings.TrimSpace(searchResp.NextPageToken),
			Since:         pinnedSince,
			Max:           maxUpdated,
		})
	} else if searchResp.IsLast != nil {
		hasMore = !*searchResp.IsLast
		if hasMore {
			nextOpaque = encodeJiraOpaqueCursor(jiraOpaqueCursor{
				StartAt:    startAt + len(searchResp.Issues),
				UseStartAt: true,
				Since:      pinnedSince,
				Max:        maxUpdated,
			})
		}
	} else if searchResp.Total > 0 && startAt+len(searchResp.Issues) < searchResp.Total {
		hasMore = true
		nextOpaque = encodeJiraOpaqueCursor(jiraOpaqueCursor{
			StartAt:    startAt + len(searchResp.Issues),
			UseStartAt: true,
			Since:      pinnedSince,
			Max:        maxUpdated,
		})
	}

	cursorValue := maxUpdated
	if hasMore {
		// Preserve watermark across pages of the same sync batch so pagination stays consistent.
		cursorValue = baseWatermark
	}

	return &extsdk.SyncBatchResponse{
		Records: records,
		NextCursor: &extsdk.SyncCursor{
			Column:      "updated_at",
			Value:       cursorValue,
			OpaqueToken: nextOpaque,
			UpdatedAt:   now,
		},
		HasMore: hasMore,
		Stats: &extsdk.SyncBatchStats{
			Fetched: len(records),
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

	webhookSecret := strings.TrimSpace(secrets["webhook_secret"])
	if webhookSecret == "" {
		return &extsdk.IngestWebhookResponse{
			Verified: false,
			Rejected: true,
			Reason:   "webhook_secret is not configured (fail-closed)",
		}, nil
	}

	sig := firstNonEmpty(
		headerValueCI(req.Headers, "X-Hub-Signature"),
		headerValueCI(req.Headers, "X-Hub-Signature-256"),
	)
	if !verifyJiraWebhookHMAC(req.RawBody, sig, webhookSecret) {
		return &extsdk.IngestWebhookResponse{
			Verified: false,
			Rejected: true,
			Reason:   "invalid Jira webhook HMAC-SHA256 signature",
		}, nil
	}

	var payload jiraWebhookPayload
	if err := json.Unmarshal(req.RawBody, &payload); err != nil {
		return &extsdk.IngestWebhookResponse{
			Verified: false,
			Rejected: true,
			Reason:   "malformed Jira webhook JSON payload",
		}, nil
	}

	eventType := strings.TrimSpace(payload.WebhookEvent)
	deliveryID := firstNonEmpty(
		req.DeliveryID,
		headerValueCI(req.Headers, "X-Atlassian-Webhook-Identifier"),
		headerValueCI(req.Headers, "X-Request-Id"),
	)

	switch eventType {
	case "jira:issue_created", "jira:issue_updated", "jira:issue_deleted", "comment_created", "comment_updated":
	default:
		return &extsdk.IngestWebhookResponse{
			Verified:   true,
			DeliveryID: deliveryID,
			EventType:  eventType,
			Ignored:    true,
			Reason:     "unsupported Jira webhook event ignored",
		}, nil
	}

	if payload.Issue == nil || firstNonEmpty(payload.Issue.ID, payload.Issue.Key) == "" {
		return &extsdk.IngestWebhookResponse{
			Verified:   true,
			DeliveryID: deliveryID,
			EventType:  eventType,
			Ignored:    true,
			Reason:     "webhook event missing issue payload",
		}, nil
	}

	// TTL + writable-field SHA-256 anti-loop echo suppression (replaces permanent origin tag blackhole).
	if (eventType == "comment_created" || eventType == "comment_updated") && payload.Comment != nil {
		if c.isJiraCommentEcho(payload.Comment, payload.Issue) {
			return &extsdk.IngestWebhookResponse{
				Verified:   true,
				DeliveryID: deliveryID,
				EventType:  eventType,
				Ignored:    true,
				Reason:     "suppressed echo matching recent FDBase writeback (TTL)",
			}, nil
		}
	} else if eventType == "jira:issue_created" || eventType == "jira:issue_updated" {
		if c.isJiraIssueEcho(*payload.Issue) {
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
	sourceTable := firstNonEmpty(req.SourceTable, defaultJiraSourceTable)
	deleted := eventType == "jira:issue_deleted"
	rec := mapJiraIssueToProjectedRecord(*payload.Issue, baseURL, sourceTable, now, req.Config, deleted)

	if (eventType == "comment_created" || eventType == "comment_updated") && payload.Comment != nil {
		identityMap := stringMapFromConfig(req.Config, "identity_map")
		rec.Data["last_comment"] = map[string]any{
			"id":        strings.TrimSpace(payload.Comment.ID),
			"body_md":   extractJiraText(payload.Comment.Body),
			"author_id": mapJiraUserIdentity(payload.Comment.Author, identityMap),
			"created":   strings.TrimSpace(payload.Comment.Created),
			"updated":   strings.TrimSpace(payload.Comment.Updated),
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

func (c *Connector) recordJiraIssueWriteback(issue jiraIssue) {
	if c.loopGuard == nil {
		return
	}
	h := computeJiraIssueLoopHash(issue)
	if id := strings.TrimSpace(issue.ID); id != "" {
		c.loopGuard.Record("issue:"+id, h)
	}
	if key := strings.TrimSpace(issue.Key); key != "" {
		c.loopGuard.Record("issue_key:"+strings.ToUpper(key), h)
	}
}

func (c *Connector) isJiraIssueEcho(issue jiraIssue) bool {
	if c.loopGuard == nil {
		return false
	}
	h := computeJiraIssueLoopHash(issue)
	if id := strings.TrimSpace(issue.ID); id != "" && c.loopGuard.IsSuppressed("issue:"+id, h) {
		return true
	}
	if key := strings.TrimSpace(issue.Key); key != "" && c.loopGuard.IsSuppressed("issue_key:"+strings.ToUpper(key), h) {
		return true
	}
	return false
}

func (c *Connector) recordJiraCommentWriteback(commentID, issueRef, body string) {
	if c.loopGuard == nil {
		return
	}
	h := computeJiraCommentLoopHash(body)
	if cid := strings.TrimSpace(commentID); cid != "" {
		c.loopGuard.Record("comment:"+cid, h)
	}
	if ref := strings.TrimSpace(issueRef); ref != "" {
		c.loopGuard.Record("comment_issue:"+strings.ToUpper(ref), h)
	}
}

func (c *Connector) isJiraCommentEcho(comment *jiraComment, issue *jiraIssue) bool {
	if c.loopGuard == nil || comment == nil {
		return false
	}
	h := computeJiraCommentLoopHash(extractJiraText(comment.Body))
	if cid := strings.TrimSpace(comment.ID); cid != "" && c.loopGuard.IsSuppressed("comment:"+cid, h) {
		return true
	}
	if issue != nil {
		if id := strings.TrimSpace(issue.ID); id != "" && c.loopGuard.IsSuppressed("comment_issue:"+strings.ToUpper(id), h) {
			return true
		}
		if key := strings.TrimSpace(issue.Key); key != "" && c.loopGuard.IsSuppressed("comment_issue:"+strings.ToUpper(key), h) {
			return true
		}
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
	authHdr, err := c.authHeader(cfg, secrets)
	if err != nil {
		return failedWriteback(req, "UNAUTHORIZED", scrubSecrets(err.Error(), secrets), false), nil
	}

	var resp *extsdk.WritebackResponse
	switch strings.TrimSpace(req.Operation) {
	case "create_issue":
		resp = c.wbCreateIssue(ctx, baseURL, authHdr, cfg, req, secrets)
	case "update_issue":
		resp = c.wbUpdateIssue(ctx, baseURL, authHdr, cfg, req, secrets)
	case "transition_issue":
		resp = c.wbTransitionIssue(ctx, baseURL, authHdr, cfg, req, secrets)
	case "link_issue":
		resp = c.wbLinkIssue(ctx, baseURL, authHdr, cfg, req, secrets)
	case "add_comment":
		resp = c.wbAddComment(ctx, baseURL, authHdr, cfg, req, secrets)
	default:
		return failedWriteback(req, "UNSUPPORTED_OPERATION", fmt.Sprintf("unsupported jira writeback operation %q", req.Operation), false), nil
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
	for _, k := range []string{"base_url", "deployment_mode", "auth_email", "status_mappings", "identity_map"} {
		if v, exists := payload[k]; exists {
			out[k] = v
		}
	}
	return out
}

func (c *Connector) fetchJiraIssue(
	ctx context.Context,
	baseURL, authHdr string,
	cfg map[string]any,
	issueRef string,
	secrets map[string]string,
) (*jiraIssue, int, error) {
	endpoint := baseURL + c.apiPrefix(cfg) + "/issue/" + url.PathEscape(issueRef)
	resp, err := doWithRateLimitRetry(ctx, c.httpClient, func() (*http.Request, error) {
		r, rErr := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if rErr != nil {
			return nil, rErr
		}
		r.Header.Set("Authorization", authHdr)
		r.Header.Set("Accept", "application/json")
		return r, nil
	}, secrets, authHdr)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	body, err := readBoundedBody(resp.Body, maxJiraRespBytes)
	if err != nil {
		return nil, resp.StatusCode, errors.New(scrubSecrets(err.Error(), secrets, authHdr))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, fmt.Errorf("jira get issue failed (%d): %s", resp.StatusCode, scrubSecrets(string(body), secrets, authHdr))
	}
	var issue jiraIssue
	if err := json.Unmarshal(body, &issue); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("decode jira issue: %s", scrubSecrets(err.Error(), secrets, authHdr))
	}
	return &issue, resp.StatusCode, nil
}

func (c *Connector) checkOptimisticETag(
	ctx context.Context,
	baseURL, authHdr string,
	cfg map[string]any,
	issueRef string,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) (*extsdk.WritebackResponse, error) {
	wantETag := firstNonEmpty(req.IfMatchETag, payloadString(req.Payload, "if_match_etag"), payloadString(req.Payload, "expected_etag"))
	if wantETag == "" {
		return nil, nil
	}
	cur, statusCode, err := c.fetchJiraIssue(ctx, baseURL, authHdr, cfg, issueRef, secrets)
	if err != nil {
		return failedWriteback(req, "FETCH_FAILED", scrubSecrets(err.Error(), secrets, authHdr), statusCode >= 500 || statusCode == http.StatusTooManyRequests), nil
	}
	curETag := computeJiraETag(*cur)
	if curETag != wantETag {
		return &extsdk.WritebackResponse{
			RequestID:   req.RequestID,
			Status:      extsdk.WritebackStatusFailed,
			ExternalRef: firstNonEmpty(cur.ID, cur.Key),
			NewETag:     curETag,
			OriginTag:   req.OriginTag,
			ErrorCode:   "CONFLICT_STALE_ETAG",
			Message:     fmt.Sprintf("stale source_etag: expected %q, current remote is %q", wantETag, curETag),
			Retryable:   false,
			CompletedAt: time.Now().UTC(),
		}, nil
	}
	return nil, nil
}

func (c *Connector) wbCreateIssue(
	ctx context.Context,
	baseURL, authHdr string,
	cfg map[string]any,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) *extsdk.WritebackResponse {
	projectKey := firstNonEmpty(payloadString(req.Payload, "project_key"), payloadString(req.Payload, "board_ref"))
	summary := firstNonEmpty(payloadString(req.Payload, "summary"), payloadString(req.Payload, "title"))
	if projectKey == "" || summary == "" {
		return failedWriteback(req, "INVALID_PARAMS", "create_issue requires project_key and summary/title", false)
	}
	issueType := firstNonEmpty(payloadString(req.Payload, "issue_type"), payloadString(req.Payload, "kind"), "Task")
	cloud := c.isCloudMode(cfg)

	fields := map[string]any{
		"project":   map[string]any{"key": projectKey},
		"issuetype": map[string]any{"name": issueType},
		"summary":   summary,
	}
	desc := firstNonEmpty(payloadString(req.Payload, "description"), payloadString(req.Payload, "description_md"))
	if desc != "" {
		fields["description"] = buildJiraDocBody(desc, cloud)
	}
	if prio := payloadString(req.Payload, "priority"); prio != "" {
		fields["priority"] = map[string]any{"name": mapCanonicalPriorityToJira(prio)}
	}
	if due := payloadString(req.Payload, "due_date"); due != "" {
		fields["duedate"] = due
	}
	if assignee := payloadString(req.Payload, "assignee_account_id"); assignee != "" {
		if cloud {
			fields["assignee"] = map[string]any{"accountId": assignee}
		} else {
			fields["assignee"] = map[string]any{"name": assignee}
		}
	}
	if labels := stringSliceFromConfig(req.Payload, "labels"); len(labels) > 0 {
		fields["labels"] = labels
	}
	if extra, ok := req.Payload["custom_fields"].(map[string]any); ok {
		for k, v := range extra {
			if strings.HasPrefix(k, "customfield_") {
				fields[k] = v
			}
		}
	}

	reqBody := map[string]any{"fields": fields}
	rawBody, _ := json.Marshal(reqBody)
	endpoint := baseURL + c.apiPrefix(cfg) + "/issue"

	resp, err := doWithRateLimitRetry(ctx, c.httpClient, func() (*http.Request, error) {
		r, rErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
		if rErr != nil {
			return nil, rErr
		}
		r.Header.Set("Authorization", authHdr)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		if req.OriginTag != "" {
			r.Header.Set("X-FDBase-Origin-Tag", req.OriginTag)
		}
		return r, nil
	}, secrets, authHdr)
	if err != nil {
		return failedWriteback(req, "UPSTREAM_ERROR", err.Error(), true)
	}
	defer resp.Body.Close()

	body, err := readBoundedBody(resp.Body, maxJiraRespBytes)
	if err != nil {
		return failedWriteback(req, "UPSTREAM_ERROR", scrubSecrets(err.Error(), secrets, authHdr), true)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return failedWriteback(req, "UPSTREAM_REJECTED", fmt.Sprintf("jira create_issue failed (%d): %s", resp.StatusCode, scrubSecrets(string(body), secrets, authHdr)), resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests)
	}

	var created struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		return failedWriteback(req, "DECODE_ERROR", scrubSecrets(err.Error(), secrets, authHdr), false)
	}

	now := c.now()
	ref := firstNonEmpty(created.ID, created.Key)
	newETag := ""
	var updatedData map[string]any
	if fresh, _, fErr := c.fetchJiraIssue(ctx, baseURL, authHdr, cfg, ref, secrets); fErr == nil && fresh != nil {
		c.recordJiraIssueWriteback(*fresh)
		rec := mapJiraIssueToProjectedRecord(*fresh, baseURL, defaultJiraSourceTable, now, cfg, false)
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
			"source_pk":    created.ID,
			"external_key": created.Key,
			"source_etag":  newETag,
		},
		UpdatedData: updatedData,
		CompletedAt: now,
	}
}

func (c *Connector) wbUpdateIssue(
	ctx context.Context,
	baseURL, authHdr string,
	cfg map[string]any,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) *extsdk.WritebackResponse {
	issueRef := firstNonEmpty(payloadString(req.Payload, "source_pk"), payloadString(req.Payload, "issue_id"), payloadString(req.Payload, "issue_key"))
	if issueRef == "" {
		return failedWriteback(req, "INVALID_PARAMS", "update_issue requires source_pk/issue_id or issue_key", false)
	}

	if conflictResp, _ := c.checkOptimisticETag(ctx, baseURL, authHdr, cfg, issueRef, req, secrets); conflictResp != nil {
		return conflictResp
	}

	cloud := c.isCloudMode(cfg)
	fields := make(map[string]any)
	if summary := firstNonEmpty(payloadString(req.Payload, "summary"), payloadString(req.Payload, "title")); summary != "" {
		fields["summary"] = summary
	}
	if desc := firstNonEmpty(payloadString(req.Payload, "description"), payloadString(req.Payload, "description_md")); desc != "" {
		fields["description"] = buildJiraDocBody(desc, cloud)
	}
	if prio := firstNonEmpty(payloadString(req.Payload, "priority"), payloadString(req.Payload, "target_priority")); prio != "" {
		fields["priority"] = map[string]any{"name": mapCanonicalPriorityToJira(prio)}
	}
	if due := payloadString(req.Payload, "due_date"); due != "" {
		fields["duedate"] = due
	}
	if assignee := payloadString(req.Payload, "assignee_account_id"); assignee != "" {
		if cloud {
			fields["assignee"] = map[string]any{"accountId": assignee}
		} else {
			fields["assignee"] = map[string]any{"name": assignee}
		}
	}
	if labels := stringSliceFromConfig(req.Payload, "labels"); len(labels) > 0 {
		fields["labels"] = labels
	}
	if extra, ok := req.Payload["custom_fields"].(map[string]any); ok {
		for k, v := range extra {
			if strings.HasPrefix(k, "customfield_") {
				fields[k] = v
			}
		}
	}

	if len(fields) > 0 {
		rawBody, _ := json.Marshal(map[string]any{"fields": fields})
		endpoint := baseURL + c.apiPrefix(cfg) + "/issue/" + url.PathEscape(issueRef)
		resp, err := doWithRateLimitRetry(ctx, c.httpClient, func() (*http.Request, error) {
			r, rErr := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(rawBody))
			if rErr != nil {
				return nil, rErr
			}
			r.Header.Set("Authorization", authHdr)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json")
			if req.OriginTag != "" {
				r.Header.Set("X-FDBase-Origin-Tag", req.OriginTag)
			}
			return r, nil
		}, secrets, authHdr)
		if err != nil {
			return failedWriteback(req, "UPSTREAM_ERROR", err.Error(), true)
		}
		body, rErr := readBoundedBody(resp.Body, maxJiraRespBytes)
		_ = resp.Body.Close()
		if rErr != nil {
			return failedWriteback(req, "UPSTREAM_ERROR", scrubSecrets(rErr.Error(), secrets, authHdr), true)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return failedWriteback(req, "UPSTREAM_REJECTED", fmt.Sprintf("jira update_issue failed (%d): %s", resp.StatusCode, scrubSecrets(string(body), secrets, authHdr)), resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests)
		}
	}

	// If status transition was requested alongside update_issue, strictly run transition probing.
	if firstNonEmpty(payloadString(req.Payload, "transition_id"), payloadString(req.Payload, "target_status"), payloadString(req.Payload, "status_category"), payloadString(req.Payload, "target_status_category")) != "" {
		trReq := req
		trReq.IfMatchETag = "" // ETag was already verified before PUT
		trResp := c.wbTransitionIssue(ctx, baseURL, authHdr, cfg, trReq, secrets)
		if trResp.Status != extsdk.WritebackStatusSucceeded {
			return trResp
		}
	}

	if comment := payloadString(req.Payload, "comment"); comment != "" {
		cReq := req
		cReq.Payload = map[string]any{
			"source_pk": issueRef,
			"body":      comment,
		}
		cResp := c.wbAddComment(ctx, baseURL, authHdr, cfg, cReq, secrets)
		if cResp.Status != extsdk.WritebackStatusSucceeded {
			return cResp
		}
	}

	now := c.now()
	fresh, statusCode, err := c.fetchJiraIssue(ctx, baseURL, authHdr, cfg, issueRef, secrets)
	if err != nil {
		return failedWriteback(req, "FETCH_AFTER_WRITE_FAILED", scrubSecrets(err.Error(), secrets, authHdr), statusCode >= 500)
	}
	c.recordJiraIssueWriteback(*fresh)
	rec := mapJiraIssueToProjectedRecord(*fresh, baseURL, defaultJiraSourceTable, now, cfg, false)
	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: rec.SourcePK,
		NewETag:     rec.Lineage.SourceETag,
		OriginTag:   req.OriginTag,
		Result: map[string]any{
			"source_pk":    rec.SourcePK,
			"external_key": fresh.Key,
			"source_etag":  rec.Lineage.SourceETag,
		},
		UpdatedData: rec.Data,
		CompletedAt: now,
	}
}

// wbTransitionIssue enforces Jira's directed state machine:
// 1) Probes GET /rest/api/{v}/issue/{id}/transitions?expand=transitions.fields
// 2) Rejects illegal transitions before any POST
// 3) Validates all required transition fields before any POST
// 4) Executes POST /rest/api/{v}/issue/{id}/transitions and returns fresh source_etag
func (c *Connector) wbTransitionIssue(
	ctx context.Context,
	baseURL, authHdr string,
	cfg map[string]any,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) *extsdk.WritebackResponse {
	issueRef := firstNonEmpty(payloadString(req.Payload, "source_pk"), payloadString(req.Payload, "issue_id"), payloadString(req.Payload, "issue_key"))
	if issueRef == "" {
		return failedWriteback(req, "INVALID_PARAMS", "transition_issue requires source_pk/issue_id or issue_key", false)
	}
	transitionID := payloadString(req.Payload, "transition_id")
	targetStatus := payloadString(req.Payload, "target_status")
	targetCat := firstNonEmpty(payloadString(req.Payload, "target_status_category"), payloadString(req.Payload, "status_category"))
	if transitionID == "" && targetStatus == "" && targetCat == "" {
		return failedWriteback(req, "INVALID_PARAMS", "transition_issue requires transition_id, target_status, or target_status_category", false)
	}

	if conflictResp, _ := c.checkOptimisticETag(ctx, baseURL, authHdr, cfg, issueRef, req, secrets); conflictResp != nil {
		return conflictResp
	}

	// Step 1: Mandatory probe of legal transitions and their required fields.
	probeURL := baseURL + c.apiPrefix(cfg) + "/issue/" + url.PathEscape(issueRef) + "/transitions?expand=transitions.fields"
	probeResp, err := doWithRateLimitRetry(ctx, c.httpClient, func() (*http.Request, error) {
		r, rErr := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
		if rErr != nil {
			return nil, rErr
		}
		r.Header.Set("Authorization", authHdr)
		r.Header.Set("Accept", "application/json")
		return r, nil
	}, secrets, authHdr)
	if err != nil {
		return failedWriteback(req, "TRANSITION_PROBE_ERROR", err.Error(), true)
	}
	probeBody, err := readBoundedBody(probeResp.Body, maxJiraRespBytes)
	_ = probeResp.Body.Close()
	if err != nil {
		return failedWriteback(req, "TRANSITION_PROBE_ERROR", scrubSecrets(err.Error(), secrets, authHdr), true)
	}
	if probeResp.StatusCode < 200 || probeResp.StatusCode >= 300 {
		return failedWriteback(req, "TRANSITION_PROBE_REJECTED", fmt.Sprintf("jira transitions probe failed (%d): %s", probeResp.StatusCode, scrubSecrets(string(probeBody), secrets, authHdr)), probeResp.StatusCode >= 500 || probeResp.StatusCode == http.StatusTooManyRequests)
	}

	var trList jiraTransitionsResponse
	if err := json.Unmarshal(probeBody, &trList); err != nil {
		return failedWriteback(req, "DECODE_ERROR", scrubSecrets(err.Error(), secrets, authHdr), false)
	}

	customStatusMap := stringMapFromConfig(cfg, "status_mappings")
	matched, allowed := selectJiraTransition(trList.Transitions, transitionID, targetStatus, targetCat, customStatusMap)
	if matched == nil {
		resp := failedWriteback(
			req,
			"INVALID_TRANSITION",
			fmt.Sprintf("illegal Jira transition to (id=%q status=%q category=%q); allowed transitions: [%s]", transitionID, targetStatus, targetCat, strings.Join(allowed, ", ")),
			false,
		)
		resp.Result = map[string]any{"allowed_transitions": allowed}
		return resp
	}

	// Step 2: Validate required transition fields before executing POST.
	providedFields := make(map[string]any)
	if rawFields, ok := req.Payload["fields"].(map[string]any); ok {
		for k, v := range rawFields {
			providedFields[k] = v
		}
	}
	if res := payloadString(req.Payload, "resolution"); res != "" {
		if _, exists := providedFields["resolution"]; !exists {
			providedFields["resolution"] = map[string]any{"name": res}
		}
	}
	if missing := validateRequiredTransitionFields(*matched, providedFields); len(missing) > 0 {
		resp := failedWriteback(
			req,
			"MISSING_REQUIRED_TRANSITION_FIELDS",
			fmt.Sprintf("Jira transition %q (%s -> %s) requires missing fields: %s", matched.ID, matched.Name, matched.To.Name, strings.Join(missing, ", ")),
			false,
		)
		resp.Result = map[string]any{
			"transition_id":  matched.ID,
			"missing_fields": missing,
		}
		return resp
	}

	// Step 3: Execute verified transition.
	execBody := map[string]any{
		"transition": map[string]any{"id": matched.ID},
	}
	if len(providedFields) > 0 {
		execBody["fields"] = providedFields
	}
	comment := payloadString(req.Payload, "comment")
	if comment != "" {
		execBody["update"] = map[string]any{
			"comment": []map[string]any{
				{"add": map[string]any{"body": buildJiraDocBody(comment, c.isCloudMode(cfg))}},
			},
		}
	}

	rawExec, _ := json.Marshal(execBody)
	execURL := baseURL + c.apiPrefix(cfg) + "/issue/" + url.PathEscape(issueRef) + "/transitions"
	execResp, err := doWithRateLimitRetry(ctx, c.httpClient, func() (*http.Request, error) {
		r, rErr := http.NewRequestWithContext(ctx, http.MethodPost, execURL, bytes.NewReader(rawExec))
		if rErr != nil {
			return nil, rErr
		}
		r.Header.Set("Authorization", authHdr)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		if req.OriginTag != "" {
			r.Header.Set("X-FDBase-Origin-Tag", req.OriginTag)
		}
		return r, nil
	}, secrets, authHdr)
	if err != nil {
		return failedWriteback(req, "UPSTREAM_ERROR", err.Error(), true)
	}
	body, err := readBoundedBody(execResp.Body, maxJiraRespBytes)
	_ = execResp.Body.Close()
	if err != nil {
		return failedWriteback(req, "UPSTREAM_ERROR", scrubSecrets(err.Error(), secrets, authHdr), true)
	}
	if execResp.StatusCode < 200 || execResp.StatusCode >= 300 {
		return failedWriteback(req, "UPSTREAM_REJECTED", fmt.Sprintf("jira transition_issue failed (%d): %s", execResp.StatusCode, scrubSecrets(string(body), secrets, authHdr)), execResp.StatusCode >= 500 || execResp.StatusCode == http.StatusTooManyRequests)
	}

	now := c.now()
	fresh, statusCode, err := c.fetchJiraIssue(ctx, baseURL, authHdr, cfg, issueRef, secrets)
	if err != nil {
		return failedWriteback(req, "FETCH_AFTER_WRITE_FAILED", scrubSecrets(err.Error(), secrets, authHdr), statusCode >= 500)
	}
	c.recordJiraIssueWriteback(*fresh)
	if comment != "" {
		c.recordJiraCommentWriteback("", issueRef, comment)
	}
	rec := mapJiraIssueToProjectedRecord(*fresh, baseURL, defaultJiraSourceTable, now, cfg, false)
	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: rec.SourcePK,
		NewETag:     rec.Lineage.SourceETag,
		OriginTag:   req.OriginTag,
		Result: map[string]any{
			"source_pk":     rec.SourcePK,
			"external_key":  fresh.Key,
			"transition_id": matched.ID,
			"to_status":     matched.To.Name,
			"source_etag":   rec.Lineage.SourceETag,
		},
		UpdatedData: rec.Data,
		CompletedAt: now,
	}
}

func (c *Connector) wbLinkIssue(
	ctx context.Context,
	baseURL, authHdr string,
	cfg map[string]any,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) *extsdk.WritebackResponse {
	inwardKey := firstNonEmpty(payloadString(req.Payload, "inward_issue_key"), payloadString(req.Payload, "from_issue_key"))
	outwardKey := firstNonEmpty(payloadString(req.Payload, "outward_issue_key"), payloadString(req.Payload, "to_issue_key"))
	if inwardKey == "" || outwardKey == "" {
		return failedWriteback(req, "INVALID_PARAMS", "link_issue requires inward_issue_key and outward_issue_key", false)
	}
	linkType := firstNonEmpty(payloadString(req.Payload, "link_type"), mapLinkRelationToJira(payloadString(req.Payload, "relation")), "Blocks")

	bodyObj := map[string]any{
		"type":         map[string]any{"name": linkType},
		"inwardIssue":  map[string]any{"key": inwardKey},
		"outwardIssue": map[string]any{"key": outwardKey},
	}
	if comment := payloadString(req.Payload, "comment"); comment != "" {
		bodyObj["comment"] = map[string]any{
			"body": buildJiraDocBody(comment, c.isCloudMode(cfg)),
		}
	}

	rawBody, _ := json.Marshal(bodyObj)
	endpoint := baseURL + c.apiPrefix(cfg) + "/issueLink"
	resp, err := doWithRateLimitRetry(ctx, c.httpClient, func() (*http.Request, error) {
		r, rErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
		if rErr != nil {
			return nil, rErr
		}
		r.Header.Set("Authorization", authHdr)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		if req.OriginTag != "" {
			r.Header.Set("X-FDBase-Origin-Tag", req.OriginTag)
		}
		return r, nil
	}, secrets, authHdr)
	if err != nil {
		return failedWriteback(req, "UPSTREAM_ERROR", err.Error(), true)
	}
	body, err := readBoundedBody(resp.Body, maxJiraRespBytes)
	_ = resp.Body.Close()
	if err != nil {
		return failedWriteback(req, "UPSTREAM_ERROR", scrubSecrets(err.Error(), secrets, authHdr), true)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return failedWriteback(req, "UPSTREAM_REJECTED", fmt.Sprintf("jira link_issue failed (%d): %s", resp.StatusCode, scrubSecrets(string(body), secrets, authHdr)), resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests)
	}

	now := time.Now().UTC()
	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: inwardKey + "->" + outwardKey,
		OriginTag:   req.OriginTag,
		Result: map[string]any{
			"inward_issue_key":  inwardKey,
			"outward_issue_key": outwardKey,
			"link_type":         linkType,
		},
		CompletedAt: now,
	}
}

func (c *Connector) wbAddComment(
	ctx context.Context,
	baseURL, authHdr string,
	cfg map[string]any,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) *extsdk.WritebackResponse {
	issueRef := firstNonEmpty(payloadString(req.Payload, "source_pk"), payloadString(req.Payload, "issue_id"), payloadString(req.Payload, "issue_key"))
	text := firstNonEmpty(payloadString(req.Payload, "body"), payloadString(req.Payload, "body_md"), payloadString(req.Payload, "comment"))
	if issueRef == "" || text == "" {
		return failedWriteback(req, "INVALID_PARAMS", "add_comment requires source_pk/issue_key and body", false)
	}

	bodyObj := map[string]any{
		"body": buildJiraDocBody(text, c.isCloudMode(cfg)),
	}
	rawBody, _ := json.Marshal(bodyObj)
	endpoint := baseURL + c.apiPrefix(cfg) + "/issue/" + url.PathEscape(issueRef) + "/comment"
	resp, err := doWithRateLimitRetry(ctx, c.httpClient, func() (*http.Request, error) {
		r, rErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
		if rErr != nil {
			return nil, rErr
		}
		r.Header.Set("Authorization", authHdr)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		if req.OriginTag != "" {
			r.Header.Set("X-FDBase-Origin-Tag", req.OriginTag)
		}
		return r, nil
	}, secrets, authHdr)
	if err != nil {
		return failedWriteback(req, "UPSTREAM_ERROR", err.Error(), true)
	}
	body, err := readBoundedBody(resp.Body, maxJiraRespBytes)
	_ = resp.Body.Close()
	if err != nil {
		return failedWriteback(req, "UPSTREAM_ERROR", scrubSecrets(err.Error(), secrets, authHdr), true)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return failedWriteback(req, "UPSTREAM_REJECTED", fmt.Sprintf("jira add_comment failed (%d): %s", resp.StatusCode, scrubSecrets(string(body), secrets, authHdr)), resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests)
	}

	var created jiraComment
	_ = json.Unmarshal(body, &created)
	now := c.now()
	c.recordJiraCommentWriteback(created.ID, issueRef, text)
	newETag := ""
	if fresh, _, fErr := c.fetchJiraIssue(ctx, baseURL, authHdr, cfg, issueRef, secrets); fErr == nil && fresh != nil {
		newETag = computeJiraETag(*fresh)
		if fresh.Key != "" {
			c.recordJiraCommentWriteback(created.ID, fresh.Key, text)
		}
	}

	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: firstNonEmpty(created.ID, issueRef),
		NewETag:     newETag,
		OriginTag:   req.OriginTag,
		Result: map[string]any{
			"comment_id":  created.ID,
			"issue_ref":   issueRef,
			"source_etag": newETag,
		},
		CompletedAt: now,
	}
}

func mapLinkRelationToJira(rel string) string {
	switch strings.ToLower(strings.TrimSpace(rel)) {
	case "blocks":
		return "Blocks"
	case "relates_to", "relates":
		return "Relates"
	case "duplicates":
		return "Duplicate"
	default:
		return ""
	}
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
