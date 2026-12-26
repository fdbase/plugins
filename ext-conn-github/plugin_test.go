package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func signGitHubPayload(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestGitHubConnector_ManifestCompliance(t *testing.T) {
	conn, err := NewConnector(Config{})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	m := conn.ManifestV2()
	if err := validateDataConnectorManifest(m, capDataConnectorV1); err != nil {
		t.Fatalf("validateDataConnectorManifest: %v", err)
	}
	if m.License != "Apache-2.0" {
		t.Fatalf("expected Apache-2.0 license, got %q", m.License)
	}
	if !m.HasCapability("cap.data.connector/v1") {
		t.Fatalf("expected cap.data.connector/v1 capability")
	}
	if m.Name["en"] == "" || m.Name["zh-CN"] == "" || m.Description["en"] == "" || m.Description["zh-CN"] == "" {
		t.Fatalf("expected complete bilingual name and description")
	}
	if len(m.Permissions.EgressDomains) != 1 || m.Permissions.EgressDomains[0] != "api.github.com" {
		t.Fatalf("expected exact egressDomains [api.github.com], got %v", m.Permissions.EgressDomains)
	}
}

func TestGitHubConnector_BidirectionalMapping(t *testing.T) {
	cases := []struct {
		state       string
		stateReason string
		labels      []string
		wantCat     string
	}{
		{"open", "", []string{"status:backlog"}, "backlog"},
		{"open", "", nil, "todo"},
		{"open", "", []string{"in-progress"}, "in_progress"},
		{"open", "", []string{"needs-review"}, "in_review"},
		{"open", "", []string{"blocked"}, "blocked"},
		{"closed", "completed", nil, "done"},
		{"closed", "not_planned", nil, "cancelled"},
		{"closed", "", []string{"wontfix"}, "cancelled"},
	}
	for _, tc := range cases {
		cat, _ := githubStatusToCanonical(tc.state, tc.stateReason, tc.labels)
		if cat != tc.wantCat {
			t.Errorf("githubStatusToCanonical(%q,%q,%v) = %q, want %q", tc.state, tc.stateReason, tc.labels, cat, tc.wantCat)
		}
	}

	st, sr, lbs := canonicalStatusToGitHub("cancelled", []string{"bug", "status:in_progress"})
	if st != "closed" || sr != "not_planned" {
		t.Fatalf("unexpected cancelled outbound mapping: state=%q reason=%q", st, sr)
	}
	if strings.Join(lbs, ",") != "bug,status:cancelled" {
		t.Fatalf("unexpected cancelled labels: %v", lbs)
	}

	if got := githubPriorityToCanonical([]string{"priority:P0", "bug"}); got != "P0" {
		t.Fatalf("expected P0, got %q", got)
	}
	if got := githubPriorityToCanonical([]string{"low"}); got != "P3" {
		t.Fatalf("expected P3, got %q", got)
	}
	updatedPrio := applyCanonicalPriorityLabel([]string{"bug", "priority:P3"}, "P1")
	if strings.Join(updatedPrio, ",") != "bug,priority:P1" {
		t.Fatalf("unexpected priority labels: %v", updatedPrio)
	}
}

func TestGitHubConnector_SyncBatch_Pagination_PRFilter_And_Lineage(t *testing.T) {
	var mockURL string
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gh_test_token_valid" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/repos/acme/core/issues" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("page") == "2" {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":           202,
					"node_id":      "I_kwDO_202",
					"number":       43,
					"title":        "Ship v2 webhooks",
					"body":         "Done",
					"state":        "closed",
					"state_reason": "completed",
					"html_url":     "https://github.com/acme/core/issues/43",
					"assignee":     map[string]any{"id": 9, "login": "bob"},
					"labels":       []map[string]any{{"name": "priority:P1"}},
					"updated_at":   "2026-12-21T12:00:00Z",
				},
			})
			return
		}
		// Page 1 must apply 5s lookback window to 2026-12-20T00:00:00Z -> 2026-12-19T23:59:55Z.
		if r.URL.Query().Get("since") != "2026-12-19T23:59:55Z" {
			t.Errorf("expected since cursor query param with 5s lookback, got %q", r.URL.RawQuery)
		}
		w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/core/issues?page=2&state=all>; rel="next", <%s/repos/acme/core/issues?page=2>; rel="last"`, mockURL, mockURL))
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"id":         201,
				"node_id":    "I_kwDO_201",
				"number":     42,
				"title":      "Fix auth race",
				"body":       "Details",
				"state":      "open",
				"html_url":   "https://github.com/acme/core/issues/42",
				"assignee":   map[string]any{"id": 7, "login": "alice", "email": "Alice@Acme.io"},
				"labels":     []map[string]any{{"name": "in-progress"}, {"name": "priority:P0"}, {"name": "backend"}},
				"milestone":  map[string]any{"number": 3, "title": "M2", "due_on": "2026-12-31T00:00:00Z"},
				"updated_at": "2026-12-21T10:00:00Z",
			},
			{
				"id":           999,
				"node_id":      "PR_kwDO_999",
				"number":       99,
				"title":        "Refactor PR",
				"state":        "open",
				"pull_request": map[string]any{"url": "https://api.github.com/repos/acme/core/pulls/99"},
				"updated_at":   "2026-12-21T10:30:00Z",
			},
		})
	}))
	defer mockAPI.Close()
	mockURL = mockAPI.URL

	fixedNow := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	conn, err := NewConnector(Config{
		BaseURL:         mockAPI.URL,
		AllowCustomBase: true,
		Now:             func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	// Page 1: PR filtered by default.
	params1, _ := json.Marshal(wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn_gh_1",
			SpaceSlug:   "eng",
			SourceTable: "github.issues",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Cursor:      &extsdk.SyncCursor{Column: "updated_at", Value: "2026-12-20T00:00:00Z"},
			BatchSize:   50,
			Config: map[string]any{
				"owner":               "acme",
				"repo":                "core",
				"board_ref":           "board_eng",
				"context_project_uri": "fdb://eng/ext:projects/project/p1",
			},
			Secrets: map[string]string{"github_token": "gh_test_token_valid"},
		},
	})
	raw1, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorSyncBatch, params1)
	if rpcErr != nil {
		t.Fatalf("sync_batch page 1 rpcErr: %v", rpcErr)
	}
	var resp1 extsdk.SyncBatchResponse
	if err := json.Unmarshal(raw1, &resp1); err != nil {
		t.Fatalf("unmarshal resp1: %v", err)
	}
	if len(resp1.Records) != 1 || !resp1.HasMore || resp1.NextCursor == nil || resp1.NextCursor.OpaqueToken == "" {
		t.Fatalf("unexpected page 1 response: %+v", resp1)
	}
	if resp1.NextCursor.Value != "2026-12-20T00:00:00Z" {
		t.Fatalf("expected page 1 NextCursor.Value to stay pinned while HasMore=true, got %q", resp1.NextCursor.Value)
	}
	rec := resp1.Records[0]
	if err := rec.Validate(); err != nil {
		t.Fatalf("ProjectedRecord.Validate failed: %v", err)
	}
	if rec.SourcePK != "I_kwDO_201" || rec.Lineage.SourceSystem != "github" || rec.Lineage.SourceChecksum == "" || rec.Lineage.SourceETag == "" {
		t.Fatalf("incomplete 5-field lineage: %+v", rec.Lineage)
	}
	if rec.Data["status_category"] != "in_progress" || rec.Data["priority"] != "P0" || rec.Data["assignee_id"] != "email:alice@acme.io" || rec.Data["due_date"] != "2026-12-31" {
		t.Fatalf("unexpected mapped data: %+v", rec.Data)
	}

	// Page 2 using Link rel="next" OpaqueToken.
	params2, _ := json.Marshal(wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn_gh_1",
			SpaceSlug:   "eng",
			SourceTable: "github.issues",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Cursor:      resp1.NextCursor,
			Config:      map[string]any{"owner": "acme", "repo": "core"},
			Secrets:     map[string]string{"github_token": "gh_test_token_valid"},
		},
	})
	raw2, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorSyncBatch, params2)
	if rpcErr != nil {
		t.Fatalf("sync_batch page 2 rpcErr: %v", rpcErr)
	}
	var resp2 extsdk.SyncBatchResponse
	_ = json.Unmarshal(raw2, &resp2)
	if len(resp2.Records) != 1 || resp2.HasMore {
		t.Fatalf("unexpected page 2 response: %+v", resp2)
	}
	if resp2.Records[0].Data["status_category"] != "done" || resp2.Records[0].Data["assignee_id"] != "ext:github:bob" {
		t.Fatalf("unexpected page 2 mapping: %+v", resp2.Records[0].Data)
	}
	if resp2.NextCursor == nil || resp2.NextCursor.Value != "2026-12-21T12:00:00Z" || resp2.NextCursor.OpaqueToken != "" {
		t.Fatalf("expected page 2 NextCursor committed to max updated_at with empty OpaqueToken, got %+v", resp2.NextCursor)
	}

	// Explicitly include PRs and verify is_pull_request flag.
	paramsPR, _ := json.Marshal(wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn_gh_1",
			SpaceSlug:   "eng",
			SourceTable: "github.issues",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Cursor:      &extsdk.SyncCursor{Value: "2026-12-20T00:00:00Z"},
			Config:      map[string]any{"owner": "acme", "repo": "core", "include_pull_requests": true},
			Secrets:     map[string]string{"github_token": "gh_test_token_valid"},
		},
	})
	rawPR, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorSyncBatch, paramsPR)
	if rpcErr != nil {
		t.Fatalf("sync_batch include PR rpcErr: %v", rpcErr)
	}
	var respPR extsdk.SyncBatchResponse
	_ = json.Unmarshal(rawPR, &respPR)
	if len(respPR.Records) != 2 || respPR.Records[1].Data["is_pull_request"] != true {
		t.Fatalf("expected PR record with is_pull_request=true, got %+v", respPR.Records)
	}
}

func TestGitHubConnector_IngestWebhook_Signature_Events_And_LoopPrevention(t *testing.T) {
	conn, err := NewConnector(Config{})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	secret := "whsec_github_test_987654"
	issueBody, _ := json.Marshal(map[string]any{
		"action": "edited",
		"repository": map[string]any{
			"name":  "core",
			"owner": map[string]any{"login": "acme"},
		},
		"issue": map[string]any{
			"id":         301,
			"node_id":    "I_kwDO_301",
			"number":     77,
			"title":      "Webhook updated issue",
			"body":       "Updated from GitHub UI",
			"state":      "open",
			"labels":     []map[string]any{{"name": "blocked"}, {"name": "P1"}},
			"assignee":   map[string]any{"id": 11, "login": "carol"},
			"updated_at": "2026-12-25T06:00:00Z",
		},
	})

	// 1. Valid HMAC-SHA256 signature succeeds.
	validParams, _ := json.Marshal(wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn_gh_1",
			SpaceSlug:   "eng",
			SourceTable: "github.issues",
			Headers: map[string]string{
				"X-Hub-Signature-256": signGitHubPayload(secret, issueBody),
				"X-GitHub-Delivery":   "deliv-gh-001",
				"X-GitHub-Event":      "issues",
			},
			RawBody: issueBody,
			Secrets: map[string]string{"webhook_secret": secret},
		},
	})
	rawValid, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorIngestWebhook, validParams)
	if rpcErr != nil {
		t.Fatalf("valid webhook rpcErr: %v", rpcErr)
	}
	var validResp extsdk.IngestWebhookResponse
	_ = json.Unmarshal(rawValid, &validResp)
	if !validResp.Verified || validResp.Rejected || validResp.Ignored || validResp.DeliveryID != "deliv-gh-001" || len(validResp.Records) != 1 {
		t.Fatalf("unexpected valid webhook response: %+v", validResp)
	}
	if err := validResp.Records[0].Validate(); err != nil {
		t.Fatalf("webhook record invalid: %v", err)
	}
	if validResp.Records[0].Data["status_category"] != "blocked" || validResp.Records[0].Data["priority"] != "P1" {
		t.Fatalf("unexpected webhook mapped data: %+v", validResp.Records[0].Data)
	}

	// 2. Forged signature hard-rejected (triggers HTTP 401 on host).
	forgedParams, _ := json.Marshal(wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn_gh_1",
			SpaceSlug:   "eng",
			SourceTable: "github.issues",
			Headers: map[string]string{
				"X-Hub-Signature-256": "sha256=" + strings.Repeat("0", 64),
				"X-GitHub-Delivery":   "deliv-forged",
				"X-GitHub-Event":      "issues",
			},
			RawBody: issueBody,
			Secrets: map[string]string{"webhook_secret": secret},
		},
	})
	rawForged, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorIngestWebhook, forgedParams)
	if rpcErr != nil {
		t.Fatalf("forged webhook unexpected rpcErr: %v", rpcErr)
	}
	var forgedResp extsdk.IngestWebhookResponse
	_ = json.Unmarshal(rawForged, &forgedResp)
	if forgedResp.Verified || !forgedResp.Rejected {
		t.Fatalf("expected forged signature to be rejected, got %+v", forgedResp)
	}

	// 3. Anti-loop guard suppresses recent FDBase writeback comment echo within TTL (no permanent origin tag).
	conn.recordGitHubCommentWriteback(githubComment{ID: 501, NodeID: "IC_kwDO_501", Body: "Synced from FDBase"}, "acme", "core", 77)
	echoCommentBody, _ := json.Marshal(map[string]any{
		"action": "created",
		"repository": map[string]any{
			"name":  "core",
			"owner": map[string]any{"login": "acme"},
		},
		"issue": map[string]any{"id": 301, "node_id": "I_kwDO_301", "number": 77},
		"comment": map[string]any{
			"id":         501,
			"node_id":    "IC_kwDO_501",
			"body":       "Synced from FDBase",
			"updated_at": "2026-12-25T06:01:00Z",
		},
	})
	echoParams, _ := json.Marshal(wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn_gh_1",
			SpaceSlug:   "eng",
			SourceTable: "github.comments",
			Headers: map[string]string{
				"x-hub-signature-256": signGitHubPayload(secret, echoCommentBody),
				"x-github-delivery":   "deliv-echo-1",
				"x-github-event":      "issue_comment",
			},
			RawBody: echoCommentBody,
			Secrets: map[string]string{"webhook_secret": secret},
		},
	})
	rawEcho, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorIngestWebhook, echoParams)
	if rpcErr != nil {
		t.Fatalf("echo webhook rpcErr: %v", rpcErr)
	}
	var echoResp extsdk.IngestWebhookResponse
	_ = json.Unmarshal(rawEcho, &echoResp)
	if !echoResp.Verified || !echoResp.Ignored || len(echoResp.Records) != 0 {
		t.Fatalf("expected recent writeback comment echo to be ignored, got %+v", echoResp)
	}

	// 4. Non-origin issue_comment produces projected comment record.
	humanCommentBody, _ := json.Marshal(map[string]any{
		"action": "created",
		"repository": map[string]any{
			"name":  "core",
			"owner": map[string]any{"login": "acme"},
		},
		"issue": map[string]any{"id": 301, "node_id": "I_kwDO_301", "number": 77},
		"comment": map[string]any{
			"id":         502,
			"node_id":    "IC_kwDO_502",
			"body":       "Looks good to ship!",
			"user":       map[string]any{"id": 22, "login": "dave"},
			"updated_at": "2026-12-25T06:02:00Z",
		},
	})
	humanParams, _ := json.Marshal(wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn_gh_1",
			SpaceSlug:   "eng",
			SourceTable: "github.comments",
			Headers: map[string]string{
				"X-Hub-Signature-256": signGitHubPayload(secret, humanCommentBody),
				"X-GitHub-Delivery":   "deliv-comm-2",
				"X-GitHub-Event":      "issue_comment",
			},
			RawBody: humanCommentBody,
			Secrets: map[string]string{"webhook_secret": secret},
		},
	})
	rawHuman, _ := conn.Dispatch(context.Background(), wireclient.MethodConnectorIngestWebhook, humanParams)
	var humanResp extsdk.IngestWebhookResponse
	_ = json.Unmarshal(rawHuman, &humanResp)
	if !humanResp.Verified || humanResp.Ignored || len(humanResp.Records) != 1 || humanResp.Records[0].SourcePK != "IC_kwDO_502" {
		t.Fatalf("expected human comment projection, got %+v", humanResp)
	}
}

func TestGitHubConnector_Writeback_AllOperations_And_OptimisticLock(t *testing.T) {
	var (
		mu              sync.Mutex
		capturedBodies  = map[string]map[string]any{}
		currentETag     = `W/"gh-etag-v1"`
		currentUpdated  = "2026-12-25T06:00:00Z"
		currentState    = "open"
		currentLabels   = []map[string]any{{"name": "backend"}}
	)
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gh_wb_token_valid" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/core/issues":
			capturedBodies["create_issue"] = body
			w.Header().Set("ETag", `W/"gh-etag-new"`)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         401,
				"node_id":    "I_kwDO_401",
				"number":     88,
				"title":      body["title"],
				"body":       body["body"],
				"state":      "open",
				"html_url":   "https://github.com/acme/core/issues/88",
				"updated_at": "2026-12-25T07:00:00Z",
			})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/core/issues/88":
			w.Header().Set("ETag", currentETag)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         401,
				"node_id":    "I_kwDO_401",
				"number":     88,
				"title":      "New Task",
				"state":      currentState,
				"labels":     currentLabels,
				"updated_at": currentUpdated,
			})

		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/core/issues/88":
			capturedBodies["update_issue"] = body
			currentETag = `W/"gh-etag-v2"`
			currentUpdated = "2026-12-25T07:05:00Z"
			currentState, _ = body["state"].(string)
			w.Header().Set("ETag", currentETag)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           401,
				"node_id":      "I_kwDO_401",
				"number":       88,
				"title":        "New Task",
				"state":        currentState,
				"state_reason": body["state_reason"],
				"html_url":     "https://github.com/acme/core/issues/88",
				"updated_at":   currentUpdated,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/core/issues/88/comments":
			capturedBodies["add_comment"] = body
			w.Header().Set("ETag", `W/"gh-comm-v1"`)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         701,
				"node_id":    "IC_kwDO_701",
				"body":       body["body"],
				"html_url":   "https://github.com/acme/core/issues/88#issuecomment-701",
				"updated_at": "2026-12-25T07:06:00Z",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			capturedBodies["set_project_field"] = body
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"updateProjectV2ItemFieldValue": map[string]any{
						"projectV2Item": map[string]any{
							"id":        "PVTI_item_1",
							"updatedAt": "2026-12-25T07:07:00Z",
						},
					},
				},
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{BaseURL: mockAPI.URL, AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	dispatchWB := func(req extsdk.WritebackRequest) extsdk.WritebackResponse {
		t.Helper()
		rawParams, _ := json.Marshal(wireclient.ConnectorWritebackParams{Request: req})
		rawResp, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorWriteback, rawParams)
		if rpcErr != nil {
			t.Fatalf("writeback %s rpcErr: %v", req.Operation, rpcErr)
		}
		var out extsdk.WritebackResponse
		if err := json.Unmarshal(rawResp, &out); err != nil {
			t.Fatalf("unmarshal writeback %s: %v", req.Operation, err)
		}
		return out
	}

	secrets := map[string]string{"github_token": "gh_wb_token_valid"}

	// 1. create_issue
	resCreate := dispatchWB(extsdk.WritebackRequest{
		RequestID:   "req-gh-create",
		ApprovalID:  "appr-gh-create",
		ConnectorID: "conn_gh_1",
		SpaceSlug:   "eng",
		Operation:   "create_issue",
		OriginTag:   "fdb:req-gh-create",
		Payload: map[string]any{
			"owner":           "acme",
			"repo":            "core",
			"title":           "New Task",
			"body":            "Implement feature X",
			"status_category": "in_progress",
			"priority":        "P1",
			"assignees":       []string{"alice"},
			"milestone":       3,
		},
		Secrets: extsdk.CloneSecrets(secrets),
	})
	if resCreate.Status != extsdk.WritebackStatusSucceeded || resCreate.ExternalRef != "acme/core#88" || resCreate.NewETag != `W/"gh-etag-new"` {
		t.Fatalf("create_issue failed: %+v", resCreate)
	}
	if capturedBodies["create_issue"]["body"].(string) != "Implement feature X" {
		t.Fatalf("create_issue body must not be polluted with origin tag: %v", capturedBodies["create_issue"]["body"])
	}

	// 2. update_issue with stale ETag rejected with CONFLICT_STALE_ETAG.
	resStale := dispatchWB(extsdk.WritebackRequest{
		RequestID:   "req-gh-stale",
		ApprovalID:  "appr-gh-stale",
		ConnectorID: "conn_gh_1",
		SpaceSlug:   "eng",
		Operation:   "update_issue",
		IfMatchETag: `W/"gh-etag-OLD"`,
		Payload: map[string]any{
			"owner":           "acme",
			"repo":            "core",
			"issue_number":    88,
			"status_category": "done",
		},
		Secrets: extsdk.CloneSecrets(secrets),
	})
	if resStale.Status != extsdk.WritebackStatusFailed || resStale.ErrorCode != "CONFLICT_STALE_ETAG" || resStale.Retryable {
		t.Fatalf("expected CONFLICT_STALE_ETAG, got %+v", resStale)
	}

	// 3. update_issue with matching ETag succeeds.
	resUpdate := dispatchWB(extsdk.WritebackRequest{
		RequestID:   "req-gh-update",
		ApprovalID:  "appr-gh-update",
		ConnectorID: "conn_gh_1",
		SpaceSlug:   "eng",
		Operation:   "update_issue",
		IfMatchETag: `W/"gh-etag-v1"`,
		OriginTag:   "fdb:req-gh-update",
		Payload: map[string]any{
			"owner":           "acme",
			"repo":            "core",
			"issue_number":    88,
			"status_category": "done",
			"priority":        "P0",
			"assignees":       []string{"bob"},
			"milestone":       4,
		},
		Secrets: extsdk.CloneSecrets(secrets),
	})
	if resUpdate.Status != extsdk.WritebackStatusSucceeded || resUpdate.NewETag != `W/"gh-etag-v2"` {
		t.Fatalf("update_issue failed: %+v", resUpdate)
	}
	if capturedBodies["update_issue"]["state"] != "closed" || capturedBodies["update_issue"]["state_reason"] != "completed" {
		t.Fatalf("unexpected update_issue patch: %+v", capturedBodies["update_issue"])
	}

	// 4. add_comment succeeds cleanly without injecting permanent origin tag.
	resComm := dispatchWB(extsdk.WritebackRequest{
		RequestID:   "req-gh-comm",
		ApprovalID:  "appr-gh-comm",
		ConnectorID: "conn_gh_1",
		SpaceSlug:   "eng",
		Operation:   "add_comment",
		OriginTag:   "fdb:req-gh-comm",
		Payload: map[string]any{
			"owner":        "acme",
			"repo":         "core",
			"issue_number": 88,
			"body":         "Approved in FDBase",
		},
		Secrets: extsdk.CloneSecrets(secrets),
	})
	if resComm.Status != extsdk.WritebackStatusSucceeded || resComm.NewETag != `W/"gh-comm-v1"` {
		t.Fatalf("add_comment failed: %+v", resComm)
	}
	if capturedBodies["add_comment"]["body"].(string) != "Approved in FDBase" {
		t.Fatalf("add_comment body must not be polluted with origin tag: %v", capturedBodies["add_comment"]["body"])
	}

	// 5. set_project_field via GraphQL.
	resProj := dispatchWB(extsdk.WritebackRequest{
		RequestID:   "req-gh-proj",
		ApprovalID:  "appr-gh-proj",
		ConnectorID: "conn_gh_1",
		SpaceSlug:   "eng",
		Operation:   "set_project_field",
		Payload: map[string]any{
			"project_id":              "PVT_proj_1",
			"item_id":                 "PVTI_item_1",
			"field_id":                "PVTF_status_1",
			"single_select_option_id": "opt_done",
		},
		Secrets: extsdk.CloneSecrets(secrets),
	})
	if resProj.Status != extsdk.WritebackStatusSucceeded || resProj.ExternalRef != "PVTI_item_1" || resProj.NewETag == "" {
		t.Fatalf("set_project_field failed: %+v", resProj)
	}
}

func TestGitHubConnector_SSRF_Redirect_And_ZeroSecretLeak(t *testing.T) {
	// 1. safeDialContext blocks loopback & cloud metadata IPs.
	for _, raw := range []string{"127.0.0.1", "::1", "10.0.0.1", "169.254.169.254", "100.64.0.2", "::ffff:127.0.0.1", "fd00:ec2::254"} {
		if !isBlockedIP(netip.MustParseAddr(raw)) {
			t.Errorf("expected %s to be blocked", raw)
		}
	}
	dialFn := safeDialContext(&net.Dialer{Timeout: time.Second}, false)
	for _, target := range []string{"127.0.0.1:443", "169.254.169.254:80", "localhost:443", "metadata.google.internal:80"} {
		if _, err := dialFn(context.Background(), "tcp", target); err == nil {
			t.Errorf("expected safeDialContext(%q) to block", target)
		}
	}

	// 2. Fail-closed base URL & GHE host allowlist validation.
	for _, bad := range []string{
		"http://api.github.com",
		"http://169.254.169.254",
		"https://127.0.0.1",
		"https://evil.example.com",
		"https://user:pass@api.github.com",
		"https://api.github.com?token=leak",
	} {
		conn, _ := NewConnector(Config{BaseURL: bad})
		if _, err := conn.resolveBaseURL(nil); err == nil {
			t.Errorf("expected resolveBaseURL(%q) to fail closed", bad)
		}
		conn.Close()
	}
	gheConn, _ := NewConnector(Config{AllowedGHEHosts: []string{"ghe.corp.example"}})
	if _, err := gheConn.resolveBaseURL(map[string]any{"ghe_base_url": "https://ghe.corp.example/api/v3"}); err != nil {
		t.Fatalf("expected allowlisted GHE HTTPS URL to succeed, got %v", err)
	}
	if _, err := gheConn.resolveBaseURL(map[string]any{"ghe_base_url": "http://ghe.corp.example/api/v3"}); err == nil {
		t.Fatalf("expected non-HTTPS GHE URL to be rejected")
	}
	gheConn.Close()

	// 3. Cross-origin redirect blocked and secret zero-leaked.
	evilTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("evil redirect target must never be contacted")
		w.WriteHeader(http.StatusOK)
	}))
	defer evilTarget.Close()

	secretToken := "gh_ultra_secret_token_999"
	redirectingAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilTarget.URL+"/steal?token="+secretToken, http.StatusFound)
	}))
	defer redirectingAPI.Close()

	conn, _ := NewConnector(Config{BaseURL: redirectingAPI.URL, AllowCustomBase: true})
	defer conn.Close()

	_, err := conn.handleSyncBatch(context.Background(), extsdk.Principal{}, extsdk.SyncBatchRequest{
		ConnectorID: "conn_gh_1",
		SpaceSlug:   "eng",
		SourceTable: "github.issues",
		SyncMode:    extsdk.SyncModeIncrementalCursor,
		Config:      map[string]any{"owner": "acme", "repo": "core"},
		Secrets:     map[string]string{"github_token": secretToken},
	})
	if err == nil || !strings.Contains(err.Error(), "cross-origin redirect") {
		t.Fatalf("expected cross-origin redirect rejection, got %v", err)
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Fatalf("error message leaked github_token: %q", err.Error())
	}

	// 4. Rate limit retry and bounded body.
	var hits atomic.Int32
	rlAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{})
	}))
	defer rlAPI.Close()
	rlConn, _ := NewConnector(Config{BaseURL: rlAPI.URL, AllowCustomBase: true})
	defer rlConn.Close()
	if _, err := rlConn.handleSyncBatch(context.Background(), extsdk.Principal{}, extsdk.SyncBatchRequest{
		ConnectorID: "conn_gh_1",
		SpaceSlug:   "eng",
		SourceTable: "github.issues",
		SyncMode:    extsdk.SyncModeFullRefresh,
		Config:      map[string]any{"owner": "acme", "repo": "core"},
		Secrets:     map[string]string{"github_token": "gh_test_rl"},
	}); err != nil {
		t.Fatalf("expected 429 retry to succeed, got %v", err)
	}
	if _, err := readBoundedBody(bytes.NewReader(make([]byte, 129)), 128); err == nil {
		t.Fatalf("expected readBoundedBody to reject oversized response")
	}
}

func TestGitHubConnector_ProxyAwareNoDeadlock(t *testing.T) {
	var proxied atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `[]`)
	}))
	defer proxySrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("NO_PROXY", "")

	hc := newHardenedHTTPClient(false, []string{"api.github.com"}, nil)
	req, _ := http.NewRequest(http.MethodGet, "http://api.github.com/repos/acme/core/issues", nil)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("expected outbound request via loopback proxy to succeed without deadlock, got: %v", err)
	}
	_ = resp.Body.Close()
	if proxied.Load() != 1 {
		t.Fatalf("expected 1 proxied request, got %d", proxied.Load())
	}

	badReq, _ := http.NewRequest(http.MethodGet, "http://169.254.169.254/latest/meta-data/", nil)
	if badResp, err := hc.Do(badReq); err == nil {
		_ = badResp.Body.Close()
		t.Fatalf("expected cloud metadata SSRF target to be blocked")
	}
	if proxied.Load() != 1 {
		t.Fatalf("forbidden SSRF target must never hit proxy")
	}
}

func TestGitHubConnector_NoSyntheticIfMatchHeader(t *testing.T) {
	var seenPatchIfMatch []string
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/core/issues/55":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         550,
				"node_id":    "I_kwDO_550",
				"number":     55,
				"title":      "Synthetic ETag test",
				"state":      "open",
				"updated_at": "2026-12-25T06:00:00Z",
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/core/issues/55":
			seenPatchIfMatch = append(seenPatchIfMatch, r.Header.Get("If-Match"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         550,
				"node_id":    "I_kwDO_550",
				"number":     55,
				"title":      "Synthetic ETag test",
				"state":      "closed",
				"updated_at": "2026-12-25T06:05:00Z",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{BaseURL: mockAPI.URL, AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	// Supply synthetic ETag produced by sync_batch (`W/"github:I_kwDO_550:2026-12-25T06:00:00Z"`).
	params, _ := json.Marshal(wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "req-synth-etag",
			ApprovalID:  "appr-synth-etag",
			ConnectorID: "conn_gh_1",
			SpaceSlug:   "eng",
			Operation:   "update_issue",
			IfMatchETag: `W/"github:I_kwDO_550:2026-12-25T06:00:00Z"`,
			Payload: map[string]any{
				"owner":           "acme",
				"repo":            "core",
				"issue_number":    55,
				"status_category": "done",
			},
			Secrets: map[string]string{"github_token": "gh_tok"},
		},
	})
	rawResp, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorWriteback, params)
	if rpcErr != nil {
		t.Fatalf("rpcErr: %v", rpcErr)
	}
	var resp extsdk.WritebackResponse
	_ = json.Unmarshal(rawResp, &resp)
	if resp.Status != extsdk.WritebackStatusSucceeded {
		t.Fatalf("expected update with matching synthetic ETag to succeed, got %+v", resp)
	}
	if len(seenPatchIfMatch) != 1 || seenPatchIfMatch[0] != "" {
		t.Fatalf("PATCH must NOT send synthetic If-Match header to GitHub, got %q", seenPatchIfMatch)
	}
}

func TestGitHubConnector_AntiLoopGuard_BodyFieldOnlyHumanEditAndTTL(t *testing.T) {
	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/core/issues":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         801,
				"node_id":    "I_kwDO_801",
				"number":     801,
				"title":      body["title"],
				"body":       body["body"],
				"state":      "open",
				"labels":     []map[string]any{{"name": "status:todo"}},
				"updated_at": "2026-12-25T10:00:00Z",
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/core/issues/801":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           801,
				"node_id":      "I_kwDO_801",
				"number":       801,
				"title":        "Anti-loop issue",
				"body":         "Clean markdown body",
				"state":        "closed",
				"state_reason": "completed",
				"labels":       []map[string]any{{"name": "priority:P0"}},
				"assignees":    []map[string]any{{"login": "bob"}},
				"updated_at":   "2026-12-25T10:00:05Z",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{
		BaseURL:         mockAPI.URL,
		AllowCustomBase: true,
		Now:             getNow,
		AntiLoopTTL:     30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	secret := "whsec_gh_loop"
	sendIssueWebhook := func(issueObj map[string]any) extsdk.IngestWebhookResponse {
		t.Helper()
		rawBody, _ := json.Marshal(map[string]any{
			"action":     "edited",
			"repository": map[string]any{"name": "core", "owner": map[string]any{"login": "acme"}},
			"issue":      issueObj,
		})
		params, _ := json.Marshal(wireclient.ConnectorIngestWebhookParams{
			Request: extsdk.IngestWebhookRequest{
				ConnectorID: "conn_gh_1",
				SpaceSlug:   "eng",
				SourceTable: "github.issues",
				Headers: map[string]string{
					"X-Hub-Signature-256": signGitHubPayload(secret, rawBody),
					"X-GitHub-Event":      "issues",
				},
				RawBody: rawBody,
				Secrets: map[string]string{"webhook_secret": secret},
			},
		})
		out, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorIngestWebhook, params)
		if rpcErr != nil {
			t.Fatalf("webhook rpcErr: %v", rpcErr)
		}
		var resp extsdk.IngestWebhookResponse
		_ = json.Unmarshal(out, &resp)
		return resp
	}

	// 1. Writeback create_issue -> matching echo suppressed within TTL.
	wbCreate, _ := json.Marshal(wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-gh-loop-1",
			ApprovalID:  "appr-gh-loop-1",
			ConnectorID: "conn_gh_1",
			SpaceSlug:   "eng",
			Operation:   "create_issue",
			Payload:     map[string]any{"owner": "acme", "repo": "core", "title": "Anti-loop issue", "body": "Clean markdown body"},
			Secrets:     map[string]string{"github_token": "gh_tok"},
		},
	})
	if _, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorWriteback, wbCreate); rpcErr != nil {
		t.Fatalf("create_issue rpcErr: %v", rpcErr)
	}

	echoCreate := sendIssueWebhook(map[string]any{
		"id": 801, "node_id": "I_kwDO_801", "number": 801, "title": "Anti-loop issue", "body": "Clean markdown body",
		"state": "open", "labels": []map[string]any{{"name": "status:todo"}}, "updated_at": "2026-12-25T10:00:01Z",
	})
	if !echoCreate.Verified || !echoCreate.Ignored || len(echoCreate.Records) != 0 {
		t.Fatalf("expected create_issue echo suppressed, got %+v", echoCreate)
	}

	// 2. Subsequent human edit on same issue (label/status change) MUST NOT be blackholed!
	humanEdit := sendIssueWebhook(map[string]any{
		"id": 801, "node_id": "I_kwDO_801", "number": 801, "title": "Anti-loop issue", "body": "Clean markdown body",
		"state": "open", "labels": []map[string]any{{"name": "status:in_progress"}}, "updated_at": "2026-12-25T10:00:02Z",
	})
	if !humanEdit.Verified || humanEdit.Ignored || len(humanEdit.Records) != 1 {
		t.Fatalf("human edit on FDBase-created issue must NOT be blackholed, got %+v", humanEdit)
	}

	// 3. Field-only writeback (status + priority + assignee, no body change) -> echo MUST be suppressed!
	wbFieldOnly, _ := json.Marshal(wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-gh-loop-2",
			ApprovalID:  "appr-gh-loop-2",
			ConnectorID: "conn_gh_1",
			SpaceSlug:   "eng",
			Operation:   "update_issue",
			Payload:     map[string]any{"owner": "acme", "repo": "core", "issue_number": 801, "status_category": "done", "priority": "P0", "assignees": []string{"bob"}},
			Secrets:     map[string]string{"github_token": "gh_tok"},
		},
	})
	if _, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorWriteback, wbFieldOnly); rpcErr != nil {
		t.Fatalf("update_issue rpcErr: %v", rpcErr)
	}

	fieldEcho := sendIssueWebhook(map[string]any{
		"id": 801, "node_id": "I_kwDO_801", "number": 801, "title": "Anti-loop issue", "body": "Clean markdown body",
		"state": "closed", "state_reason": "completed", "labels": []map[string]any{{"name": "priority:P0"}},
		"assignees": []map[string]any{{"login": "bob"}}, "updated_at": "2026-12-25T10:00:06Z",
	})
	if !fieldEcho.Verified || !fieldEcho.Ignored || len(fieldEcho.Records) != 0 {
		t.Fatalf("expected field-only echo suppressed, got %+v", fieldEcho)
	}

	// 4. After TTL expiry, webhook is no longer suppressed.
	clockMu.Lock()
	curNow = curNow.Add(35 * time.Second)
	clockMu.Unlock()

	afterTTL := sendIssueWebhook(map[string]any{
		"id": 801, "node_id": "I_kwDO_801", "number": 801, "title": "Anti-loop issue", "body": "Clean markdown body",
		"state": "closed", "state_reason": "completed", "labels": []map[string]any{{"name": "priority:P0"}},
		"assignees": []map[string]any{{"login": "bob"}}, "updated_at": "2026-12-25T10:00:36Z",
	})
	if !afterTTL.Verified || afterTTL.Ignored || len(afterTTL.Records) != 1 {
		t.Fatalf("expected webhook after TTL expiry to be ingested, got %+v", afterTTL)
	}
}

func TestGitHubConnector_Writeback_ApprovalIDAndIdempotency(t *testing.T) {
	var apiCalls atomic.Int32
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 901, "node_id": "I_kwDO_901", "number": 901, "title": "Idem", "state": "open", "updated_at": "2026-12-25T10:00:00Z",
		})
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{BaseURL: mockAPI.URL, AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	// 1. Missing ApprovalID rejected with 0 upstream calls.
	noAppr, _ := json.Marshal(wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "req-gh-no-appr",
			ConnectorID: "conn_gh_1",
			SpaceSlug:   "eng",
			Operation:   "create_issue",
			Payload:     map[string]any{"owner": "acme", "repo": "core", "title": "Blocked"},
			Secrets:     map[string]string{"github_token": "gh_tok"},
		},
	})
	rawNoAppr, _ := conn.Dispatch(context.Background(), wireclient.MethodConnectorWriteback, noAppr)
	var respNoAppr extsdk.WritebackResponse
	_ = json.Unmarshal(rawNoAppr, &respNoAppr)
	if respNoAppr.Status != extsdk.WritebackStatusFailed || respNoAppr.ErrorCode != "APPROVAL_REQUIRED" || apiCalls.Load() != 0 {
		t.Fatalf("expected APPROVAL_REQUIRED with 0 calls, got %+v calls=%d", respNoAppr, apiCalls.Load())
	}

	// 2. Duplicate idempotency key returns cached response without calling upstream twice.
	first, _ := json.Marshal(wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "req-gh-idem-1",
			ApprovalID:  "appr-gh-idem-1",
			ConnectorID: "conn_gh_1",
			SpaceSlug:   "eng",
			Operation:   "create_issue",
			Payload:     map[string]any{"owner": "acme", "repo": "core", "title": "Idem", "idempotency_key": "idem-gh-1"},
			Secrets:     map[string]string{"github_token": "gh_tok"},
		},
	})
	raw1, _ := conn.Dispatch(context.Background(), wireclient.MethodConnectorWriteback, first)
	var r1 extsdk.WritebackResponse
	_ = json.Unmarshal(raw1, &r1)
	if r1.Status != extsdk.WritebackStatusSucceeded || apiCalls.Load() != 1 {
		t.Fatalf("expected first writeback succeeded with 1 call, got %+v calls=%d", r1, apiCalls.Load())
	}

	retry, _ := json.Marshal(wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "req-gh-idem-1-retry",
			ApprovalID:  "appr-gh-idem-1",
			ConnectorID: "conn_gh_1",
			SpaceSlug:   "eng",
			Operation:   "create_issue",
			Payload:     map[string]any{"owner": "acme", "repo": "core", "title": "Idem", "idempotency_key": "idem-gh-1"},
			Secrets:     map[string]string{"github_token": "gh_tok"},
		},
	})
	raw2, _ := conn.Dispatch(context.Background(), wireclient.MethodConnectorWriteback, retry)
	var r2 extsdk.WritebackResponse
	_ = json.Unmarshal(raw2, &r2)
	if r2.Status != extsdk.WritebackStatusSucceeded || r2.ExternalRef != r1.ExternalRef || apiCalls.Load() != 1 {
		t.Fatalf("expected cached response with 1 total API call, got %+v calls=%d", r2, apiCalls.Load())
	}
}
