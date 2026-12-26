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

func signLinearPayload(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestLinearConnector_ManifestCompliance(t *testing.T) {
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
	if len(m.Permissions.EgressDomains) != 1 || m.Permissions.EgressDomains[0] != "api.linear.app" {
		t.Fatalf("expected exact egressDomains [api.linear.app], got %v", m.Permissions.EgressDomains)
	}
}

func TestLinearConnector_BidirectionalMapping(t *testing.T) {
	stateCases := []struct {
		st   *linearState
		want string
	}{
		{&linearState{Type: "triage", Name: "Triage"}, "backlog"},
		{&linearState{Type: "backlog", Name: "Backlog"}, "backlog"},
		{&linearState{Type: "unstarted", Name: "Todo"}, "todo"},
		{&linearState{Type: "started", Name: "In Progress"}, "in_progress"},
		{&linearState{Type: "started", Name: "In Review"}, "in_review"},
		{&linearState{Type: "started", Name: "Blocked on Infra"}, "blocked"},
		{&linearState{Type: "completed", Name: "Done"}, "done"},
		{&linearState{Type: "canceled", Name: "Canceled"}, "cancelled"},
	}
	for _, tc := range stateCases {
		got, _ := linearStateToCanonical(tc.st)
		if got != tc.want {
			t.Errorf("linearStateToCanonical(%+v) = %q, want %q", tc.st, got, tc.want)
		}
	}

	if canonicalStatusToLinearStateType("done") != "completed" || canonicalStatusToLinearStateType("cancelled") != "canceled" {
		t.Fatalf("unexpected outbound state type mapping")
	}

	prioCases := []struct {
		num  int
		want string
	}{
		{1, "P0"}, {2, "P1"}, {3, "P2"}, {4, "P3"}, {0, "P2"},
	}
	for _, tc := range prioCases {
		if got := linearPriorityToCanonical(tc.num); got != tc.want {
			t.Errorf("linearPriorityToCanonical(%d) = %q, want %q", tc.num, got, tc.want)
		}
	}
	if p, ok := canonicalPriorityToLinear("P0"); !ok || p != 1 {
		t.Fatalf("expected P0 -> 1, got %d (%v)", p, ok)
	}
	if p, ok := canonicalPriorityToLinear("P3"); !ok || p != 4 {
		t.Fatalf("expected P3 -> 4, got %d (%v)", p, ok)
	}
}

func TestLinearConnector_SyncBatch_GraphQL_Cursor_And_Lineage(t *testing.T) {
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "lin_test_api_key_valid" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var reqBody struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&reqBody)

		after, _ := reqBody.Variables["after"].(string)
		if after == "cur_lin_2" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"issues": map[string]any{
						"nodes": []map[string]any{
							{
								"id":         "lin-uuid-2",
								"identifier": "ENG-43",
								"title":      "Archived task",
								"priority":   4,
								"updatedAt":  "2026-12-25T05:30:00Z",
								"trashed":    true,
								"state":      map[string]any{"id": "st-5", "name": "Canceled", "type": "canceled"},
								"assignee":   map[string]any{"id": "usr-2", "name": "Bob"},
								"team":       map[string]any{"id": "tm-1", "key": "ENG", "name": "Engineering"},
							},
						},
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
					},
				},
			})
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"issues": map[string]any{
					"nodes": []map[string]any{
						{
							"id":          "lin-uuid-1",
							"identifier":  "ENG-42",
							"title":       "Build ontology interface fanout",
							"description": "Implement polymorphic query",
							"priority":    1,
							"dueDate":     "2026-12-30",
							"url":         "https://linear.app/acme/issue/ENG-42",
							"updatedAt":   "2026-12-25T05:00:00Z",
							"state":       map[string]any{"id": "st-2", "name": "In Review", "type": "started"},
							"assignee":    map[string]any{"id": "usr-1", "name": "Alice", "email": "alice@acme.io"},
							"cycle":       map[string]any{"id": "cyc-12", "number": 12, "name": "Cycle 12", "startsAt": "2026-12-20", "endsAt": "2027-01-03"},
							"team":        map[string]any{"id": "tm-1", "key": "ENG", "name": "Engineering"},
							"labels":      map[string]any{"nodes": []map[string]any{{"id": "lb-1", "name": "platform"}}},
						},
					},
					"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "cur_lin_2"},
				},
			},
		})
	}))
	defer mockAPI.Close()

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

	// Page 1
	p1, _ := json.Marshal(wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn_lin_1",
			SpaceSlug:   "eng",
			SourceTable: "linear.issues",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Cursor:      &extsdk.SyncCursor{Column: "updatedAt", Value: "2026-12-24T00:00:00Z"},
			Config:      map[string]any{"team_key": "ENG", "context_project_uri": "fdb://eng/ext:projects/project/p1"},
			Secrets:     map[string]string{"linear_api_key": "lin_test_api_key_valid"},
		},
	})
	raw1, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorSyncBatch, p1)
	if rpcErr != nil {
		t.Fatalf("sync_batch page 1 rpcErr: %v", rpcErr)
	}
	var resp1 extsdk.SyncBatchResponse
	_ = json.Unmarshal(raw1, &resp1)
	decodedCur, isStructured := decodeLinearOpaqueCursor(resp1.NextCursor.OpaqueToken)
	if len(resp1.Records) != 1 || !resp1.HasMore || resp1.NextCursor == nil || !isStructured || decodedCur.After != "cur_lin_2" {
		t.Fatalf("unexpected page 1 response: %+v", resp1)
	}
	if resp1.NextCursor.Value != "2026-12-24T00:00:00Z" {
		t.Fatalf("expected NextCursor.Value to stay pinned while HasMore=true, got %q", resp1.NextCursor.Value)
	}
	rec := resp1.Records[0]
	if err := rec.Validate(); err != nil {
		t.Fatalf("ProjectedRecord.Validate failed: %v", err)
	}
	if rec.SourcePK != "lin-uuid-1" || rec.Lineage.SourceSystem != "linear" || rec.Lineage.SourceChecksum == "" || rec.Lineage.SourceETag == "" {
		t.Fatalf("incomplete 5-field lineage: %+v", rec.Lineage)
	}
	if rec.Data["item_key"] != "ENG-42" || rec.Data["status_category"] != "in_review" || rec.Data["priority"] != "P0" || rec.Data["assignee_id"] != "email:alice@acme.io" || rec.Data["cycle_id"] != "cyc-12" || rec.Data["due_date"] != "2026-12-30" {
		t.Fatalf("unexpected mapped data: %+v", rec.Data)
	}

	// Page 2 (tombstone detection + cursor completion)
	p2, _ := json.Marshal(wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn_lin_1",
			SpaceSlug:   "eng",
			SourceTable: "linear.issues",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Cursor:      resp1.NextCursor,
			Secrets:     map[string]string{"linear_api_key": "lin_test_api_key_valid"},
		},
	})
	raw2, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorSyncBatch, p2)
	if rpcErr != nil {
		t.Fatalf("sync_batch page 2 rpcErr: %v", rpcErr)
	}
	var resp2 extsdk.SyncBatchResponse
	_ = json.Unmarshal(raw2, &resp2)
	if len(resp2.Records) != 1 || resp2.HasMore || !resp2.Records[0].Deleted || resp2.Stats == nil || resp2.Stats.Deleted != 1 {
		t.Fatalf("expected trashed record tombstone, got %+v", resp2)
	}
	if resp2.Records[0].Data["assignee_id"] != "ext:linear:usr-2" {
		t.Fatalf("expected ext:linear:usr-2 fallback identity, got %v", resp2.Records[0].Data["assignee_id"])
	}
	if resp2.NextCursor == nil || resp2.NextCursor.Value != "2026-12-25T05:30:00Z" || resp2.NextCursor.OpaqueToken != "" {
		t.Fatalf("expected final cursor committed to max updatedAt with empty OpaqueToken, got %+v", resp2.NextCursor)
	}
}

func TestLinearConnector_IngestWebhook_Signature_ReplayWindow_And_OriginTag(t *testing.T) {
	fixedNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	conn, err := NewConnector(Config{Now: func() time.Time { return fixedNow }})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	secret := "whsec_linear_test_456789"
	validTS := fixedNow.Add(-30 * time.Second).UnixMilli()
	issuePayload, _ := json.Marshal(map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookId":        "wh-lin-001",
		"webhookTimestamp": validTS,
		"data": map[string]any{
			"id":          "lin-uuid-77",
			"identifier":  "ENG-77",
			"title":       "Webhook issue",
			"description": "Human update",
			"priority":    2,
			"updatedAt":   "2026-12-25T09:59:30Z",
			"state":       map[string]any{"id": "st-1", "name": "In Progress", "type": "started"},
		},
	})

	// 1. Valid signature + fresh timestamp succeeds.
	validParams, _ := json.Marshal(wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn_lin_1",
			SpaceSlug:   "eng",
			SourceTable: "linear.issues",
			Headers: map[string]string{
				"Linear-Signature": signLinearPayload(secret, issuePayload),
				"Linear-Delivery":  "lin-deliv-1",
			},
			RawBody: issuePayload,
			Secrets: map[string]string{"webhook_secret": secret},
		},
	})
	rawValid, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorIngestWebhook, validParams)
	if rpcErr != nil {
		t.Fatalf("valid linear webhook rpcErr: %v", rpcErr)
	}
	var validResp extsdk.IngestWebhookResponse
	_ = json.Unmarshal(rawValid, &validResp)
	if !validResp.Verified || validResp.Rejected || validResp.Ignored || len(validResp.Records) != 1 || validResp.Records[0].SourcePK != "lin-uuid-77" {
		t.Fatalf("unexpected valid linear webhook response: %+v", validResp)
	}

	// 2. Forged signature rejected.
	forgedParams, _ := json.Marshal(wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn_lin_1",
			SpaceSlug:   "eng",
			SourceTable: "linear.issues",
			Headers:     map[string]string{"Linear-Signature": strings.Repeat("a", 64)},
			RawBody:     issuePayload,
			Secrets:     map[string]string{"webhook_secret": secret},
		},
	})
	rawForged, _ := conn.Dispatch(context.Background(), wireclient.MethodConnectorIngestWebhook, forgedParams)
	var forgedResp extsdk.IngestWebhookResponse
	_ = json.Unmarshal(rawForged, &forgedResp)
	if forgedResp.Verified || !forgedResp.Rejected {
		t.Fatalf("expected forged signature rejection, got %+v", forgedResp)
	}

	// 3. Stale webhookTimestamp outside +/-300s replay window rejected even with valid signature.
	stalePayload, _ := json.Marshal(map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": fixedNow.Add(-10 * time.Minute).UnixMilli(),
		"data": map[string]any{
			"id":        "lin-uuid-77",
			"title":     "Replayed payload",
			"updatedAt": "2026-12-25T09:50:00Z",
		},
	})
	staleParams, _ := json.Marshal(wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn_lin_1",
			SpaceSlug:   "eng",
			SourceTable: "linear.issues",
			Headers:     map[string]string{"Linear-Signature": signLinearPayload(secret, stalePayload)},
			RawBody:     stalePayload,
			Secrets:     map[string]string{"webhook_secret": secret},
		},
	})
	rawStale, _ := conn.Dispatch(context.Background(), wireclient.MethodConnectorIngestWebhook, staleParams)
	var staleResp extsdk.IngestWebhookResponse
	_ = json.Unmarshal(rawStale, &staleResp)
	if staleResp.Verified || !staleResp.Rejected || !strings.Contains(staleResp.Reason, "replay window") {
		t.Fatalf("expected stale timestamp rejection, got %+v", staleResp)
	}

	// 4. Anti-loop guard suppresses recent writeback comment echo within TTL (no permanent origin tag needed).
	conn.recordLinearCommentWriteback("comm-lin-1", "lin-uuid-77", "Synced reply")
	echoComment, _ := json.Marshal(map[string]any{
		"action":           "create",
		"type":             "Comment",
		"webhookTimestamp": validTS,
		"data": map[string]any{
			"id":        "comm-lin-1",
			"issueId":   "lin-uuid-77",
			"body":      "Synced reply",
			"updatedAt": "2026-12-25T09:59:45Z",
		},
	})
	echoParams, _ := json.Marshal(wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn_lin_1",
			SpaceSlug:   "eng",
			SourceTable: "linear.comments",
			Headers:     map[string]string{"linear-signature": signLinearPayload(secret, echoComment)},
			RawBody:     echoComment,
			Secrets:     map[string]string{"webhook_secret": secret},
		},
	})
	rawEcho, _ := conn.Dispatch(context.Background(), wireclient.MethodConnectorIngestWebhook, echoParams)
	var echoResp extsdk.IngestWebhookResponse
	_ = json.Unmarshal(rawEcho, &echoResp)
	if !echoResp.Verified || !echoResp.Ignored || len(echoResp.Records) != 0 {
		t.Fatalf("expected recent writeback comment echo to be ignored, got %+v", echoResp)
	}

	// 5. Human Comment webhook produces valid projected record.
	humanComment, _ := json.Marshal(map[string]any{
		"action":           "create",
		"type":             "Comment",
		"webhookTimestamp": validTS,
		"data": map[string]any{
			"id":        "comm-lin-2",
			"issueId":   "lin-uuid-77",
			"body":      "Ready for QA",
			"userId":    "usr-9",
			"updatedAt": "2026-12-25T09:59:50Z",
		},
	})
	humanParams, _ := json.Marshal(wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn_lin_1",
			SpaceSlug:   "eng",
			SourceTable: "linear.comments",
			Headers:     map[string]string{"Linear-Signature": signLinearPayload(secret, humanComment)},
			RawBody:     humanComment,
			Secrets:     map[string]string{"webhook_secret": secret},
		},
	})
	rawHuman, _ := conn.Dispatch(context.Background(), wireclient.MethodConnectorIngestWebhook, humanParams)
	var humanResp extsdk.IngestWebhookResponse
	_ = json.Unmarshal(rawHuman, &humanResp)
	if !humanResp.Verified || humanResp.Ignored || len(humanResp.Records) != 1 || humanResp.Records[0].SourcePK != "comm-lin-2" {
		t.Fatalf("expected human comment record, got %+v", humanResp)
	}
}

func TestLinearConnector_Writeback_AllOperations_And_OptimisticLock(t *testing.T) {
	var (
		mu             sync.Mutex
		capturedInputs = map[string]map[string]any{}
		issueUpdatedAt = "2026-12-25T07:00:00Z"
	)

	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "lin_wb_api_key_valid" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var reqBody struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&reqBody)

		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(reqBody.Query, "issueCreate"):
			in, _ := reqBody.Variables["input"].(map[string]any)
			capturedInputs["create_issue"] = in
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"issueCreate": map[string]any{
						"success": true,
						"issue": map[string]any{
							"id":          "lin-new-1",
							"identifier":  "ENG-101",
							"title":       in["title"],
							"description": in["description"],
							"priority":    1,
							"url":         "https://linear.app/acme/issue/ENG-101",
							"updatedAt":   issueUpdatedAt,
							"state":       map[string]any{"id": "st-1", "name": "Todo", "type": "unstarted"},
						},
					},
				},
			})

		case strings.Contains(reqBody.Query, "IssueETag"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"issue": map[string]any{
						"id":        reqBody.Variables["id"],
						"updatedAt": issueUpdatedAt,
					},
				},
			})

		case strings.Contains(reqBody.Query, "issueUpdate"):
			in, _ := reqBody.Variables["input"].(map[string]any)
			if _, hasCycle := in["cycleId"]; hasCycle && len(in) <= 2 {
				capturedInputs["update_cycle"] = in
			} else {
				capturedInputs["update_issue"] = in
			}
			issueUpdatedAt = "2026-12-25T07:10:00Z"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"issueUpdate": map[string]any{
						"success": true,
						"issue": map[string]any{
							"id":          "lin-new-1",
							"identifier":  "ENG-101",
							"title":       "Updated Linear Task",
							"description": in["description"],
							"priority":    2,
							"cycleId":     in["cycleId"],
							"url":         "https://linear.app/acme/issue/ENG-101",
							"updatedAt":   issueUpdatedAt,
							"state":       map[string]any{"id": "st-done", "name": "Done", "type": "completed"},
						},
					},
				},
			})

		case strings.Contains(reqBody.Query, "commentCreate"):
			in, _ := reqBody.Variables["input"].(map[string]any)
			capturedInputs["add_comment"] = in
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"commentCreate": map[string]any{
						"success": true,
						"comment": map[string]any{
							"id":        "lin-comm-1",
							"body":      in["body"],
							"url":       "https://linear.app/acme/issue/ENG-101#comment-1",
							"updatedAt": "2026-12-25T07:12:00Z",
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
		_ = json.Unmarshal(rawResp, &out)
		return out
	}

	secrets := map[string]string{"linear_api_key": "lin_wb_api_key_valid"}

	// 1. create_issue
	resCreate := dispatchWB(extsdk.WritebackRequest{
		RequestID:   "req-lin-1",
		ApprovalID:  "appr-lin-1",
		ConnectorID: "conn_lin_1",
		SpaceSlug:   "eng",
		Operation:   "create_issue",
		OriginTag:   "fdb:req-lin-1",
		Payload: map[string]any{
			"team_id":     "tm-1",
			"title":       "Build Linear Connector",
			"description": "Specs attached",
			"priority":    "P0",
			"due_date":    "2026-12-31",
		},
		Secrets: extsdk.CloneSecrets(secrets),
	})
	if resCreate.Status != extsdk.WritebackStatusSucceeded || resCreate.ExternalRef != "ENG-101" || resCreate.NewETag == "" {
		t.Fatalf("create_issue failed: %+v", resCreate)
	}
	if strings.Contains(capturedInputs["create_issue"]["description"].(string), "fdbase-origin") {
		t.Fatalf("create_issue must not inject permanent origin tag into body: %v", capturedInputs["create_issue"]["description"])
	}

	// 2. update_issue with stale ETag rejected.
	resStale := dispatchWB(extsdk.WritebackRequest{
		RequestID:   "req-lin-stale",
		ApprovalID:  "appr-lin-stale",
		ConnectorID: "conn_lin_1",
		SpaceSlug:   "eng",
		Operation:   "update_issue",
		IfMatchETag: `W/"linear:lin-new-1:2026-01-01T00:00:00Z"`,
		Payload: map[string]any{
			"source_pk": "lin-new-1",
			"title":     "Should fail",
		},
		Secrets: extsdk.CloneSecrets(secrets),
	})
	if resStale.Status != extsdk.WritebackStatusFailed || resStale.ErrorCode != "CONFLICT_STALE_ETAG" || resStale.Retryable {
		t.Fatalf("expected CONFLICT_STALE_ETAG, got %+v", resStale)
	}

	// 3. update_issue with matching ETag succeeds.
	resUpdate := dispatchWB(extsdk.WritebackRequest{
		RequestID:   "req-lin-2",
		ApprovalID:  "appr-lin-2",
		ConnectorID: "conn_lin_1",
		SpaceSlug:   "eng",
		Operation:   "update_issue",
		IfMatchETag: resCreate.NewETag,
		OriginTag:   "fdb:req-lin-2",
		Payload: map[string]any{
			"source_pk":       "lin-new-1",
			"title":           "Updated Linear Task",
			"description":     "Updated body",
			"priority":        "P1",
			"status_category": "done",
			"state_id_map":    map[string]any{"completed": "st-done"},
		},
		Secrets: extsdk.CloneSecrets(secrets),
	})
	if resUpdate.Status != extsdk.WritebackStatusSucceeded || resUpdate.NewETag == resCreate.NewETag {
		t.Fatalf("update_issue failed or etag did not advance: %+v", resUpdate)
	}
	if capturedInputs["update_issue"]["stateId"] != "st-done" {
		t.Fatalf("expected stateId=st-done, got %v", capturedInputs["update_issue"]["stateId"])
	}

	// 4. update_cycle with latest ETag succeeds.
	resCycle := dispatchWB(extsdk.WritebackRequest{
		RequestID:   "req-lin-3",
		ApprovalID:  "appr-lin-3",
		ConnectorID: "conn_lin_1",
		SpaceSlug:   "eng",
		Operation:   "update_cycle",
		IfMatchETag: resUpdate.NewETag,
		OriginTag:   "fdb:req-lin-3",
		Payload: map[string]any{
			"source_pk": "lin-new-1",
			"cycle_id":  "cyc-13",
			"due_date":  "2027-01-10",
		},
		Secrets: extsdk.CloneSecrets(secrets),
	})
	if resCycle.Status != extsdk.WritebackStatusSucceeded || capturedInputs["update_cycle"]["cycleId"] != "cyc-13" {
		t.Fatalf("update_cycle failed: %+v, captured=%+v", resCycle, capturedInputs["update_cycle"])
	}

	// 5. add_comment succeeds cleanly without injecting permanent origin tag.
	resComm := dispatchWB(extsdk.WritebackRequest{
		RequestID:   "req-lin-4",
		ApprovalID:  "appr-lin-4",
		ConnectorID: "conn_lin_1",
		SpaceSlug:   "eng",
		Operation:   "add_comment",
		OriginTag:   "fdb:req-lin-4",
		Payload: map[string]any{
			"issue_id": "lin-new-1",
			"body":     "Approved cycle move",
		},
		Secrets: extsdk.CloneSecrets(secrets),
	})
	if resComm.Status != extsdk.WritebackStatusSucceeded || capturedInputs["add_comment"]["body"].(string) != "Approved cycle move" {
		t.Fatalf("add_comment failed or body mutated: %+v body=%v", resComm, capturedInputs["add_comment"]["body"])
	}
}

func TestLinearConnector_SSRF_Redirect_And_ZeroSecretLeak(t *testing.T) {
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

	// 2. Base URL validation fails closed.
	for _, bad := range []string{
		"http://api.linear.app",
		"http://169.254.169.254",
		"https://127.0.0.1",
		"https://evil.example.com",
		"https://user:pass@api.linear.app",
		"https://api.linear.app?api_key=leak",
	} {
		conn, _ := NewConnector(Config{BaseURL: bad})
		if _, err := conn.resolveGraphQLEndpoint(); err == nil {
			t.Errorf("expected resolveGraphQLEndpoint(%q) to fail closed", bad)
		}
		conn.Close()
	}

	// 3. Cross-origin redirect blocked and secret zero-leaked.
	evilTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("evil redirect target must never be reached")
		w.WriteHeader(http.StatusOK)
	}))
	defer evilTarget.Close()

	secretKey := "lin_api_ultra_secret_value_888"
	redirectingAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilTarget.URL+"/steal?api_key="+secretKey, http.StatusFound)
	}))
	defer redirectingAPI.Close()

	conn, _ := NewConnector(Config{BaseURL: redirectingAPI.URL, AllowCustomBase: true})
	defer conn.Close()

	_, err := conn.handleSyncBatch(context.Background(), extsdk.Principal{}, extsdk.SyncBatchRequest{
		ConnectorID: "conn_lin_1",
		SpaceSlug:   "eng",
		SourceTable: "linear.issues",
		SyncMode:    extsdk.SyncModeIncrementalCursor,
		Secrets:     map[string]string{"linear_api_key": secretKey},
	})
	if err == nil || !strings.Contains(err.Error(), "cross-origin redirect") {
		t.Fatalf("expected cross-origin redirect rejection, got %v", err)
	}
	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("error message leaked linear_api_key: %q", err.Error())
	}

	// 4. Rate limit retry and bounded body.
	var hits atomic.Int32
	rlAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"issues": map[string]any{
					"nodes":    []map[string]any{},
					"pageInfo": map[string]any{"hasNextPage": false},
				},
			},
		})
	}))
	defer rlAPI.Close()
	rlConn, _ := NewConnector(Config{BaseURL: rlAPI.URL, AllowCustomBase: true})
	defer rlConn.Close()
	if _, err := rlConn.handleSyncBatch(context.Background(), extsdk.Principal{}, extsdk.SyncBatchRequest{
		ConnectorID: "conn_lin_1",
		SpaceSlug:   "eng",
		SourceTable: "linear.issues",
		SyncMode:    extsdk.SyncModeFullRefresh,
		Secrets:     map[string]string{"linear_api_key": "lin_test_rl"},
	}); err != nil {
		t.Fatalf("expected 429 retry to succeed, got %v", err)
	}
	if _, err := readBoundedBody(bytes.NewReader(make([]byte, 129)), 128); err == nil {
		t.Fatalf("expected readBoundedBody to reject oversized response")
	}
}

func TestLinearConnector_ProxyAwareNoDeadlock(t *testing.T) {
	var proxied atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer proxySrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("NO_PROXY", "")

	hc := newHardenedHTTPClient(false, []string{"api.linear.app"}, nil)
	req, _ := http.NewRequest(http.MethodGet, "http://api.linear.app/graphql", nil)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("expected outbound request via loopback proxy to succeed without deadlock, got: %v", err)
	}
	_ = resp.Body.Close()
	if proxied.Load() != 1 {
		t.Fatalf("expected 1 proxied request, got %d", proxied.Load())
	}

	// Direct SSRF target must still be blocked even when proxy is configured.
	badReq, _ := http.NewRequest(http.MethodGet, "http://169.254.169.254/latest/meta-data/", nil)
	if badResp, err := hc.Do(badReq); err == nil {
		_ = badResp.Body.Close()
		t.Fatalf("expected cloud metadata SSRF target to be blocked")
	}
	if proxied.Load() != 1 {
		t.Fatalf("forbidden SSRF target must never hit proxy")
	}
}

func TestLinearConnector_SyncBatch_MultiPage_120Issues_ZeroDataLoss(t *testing.T) {
	const totalIssues = 120
	baseTime := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)

	// Build 120 issues sorted newest-first (DESC) matching real Linear orderBy: updatedAt behavior.
	type mockIssue struct {
		ID        string
		UpdatedAt time.Time
	}
	all := make([]mockIssue, totalIssues)
	for i := 0; i < totalIssues; i++ {
		// Index 0 is newest (+120m), index 119 is oldest (+1m).
		all[i] = mockIssue{
			ID:        fmt.Sprintf("lin-issue-%03d", i+1),
			UpdatedAt: baseTime.Add(time.Duration(totalIssues-i) * time.Minute),
		}
	}
	expectedNewest := all[0].UpdatedAt.Format(time.RFC3339)

	var seenGTE []string
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqBody struct {
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&reqBody)

		first := 50
		if f, ok := reqBody.Variables["first"].(float64); ok && int(f) > 0 {
			first = int(f)
		}
		after, _ := reqBody.Variables["after"].(string)

		// Enforce Linear's updatedAt.gte filter strictly so advancing cursor on Page 1 would drop Page 2+!
		var gteTime time.Time
		if filter, ok := reqBody.Variables["filter"].(map[string]any); ok {
			if ua, ok := filter["updatedAt"].(map[string]any); ok {
				if gteStr, ok := ua["gte"].(string); ok && gteStr != "" {
					seenGTE = append(seenGTE, gteStr)
					gteTime, _ = time.Parse(time.RFC3339Nano, gteStr)
				}
			}
		}

		filtered := make([]mockIssue, 0, len(all))
		for _, item := range all {
			if !gteTime.IsZero() && item.UpdatedAt.Before(gteTime) {
				continue
			}
			filtered = append(filtered, item)
		}

		offset := 0
		if after != "" {
			_, _ = fmt.Sscanf(after, "offset:%d", &offset)
		}
		if offset > len(filtered) {
			offset = len(filtered)
		}
		end := offset + first
		hasNext := true
		if end >= len(filtered) {
			end = len(filtered)
			hasNext = false
		}
		pageSlice := filtered[offset:end]
		nodes := make([]map[string]any, 0, len(pageSlice))
		for _, item := range pageSlice {
			nodes = append(nodes, map[string]any{
				"id":         item.ID,
				"identifier": "ENG-" + item.ID,
				"title":      "Task " + item.ID,
				"priority":   2,
				"updatedAt":  item.UpdatedAt.Format(time.RFC3339),
				"state":      map[string]any{"id": "st-1", "name": "Todo", "type": "unstarted"},
			})
		}
		endCursor := ""
		if hasNext {
			endCursor = fmt.Sprintf("offset:%d", end)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"issues": map[string]any{
					"nodes":    nodes,
					"pageInfo": map[string]any{"hasNextPage": hasNext, "endCursor": endCursor},
				},
			},
		})
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{
		BaseURL:         mockAPI.URL,
		AllowCustomBase: true,
		Now:             func() time.Time { return time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	inputWatermark := "2026-12-24T01:00:00Z"
	expectedLookback := "2026-12-24T00:59:55Z"

	cursor := &extsdk.SyncCursor{Column: "updatedAt", Value: inputWatermark}
	seenIDs := make(map[string]struct{})
	pages := 0
	for {
		pages++
		params, _ := json.Marshal(wireclient.ConnectorSyncBatchParams{
			Request: extsdk.SyncBatchRequest{
				ConnectorID: "conn_lin_120",
				SpaceSlug:   "eng",
				SourceTable: "linear.issues",
				SyncMode:    extsdk.SyncModeIncrementalCursor,
				BatchSize:   50,
				Cursor:      cursor,
				Secrets:     map[string]string{"linear_api_key": "lin_test_120"},
			},
		})
		raw, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorSyncBatch, params)
		if rpcErr != nil {
			t.Fatalf("page %d rpcErr: %v", pages, rpcErr)
		}
		var resp extsdk.SyncBatchResponse
		_ = json.Unmarshal(raw, &resp)
		for _, r := range resp.Records {
			seenIDs[r.SourcePK] = struct{}{}
		}
		if resp.HasMore {
			if resp.NextCursor.Value != inputWatermark {
				t.Fatalf("page %d advanced NextCursor.Value prematurely: got %q want %q", pages, resp.NextCursor.Value, inputWatermark)
			}
			cursor = resp.NextCursor
			continue
		}
		// Final page must commit global maxUpdated and clear OpaqueToken.
		if resp.NextCursor.Value != expectedNewest {
			t.Fatalf("final page NextCursor.Value = %q, want %q", resp.NextCursor.Value, expectedNewest)
		}
		if resp.NextCursor.OpaqueToken != "" {
			t.Fatalf("final page OpaqueToken should be empty, got %q", resp.NextCursor.OpaqueToken)
		}
		break
	}

	if pages != 3 {
		t.Fatalf("expected 3 pages (50+50+20), got %d", pages)
	}
	if len(seenIDs) != totalIssues {
		t.Fatalf("expected all %d issues without data loss, got %d", totalIssues, len(seenIDs))
	}
	if len(seenGTE) != 3 {
		t.Fatalf("expected 3 GraphQL queries with updatedAt.gte, got %v", seenGTE)
	}
	for i, gte := range seenGTE {
		if gte != expectedLookback {
			t.Fatalf("page %d updatedAt.gte = %q, want pinned lookback %q", i+1, gte, expectedLookback)
		}
	}
}

func TestLinearConnector_AntiLoopGuard_BodyFieldOnlyHumanEditAndTTL(t *testing.T) {
	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqBody struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
		in, _ := reqBody.Variables["input"].(map[string]any)
		switch {
		case strings.Contains(reqBody.Query, "issueCreate"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"issueCreate": map[string]any{
						"success": true,
						"issue": map[string]any{
							"id":          "lin-echo-1",
							"identifier":  "ENG-200",
							"title":       in["title"],
							"description": in["description"],
							"priority":    2,
							"updatedAt":   "2026-12-25T10:00:00Z",
							"state":       map[string]any{"id": "st-todo", "name": "Todo", "type": "unstarted"},
						},
					},
				},
			})
		case strings.Contains(reqBody.Query, "issueUpdate"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"issueUpdate": map[string]any{
						"success": true,
						"issue": map[string]any{
							"id":          "lin-echo-1",
							"identifier":  "ENG-200",
							"title":       "Echo Test",
							"description": "Clean body",
							"priority":    2,
							"cycle":       map[string]any{"id": "cyc-99", "number": 99},
							"updatedAt":   "2026-12-25T10:00:05Z",
							"state":       map[string]any{"id": "st-done", "name": "Done", "type": "completed"},
						},
					},
				},
			})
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

	secret := "whsec_lin_loop"
	sendIssueWebhook := func(issueData map[string]any) extsdk.IngestWebhookResponse {
		t.Helper()
		rawBody, _ := json.Marshal(map[string]any{
			"action":           "update",
			"type":             "Issue",
			"webhookTimestamp": getNow().UnixMilli(),
			"data":             issueData,
		})
		params, _ := json.Marshal(wireclient.ConnectorIngestWebhookParams{
			Request: extsdk.IngestWebhookRequest{
				ConnectorID: "conn_lin_1",
				SpaceSlug:   "eng",
				SourceTable: "linear.issues",
				Headers:     map[string]string{"Linear-Signature": signLinearPayload(secret, rawBody)},
				RawBody:     rawBody,
				Secrets:     map[string]string{"webhook_secret": secret},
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

	// 1. Writeback create_issue with body -> matching webhook echo MUST be suppressed within TTL.
	wbCreate, _ := json.Marshal(wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-echo-1",
			ApprovalID:  "appr-echo-1",
			ConnectorID: "conn_lin_1",
			SpaceSlug:   "eng",
			Operation:   "create_issue",
			Payload:     map[string]any{"team_id": "tm-1", "title": "Echo Test", "description": "Clean body"},
			Secrets:     map[string]string{"linear_api_key": "lin_key"},
		},
	})
	if _, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorWriteback, wbCreate); rpcErr != nil {
		t.Fatalf("create_issue rpcErr: %v", rpcErr)
	}

	echo1 := sendIssueWebhook(map[string]any{
		"id": "lin-echo-1", "identifier": "ENG-200", "title": "Echo Test", "description": "Clean body",
		"priority": 2, "updatedAt": "2026-12-25T10:00:01Z",
		"state": map[string]any{"id": "st-todo", "name": "Todo", "type": "unstarted"},
	})
	if !echo1.Verified || !echo1.Ignored || len(echo1.Records) != 0 {
		t.Fatalf("expected create_issue echo to be suppressed, got %+v", echo1)
	}

	// 2. Subsequent human edit on the SAME issue (e.g. changing status or title) MUST NOT be blackholed!
	humanEdit := sendIssueWebhook(map[string]any{
		"id": "lin-echo-1", "identifier": "ENG-200", "title": "Echo Test", "description": "Clean body",
		"priority": 1, "updatedAt": "2026-12-25T10:00:02Z",
		"state": map[string]any{"id": "st-prog", "name": "In Progress", "type": "started"},
	})
	if !humanEdit.Verified || humanEdit.Ignored || len(humanEdit.Records) != 1 {
		t.Fatalf("human edit on FDBase-created issue must NOT be blackholed, got %+v", humanEdit)
	}

	// 3. Field-only writeback (update_cycle, no body change) -> field-only echo MUST be suppressed!
	wbFieldOnly, _ := json.Marshal(wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-echo-2",
			ApprovalID:  "appr-echo-2",
			ConnectorID: "conn_lin_1",
			SpaceSlug:   "eng",
			Operation:   "update_cycle",
			Payload:     map[string]any{"source_pk": "lin-echo-1", "cycle_id": "cyc-99"},
			Secrets:     map[string]string{"linear_api_key": "lin_key"},
		},
	})
	if _, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorWriteback, wbFieldOnly); rpcErr != nil {
		t.Fatalf("update_cycle rpcErr: %v", rpcErr)
	}

	fieldEcho := sendIssueWebhook(map[string]any{
		"id": "lin-echo-1", "identifier": "ENG-200", "title": "Echo Test", "description": "Clean body",
		"priority": 2, "cycleId": "cyc-99", "stateId": "st-done", "updatedAt": "2026-12-25T10:00:06Z",
	})
	if !fieldEcho.Verified || !fieldEcho.Ignored || len(fieldEcho.Records) != 0 {
		t.Fatalf("expected field-only writeback echo to be suppressed, got %+v", fieldEcho)
	}

	// 4. Advance clock past 30s TTL -> same payload is no longer suppressed!
	clockMu.Lock()
	curNow = curNow.Add(35 * time.Second)
	clockMu.Unlock()

	afterTTL := sendIssueWebhook(map[string]any{
		"id": "lin-echo-1", "identifier": "ENG-200", "title": "Echo Test", "description": "Clean body",
		"priority": 2, "cycleId": "cyc-99", "stateId": "st-done", "updatedAt": "2026-12-25T10:00:36Z",
	})
	if !afterTTL.Verified || afterTTL.Ignored || len(afterTTL.Records) != 1 {
		t.Fatalf("expected webhook after TTL expiry to be ingested, got %+v", afterTTL)
	}
}

func TestLinearConnector_Writeback_ApprovalIDAndIdempotency(t *testing.T) {
	var apiCalls atomic.Int32
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"issueCreate": map[string]any{
					"success": true,
					"issue": map[string]any{
						"id":         "lin-idem-1",
						"identifier": "ENG-300",
						"title":      "Idempotent task",
						"updatedAt":  "2026-12-25T10:00:00Z",
					},
				},
			},
		})
	}))
	defer mockAPI.Close()

	conn, err := NewConnector(Config{BaseURL: mockAPI.URL, AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	// 1. Missing ApprovalID must be rejected with 0 upstream calls.
	noApprParams, _ := json.Marshal(wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "req-no-appr",
			ConnectorID: "conn_lin_1",
			SpaceSlug:   "eng",
			Operation:   "create_issue",
			Payload:     map[string]any{"team_id": "tm-1", "title": "Blocked"},
			Secrets:     map[string]string{"linear_api_key": "lin_key"},
		},
	})
	rawNoAppr, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorWriteback, noApprParams)
	if rpcErr != nil {
		t.Fatalf("unexpected rpcErr: %v", rpcErr)
	}
	var noApprResp extsdk.WritebackResponse
	_ = json.Unmarshal(rawNoAppr, &noApprResp)
	if noApprResp.Status != extsdk.WritebackStatusFailed || noApprResp.ErrorCode != "APPROVAL_REQUIRED" || apiCalls.Load() != 0 {
		t.Fatalf("expected APPROVAL_REQUIRED with 0 API calls, got resp=%+v calls=%d", noApprResp, apiCalls.Load())
	}

	// 2. Duplicate idempotency_key returns cached result without calling upstream twice.
	firstParams, _ := json.Marshal(wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "req-idem-1",
			ApprovalID:  "appr-idem-1",
			ConnectorID: "conn_lin_1",
			SpaceSlug:   "eng",
			Operation:   "create_issue",
			Payload:     map[string]any{"team_id": "tm-1", "title": "Idempotent task", "idempotency_key": "idem-lin-key-1"},
			Secrets:     map[string]string{"linear_api_key": "lin_key"},
		},
	})
	rawFirst, _ := conn.Dispatch(context.Background(), wireclient.MethodConnectorWriteback, firstParams)
	var respFirst extsdk.WritebackResponse
	_ = json.Unmarshal(rawFirst, &respFirst)
	if respFirst.Status != extsdk.WritebackStatusSucceeded || apiCalls.Load() != 1 {
		t.Fatalf("expected first call to succeed with 1 API call, got %+v calls=%d", respFirst, apiCalls.Load())
	}

	retryParams, _ := json.Marshal(wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "req-idem-1-retry",
			ApprovalID:  "appr-idem-1",
			ConnectorID: "conn_lin_1",
			SpaceSlug:   "eng",
			Operation:   "create_issue",
			Payload:     map[string]any{"team_id": "tm-1", "title": "Idempotent task", "idempotency_key": "idem-lin-key-1"},
			Secrets:     map[string]string{"linear_api_key": "lin_key"},
		},
	})
	rawRetry, _ := conn.Dispatch(context.Background(), wireclient.MethodConnectorWriteback, retryParams)
	var respRetry extsdk.WritebackResponse
	_ = json.Unmarshal(rawRetry, &respRetry)
	if respRetry.Status != extsdk.WritebackStatusSucceeded || respRetry.ExternalRef != respFirst.ExternalRef || apiCalls.Load() != 1 {
		t.Fatalf("expected idempotent retry to return cached response with 1 total API call, got %+v calls=%d", respRetry, apiCalls.Load())
	}
}
