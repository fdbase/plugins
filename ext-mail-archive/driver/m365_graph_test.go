package driver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/plugins/ext-mail-archive/storage"
)

func TestM365GraphDriver_OAuthProbeDiscoverAndDeltaStream(t *testing.T) {
	var tokenCalls atomic.Int32
	var forceExpiredOnce atomic.Bool
	forceExpiredOnce.Store(true)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/oauth2/v2.0/token"):
			n := tokenCalls.Add(1)
			_ = r.ParseForm()
			if r.FormValue("client_id") != "cid-1" {
				http.Error(w, "bad client_id", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "tok-" + string(rune('0'+n)),
				"expires_in":   3600,
			})
			return

		case strings.HasPrefix(r.URL.Path, "/v1.0/users/"):
			// Simulate one 401 on the very first Graph call to test single-retry token refresh.
			if r.Header.Get("Authorization") == "Bearer tok-1" && forceExpiredOnce.Swap(false) {
				http.Error(w, `{"error":{"code":"InvalidAuthenticationToken"}}`, http.StatusUnauthorized)
				return
			}
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer tok-") {
				http.Error(w, "missing token", http.StatusUnauthorized)
				return
			}

			switch {
			case strings.HasSuffix(r.URL.Path, "/mailFolders/inbox"):
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "inbox-id", "displayName": "Inbox"})

			case strings.HasSuffix(r.URL.Path, "/mailFolders") && r.URL.Query().Get("page") == "":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"value": []map[string]any{
						{"id": "f-inbox", "displayName": "Inbox", "wellKnownName": "inbox"},
						{"id": "f-sent", "displayName": "Sent Items", "wellKnownName": "sentitems"},
					},
					"@odata.nextLink": srvURL + "/v1.0/users/alice%40acme.com/mailFolders?page=2",
				})

			case strings.HasSuffix(r.URL.Path, "/mailFolders") && r.URL.Query().Get("page") == "2":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"value": []map[string]any{
						{"id": "f-drafts", "displayName": "Drafts", "wellKnownName": "drafts"},
					},
				})

			case strings.Contains(r.URL.Path, "/messages/delta") && r.URL.Query().Get("skip") == "":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"value": []map[string]any{
						{
							"id":                "msg-1",
							"internetMessageId": "<m1@acme.com>",
							"conversationId":    "conv-1",
							"receivedDateTime":  "2026-04-10T08:00:00Z",
							"isRead":            true,
						},
						{
							"id":       "msg-deleted",
							"@removed": map[string]string{"reason": "deleted"},
						},
					},
					"@odata.nextLink": srvURL + "/v1.0/users/alice%40acme.com/mailFolders/f-inbox/messages/delta?skip=1",
				})

			case strings.Contains(r.URL.Path, "/messages/delta") && r.URL.Query().Get("skip") == "1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"value": []map[string]any{
						{
							"id":                "msg-2",
							"internetMessageId": "<m2@acme.com>",
							"conversationId":    "conv-1",
							"receivedDateTime":  "2026-04-10T09:00:00Z",
							"isRead":            false,
						},
					},
					"@odata.deltaLink": srvURL + "/v1.0/users/alice%40acme.com/mailFolders/f-inbox/messages/delta?deltatoken=dt-final",
				})

			case strings.HasSuffix(r.URL.Path, "/messages/msg-1/$value"):
				w.Header().Set("Content-Type", "message/rfc822")
				_, _ = io.WriteString(w, "From: buyer@client.com\r\nTo: alice@acme.com\r\nSubject: RFQ 1\r\nMessage-ID: <m1@acme.com>\r\n\r\nHello M365 1\r\n")

			case strings.HasSuffix(r.URL.Path, "/messages/msg-2/$value"):
				w.Header().Set("Content-Type", "message/rfc822")
				_, _ = io.WriteString(w, "From: buyer@client.com\r\nTo: alice@acme.com\r\nSubject: RFQ 2\r\nMessage-ID: <m2@acme.com>\r\n\r\nHello M365 2\r\n")

			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	drv := NewM365GraphDriver(M365GraphOptions{
		GraphBaseURL:    srv.URL,
		AuthBaseURL:     srv.URL,
		AllowCustomBase: true,
	})
	acc := storage.MailAccount{
		EmailAddress: "alice@acme.com",
		DriverType:   "m365_graph",
		Config:       map[string]any{"tenant_id": "tenant-1"},
	}
	creds := &TransientCreds{
		ClientID:     "cid-1",
		ClientSecret: "super-secret-value-999",
	}

	probe, err := drv.Probe(context.Background(), acc, creds)
	if err != nil || !probe.OK {
		t.Fatalf("Probe failed: %v %+v", err, probe)
	}
	if tokenCalls.Load() != 2 {
		t.Fatalf("expected 2 token acquisitions due to 401 single-retry, got %d", tokenCalls.Load())
	}

	folders, err := drv.DiscoverFolders(context.Background(), acc, creds)
	if err != nil {
		t.Fatalf("DiscoverFolders failed: %v", err)
	}
	if len(folders) != 3 || folders[0].SpecialUse != "inbox" || folders[1].SpecialUse != "sent" || folders[2].SyncPolicy != "skip" {
		t.Fatalf("unexpected folders: %+v", folders)
	}
	// Cached token should be reused across DiscoverFolders.
	if tokenCalls.Load() != 2 {
		t.Fatalf("expected token cache hit, got %d token calls", tokenCalls.Load())
	}

	var gotIDs []string
	var gotBodies []string
	res, err := drv.SyncWindow(context.Background(), SyncWindowRequest{
		Account: acc,
		Folder:  storage.MailFolder{RemoteName: "f-inbox"},
		Mode:    "incremental",
	}, creds, func(_ context.Context, env RawMessageEnvelope, r io.Reader) error {
		b, rErr := io.ReadAll(r)
		if rErr != nil {
			return rErr
		}
		gotIDs = append(gotIDs, env.RemoteMsgID)
		gotBodies = append(gotBodies, string(b))
		return nil
	})
	if err != nil {
		t.Fatalf("SyncWindow failed: %v", err)
	}
	if res.FetchedCount != 2 || !res.BackfillDone {
		t.Fatalf("unexpected sync result: %+v", res)
	}
	if !strings.Contains(res.DeltaLink, "deltatoken=dt-final") {
		t.Fatalf("expected persisted deltaLink, got %q", res.DeltaLink)
	}
	if len(gotIDs) != 2 || gotIDs[0] != "msg-1" || gotIDs[1] != "msg-2" {
		t.Fatalf("unexpected message IDs: %v", gotIDs)
	}
	if !strings.Contains(gotBodies[0], "Hello M365 1") || !strings.Contains(gotBodies[1], "Hello M365 2") {
		t.Fatalf("unexpected streamed bodies: %v", gotBodies)
	}
}

func TestM365GraphDriver_RateLimitExpiredDeltaAndSecurityGuards(t *testing.T) {
	// 1. 429 Retry-After handling
	rlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "45")
		http.Error(w, "throttled", http.StatusTooManyRequests)
	}))
	defer rlSrv.Close()

	drvRL := NewM365GraphDriver(M365GraphOptions{
		GraphBaseURL:    rlSrv.URL,
		AuthBaseURL:     rlSrv.URL,
		AllowCustomBase: true,
	})
	res, err := drvRL.SyncWindow(context.Background(), SyncWindowRequest{
		Account: storage.MailAccount{EmailAddress: "alice@acme.com"},
		Folder:  storage.MailFolder{RemoteName: "inbox"},
	}, &TransientCreds{AccessToken: "tok-static"}, nil)
	if err != nil || !res.RateLimited || res.RetryAfter != 45*time.Second {
		t.Fatalf("expected RateLimited=true RetryAfter=45s, got err=%v res=%+v", err, res)
	}

	// 2. 410 Gone automatic delta reset
	var goneCalls atomic.Int32
	var goneURL string
	goneSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if goneCalls.Add(1) == 1 && strings.Contains(r.URL.RawQuery, "expired-dt") {
			http.Error(w, `{"error":{"code":"syncStateNotFound"}}`, http.StatusGone)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"value":            []any{},
			"@odata.deltaLink": goneURL + "/v1.0/users/alice%40acme.com/mailFolders/inbox/messages/delta?deltatoken=fresh",
		})
	}))
	defer goneSrv.Close()
	goneURL = goneSrv.URL

	drvGone := NewM365GraphDriver(M365GraphOptions{
		GraphBaseURL:    goneSrv.URL,
		AuthBaseURL:     goneSrv.URL,
		AllowCustomBase: true,
	})
	res2, err := drvGone.SyncWindow(context.Background(), SyncWindowRequest{
		Account: storage.MailAccount{EmailAddress: "alice@acme.com"},
		Folder:  storage.MailFolder{RemoteName: "inbox", DeltaLink: goneSrv.URL + "/v1.0/users/alice%40acme.com/mailFolders/inbox/messages/delta?deltatoken=expired-dt"},
	}, &TransientCreds{AccessToken: "tok-static"}, nil)
	if err != nil || !strings.Contains(res2.DeltaLink, "deltatoken=fresh") {
		t.Fatalf("expected 410 automatic reset to fresh deltaLink, got err=%v res=%+v", err, res2)
	}

	// 3. Poisoned cursor SSRF protection
	_, err = drvGone.SyncWindow(context.Background(), SyncWindowRequest{
		Account: storage.MailAccount{EmailAddress: "alice@acme.com"},
		Folder:  storage.MailFolder{RemoteName: "inbox", DeltaLink: "http://169.254.169.254/latest/meta-data/"},
	}, &TransientCreds{AccessToken: "tok-static"}, nil)
	if err == nil || !strings.Contains(err.Error(), "does not match allowed host") {
		t.Fatalf("expected poisoned cursor rejection, got %v", err)
	}

	// 4. Cross-origin redirect token-leak block
	evilHit := atomic.Bool{}
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSrv.URL+"/steal", http.StatusFound)
	}))
	defer redirSrv.Close()

	drvRedir := NewM365GraphDriver(M365GraphOptions{
		GraphBaseURL:    redirSrv.URL,
		AuthBaseURL:     redirSrv.URL,
		AllowCustomBase: true,
	})
	_, err = drvRedir.Probe(context.Background(), storage.MailAccount{EmailAddress: "alice@acme.com"}, &TransientCreds{AccessToken: "secret-bearer-token-xyz"})
	if err == nil || evilHit.Load() {
		t.Fatalf("expected cross-origin redirect to be blocked without hitting evilSrv, err=%v evilHit=%v", err, evilHit.Load())
	}
	if strings.Contains(err.Error(), "secret-bearer-token-xyz") {
		t.Fatalf("bearer token leaked in error: %v", err)
	}

	// 5. Production mode (AllowCustomBase=false) rejects loopback & non-egress hosts
	drvProd := NewM365GraphDriver(M365GraphOptions{
		GraphBaseURL: "https://127.0.0.1:8443",
	})
	if _, err := drvProd.Probe(context.Background(), storage.MailAccount{EmailAddress: "alice@acme.com"}, &TransientCreds{AccessToken: "tok"}); err == nil {
		t.Fatalf("expected production driver to reject loopback GraphBaseURL")
	}
}

func TestValidateM365Webhook(t *testing.T) {
	// Fail-closed handshake when expectedClientState is unconfigured
	if _, err := ValidateM365Webhook("abc-handshake-token-123", "", nil); !errors.Is(err, ErrM365WebhookAuthFailed) {
		t.Fatalf("expected fail-closed handshake rejection when secret empty, got %v", err)
	}
	// Handshake with configured secret
	res, err := ValidateM365Webhook("abc-handshake-token-123", "my-secret", nil)
	if err != nil || !res.IsHandshake || res.ValidationToken != "abc-handshake-token-123" {
		t.Fatalf("expected handshake ok, got err=%v res=%+v", err, res)
	}
	if _, err := ValidateM365Webhook("bad\r\nInjected: 1", "my-secret", nil); err == nil {
		t.Fatalf("expected CRLF validationToken rejection")
	}

	// Fail-closed when secret unconfigured
	validBody := []byte(`{"value":[{"subscriptionId":"sub-1","changeType":"created","resource":"Users/u1/Messages/m1","clientState":"my-secret","resourceData":{"id":"m1"}}]}`)
	if _, err := ValidateM365Webhook("", "", validBody); !errors.Is(err, ErrM365WebhookAuthFailed) {
		t.Fatalf("expected fail-closed ErrM365WebhookAuthFailed, got %v", err)
	}
	// Wrong secret
	if _, err := ValidateM365Webhook("", "other-secret", validBody); !errors.Is(err, ErrM365WebhookAuthFailed) {
		t.Fatalf("expected mismatch ErrM365WebhookAuthFailed, got %v", err)
	}
	// Oversized body (> 1 MiB)
	bigBody := make([]byte, maxWebhookBodyBytes+10)
	if _, err := ValidateM365Webhook("", "my-secret", bigBody); !errors.Is(err, ErrM365WebhookTooLarge) {
		t.Fatalf("expected ErrM365WebhookTooLarge, got %v", err)
	}
	// Valid notification -> P100 jobs
	res, err = ValidateM365Webhook("", "my-secret", validBody)
	if err != nil || len(res.Events) != 1 {
		t.Fatalf("expected 1 verified event, got err=%v res=%+v", err, res)
	}
	jobs := BuildM365SyncJobs("org-1", "acct-1", "fld-1", res.Events, time.Unix(1700000000, 0).UTC())
	if len(jobs) != 1 || jobs[0].Priority != storage.PriorityRealtime || jobs[0].JobType != "incremental" {
		t.Fatalf("unexpected jobs: %+v", jobs)
	}
}
