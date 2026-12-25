package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func signJiraPayload(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func mustDispatch[T any](t *testing.T, conn *Connector, method string, params any) T {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	outRaw, rpcErr := conn.Dispatch(context.Background(), method, raw)
	if rpcErr != nil {
		t.Fatalf("dispatch %s failed: code=%d msg=%s", method, rpcErr.Code, rpcErr.Message)
	}
	var out T
	if err := json.Unmarshal(outRaw, &out); err != nil {
		t.Fatalf("unmarshal %s response: %v (raw=%s)", method, err, string(outRaw))
	}
	return out
}

func TestJiraManifestValidation(t *testing.T) {
	conn, err := NewConnector(Config{AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector failed: %v", err)
	}
	defer conn.Close()

	m := conn.ManifestV2()
	if !m.HasCapability(capDataConnectorV1) {
		t.Fatalf("expected capability %s", capDataConnectorV1)
	}
	if m.Slug != "ext-conn-jira" {
		t.Fatalf("unexpected slug %q", m.Slug)
	}
	props, _ := m.ConfigSchema["properties"].(map[string]any)
	for _, secretKey := range []string{"api_token", "webhook_secret"} {
		def, _ := props[secretKey].(map[string]any)
		if def == nil || def["x-secret"] != true {
			t.Fatalf("expected %s to declare x-secret: true", secretKey)
		}
	}
}

func TestJiraSyncBatchIncrementalCursorAndLineage(t *testing.T) {
	var seenJQLs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/api/3/search" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Basic ") {
			t.Errorf("expected Basic auth header for cloud mode, got %q", r.Header.Get("Authorization"))
		}
		seenJQLs = append(seenJQLs, r.URL.Query().Get("jql"))
		token := r.URL.Query().Get("nextPageToken")
		w.Header().Set("Content-Type", "application/json")
		if token == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"startAt":       0,
				"maxResults":    1,
				"total":         2,
				"nextPageToken": "page-2-tok",
				"issues": []map[string]any{
					{
						"id":  "10042",
						"key": "ENG-42",
						"fields": map[string]any{
							"summary": "Fix auth race condition",
							"description": map[string]any{
								"type":    "doc",
								"version": 1,
								"content": []map[string]any{
									{
										"type": "paragraph",
										"content": []map[string]any{
											{"type": "text", "text": "Detailed ADF description"},
										},
									},
								},
							},
							"status": map[string]any{
								"name":           "In Review",
								"statusCategory": map[string]any{"key": "indeterminate"},
							},
							"priority":  map[string]any{"name": "Highest"},
							"issuetype": map[string]any{"name": "Bug"},
							"project":   map[string]any{"key": "ENG"},
							"assignee": map[string]any{
								"accountId":    "acc-alice",
								"emailAddress": "alice@example.com",
								"displayName":  "Alice",
							},
							"duedate":            "2026-12-30",
							"updated":            "2026-12-25T05:00:00.000+0000",
							"customfield_10016":  5,
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"startAt":    1,
			"maxResults": 1,
			"total":      2,
			"isLast":     true,
			"issues": []map[string]any{
				{
					"id":  "10043",
					"key": "ENG-43",
					"fields": map[string]any{
						"summary": "Blocked deployment task",
						"status": map[string]any{
							"name":           "Blocked",
							"statusCategory": map[string]any{"key": "indeterminate"},
						},
						"priority":  map[string]any{"name": "Low"},
						"issuetype": map[string]any{"name": "Task"},
						"project":   map[string]any{"key": "ENG"},
						"assignee": map[string]any{
							"accountId":    "acc-unmapped",
							"emailAddress": "bob@example.com",
						},
						"updated": "2026-12-25T06:00:00.000+0000",
					},
				},
			},
		})
	}))
	defer srv.Close()

	conn, err := NewConnector(Config{
		BaseURL:         srv.URL,
		AllowCustomBase: true,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	cfg := map[string]any{
		"deployment_mode": "cloud",
		"auth_email":      "bot@example.com",
		"project_keys":    []string{"ENG"},
		"identity_map": map[string]any{
			"acc-alice":       "usr-alice-fdb",
			"bob@example.com": "usr-bob-fdb",
		},
	}

	// Page 1 with incremental cursor.
	resp1 := mustDispatch[extsdk.SyncBatchResponse](t, conn, wireclient.MethodConnectorSyncBatch, wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn-jira-1",
			SpaceSlug:   "eng",
			SourceTable: "jira.issues",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Cursor:      &extsdk.SyncCursor{Column: "updated_at", Value: "2026-12-24T00:00:00Z"},
			BatchSize:   1,
			Config:      cfg,
			Secrets:     map[string]string{"api_token": "ATATT3xSecretJiraToken12345"},
		},
	})
	if !resp1.HasMore || resp1.NextCursor == nil || resp1.NextCursor.OpaqueToken != "page-2-tok" {
		t.Fatalf("expected HasMore with nextPageToken, got %+v", resp1)
	}
	if len(resp1.Records) != 1 {
		t.Fatalf("expected 1 record on page 1, got %d", len(resp1.Records))
	}
	rec1 := resp1.Records[0]
	if err := rec1.Validate(); err != nil {
		t.Fatalf("record lineage validation failed: %v", err)
	}
	// Immutable issue.id as source_pk, mutable ENG-42 in external_key.
	if rec1.SourcePK != "10042" || rec1.Lineage.SourcePK != "10042" {
		t.Fatalf("expected immutable source_pk=10042, got %q", rec1.SourcePK)
	}
	if rec1.Data["external_key"] != "ENG-42" {
		t.Fatalf("expected external_key=ENG-42, got %v", rec1.Data["external_key"])
	}
	if rec1.Lineage.SourceSystem != "jira" || rec1.Lineage.SourceTable != "jira.issues" || rec1.Lineage.SourceChecksum == "" || rec1.Lineage.SourceETag == "" || rec1.Lineage.SyncedAt.IsZero() {
		t.Fatalf("incomplete 5-field lineage: %+v", rec1.Lineage)
	}
	if rec1.Data["status_category"] != "in_review" || rec1.Data["priority"] != "P0" || rec1.Data["kind"] != "bug" {
		t.Fatalf("unexpected canonical mapping: status=%v prio=%v kind=%v", rec1.Data["status_category"], rec1.Data["priority"], rec1.Data["kind"])
	}
	if rec1.Data["assignee_id"] != "usr-alice-fdb" {
		t.Fatalf("expected mapped assignee usr-alice-fdb, got %v", rec1.Data["assignee_id"])
	}
	if rec1.Data["description_md"] != "Detailed ADF description" {
		t.Fatalf("expected ADF description extraction, got %q", rec1.Data["description_md"])
	}

	// Page 2 using returned NextCursor.
	resp2 := mustDispatch[extsdk.SyncBatchResponse](t, conn, wireclient.MethodConnectorSyncBatch, wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn-jira-1",
			SpaceSlug:   "eng",
			SourceTable: "jira.issues",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Cursor:      resp1.NextCursor,
			BatchSize:   1,
			Config:      cfg,
			Secrets:     map[string]string{"api_token": "ATATT3xSecretJiraToken12345"},
		},
	})
	if resp2.HasMore || len(resp2.Records) != 1 {
		t.Fatalf("expected final page with 1 record, got hasMore=%v len=%d", resp2.HasMore, len(resp2.Records))
	}
	rec2 := resp2.Records[0]
	if rec2.Data["status_category"] != "blocked" || rec2.Data["priority"] != "P3" || rec2.Data["assignee_id"] != "usr-bob-fdb" {
		t.Fatalf("unexpected page 2 mapping: %+v", rec2.Data)
	}
	if len(seenJQLs) != 2 || !strings.Contains(seenJQLs[0], `updated >= "2026-12-24 00:00"`) {
		t.Fatalf("expected JQL incremental watermark, got %v", seenJQLs)
	}
}

func TestJiraIngestWebhookSignatureAndOriginTagLoopPrevention(t *testing.T) {
	conn, err := NewConnector(Config{BaseURL: "https://acme.atlassian.net", AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	secret := "whsec_jira_super_secret_001"
	validPayload := []byte(`{
		"webhookEvent": "jira:issue_updated",
		"issue": {
			"id": "10100",
			"key": "ENG-100",
			"fields": {
				"summary": "Updated from Jira UI",
				"status": {"name": "Done", "statusCategory": {"key": "done"}},
				"priority": {"name": "High"},
				"project": {"key": "ENG"},
				"updated": "2026-12-25T05:30:00.000+0000"
			}
		}
	}`)

	// 1. Valid HMAC signature -> accepted & normalized.
	okResp := mustDispatch[extsdk.IngestWebhookResponse](t, conn, wireclient.MethodConnectorIngestWebhook, wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn-jira-1",
			SpaceSlug:   "eng",
			SourceTable: "jira.issues",
			Headers:     map[string]string{"X-Hub-Signature": signJiraPayload(validPayload, secret)},
			RawBody:     validPayload,
			Secrets:     map[string]string{"webhook_secret": secret},
		},
	})
	if !okResp.Verified || okResp.Rejected || okResp.Ignored || len(okResp.Records) != 1 {
		t.Fatalf("expected verified webhook with 1 record, got %+v", okResp)
	}
	if okResp.Records[0].SourcePK != "10100" || okResp.Records[0].Data["status_category"] != "done" || okResp.Records[0].Data["priority"] != "P1" {
		t.Fatalf("unexpected webhook record: %+v", okResp.Records[0])
	}

	// 2. Forged signature -> hard reject.
	forgedResp := mustDispatch[extsdk.IngestWebhookResponse](t, conn, wireclient.MethodConnectorIngestWebhook, wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn-jira-1",
			SpaceSlug:   "eng",
			SourceTable: "jira.issues",
			Headers:     map[string]string{"X-Hub-Signature": "sha256=" + strings.Repeat("aa", 32)},
			RawBody:     validPayload,
			Secrets:     map[string]string{"webhook_secret": secret},
		},
	})
	if forgedResp.Verified || !forgedResp.Rejected {
		t.Fatalf("forged signature must be rejected, got %+v", forgedResp)
	}

	// 3. Origin Tag echo loop prevention (comment_created carrying [fdbase-origin:...]).
	echoPayload := []byte(`{
		"webhookEvent": "comment_created",
		"issue": {"id": "10100", "key": "ENG-100", "fields": {"summary": "Test"}},
		"comment": {"id": "9901", "body": "Approved in FDBase\n\n[fdbase-origin:fdb-wb-12345678-aabbcc]"}
	}`)
	echoResp := mustDispatch[extsdk.IngestWebhookResponse](t, conn, wireclient.MethodConnectorIngestWebhook, wireclient.ConnectorIngestWebhookParams{
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn-jira-1",
			SpaceSlug:   "eng",
			SourceTable: "jira.issues",
			Headers:     map[string]string{"X-Hub-Signature": signJiraPayload(echoPayload, secret)},
			RawBody:     echoPayload,
			Secrets:     map[string]string{"webhook_secret": secret},
		},
	})
	if !echoResp.Verified || !echoResp.Ignored || echoResp.OriginTag != "fdb-wb-12345678-aabbcc" || len(echoResp.Records) != 0 {
		t.Fatalf("expected Origin Tag echo to be suppressed, got %+v", echoResp)
	}
}

func TestJiraWritebackTransitionsProbeAndOptimisticLock(t *testing.T) {
	var transitionPostCount atomic.Int32
	var issueStatus atomic.Value
	issueStatus.Store("To Do")
	var issueUpdated atomic.Value
	issueUpdated.Store("2026-12-25T05:00:00.000+0000")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/rest/api/3/issue":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "10042", "key": "ENG-42"})

		case r.Method == http.MethodPut && r.URL.Path == "/rest/api/3/issue/10042":
			issueUpdated.Store("2026-12-25T05:05:00.000+0000")
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/issue/10042":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":  "10042",
				"key": "ENG-42",
				"fields": map[string]any{
					"summary":  "Ship Jira connector",
					"status":   map[string]any{"name": issueStatus.Load().(string), "statusCategory": map[string]any{"key": "new"}},
					"priority": map[string]any{"name": "Medium"},
					"project":  map[string]any{"key": "ENG"},
					"updated":  issueUpdated.Load().(string),
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/issue/10042/transitions":
			// Only To Do -> In Progress (no required fields) and To Do -> Done (requires resolution) are legal.
			// Direct jump to "In Review" or "Cancelled" is NOT allowed!
			_ = json.NewEncoder(w).Encode(map[string]any{
				"transitions": []map[string]any{
					{
						"id":   "21",
						"name": "Start Progress",
						"to":   map[string]any{"name": "In Progress", "statusCategory": map[string]any{"key": "indeterminate"}},
					},
					{
						"id":   "31",
						"name": "Resolve Issue",
						"to":   map[string]any{"name": "Done", "statusCategory": map[string]any{"key": "done"}},
						"fields": map[string]any{
							"resolution": map[string]any{"required": true, "name": "Resolution"},
						},
					},
				},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/rest/api/3/issue/10042/transitions":
			transitionPostCount.Add(1)
			var reqBody map[string]any
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			tr, _ := reqBody["transition"].(map[string]any)
			if tr["id"] == "21" {
				issueStatus.Store("In Progress")
				issueUpdated.Store("2026-12-25T05:10:00.000+0000")
			} else if tr["id"] == "31" {
				issueStatus.Store("Done")
				issueUpdated.Store("2026-12-25T05:20:00.000+0000")
			}
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPost && r.URL.Path == "/rest/api/3/issueLink":
			w.WriteHeader(http.StatusCreated)

		case r.Method == http.MethodPost && r.URL.Path == "/rest/api/3/issue/10042/comment":
			var reqBody map[string]any
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			if !strings.Contains(extractJiraText(reqBody["body"]), "[fdbase-origin:fdb-wb-c1]") {
				t.Errorf("expected origin tag embedded in comment body")
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cmt-55"})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	conn, err := NewConnector(Config{
		BaseURL:         srv.URL,
		DeploymentMode:  "cloud",
		AuthEmail:       "bot@example.com",
		AllowCustomBase: true,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	secrets := map[string]string{"api_token": "ATATT3xWritebackSecret999"}

	// 1. Stale ETag rejected before any mutation.
	staleResp := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-stale",
			ConnectorID: "conn-jira-1",
			SpaceSlug:   "eng",
			Operation:   "transition_issue",
			IfMatchETag: "jira-outdated-etag",
			Payload:     map[string]any{"source_pk": "10042", "target_status_category": "in_progress"},
			Secrets:     secrets,
		},
	})
	if staleResp.Status != extsdk.WritebackStatusFailed || staleResp.ErrorCode != "CONFLICT_STALE_ETAG" {
		t.Fatalf("expected CONFLICT_STALE_ETAG, got %+v", staleResp)
	}
	validETag := staleResp.NewETag

	// 2. Illegal transition (To Do -> in_review not in transitions list) -> hard reject, 0 POSTs!
	illegalResp := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-illegal",
			ConnectorID: "conn-jira-1",
			SpaceSlug:   "eng",
			Operation:   "transition_issue",
			IfMatchETag: validETag,
			Payload:     map[string]any{"source_pk": "10042", "target_status_category": "in_review"},
			Secrets:     secrets,
		},
	})
	if illegalResp.Status != extsdk.WritebackStatusFailed || illegalResp.ErrorCode != "INVALID_TRANSITION" {
		t.Fatalf("expected INVALID_TRANSITION, got %+v", illegalResp)
	}
	if transitionPostCount.Load() != 0 {
		t.Fatalf("expected 0 transition POSTs for illegal transition, got %d", transitionPostCount.Load())
	}

	// 3. Transition missing required field (Done requires resolution) -> hard reject, 0 POSTs!
	missingFieldResp := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-missing-field",
			ConnectorID: "conn-jira-1",
			SpaceSlug:   "eng",
			Operation:   "transition_issue",
			IfMatchETag: validETag,
			Payload:     map[string]any{"source_pk": "10042", "target_status_category": "done"},
			Secrets:     secrets,
		},
	})
	if missingFieldResp.Status != extsdk.WritebackStatusFailed || missingFieldResp.ErrorCode != "MISSING_REQUIRED_TRANSITION_FIELDS" {
		t.Fatalf("expected MISSING_REQUIRED_TRANSITION_FIELDS, got %+v", missingFieldResp)
	}
	if transitionPostCount.Load() != 0 {
		t.Fatalf("expected 0 transition POSTs when required field missing, got %d", transitionPostCount.Load())
	}

	// 4. Legal transition (To Do -> In Progress) -> probed & executed, returns new ETag!
	okTrResp := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-legal-tr",
			ConnectorID: "conn-jira-1",
			SpaceSlug:   "eng",
			Operation:   "transition_issue",
			IfMatchETag: validETag,
			OriginTag:   "fdb-wb-tr1",
			Payload:     map[string]any{"source_pk": "10042", "target_status_category": "in_progress"},
			Secrets:     secrets,
		},
	})
	if okTrResp.Status != extsdk.WritebackStatusSucceeded || okTrResp.NewETag == "" || okTrResp.NewETag == validETag {
		t.Fatalf("expected successful transition with fresh NewETag, got %+v", okTrResp)
	}
	if transitionPostCount.Load() != 1 {
		t.Fatalf("expected exactly 1 transition POST, got %d", transitionPostCount.Load())
	}

	// 5. link_issue & add_comment with Origin Tag.
	linkResp := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-link",
			ConnectorID: "conn-jira-1",
			SpaceSlug:   "eng",
			Operation:   "link_issue",
			OriginTag:   "fdb-wb-lnk1",
			Payload:     map[string]any{"inward_issue_key": "ENG-42", "outward_issue_key": "ENG-99", "relation": "blocks"},
			Secrets:     secrets,
		},
	})
	if linkResp.Status != extsdk.WritebackStatusSucceeded {
		t.Fatalf("expected link_issue succeeded, got %+v", linkResp)
	}

	cmtResp := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-cmt",
			ConnectorID: "conn-jira-1",
			SpaceSlug:   "eng",
			Operation:   "add_comment",
			OriginTag:   "fdb-wb-c1",
			Payload:     map[string]any{"source_pk": "10042", "body": "Ready for QA"},
			Secrets:     secrets,
		},
	})
	if cmtResp.Status != extsdk.WritebackStatusSucceeded || cmtResp.ExternalRef != "cmt-55" {
		t.Fatalf("expected add_comment succeeded, got %+v", cmtResp)
	}

	// 6. create_issue & update_issue with Origin Tag and matching ETag.
	createResp := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-create",
			ConnectorID: "conn-jira-1",
			SpaceSlug:   "eng",
			Operation:   "create_issue",
			OriginTag:   "fdb-wb-cr1",
			Payload:     map[string]any{"project_key": "ENG", "summary": "New issue", "priority": "P1"},
			Secrets:     secrets,
		},
	})
	if createResp.Status != extsdk.WritebackStatusSucceeded || createResp.ExternalRef != "10042" || createResp.NewETag == "" {
		t.Fatalf("expected create_issue succeeded with NewETag, got %+v", createResp)
	}

	updResp := mustDispatch[extsdk.WritebackResponse](t, conn, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-upd",
			ConnectorID: "conn-jira-1",
			SpaceSlug:   "eng",
			Operation:   "update_issue",
			IfMatchETag: createResp.NewETag,
			OriginTag:   "fdb-wb-u1",
			Payload:     map[string]any{"source_pk": "10042", "summary": "Updated title", "priority": "P0"},
			Secrets:     secrets,
		},
	})
	if updResp.Status != extsdk.WritebackStatusSucceeded || updResp.NewETag == "" || updResp.NewETag == createResp.NewETag {
		t.Fatalf("expected update_issue succeeded with refreshed NewETag, got %+v", updResp)
	}
}

func TestJiraSSRFProtectionAndDCPrivateHostAllowlist(t *testing.T) {
	dialer := &net.Dialer{Timeout: time.Second}
	egress := []string{"*.atlassian.net", "api.atlassian.com"}

	// 1. Default mode blocks cloud metadata, loopback, and RFC1918 private IPs.
	safeDial := safeDialContext(dialer, false, nil)
	for _, target := range []string{
		"169.254.169.254:80",
		"127.0.0.1:8080",
		"10.0.0.12:443",
		"[fd00:ec2::254]:80",
		"metadata.google.internal:80",
		"localhost:8080",
	} {
		if _, err := safeDial(context.Background(), "tcp", target); err == nil {
			t.Fatalf("expected SSRF block for %s", target)
		}
	}

	// 2. Private Jira Data Center exact-host allowlist:
	//    - rejects wildcards, localhost, and 169.254.169.254 even if supplied in env
	//    - allows exact host ONLY over HTTPS
	//    - rejects non-listed hosts and HTTP plaintext
	allowlist := parsePrivateHostAllowlist("jira.internal.corp, *.evil.corp, 169.254.169.254, localhost, 127.0.0.1")
	if _, ok := allowlist["jira.internal.corp"]; !ok {
		t.Fatal("expected exact private host jira.internal.corp in allowlist")
	}
	for _, forbidden := range []string{"*.evil.corp", "169.254.169.254", "localhost", "127.0.0.1"} {
		if _, ok := allowlist[forbidden]; ok {
			t.Fatalf("forbidden entry %q must never enter private allowlist", forbidden)
		}
	}

	if _, err := validateBaseURL("https://jira.internal.corp", false, egress, allowlist, "jira base_url"); err != nil {
		t.Fatalf("expected exact allowlisted HTTPS DC host to pass: %v", err)
	}
	if _, err := validateBaseURL("http://jira.internal.corp", false, egress, allowlist, "jira base_url"); err == nil {
		t.Fatal("expected plaintext http:// to be rejected even for allowlisted DC host")
	}
	if _, err := validateBaseURL("https://other.internal.corp", false, egress, allowlist, "jira base_url"); err == nil {
		t.Fatal("expected non-allowlisted private host to be rejected")
	}
	if _, err := validateBaseURL("https://169.254.169.254", false, egress, allowlist, "jira base_url"); err == nil {
		t.Fatal("expected metadata IP URL to be rejected")
	}

	// Even with private allowlist active, dialing 169.254.169.254 or 127.0.0.1 is unconditionally blocked.
	safeDialWithDC := safeDialContext(dialer, false, allowlist)
	for _, target := range []string{"169.254.169.254:443", "127.0.0.1:443", "[fd00:ec2::254]:443"} {
		if _, err := safeDialWithDC(context.Background(), "tcp", target); err == nil {
			t.Fatalf("expected metadata/loopback %s to remain blocked with DC allowlist", target)
		}
	}
}

func TestJiraZeroSecretLeakage(t *testing.T) {
	secretToken := "ATATT3xSuperSensitiveJiraTokenXYZ987"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("auth failed for token " + secretToken + " Authorization: Bearer " + secretToken))
	}))
	defer srv.Close()

	conn, err := NewConnector(Config{BaseURL: srv.URL, AllowCustomBase: true})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	raw, _ := json.Marshal(wireclient.ConnectorSyncBatchParams{
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn-jira-1",
			SpaceSlug:   "eng",
			SourceTable: "jira.issues",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Secrets:     map[string]string{"api_token": secretToken},
		},
	})
	_, rpcErr := conn.Dispatch(context.Background(), wireclient.MethodConnectorSyncBatch, raw)
	if rpcErr == nil {
		t.Fatal("expected error from 401 upstream")
	}
	if strings.Contains(rpcErr.Message, secretToken) {
		t.Fatalf("secret token leaked into RPC error message: %s", rpcErr.Message)
	}
}
