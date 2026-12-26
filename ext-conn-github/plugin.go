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

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultGitHubSlug     = "ext-conn-github"
	defaultGitHubBaseURL  = "https://api.github.com"
	capDataConnectorV1    = "cap.data.connector/v1"
	githubAPIVersion      = "2022-11-28"
	maxGitHubRespBytes    = 4 << 20
	defaultCursorLookback = 5 * time.Second
)

type githubOpaqueCursor struct {
	NextURL string `json:"next_url"`
	Since   string `json:"since,omitempty"`
	Max     string `json:"max,omitempty"`
}

func encodeGitHubOpaqueCursor(c githubOpaqueCursor) string {
	raw, err := json.Marshal(c)
	if err != nil {
		return c.NextURL
	}
	return string(raw)
}

func decodeGitHubOpaqueCursor(raw string) (githubOpaqueCursor, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return githubOpaqueCursor{}, false
	}
	if strings.HasPrefix(trimmed, "{") {
		var parsed githubOpaqueCursor
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil && strings.TrimSpace(parsed.NextURL) != "" {
			parsed.NextURL = strings.TrimSpace(parsed.NextURL)
			parsed.Since = strings.TrimSpace(parsed.Since)
			parsed.Max = strings.TrimSpace(parsed.Max)
			return parsed, true
		}
	}
	return githubOpaqueCursor{NextURL: trimmed}, false
}

func applyLookbackRFC3339(raw string, lookback time.Duration) string {
	s := strings.TrimSpace(raw)
	if s == "" || lookback <= 0 {
		return s
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			rewound := t.UTC().Add(-lookback)
			if rewound.Nanosecond() == 0 {
				return rewound.Format(time.RFC3339)
			}
			return rewound.Format(time.RFC3339Nano)
		}
	}
	return s
}

func isNewerTimestamp(candidate, current string) bool {
	c := strings.TrimSpace(candidate)
	cur := strings.TrimSpace(current)
	if c == "" {
		return false
	}
	if cur == "" {
		return true
	}
	tc, errC := time.Parse(time.RFC3339Nano, c)
	tCur, errCur := time.Parse(time.RFC3339Nano, cur)
	if errC == nil && errCur == nil {
		return tc.After(tCur)
	}
	return c > cur
}

// Config configures the GitHub Issues & Projects v2 Tier C bidirectional connector.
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
	AllowedGHEHosts   []string
	Now               func() time.Time
	AntiLoopTTL       time.Duration
}

// Connector implements cap.data.connector/v1 for GitHub Issues & Projects v2 over ext/wire v2.
type Connector struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client
	nowFn      func() time.Time
	loopGuard  *antiLoopGuard
	idemCache  *writebackIdemCache
}

// NewConnector builds a configured GitHub bidirectional connector sidecar.
func NewConnector(cfg Config) (*Connector, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded github manifest: %w", err)
	}
	if err := validateDataConnectorManifest(m, capDataConnectorV1); err != nil {
		return nil, fmt.Errorf("validate github connector manifest: %w", err)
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
		cfg.BaseURL = defaultGitHubBaseURL
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	egress := append([]string(nil), m.Permissions.EgressDomains...)
	egress = append(egress, cfg.AllowedGHEHosts...)
	hc := newHardenedHTTPClient(cfg.AllowCustomBase, egress, cfg.HTTPClient)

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
		nowFn:      nowFn,
		loopGuard:  newAntiLoopGuard(cfg.AntiLoopTTL, nowFn),
		idemCache:  newWritebackIdemCache(defaultWritebackIdemTTL, nowFn),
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
		},
	})

	c.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   "github connector ready",
			CheckedAt: c.nowFn(),
		}
	}).HandleConnectorSyncBatch(c.handleSyncBatch).
		HandleConnectorWriteback(c.handleWriteback).
		HandleConnectorIngestWebhook(c.handleIngestWebhook)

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

func (c *Connector) resolveBaseURL(cfg map[string]any) (string, error) {
	raw := c.cfg.BaseURL
	if ghe := configString(cfg, "ghe_base_url"); ghe != "" {
		raw = ghe
	}
	egress := append([]string(nil), c.manifest.Permissions.EgressDomains...)
	egress = append(egress, c.cfg.AllowedGHEHosts...)
	return validateBaseURL(raw, c.cfg.AllowCustomBase, egress, "github base URL")
}

func resolveGitHubOwnerRepo(cfg, payload map[string]any) (string, string, error) {
	owner := configString(payload, "owner")
	repo := configString(payload, "repo")
	if owner == "" {
		owner = configString(cfg, "owner")
	}
	if repo == "" {
		repo = configString(cfg, "repo")
	}
	if owner == "" || repo == "" {
		full := configString(payload, "repository")
		if full == "" {
			full = configString(cfg, "repository")
		}
		if parts := strings.Split(full, "/"); len(parts) == 2 {
			if owner == "" {
				owner = strings.TrimSpace(parts[0])
			}
			if repo == "" {
				repo = strings.TrimSpace(parts[1])
			}
		}
	}
	if owner == "" || repo == "" {
		return "", "", errors.New("github owner and repo are required")
	}
	if strings.ContainsAny(owner, "/\\?# ") || strings.ContainsAny(repo, "/\\?# ") {
		return "", "", errors.New("github owner and repo contain invalid path characters")
	}
	return owner, repo, nil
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

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	token := strings.TrimSpace(secrets["github_token"])
	if token == "" {
		return nil, errors.New("github_token secret is required")
	}
	baseURL, err := c.resolveBaseURL(req.Config)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secrets))
	}
	owner, repo, err := resolveGitHubOwnerRepo(req.Config, nil)
	if err != nil {
		return nil, err
	}

	batchSize := req.BatchSize
	if batchSize <= 0 || batchSize > 100 {
		batchSize = 50
	}

	var (
		targetURL     string
		prevNextURL   string
		baseWatermark string
		pinnedSince   string
		maxUpdated    string
	)
	if req.Cursor != nil {
		if req.SyncMode != extsdk.SyncModeFullRefresh {
			baseWatermark = strings.TrimSpace(req.Cursor.Value)
		}
		pageCursor, structured := decodeGitHubOpaqueCursor(req.Cursor.OpaqueToken)
		prevNextURL = pageCursor.NextURL
		if prevNextURL != "" {
			if structured {
				pinnedSince = pageCursor.Since
			} else {
				pinnedSince = baseWatermark
			}
			maxUpdated = baseWatermark
			if isNewerTimestamp(pageCursor.Max, maxUpdated) {
				maxUpdated = pageCursor.Max
			}
		} else {
			maxUpdated = baseWatermark
			if baseWatermark != "" {
				pinnedSince = applyLookbackRFC3339(baseWatermark, defaultCursorLookback)
			}
		}
	}
	if prevNextURL != "" {
		validated, vErr := validateSameOriginNextURL(prevNextURL, baseURL)
		if vErr != nil {
			return nil, errors.New(scrubSecrets(vErr.Error(), secrets))
		}
		targetURL = validated
	} else {
		q := url.Values{}
		q.Set("state", "all")
		q.Set("sort", "updated")
		q.Set("direction", "asc")
		q.Set("per_page", strconv.Itoa(batchSize))
		if pinnedSince != "" {
			q.Set("since", pinnedSince)
		}
		targetURL = fmt.Sprintf("%s/repos/%s/%s/issues?%s", baseURL, url.PathEscape(owner), url.PathEscape(repo), q.Encode())
	}

	var issues []githubIssue
	headers, statusCode, err := c.doGitHubJSON(ctx, http.MethodGet, targetURL, token, nil, nil, &issues, secrets)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("github list issues HTTP %d", statusCode)
	}

	includePRs := configBool(req.Config, "include_pull_requests")
	now := c.nowFn()
	records := make([]extsdk.ProjectedRecord, 0, len(issues))

	for _, iss := range issues {
		if iss.PullRequest != nil && !includePRs {
			if isNewerTimestamp(iss.UpdatedAt, maxUpdated) {
				maxUpdated = iss.UpdatedAt
			}
			continue
		}
		rec := mapGitHubIssueToProjectedRecord(iss, owner, repo, req.SourceTable, "", req.Config, now, false)
		if rec.SourcePK == "" {
			continue
		}
		records = append(records, rec)
		if isNewerTimestamp(iss.UpdatedAt, maxUpdated) {
			maxUpdated = iss.UpdatedAt
		}
	}

	nextLink := parseNextLinkURL(headers.Get("Link"))
	hasMore := false
	nextOpaque := ""
	nextCursorValue := maxUpdated
	if nextLink != "" {
		if safeNext, vErr := validateSameOriginNextURL(nextLink, baseURL); vErr == nil && safeNext != prevNextURL {
			hasMore = true
			nextCursorValue = baseWatermark
			nextOpaque = encodeGitHubOpaqueCursor(githubOpaqueCursor{
				NextURL: safeNext,
				Since:   pinnedSince,
				Max:     maxUpdated,
			})
		}
	}

	nextCursor := &extsdk.SyncCursor{
		Column:      "updated_at",
		Value:       nextCursorValue,
		OpaqueToken: nextOpaque,
		UpdatedAt:   now,
	}

	return &extsdk.SyncBatchResponse{
		Records:    records,
		NextCursor: nextCursor,
		HasMore:    hasMore,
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

	secret := strings.TrimSpace(secrets["webhook_secret"])
	if secret == "" {
		return &extsdk.IngestWebhookResponse{
			Verified: false,
			Rejected: true,
			Reason:   "github webhook_secret is missing",
		}, nil
	}

	sigHeader := headerGetFold(req.Headers, "X-Hub-Signature-256")
	if !verifyGitHubHMAC256(secret, req.RawBody, sigHeader) {
		return &extsdk.IngestWebhookResponse{
			Verified: false,
			Rejected: true,
			Reason:   "invalid X-Hub-Signature-256 signature",
		}, nil
	}

	deliveryID := headerGetFold(req.Headers, "X-GitHub-Delivery")
	if deliveryID == "" {
		deliveryID = strings.TrimSpace(req.DeliveryID)
	}
	eventType := strings.ToLower(headerGetFold(req.Headers, "X-GitHub-Event"))

	if eventType == "ping" {
		return &extsdk.IngestWebhookResponse{
			Verified:   true,
			DeliveryID: deliveryID,
			EventType:  "ping",
			Ignored:    true,
		}, nil
	}

	var payload githubWebhookPayload
	if err := json.Unmarshal(req.RawBody, &payload); err != nil {
		return &extsdk.IngestWebhookResponse{
			Verified:   false,
			Rejected:   true,
			DeliveryID: deliveryID,
			EventType:  eventType,
			Reason:     "malformed github webhook JSON payload",
		}, nil
	}

	owner, repo := configString(req.Config, "owner"), configString(req.Config, "repo")
	if payload.Repository != nil {
		if payload.Repository.Owner != nil && strings.TrimSpace(payload.Repository.Owner.Login) != "" {
			owner = strings.TrimSpace(payload.Repository.Owner.Login)
		}
		if strings.TrimSpace(payload.Repository.Name) != "" {
			repo = strings.TrimSpace(payload.Repository.Name)
		}
	}

	now := c.nowFn()
	switch eventType {
	case "issues":
		if payload.Issue == nil {
			return &extsdk.IngestWebhookResponse{
				Verified:   true,
				DeliveryID: deliveryID,
				EventType:  eventType,
				Ignored:    true,
			}, nil
		}
		if payload.Issue.PullRequest != nil && !configBool(req.Config, "include_pull_requests") {
			return &extsdk.IngestWebhookResponse{
				Verified:   true,
				DeliveryID: deliveryID,
				EventType:  eventType,
				Ignored:    true,
			}, nil
		}
		deleted := strings.EqualFold(payload.Action, "deleted") || strings.EqualFold(payload.Action, "transferred")
		if !deleted && c.isGitHubIssueEcho(*payload.Issue, owner, repo) {
			return &extsdk.IngestWebhookResponse{
				Verified:   true,
				DeliveryID: deliveryID,
				EventType:  eventType,
				Ignored:    true,
				Reason:     "suppressed echo matching recent FDBase writeback (TTL)",
			}, nil
		}
		rec := mapGitHubIssueToProjectedRecord(*payload.Issue, owner, repo, req.SourceTable, "", req.Config, now, deleted)
		return &extsdk.IngestWebhookResponse{
			Verified:   true,
			DeliveryID: deliveryID,
			EventType:  eventType + "." + strings.ToLower(strings.TrimSpace(payload.Action)),
			Records:    []extsdk.ProjectedRecord{rec},
		}, nil

	case "issue_comment":
		if payload.Comment == nil {
			return &extsdk.IngestWebhookResponse{
				Verified:   true,
				DeliveryID: deliveryID,
				EventType:  eventType,
				Ignored:    true,
			}, nil
		}
		deleted := strings.EqualFold(payload.Action, "deleted")
		if !deleted && c.isGitHubCommentEcho(*payload.Comment, payload.Issue, owner, repo) {
			return &extsdk.IngestWebhookResponse{
				Verified:   true,
				DeliveryID: deliveryID,
				EventType:  eventType,
				Ignored:    true,
				Reason:     "suppressed echo matching recent FDBase writeback (TTL)",
			}, nil
		}
		rec := mapGitHubCommentToProjectedRecord(*payload.Comment, payload.Issue, owner, repo, req.SourceTable, req.Config, now, deleted)
		return &extsdk.IngestWebhookResponse{
			Verified:   true,
			DeliveryID: deliveryID,
			EventType:  eventType + "." + strings.ToLower(strings.TrimSpace(payload.Action)),
			Records:    []extsdk.ProjectedRecord{rec},
		}, nil

	default:
		return &extsdk.IngestWebhookResponse{
			Verified:   true,
			DeliveryID: deliveryID,
			EventType:  eventType,
			Ignored:    true,
		}, nil
	}
}

func (c *Connector) recordGitHubIssueWriteback(iss githubIssue, owner, repo string) {
	if c.loopGuard == nil {
		return
	}
	h := computeGitHubIssueLoopHash(iss)
	if pk := githubImmutablePK(iss.NodeID, iss.ID); pk != "" {
		c.loopGuard.Record("issue:"+pk, h)
	}
	if owner != "" && repo != "" && iss.Number > 0 {
		c.loopGuard.Record(fmt.Sprintf("issue_num:%s/%s#%d", strings.ToLower(owner), strings.ToLower(repo), iss.Number), h)
	}
}

func (c *Connector) isGitHubIssueEcho(iss githubIssue, owner, repo string) bool {
	if c.loopGuard == nil {
		return false
	}
	h := computeGitHubIssueLoopHash(iss)
	if pk := githubImmutablePK(iss.NodeID, iss.ID); pk != "" && c.loopGuard.IsSuppressed("issue:"+pk, h) {
		return true
	}
	if owner != "" && repo != "" && iss.Number > 0 {
		if c.loopGuard.IsSuppressed(fmt.Sprintf("issue_num:%s/%s#%d", strings.ToLower(owner), strings.ToLower(repo), iss.Number), h) {
			return true
		}
	}
	return false
}

func (c *Connector) recordGitHubCommentWriteback(comm githubComment, owner, repo string, issueNumber int) {
	if c.loopGuard == nil {
		return
	}
	h := computeGitHubCommentLoopHash(comm.Body)
	if pk := githubImmutablePK(comm.NodeID, comm.ID); pk != "" {
		c.loopGuard.Record("comment:"+pk, h)
	}
	if owner != "" && repo != "" && issueNumber > 0 {
		c.loopGuard.Record(fmt.Sprintf("comment_issue:%s/%s#%d", strings.ToLower(owner), strings.ToLower(repo), issueNumber), h)
	}
}

func (c *Connector) isGitHubCommentEcho(comm githubComment, issue *githubIssue, owner, repo string) bool {
	if c.loopGuard == nil {
		return false
	}
	h := computeGitHubCommentLoopHash(comm.Body)
	if pk := githubImmutablePK(comm.NodeID, comm.ID); pk != "" && c.loopGuard.IsSuppressed("comment:"+pk, h) {
		return true
	}
	if issue != nil && owner != "" && repo != "" && issue.Number > 0 {
		if c.loopGuard.IsSuppressed(fmt.Sprintf("comment_issue:%s/%s#%d", strings.ToLower(owner), strings.ToLower(repo), issue.Number), h) {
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
			ErrorCode:   "APPROVAL_REQUIRED",
			Message:     "writeback rejected: non-empty approval_id and request_id are mandatory (HITL approval required)",
			Retryable:   false,
			CompletedAt: c.nowFn(),
		}, nil
	}

	idemKey := writebackIdempotencyKey(req)
	if prev, ok := c.idemCache.Get(idemKey); ok {
		cp := prev
		cp.RequestID = reqID
		return &cp, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	token := strings.TrimSpace(secrets["github_token"])
	if token == "" {
		return &extsdk.WritebackResponse{
			RequestID: reqID,
			Status:    extsdk.WritebackStatusFailed,
			ErrorCode: "MISSING_CREDENTIAL",
			Message:   "github_token secret is required",
			Retryable: false,
		}, nil
	}
	baseURL, err := c.resolveBaseURL(req.Payload)
	if err != nil {
		return &extsdk.WritebackResponse{
			RequestID: reqID,
			Status:    extsdk.WritebackStatusFailed,
			ErrorCode: "INVALID_BASE_URL",
			Message:   scrubSecrets(err.Error(), secrets),
			Retryable: false,
		}, nil
	}

	originTag := strings.TrimSpace(req.OriginTag)
	if originTag == "" {
		originTag = "fdb:" + reqID
	}

	var resp *extsdk.WritebackResponse
	switch req.Operation {
	case "create_issue":
		resp, err = c.wbCreateIssue(ctx, baseURL, token, originTag, req, secrets)
	case "update_issue":
		resp, err = c.wbUpdateIssue(ctx, baseURL, token, originTag, req, secrets)
	case "add_comment":
		resp, err = c.wbAddComment(ctx, baseURL, token, originTag, req, secrets)
	case "set_project_field":
		resp, err = c.wbSetProjectField(ctx, baseURL, token, originTag, req, secrets)
	default:
		return &extsdk.WritebackResponse{
			RequestID: reqID,
			Status:    extsdk.WritebackStatusFailed,
			ErrorCode: "UNSUPPORTED_OPERATION",
			Message:   fmt.Sprintf("unsupported github writeback operation %q", req.Operation),
			Retryable: false,
		}, nil
	}
	if err == nil && resp != nil && resp.Status == extsdk.WritebackStatusSucceeded {
		c.idemCache.Put(idemKey, *resp)
	}
	return resp, err
}

func (c *Connector) wbCreateIssue(
	ctx context.Context,
	baseURL, token, originTag string,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) (*extsdk.WritebackResponse, error) {
	owner, repo, err := resolveGitHubOwnerRepo(nil, req.Payload)
	if err != nil {
		return failWriteback(req.RequestID, "INVALID_PAYLOAD", err.Error(), false, secrets), nil
	}
	title := configString(req.Payload, "title")
	if title == "" {
		return failWriteback(req.RequestID, "INVALID_PAYLOAD", "create_issue requires title", false, secrets), nil
	}

	bodyText := configString(req.Payload, "body", "description_md")
	labels := payloadStringSlice(req.Payload, "labels")
	if statusCat := configString(req.Payload, "status_category"); statusCat != "" {
		_, _, labels = canonicalStatusToGitHub(statusCat, labels)
	}
	if prio := configString(req.Payload, "priority"); prio != "" {
		labels = applyCanonicalPriorityLabel(labels, prio)
	}

	ghReq := map[string]any{
		"title": title,
		"body":  bodyText,
	}
	if len(labels) > 0 {
		ghReq["labels"] = labels
	}
	if assignees := payloadStringSlice(req.Payload, "assignees"); len(assignees) > 0 {
		ghReq["assignees"] = assignees
	}
	if ms, ok := payloadInt(req.Payload, "milestone"); ok && ms > 0 {
		ghReq["milestone"] = ms
	}

	targetURL := fmt.Sprintf("%s/repos/%s/%s/issues", baseURL, url.PathEscape(owner), url.PathEscape(repo))
	var created githubIssue
	headers, statusCode, err := c.doGitHubJSON(ctx, http.MethodPost, targetURL, token, nil, ghReq, &created, secrets)
	if err != nil {
		return failWriteback(req.RequestID, "UPSTREAM_ERROR", err.Error(), true, secrets), nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return failWriteback(req.RequestID, fmt.Sprintf("HTTP_%d", statusCode), fmt.Sprintf("github create_issue HTTP %d", statusCode), isRetryableHTTP(statusCode), secrets), nil
	}

	now := c.nowFn()
	c.recordGitHubIssueWriteback(created, owner, repo)
	rec := mapGitHubIssueToProjectedRecord(created, owner, repo, defaultGitHubTable, headers.Get("ETag"), req.Payload, now, false)
	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: fmt.Sprintf("%s/%s#%d", owner, repo, created.Number),
		NewETag:     rec.Lineage.SourceETag,
		OriginTag:   originTag,
		Result: map[string]any{
			"source_pk": rec.SourcePK,
			"number":    created.Number,
			"html_url":  created.HTMLURL,
		},
		UpdatedData: rec.Data,
		CompletedAt: now,
	}, nil
}

func (c *Connector) wbUpdateIssue(
	ctx context.Context,
	baseURL, token, originTag string,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) (*extsdk.WritebackResponse, error) {
	owner, repo, err := resolveGitHubOwnerRepo(nil, req.Payload)
	if err != nil {
		return failWriteback(req.RequestID, "INVALID_PAYLOAD", err.Error(), false, secrets), nil
	}
	issueNumber, ok := payloadInt(req.Payload, "issue_number", "number")
	if !ok || issueNumber <= 0 {
		return failWriteback(req.RequestID, "INVALID_PAYLOAD", "update_issue requires positive issue_number", false, secrets), nil
	}

	issueURL := fmt.Sprintf("%s/repos/%s/%s/issues/%d", baseURL, url.PathEscape(owner), url.PathEscape(repo), issueNumber)

	// Optimistic lock verification when IfMatchETag is supplied.
	var current githubIssue
	if expectedETag := strings.TrimSpace(req.IfMatchETag); expectedETag != "" {
		getHeaders, getStatus, getErr := c.doGitHubJSON(ctx, http.MethodGet, issueURL, token, nil, nil, &current, secrets)
		if getErr != nil {
			return failWriteback(req.RequestID, "UPSTREAM_ERROR", getErr.Error(), true, secrets), nil
		}
		if getStatus < 200 || getStatus >= 300 {
			return failWriteback(req.RequestID, fmt.Sprintf("HTTP_%d", getStatus), fmt.Sprintf("github pre-check issue HTTP %d", getStatus), isRetryableHTTP(getStatus), secrets), nil
		}
		currentPK := githubImmutablePK(current.NodeID, current.ID)
		currentETag := githubIssueETag(getHeaders.Get("ETag"), currentPK, current.UpdatedAt)
		synthETag := githubIssueETag("", currentPK, current.UpdatedAt)
		if expectedETag != currentETag && expectedETag != synthETag && expectedETag != strings.TrimSpace(getHeaders.Get("ETag")) {
			return &extsdk.WritebackResponse{
				RequestID: req.RequestID,
				Status:    extsdk.WritebackStatusFailed,
				ErrorCode: "CONFLICT_STALE_ETAG",
				Message:   "github issue ETag mismatch; refresh projection before retrying writeback",
				Retryable: false,
			}, nil
		}
	}

	patch := make(map[string]any)
	if title := configString(req.Payload, "title"); title != "" {
		patch["title"] = title
	}
	if _, hasBody := req.Payload["body"]; hasBody {
		patch["body"] = configString(req.Payload, "body")
	} else if _, hasDesc := req.Payload["description_md"]; hasDesc {
		patch["body"] = configString(req.Payload, "description_md")
	}

	labels := payloadStringSlice(req.Payload, "labels")
	labelsTouched := hasKey(req.Payload, "labels")
	if !labelsTouched && len(current.Labels) > 0 {
		labels = githubLabelNames(current.Labels)
	}

	if statusCat := configString(req.Payload, "status_category"); statusCat != "" {
		st, sr, nextLabels := canonicalStatusToGitHub(statusCat, labels)
		patch["state"] = st
		if sr != "" {
			patch["state_reason"] = sr
		}
		labels = nextLabels
		labelsTouched = true
	} else if rawState := configString(req.Payload, "state"); rawState != "" {
		patch["state"] = rawState
		if sr := configString(req.Payload, "state_reason"); sr != "" {
			patch["state_reason"] = sr
		}
	}

	if prio := configString(req.Payload, "priority"); prio != "" {
		labels = applyCanonicalPriorityLabel(labels, prio)
		labelsTouched = true
	}
	if labelsTouched {
		patch["labels"] = labels
	}
	if hasKey(req.Payload, "assignees") {
		patch["assignees"] = payloadStringSlice(req.Payload, "assignees")
	}
	if hasKey(req.Payload, "milestone") {
		if req.Payload["milestone"] == nil {
			patch["milestone"] = nil
		} else if ms, ok := payloadInt(req.Payload, "milestone"); ok {
			patch["milestone"] = ms
		}
	}

	extraHeaders := map[string]string{}
	// Only forward If-Match if caller supplied a real upstream ETag; never send synthetic W/"github:..." headers to GitHub.
	if et := strings.TrimSpace(req.IfMatchETag); et != "" && !isSyntheticGitHubETag(et) {
		extraHeaders["If-Match"] = et
	}

	var updated githubIssue
	headers, statusCode, err := c.doGitHubJSON(ctx, http.MethodPatch, issueURL, token, extraHeaders, patch, &updated, secrets)
	if err != nil {
		return failWriteback(req.RequestID, "UPSTREAM_ERROR", err.Error(), true, secrets), nil
	}
	if statusCode == http.StatusPreconditionFailed {
		return failWriteback(req.RequestID, "CONFLICT_STALE_ETAG", "github rejected update due to If-Match precondition failure", false, secrets), nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return failWriteback(req.RequestID, fmt.Sprintf("HTTP_%d", statusCode), fmt.Sprintf("github update_issue HTTP %d", statusCode), isRetryableHTTP(statusCode), secrets), nil
	}

	now := c.nowFn()
	c.recordGitHubIssueWriteback(updated, owner, repo)
	rec := mapGitHubIssueToProjectedRecord(updated, owner, repo, defaultGitHubTable, headers.Get("ETag"), req.Payload, now, false)
	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: fmt.Sprintf("%s/%s#%d", owner, repo, updated.Number),
		NewETag:     rec.Lineage.SourceETag,
		OriginTag:   originTag,
		Result: map[string]any{
			"source_pk": rec.SourcePK,
			"number":    updated.Number,
			"state":     updated.State,
			"html_url":  updated.HTMLURL,
		},
		UpdatedData: rec.Data,
		CompletedAt: now,
	}, nil
}

func (c *Connector) wbAddComment(
	ctx context.Context,
	baseURL, token, originTag string,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) (*extsdk.WritebackResponse, error) {
	owner, repo, err := resolveGitHubOwnerRepo(nil, req.Payload)
	if err != nil {
		return failWriteback(req.RequestID, "INVALID_PAYLOAD", err.Error(), false, secrets), nil
	}
	issueNumber, ok := payloadInt(req.Payload, "issue_number", "number")
	if !ok || issueNumber <= 0 {
		return failWriteback(req.RequestID, "INVALID_PAYLOAD", "add_comment requires positive issue_number", false, secrets), nil
	}
	rawBody := configString(req.Payload, "body", "body_md", "comment")
	if rawBody == "" {
		return failWriteback(req.RequestID, "INVALID_PAYLOAD", "add_comment requires non-empty body", false, secrets), nil
	}

	commentBody := rawBody
	targetURL := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", baseURL, url.PathEscape(owner), url.PathEscape(repo), issueNumber)
	var created githubComment
	headers, statusCode, err := c.doGitHubJSON(ctx, http.MethodPost, targetURL, token, nil, map[string]any{"body": commentBody}, &created, secrets)
	if err != nil {
		return failWriteback(req.RequestID, "UPSTREAM_ERROR", err.Error(), true, secrets), nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return failWriteback(req.RequestID, fmt.Sprintf("HTTP_%d", statusCode), fmt.Sprintf("github add_comment HTTP %d", statusCode), isRetryableHTTP(statusCode), secrets), nil
	}

	now := c.nowFn()
	if strings.TrimSpace(created.Body) == "" {
		created.Body = commentBody
	}
	c.recordGitHubCommentWriteback(created, owner, repo, issueNumber)
	commentPK := githubImmutablePK(created.NodeID, created.ID)
	newETag := strings.TrimSpace(headers.Get("ETag"))
	if newETag == "" {
		newETag = fmt.Sprintf(`W/"github-comment:%s:%s"`, commentPK, created.UpdatedAt)
	}
	extRef := created.HTMLURL
	if extRef == "" {
		extRef = fmt.Sprintf("%s/%s#%d#comment-%s", owner, repo, issueNumber, commentPK)
	}
	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: extRef,
		NewETag:     newETag,
		OriginTag:   originTag,
		Result: map[string]any{
			"comment_id": created.ID,
			"node_id":    created.NodeID,
			"html_url":   created.HTMLURL,
		},
		CompletedAt: now,
	}, nil
}

func (c *Connector) wbSetProjectField(
	ctx context.Context,
	baseURL, token, originTag string,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) (*extsdk.WritebackResponse, error) {
	projectID := configString(req.Payload, "project_id")
	itemID := configString(req.Payload, "item_id")
	fieldID := configString(req.Payload, "field_id")
	if projectID == "" || itemID == "" || fieldID == "" {
		return failWriteback(req.RequestID, "INVALID_PAYLOAD", "set_project_field requires project_id, item_id, and field_id", false, secrets), nil
	}

	fieldVal, err := buildProjectV2FieldValue(req.Payload)
	if err != nil {
		return failWriteback(req.RequestID, "INVALID_PAYLOAD", err.Error(), false, secrets), nil
	}

	const mutation = `mutation UpdateProjectV2Field($input: UpdateProjectV2ItemFieldValueInput!) {
  updateProjectV2ItemFieldValue(input: $input) {
    projectV2Item {
      id
      updatedAt
    }
  }
}`
	gqlBody := map[string]any{
		"query": mutation,
		"variables": map[string]any{
			"input": map[string]any{
				"projectId": projectID,
				"itemId":    itemID,
				"fieldId":   fieldID,
				"value":     fieldVal,
			},
		},
	}

	var gqlResp struct {
		Data struct {
			UpdateProjectV2ItemFieldValue struct {
				ProjectV2Item struct {
					ID        string `json:"id"`
					UpdatedAt string `json:"updatedAt"`
				} `json:"projectV2Item"`
			} `json:"updateProjectV2ItemFieldValue"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}

	targetURL := strings.TrimRight(baseURL, "/") + "/graphql"
	headers, statusCode, err := c.doGitHubJSON(ctx, http.MethodPost, targetURL, token, nil, gqlBody, &gqlResp, secrets)
	if err != nil {
		return failWriteback(req.RequestID, "UPSTREAM_ERROR", err.Error(), true, secrets), nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return failWriteback(req.RequestID, fmt.Sprintf("HTTP_%d", statusCode), fmt.Sprintf("github set_project_field HTTP %d", statusCode), isRetryableHTTP(statusCode), secrets), nil
	}
	if len(gqlResp.Errors) > 0 {
		return failWriteback(req.RequestID, "GRAPHQL_ERROR", gqlResp.Errors[0].Message, false, secrets), nil
	}

	updatedItem := gqlResp.Data.UpdateProjectV2ItemFieldValue.ProjectV2Item
	refID := updatedItem.ID
	if refID == "" {
		refID = itemID
	}
	now := c.nowFn()
	newETag := strings.TrimSpace(headers.Get("ETag"))
	if newETag == "" {
		ts := strings.TrimSpace(updatedItem.UpdatedAt)
		if ts == "" {
			ts = now.Format(time.RFC3339)
		}
		newETag = fmt.Sprintf(`W/"github-project-item:%s:%s"`, refID, ts)
	}
	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: refID,
		NewETag:     newETag,
		OriginTag:   originTag,
		Result: map[string]any{
			"project_id": projectID,
			"item_id":    refID,
			"field_id":   fieldID,
			"updated_at": updatedItem.UpdatedAt,
		},
		CompletedAt: now,
	}, nil
}

func buildProjectV2FieldValue(payload map[string]any) (map[string]any, error) {
	if rawVal, ok := payload["value"].(map[string]any); ok && len(rawVal) > 0 {
		return rawVal, nil
	}
	if opt := configString(payload, "single_select_option_id"); opt != "" {
		return map[string]any{"singleSelectOptionId": opt}, nil
	}
	if iter := configString(payload, "iteration_id"); iter != "" {
		return map[string]any{"iterationId": iter}, nil
	}
	if d := configString(payload, "date"); d != "" {
		return map[string]any{"date": d}, nil
	}
	if txt := configString(payload, "text"); txt != "" {
		return map[string]any{"text": txt}, nil
	}
	if rawNum, ok := payload["number"]; ok && rawNum != nil {
		switch n := rawNum.(type) {
		case float64:
			return map[string]any{"number": n}, nil
		case int:
			return map[string]any{"number": float64(n)}, nil
		}
	}
	return nil, errors.New("set_project_field requires value (single_select_option_id, iteration_id, date, text, or number)")
}

func (c *Connector) doGitHubJSON(
	ctx context.Context,
	method, targetURL, token string,
	extraHeaders map[string]string,
	reqBody any,
	dst any,
	secrets map[string]string,
) (http.Header, int, error) {
	var bodyBytes []byte
	if reqBody != nil {
		var err error
		bodyBytes, err = json.Marshal(reqBody)
		if err != nil {
			return nil, 0, errors.New(scrubSecrets(err.Error(), secrets, token))
		}
	}

	makeReq := func() (*http.Request, error) {
		var r io.Reader
		if len(bodyBytes) > 0 {
			r = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, targetURL, r)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
		req.Header.Set("User-Agent", "FDBase-ext-conn-github/"+c.cfg.Version)
		if len(bodyBytes) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		return req, nil
	}

	resp, err := doWithRateLimitRetry(ctx, c.httpClient, makeReq, secrets)
	if err != nil {
		return nil, 0, errors.New(scrubSecrets(err.Error(), secrets, token))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return resp.Header, resp.StatusCode, errors.New("github api HTTP 429 rate limited")
	}

	raw, err := readBoundedBody(resp.Body, maxGitHubRespBytes)
	if err != nil {
		return resp.Header, resp.StatusCode, errors.New(scrubSecrets(err.Error(), secrets, token))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.Header, resp.StatusCode, nil
	}
	if dst != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, dst); err != nil {
			return resp.Header, resp.StatusCode, fmt.Errorf("decode github response: %s", scrubSecrets(err.Error(), secrets, token))
		}
	}
	return resp.Header, resp.StatusCode, nil
}

func failWriteback(requestID, code, msg string, retryable bool, secrets map[string]string) *extsdk.WritebackResponse {
	return &extsdk.WritebackResponse{
		RequestID: requestID,
		Status:    extsdk.WritebackStatusFailed,
		ErrorCode: code,
		Message:   scrubSecrets(msg, secrets),
		Retryable: retryable,
	}
}

func isRetryableHTTP(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}

func hasKey(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	_, ok := m[key]
	return ok
}

func payloadStringSlice(m map[string]any, key string) []string {
	if m == nil {
		return nil
	}
	raw, ok := m[key]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, s := range v {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func payloadInt(m map[string]any, keys ...string) (int, bool) {
	if m == nil {
		return 0, false
	}
	for _, key := range keys {
		raw, ok := m[key]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case int:
			return v, true
		case int64:
			return int(v), true
		case float64:
			return int(v), true
		case json.Number:
			if n, err := v.Int64(); err == nil {
				return int(n), true
			}
		case string:
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				return n, true
			}
		}
	}
	return 0, false
}
