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
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultLinearSlug     = "ext-conn-linear"
	defaultLinearBaseURL  = "https://api.linear.app"
	capDataConnectorV1    = "cap.data.connector/v1"
	maxLinearRespBytes    = 4 << 20
	defaultCursorLookback = 5 * time.Second
)

type linearOpaqueCursor struct {
	After string `json:"after"`
	Since string `json:"since,omitempty"`
	Max   string `json:"max,omitempty"`
}

func encodeLinearOpaqueCursor(c linearOpaqueCursor) string {
	raw, err := json.Marshal(c)
	if err != nil {
		return c.After
	}
	return string(raw)
}

func decodeLinearOpaqueCursor(raw string) (linearOpaqueCursor, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return linearOpaqueCursor{}, false
	}
	if strings.HasPrefix(trimmed, "{") {
		var parsed linearOpaqueCursor
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil && strings.TrimSpace(parsed.After) != "" {
			parsed.After = strings.TrimSpace(parsed.After)
			parsed.Since = strings.TrimSpace(parsed.Since)
			parsed.Max = strings.TrimSpace(parsed.Max)
			return parsed, true
		}
	}
	return linearOpaqueCursor{After: trimmed}, false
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

// Config configures the Linear Tier C bidirectional data connector.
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
	Now               func() time.Time
	AntiLoopTTL       time.Duration
}

// Connector implements cap.data.connector/v1 for Linear over ext/wire v2.
type Connector struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client
	nowFn      func() time.Time
	loopGuard  *antiLoopGuard
	idemCache  *writebackIdemCache
}

// NewConnector builds a configured Linear bidirectional connector sidecar.
func NewConnector(cfg Config) (*Connector, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded linear manifest: %w", err)
	}
	if err := validateDataConnectorManifest(m, capDataConnectorV1); err != nil {
		return nil, fmt.Errorf("validate linear connector manifest: %w", err)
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
		cfg.BaseURL = defaultLinearBaseURL
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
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
			Message:   "linear connector ready",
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

func (c *Connector) resolveGraphQLEndpoint() (string, error) {
	base, err := validateBaseURL(c.cfg.BaseURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains, "linear base URL")
	if err != nil {
		return "", err
	}
	if strings.HasSuffix(base, "/graphql") {
		return base, nil
	}
	return base + "/graphql", nil
}

const linearSyncIssuesQuery = `query SyncIssues($first: Int!, $after: String, $filter: IssueFilter) {
  issues(first: $first, after: $after, filter: $filter, orderBy: updatedAt, includeArchived: true) {
    nodes {
      id
      identifier
      title
      description
      priority
      dueDate
      estimate
      url
      createdAt
      updatedAt
      archivedAt
      trashed
      state { id name type }
      assignee { id name email }
      cycle { id number name startsAt endsAt }
      team { id key name }
      labels { nodes { id name } }
    }
    pageInfo {
      hasNextPage
      endCursor
    }
  }
}`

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
	apiKey := strings.TrimSpace(secrets["linear_api_key"])
	if apiKey == "" {
		return nil, errors.New("linear_api_key secret is required")
	}
	endpoint, err := c.resolveGraphQLEndpoint()
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secrets))
	}

	batchSize := req.BatchSize
	if batchSize <= 0 || batchSize > 100 {
		batchSize = 50
	}

	var (
		prevAfter     string
		baseWatermark string
		filterSince   string
		maxUpdated    string
	)
	if req.Cursor != nil {
		if req.SyncMode != extsdk.SyncModeFullRefresh {
			baseWatermark = strings.TrimSpace(req.Cursor.Value)
		}
		pageCursor, structured := decodeLinearOpaqueCursor(req.Cursor.OpaqueToken)
		prevAfter = pageCursor.After
		if prevAfter != "" {
			if structured {
				filterSince = pageCursor.Since
			} else {
				filterSince = baseWatermark
			}
			maxUpdated = baseWatermark
			if isNewerTimestamp(pageCursor.Max, maxUpdated) {
				maxUpdated = pageCursor.Max
			}
		} else {
			maxUpdated = baseWatermark
			if baseWatermark != "" {
				filterSince = applyLookbackRFC3339(baseWatermark, defaultCursorLookback)
			}
		}
	}

	filter := map[string]any{}
	if filterSince != "" {
		filter["updatedAt"] = map[string]any{"gte": filterSince}
	}
	if teamID := configString(req.Config, "team_id"); teamID != "" {
		filter["team"] = map[string]any{"id": map[string]any{"eq": teamID}}
	} else if teamKey := configString(req.Config, "team_key"); teamKey != "" {
		filter["team"] = map[string]any{"key": map[string]any{"eq": teamKey}}
	}

	variables := map[string]any{
		"first": batchSize,
	}
	if prevAfter != "" {
		variables["after"] = prevAfter
	}
	if len(filter) > 0 {
		variables["filter"] = filter
	}

	var gqlResp struct {
		Data struct {
			Issues struct {
				Nodes    []linearIssue `json:"nodes"`
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
			} `json:"issues"`
		} `json:"data"`
		Errors []linearGraphQLError `json:"errors"`
	}

	statusCode, err := c.doLinearGraphQL(ctx, endpoint, apiKey, linearSyncIssuesQuery, variables, &gqlResp, secrets)
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("linear sync_batch HTTP %d", statusCode)
	}
	if len(gqlResp.Errors) > 0 {
		return nil, errors.New(scrubSecrets("linear graphql error: "+gqlResp.Errors[0].Message, secrets))
	}

	now := c.nowFn()
	nodes := gqlResp.Data.Issues.Nodes
	records := make([]extsdk.ProjectedRecord, 0, len(nodes))
	deletedCount := 0

	for _, iss := range nodes {
		if strings.TrimSpace(iss.ID) == "" {
			continue
		}
		rec := mapLinearIssueToProjectedRecord(iss, req.SourceTable, req.Config, now, false)
		if rec.Deleted {
			deletedCount++
		}
		records = append(records, rec)
		if isNewerTimestamp(iss.UpdatedAt, maxUpdated) {
			maxUpdated = iss.UpdatedAt
		}
	}

	hasMore := gqlResp.Data.Issues.PageInfo.HasNextPage
	endCursor := strings.TrimSpace(gqlResp.Data.Issues.PageInfo.EndCursor)
	if hasMore && (endCursor == "" || endCursor == prevAfter) {
		hasMore = false
		endCursor = ""
	}

	nextCursorValue := maxUpdated
	nextOpaque := ""
	if hasMore {
		// Pin original watermark in NextCursor.Value until pagination finishes;
		// carry pinned filterSince + running maxUpdated in OpaqueToken so DESC pages never drop older items.
		nextCursorValue = baseWatermark
		nextOpaque = encodeLinearOpaqueCursor(linearOpaqueCursor{
			After: endCursor,
			Since: filterSince,
			Max:   maxUpdated,
		})
	}

	return &extsdk.SyncBatchResponse{
		Records: records,
		NextCursor: &extsdk.SyncCursor{
			Column:      "updatedAt",
			Value:       nextCursorValue,
			OpaqueToken: nextOpaque,
			UpdatedAt:   now,
		},
		HasMore: hasMore,
		Stats: &extsdk.SyncBatchStats{
			Fetched: len(records),
			Deleted: deletedCount,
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
			Reason:   "linear webhook_secret is missing",
		}, nil
	}

	sigHeader := headerGetFold(req.Headers, "Linear-Signature")
	if !verifyLinearHMAC256(secret, req.RawBody, sigHeader) {
		return &extsdk.IngestWebhookResponse{
			Verified: false,
			Rejected: true,
			Reason:   "invalid Linear-Signature HMAC-SHA256",
		}, nil
	}

	var env linearWebhookEnvelope
	if err := json.Unmarshal(req.RawBody, &env); err != nil {
		return &extsdk.IngestWebhookResponse{
			Verified: false,
			Rejected: true,
			Reason:   "malformed linear webhook JSON payload",
		}, nil
	}

	maxSkew := time.Duration(defaultWebhookMaxSkewSecs) * time.Second
	if req.Config != nil {
		if rawSkew, ok := req.Config["webhook_max_skew_seconds"]; ok {
			switch v := rawSkew.(type) {
			case float64:
				if v > 0 {
					maxSkew = time.Duration(v) * time.Second
				}
			case int:
				if v > 0 {
					maxSkew = time.Duration(v) * time.Second
				}
			}
		}
	}

	now := c.nowFn()
	if err := verifyLinearWebhookTimestamp(env.WebhookTimestamp, req.Timestamp, now, maxSkew); err != nil {
		return &extsdk.IngestWebhookResponse{
			Verified: false,
			Rejected: true,
			Reason:   err.Error(),
		}, nil
	}

	deliveryID := headerGetFold(req.Headers, "Linear-Delivery")
	if deliveryID == "" {
		deliveryID = strings.TrimSpace(req.DeliveryID)
	}
	if deliveryID == "" {
		deliveryID = strings.TrimSpace(env.WebhookID)
	}

	eventType := strings.TrimSpace(env.Type)
	action := strings.ToLower(strings.TrimSpace(env.Action))

	switch strings.ToLower(eventType) {
	case "issue":
		var iss linearIssue
		if err := json.Unmarshal(env.Data, &iss); err != nil || strings.TrimSpace(iss.ID) == "" {
			return &extsdk.IngestWebhookResponse{
				Verified:   false,
				Rejected:   true,
				DeliveryID: deliveryID,
				EventType:  eventType,
				Reason:     "malformed linear Issue webhook data",
			}, nil
		}
		deleted := action == "remove" || iss.Trashed || strings.TrimSpace(iss.ArchivedAt) != ""
		if !deleted && c.isLinearIssueEcho(iss) {
			return &extsdk.IngestWebhookResponse{
				Verified:   true,
				DeliveryID: deliveryID,
				EventType:  "Issue." + action,
				Ignored:    true,
				Reason:     "suppressed echo matching recent FDBase writeback (TTL)",
			}, nil
		}
		rec := mapLinearIssueToProjectedRecord(iss, req.SourceTable, req.Config, now, deleted)
		return &extsdk.IngestWebhookResponse{
			Verified:   true,
			DeliveryID: deliveryID,
			EventType:  "Issue." + action,
			Records:    []extsdk.ProjectedRecord{rec},
		}, nil

	case "comment":
		var comm linearComment
		if err := json.Unmarshal(env.Data, &comm); err != nil || strings.TrimSpace(comm.ID) == "" {
			return &extsdk.IngestWebhookResponse{
				Verified:   false,
				Rejected:   true,
				DeliveryID: deliveryID,
				EventType:  eventType,
				Reason:     "malformed linear Comment webhook data",
			}, nil
		}
		deleted := action == "remove"
		if !deleted && c.isLinearCommentEcho(comm) {
			return &extsdk.IngestWebhookResponse{
				Verified:   true,
				DeliveryID: deliveryID,
				EventType:  "Comment." + action,
				Ignored:    true,
				Reason:     "suppressed echo matching recent FDBase writeback (TTL)",
			}, nil
		}
		rec := mapLinearCommentToProjectedRecord(comm, req.SourceTable, now, deleted)
		return &extsdk.IngestWebhookResponse{
			Verified:   true,
			DeliveryID: deliveryID,
			EventType:  "Comment." + action,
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

func (c *Connector) recordLinearIssueWriteback(iss linearIssue) {
	if c.loopGuard == nil || strings.TrimSpace(iss.ID) == "" {
		return
	}
	entityKey := "issue:" + strings.TrimSpace(iss.ID)
	for _, h := range computeLinearIssueLoopHashes(iss) {
		c.loopGuard.Record(entityKey, h)
	}
}

func (c *Connector) isLinearIssueEcho(iss linearIssue) bool {
	if c.loopGuard == nil || strings.TrimSpace(iss.ID) == "" {
		return false
	}
	entityKey := "issue:" + strings.TrimSpace(iss.ID)
	for _, h := range computeLinearIssueLoopHashes(iss) {
		if c.loopGuard.IsSuppressed(entityKey, h) {
			return true
		}
	}
	return false
}

func (c *Connector) recordLinearCommentWriteback(commentID, issueID, body string) {
	if c.loopGuard == nil {
		return
	}
	h := computeLinearCommentLoopHash(body)
	if cid := strings.TrimSpace(commentID); cid != "" {
		c.loopGuard.Record("comment:"+cid, h)
	}
	if iid := strings.TrimSpace(issueID); iid != "" {
		c.loopGuard.Record("comment_issue:"+iid, h)
	}
}

func (c *Connector) isLinearCommentEcho(comm linearComment) bool {
	if c.loopGuard == nil {
		return false
	}
	h := computeLinearCommentLoopHash(comm.Body)
	if cid := strings.TrimSpace(comm.ID); cid != "" && c.loopGuard.IsSuppressed("comment:"+cid, h) {
		return true
	}
	issueID := strings.TrimSpace(comm.IssueID)
	if issueID == "" && comm.Issue != nil {
		issueID = strings.TrimSpace(comm.Issue.ID)
	}
	if issueID != "" && c.loopGuard.IsSuppressed("comment_issue:"+issueID, h) {
		return true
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
	apiKey := strings.TrimSpace(secrets["linear_api_key"])
	if apiKey == "" {
		return failWriteback(reqID, "MISSING_CREDENTIAL", "linear_api_key secret is required", false, secrets), nil
	}
	endpoint, err := c.resolveGraphQLEndpoint()
	if err != nil {
		return failWriteback(reqID, "INVALID_BASE_URL", err.Error(), false, secrets), nil
	}

	originTag := strings.TrimSpace(req.OriginTag)
	if originTag == "" {
		originTag = "fdb:" + reqID
	}

	var resp *extsdk.WritebackResponse
	switch req.Operation {
	case "create_issue":
		resp, err = c.wbCreateIssue(ctx, endpoint, apiKey, originTag, req, secrets)
	case "update_issue":
		resp, err = c.wbUpdateIssue(ctx, endpoint, apiKey, originTag, req, secrets)
	case "add_comment":
		resp, err = c.wbAddComment(ctx, endpoint, apiKey, originTag, req, secrets)
	case "update_cycle":
		resp, err = c.wbUpdateCycle(ctx, endpoint, apiKey, originTag, req, secrets)
	default:
		return failWriteback(reqID, "UNSUPPORTED_OPERATION", fmt.Sprintf("unsupported linear writeback operation %q", req.Operation), false, secrets), nil
	}
	if err == nil && resp != nil && resp.Status == extsdk.WritebackStatusSucceeded {
		c.idemCache.Put(idemKey, *resp)
	}
	return resp, err
}

const linearIssueCreateMutation = `mutation IssueCreate($input: IssueCreateInput!) {
  issueCreate(input: $input) {
    success
    issue {
      id
      identifier
      title
      description
      priority
      dueDate
      url
      updatedAt
      state { id name type }
      assignee { id name email }
      cycle { id number name startsAt endsAt }
      team { id key name }
      labels { nodes { id name } }
    }
  }
}`

func (c *Connector) wbCreateIssue(
	ctx context.Context,
	endpoint, apiKey, originTag string,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) (*extsdk.WritebackResponse, error) {
	teamID := configString(req.Payload, "team_id", "teamId")
	title := configString(req.Payload, "title")
	if teamID == "" || title == "" {
		return failWriteback(req.RequestID, "INVALID_PAYLOAD", "create_issue requires team_id and title", false, secrets), nil
	}

	input := map[string]any{
		"teamId": teamID,
		"title":  title,
	}
	if desc := configString(req.Payload, "description", "description_md"); desc != "" {
		input["description"] = desc
	}
	if prioStr := configString(req.Payload, "priority"); prioStr != "" {
		if p, ok := canonicalPriorityToLinear(prioStr); ok {
			input["priority"] = p
		}
	} else if rawP, ok := payloadInt(req.Payload, "priority"); ok && rawP >= 0 && rawP <= 4 {
		input["priority"] = rawP
	}
	if stateID := configString(req.Payload, "state_id", "stateId"); stateID != "" {
		input["stateId"] = stateID
	}
	if assigneeID := configString(req.Payload, "assignee_id", "assigneeId"); assigneeID != "" {
		input["assigneeId"] = assigneeID
	}
	if cycleID := configString(req.Payload, "cycle_id", "cycleId"); cycleID != "" {
		input["cycleId"] = cycleID
	}
	if dueDate := normalizeDateOnly(configString(req.Payload, "due_date", "dueDate")); dueDate != "" {
		input["dueDate"] = dueDate
	}

	var gqlResp struct {
		Data struct {
			IssueCreate struct {
				Success bool         `json:"success"`
				Issue   *linearIssue `json:"issue"`
			} `json:"issueCreate"`
		} `json:"data"`
		Errors []linearGraphQLError `json:"errors"`
	}
	statusCode, err := c.doLinearGraphQL(ctx, endpoint, apiKey, linearIssueCreateMutation, map[string]any{"input": input}, &gqlResp, secrets)
	if err != nil {
		return failWriteback(req.RequestID, "UPSTREAM_ERROR", err.Error(), true, secrets), nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return failWriteback(req.RequestID, fmt.Sprintf("HTTP_%d", statusCode), fmt.Sprintf("linear create_issue HTTP %d", statusCode), isRetryableHTTP(statusCode), secrets), nil
	}
	if len(gqlResp.Errors) > 0 {
		return failWriteback(req.RequestID, "GRAPHQL_ERROR", gqlResp.Errors[0].Message, false, secrets), nil
	}
	if !gqlResp.Data.IssueCreate.Success || gqlResp.Data.IssueCreate.Issue == nil {
		return failWriteback(req.RequestID, "MUTATION_FAILED", "linear issueCreate returned success=false", false, secrets), nil
	}

	now := c.nowFn()
	iss := *gqlResp.Data.IssueCreate.Issue
	c.recordLinearIssueWriteback(iss)
	rec := mapLinearIssueToProjectedRecord(iss, defaultLinearTable, req.Payload, now, false)
	extRef := strings.TrimSpace(iss.Identifier)
	if extRef == "" {
		extRef = iss.ID
	}
	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: extRef,
		NewETag:     rec.Lineage.SourceETag,
		OriginTag:   originTag,
		Result: map[string]any{
			"source_pk":  iss.ID,
			"identifier": iss.Identifier,
			"url":        iss.URL,
		},
		UpdatedData: rec.Data,
		CompletedAt: now,
	}, nil
}

const linearIssueETagQuery = `query IssueETag($id: String!) {
  issue(id: $id) {
    id
    updatedAt
  }
}`

const linearIssueUpdateMutation = `mutation IssueUpdate($id: String!, $input: IssueUpdateInput!) {
  issueUpdate(id: $id, input: $input) {
    success
    issue {
      id
      identifier
      title
      description
      priority
      dueDate
      url
      updatedAt
      state { id name type }
      assignee { id name email }
      cycle { id number name startsAt endsAt }
      team { id key name }
      labels { nodes { id name } }
    }
  }
}`

func (c *Connector) verifyIssueETag(ctx context.Context, endpoint, apiKey, issueID, expectedETag string, secrets map[string]string) *extsdk.WritebackResponse {
	if strings.TrimSpace(expectedETag) == "" {
		return nil
	}
	var preResp struct {
		Data struct {
			Issue *struct {
				ID        string `json:"id"`
				UpdatedAt string `json:"updatedAt"`
			} `json:"issue"`
		} `json:"data"`
		Errors []linearGraphQLError `json:"errors"`
	}
	statusCode, err := c.doLinearGraphQL(ctx, endpoint, apiKey, linearIssueETagQuery, map[string]any{"id": issueID}, &preResp, secrets)
	if err != nil {
		return failWriteback("", "UPSTREAM_ERROR", err.Error(), true, secrets)
	}
	if statusCode < 200 || statusCode >= 300 {
		return failWriteback("", fmt.Sprintf("HTTP_%d", statusCode), fmt.Sprintf("linear pre-check HTTP %d", statusCode), isRetryableHTTP(statusCode), secrets)
	}
	if len(preResp.Errors) > 0 || preResp.Data.Issue == nil {
		return failWriteback("", "NOT_FOUND", "linear issue not found for optimistic lock verification", false, secrets)
	}
	currentETag := linearIssueETag(preResp.Data.Issue.ID, preResp.Data.Issue.UpdatedAt)
	if strings.TrimSpace(expectedETag) != currentETag {
		return &extsdk.WritebackResponse{
			Status:    extsdk.WritebackStatusFailed,
			ErrorCode: "CONFLICT_STALE_ETAG",
			Message:   "linear issue ETag mismatch; refresh projection before retrying writeback",
			Retryable: false,
		}
	}
	return nil
}

func (c *Connector) wbUpdateIssue(
	ctx context.Context,
	endpoint, apiKey, originTag string,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) (*extsdk.WritebackResponse, error) {
	issueID := configString(req.Payload, "source_pk", "issue_id", "id")
	if issueID == "" {
		return failWriteback(req.RequestID, "INVALID_PAYLOAD", "update_issue requires issue_id or source_pk", false, secrets), nil
	}

	if mismatch := c.verifyIssueETag(ctx, endpoint, apiKey, issueID, req.IfMatchETag, secrets); mismatch != nil {
		mismatch.RequestID = req.RequestID
		return mismatch, nil
	}

	input := map[string]any{}
	if title := configString(req.Payload, "title"); title != "" {
		input["title"] = title
	}
	if hasKey(req.Payload, "description") {
		input["description"] = configString(req.Payload, "description")
	} else if hasKey(req.Payload, "description_md") {
		input["description"] = configString(req.Payload, "description_md")
	}
	if prioStr := configString(req.Payload, "priority"); prioStr != "" {
		if p, ok := canonicalPriorityToLinear(prioStr); ok {
			input["priority"] = p
		}
	} else if rawP, ok := payloadInt(req.Payload, "priority"); ok && rawP >= 0 && rawP <= 4 {
		input["priority"] = rawP
	}
	if stateID := configString(req.Payload, "state_id", "stateId"); stateID != "" {
		input["stateId"] = stateID
	} else if statusCat := configString(req.Payload, "status_category"); statusCat != "" {
		if stateMap, ok := req.Payload["state_id_map"].(map[string]any); ok {
			targetType := canonicalStatusToLinearStateType(statusCat)
			if sid, ok := stateMap[statusCat].(string); ok && strings.TrimSpace(sid) != "" {
				input["stateId"] = strings.TrimSpace(sid)
			} else if sid, ok := stateMap[targetType].(string); ok && strings.TrimSpace(sid) != "" {
				input["stateId"] = strings.TrimSpace(sid)
			}
		}
	}
	if assigneeID := configString(req.Payload, "assignee_id", "assigneeId"); assigneeID != "" {
		input["assigneeId"] = assigneeID
	}
	if hasKey(req.Payload, "cycle_id") || hasKey(req.Payload, "cycleId") {
		if cid := configString(req.Payload, "cycle_id", "cycleId"); cid != "" {
			input["cycleId"] = cid
		} else {
			input["cycleId"] = nil
		}
	}
	if dueDate := normalizeDateOnly(configString(req.Payload, "due_date", "dueDate")); dueDate != "" {
		input["dueDate"] = dueDate
	}

	return c.execIssueUpdate(ctx, endpoint, apiKey, issueID, originTag, req.RequestID, input, req.Payload, secrets)
}

func (c *Connector) wbUpdateCycle(
	ctx context.Context,
	endpoint, apiKey, originTag string,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) (*extsdk.WritebackResponse, error) {
	issueID := configString(req.Payload, "source_pk", "issue_id", "id")
	if issueID == "" {
		return failWriteback(req.RequestID, "INVALID_PAYLOAD", "update_cycle requires issue_id or source_pk", false, secrets), nil
	}
	if !hasKey(req.Payload, "cycle_id") && !hasKey(req.Payload, "cycleId") {
		return failWriteback(req.RequestID, "INVALID_PAYLOAD", "update_cycle requires cycle_id", false, secrets), nil
	}

	if mismatch := c.verifyIssueETag(ctx, endpoint, apiKey, issueID, req.IfMatchETag, secrets); mismatch != nil {
		mismatch.RequestID = req.RequestID
		return mismatch, nil
	}

	input := map[string]any{}
	if cid := configString(req.Payload, "cycle_id", "cycleId"); cid != "" {
		input["cycleId"] = cid
	} else {
		input["cycleId"] = nil
	}
	if dueDate := normalizeDateOnly(configString(req.Payload, "due_date", "dueDate")); dueDate != "" {
		input["dueDate"] = dueDate
	}
	if desc := configString(req.Payload, "description", "description_md"); desc != "" {
		input["description"] = desc
	}

	return c.execIssueUpdate(ctx, endpoint, apiKey, issueID, originTag, req.RequestID, input, req.Payload, secrets)
}

func (c *Connector) execIssueUpdate(
	ctx context.Context,
	endpoint, apiKey, issueID, originTag, requestID string,
	input, cfgPayload map[string]any,
	secrets map[string]string,
) (*extsdk.WritebackResponse, error) {
	var gqlResp struct {
		Data struct {
			IssueUpdate struct {
				Success bool         `json:"success"`
				Issue   *linearIssue `json:"issue"`
			} `json:"issueUpdate"`
		} `json:"data"`
		Errors []linearGraphQLError `json:"errors"`
	}
	statusCode, err := c.doLinearGraphQL(ctx, endpoint, apiKey, linearIssueUpdateMutation, map[string]any{
		"id":    issueID,
		"input": input,
	}, &gqlResp, secrets)
	if err != nil {
		return failWriteback(requestID, "UPSTREAM_ERROR", err.Error(), true, secrets), nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return failWriteback(requestID, fmt.Sprintf("HTTP_%d", statusCode), fmt.Sprintf("linear issueUpdate HTTP %d", statusCode), isRetryableHTTP(statusCode), secrets), nil
	}
	if len(gqlResp.Errors) > 0 {
		return failWriteback(requestID, "GRAPHQL_ERROR", gqlResp.Errors[0].Message, false, secrets), nil
	}
	if !gqlResp.Data.IssueUpdate.Success || gqlResp.Data.IssueUpdate.Issue == nil {
		return failWriteback(requestID, "MUTATION_FAILED", "linear issueUpdate returned success=false", false, secrets), nil
	}

	now := c.nowFn()
	iss := *gqlResp.Data.IssueUpdate.Issue
	c.recordLinearIssueWriteback(iss)
	rec := mapLinearIssueToProjectedRecord(iss, defaultLinearTable, cfgPayload, now, false)
	extRef := strings.TrimSpace(iss.Identifier)
	if extRef == "" {
		extRef = iss.ID
	}
	return &extsdk.WritebackResponse{
		RequestID:   requestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: extRef,
		NewETag:     rec.Lineage.SourceETag,
		OriginTag:   originTag,
		Result: map[string]any{
			"source_pk":  iss.ID,
			"identifier": iss.Identifier,
			"url":        iss.URL,
		},
		UpdatedData: rec.Data,
		CompletedAt: now,
	}, nil
}

const linearCommentCreateMutation = `mutation CommentCreate($input: CommentCreateInput!) {
  commentCreate(input: $input) {
    success
    comment {
      id
      body
      url
      createdAt
      updatedAt
      issue { id identifier }
    }
  }
}`

func (c *Connector) wbAddComment(
	ctx context.Context,
	endpoint, apiKey, originTag string,
	req extsdk.WritebackRequest,
	secrets map[string]string,
) (*extsdk.WritebackResponse, error) {
	issueID := configString(req.Payload, "source_pk", "issue_id", "issueId")
	rawBody := configString(req.Payload, "body", "body_md", "comment")
	if issueID == "" || rawBody == "" {
		return failWriteback(req.RequestID, "INVALID_PAYLOAD", "add_comment requires issue_id and non-empty body", false, secrets), nil
	}

	input := map[string]any{
		"issueId": issueID,
		"body":    rawBody,
	}

	var gqlResp struct {
		Data struct {
			CommentCreate struct {
				Success bool           `json:"success"`
				Comment *linearComment `json:"comment"`
			} `json:"commentCreate"`
		} `json:"data"`
		Errors []linearGraphQLError `json:"errors"`
	}
	statusCode, err := c.doLinearGraphQL(ctx, endpoint, apiKey, linearCommentCreateMutation, map[string]any{"input": input}, &gqlResp, secrets)
	if err != nil {
		return failWriteback(req.RequestID, "UPSTREAM_ERROR", err.Error(), true, secrets), nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return failWriteback(req.RequestID, fmt.Sprintf("HTTP_%d", statusCode), fmt.Sprintf("linear add_comment HTTP %d", statusCode), isRetryableHTTP(statusCode), secrets), nil
	}
	if len(gqlResp.Errors) > 0 {
		return failWriteback(req.RequestID, "GRAPHQL_ERROR", gqlResp.Errors[0].Message, false, secrets), nil
	}
	if !gqlResp.Data.CommentCreate.Success || gqlResp.Data.CommentCreate.Comment == nil {
		return failWriteback(req.RequestID, "MUTATION_FAILED", "linear commentCreate returned success=false", false, secrets), nil
	}

	now := c.nowFn()
	comm := *gqlResp.Data.CommentCreate.Comment
	c.recordLinearCommentWriteback(comm.ID, issueID, comm.Body)
	ts := strings.TrimSpace(comm.UpdatedAt)
	if ts == "" {
		ts = strings.TrimSpace(comm.CreatedAt)
	}
	newETag := fmt.Sprintf(`W/"linear-comment:%s:%s"`, comm.ID, ts)
	extRef := comm.URL
	if extRef == "" {
		extRef = comm.ID
	}
	return &extsdk.WritebackResponse{
		RequestID:   req.RequestID,
		Status:      extsdk.WritebackStatusSucceeded,
		ExternalRef: extRef,
		NewETag:     newETag,
		OriginTag:   originTag,
		Result: map[string]any{
			"comment_id": comm.ID,
			"url":        comm.URL,
		},
		CompletedAt: now,
	}, nil
}

type linearGraphQLError struct {
	Message string `json:"message"`
}

func (c *Connector) doLinearGraphQL(
	ctx context.Context,
	endpoint, apiKey, query string,
	variables map[string]any,
	dst any,
	secrets map[string]string,
) (int, error) {
	payload := map[string]any{
		"query":     query,
		"variables": variables,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return 0, errors.New(scrubSecrets(err.Error(), secrets, apiKey))
	}

	authHeader := strings.TrimSpace(apiKey)

	makeReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", authHeader)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "FDBase-ext-conn-linear/"+c.cfg.Version)
		return req, nil
	}

	resp, err := doWithRateLimitRetry(ctx, c.httpClient, makeReq, secrets)
	if err != nil {
		return 0, errors.New(scrubSecrets(err.Error(), secrets, apiKey))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, errors.New("linear api HTTP 429 rate limited")
	}

	raw, err := readBoundedBody(resp.Body, maxLinearRespBytes)
	if err != nil {
		return resp.StatusCode, errors.New(scrubSecrets(err.Error(), secrets, apiKey))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, nil
	}
	if dst != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, dst); err != nil {
			return resp.StatusCode, fmt.Errorf("decode linear graphql response: %s", scrubSecrets(err.Error(), secrets, apiKey))
		}
	}
	return resp.StatusCode, nil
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
		}
	}
	return 0, false
}
