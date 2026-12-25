package driver

import (
	"context"
	"encoding/base64"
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

func TestGmailAPIDriver_HistorySyncStreamingRawAnd404Fallback(t *testing.T) {
	var tokenCalls atomic.Int32
	rawEML1 := "From: buyer@client.com\r\nTo: bob@acme.com\r\nSubject: Order #1001\r\nMessage-ID: <g1@client.com>\r\n\r\nHello Gmail Stream 1\r\n"
	rawEML2 := "From: buyer@client.com\r\nTo: bob@acme.com\r\nSubject: Hot Fallback\r\nMessage-ID: <g2@client.com>\r\n\r\nHello Gmail Fallback 2\r\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			n := tokenCalls.Add(1)
			_ = r.ParseForm()
			if r.FormValue("refresh_token") != "rt-secret-999" {
				http.Error(w, "invalid refresh_token", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "gtok-" + string(rune('0'+n)),
				"expires_in":   3600,
			})
			return

		case r.URL.Path == "/gmail/v1/users/bob@acme.com/profile":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"emailAddress": "bob@acme.com",
				"historyId":    "55000",
			})

		case r.URL.Path == "/gmail/v1/users/bob@acme.com/labels":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"labels": []map[string]any{
					{"id": "INBOX", "name": "INBOX", "type": "system"},
					{"id": "SENT", "name": "SENT", "type": "system"},
					{"id": "SPAM", "name": "SPAM", "type": "system"},
					{"id": "Label_1", "name": "VIP Customers", "type": "user"},
				},
			})

		case r.URL.Path == "/gmail/v1/users/bob@acme.com/history":
			startID := r.URL.Query().Get("startHistoryId")
			if startID == "100" {
				// Simulate expired historyId -> 404
				http.Error(w, `{"error":{"code":404,"message":"Requested entity was not found."}}`, http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"historyId": "50200",
				"history": []map[string]any{
					{
						"id": "50150",
						"messagesAdded": []map[string]any{
							{"message": map[string]any{"id": "gm-1", "threadId": "gt-1"}},
						},
					},
				},
			})

		case r.URL.Path == "/gmail/v1/users/bob@acme.com/messages":
			// 30-day hot fallback query check
			if !strings.HasPrefix(r.URL.Query().Get("q"), "after:") {
				http.Error(w, "missing after: query", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []map[string]any{
					{"id": "gm-2", "threadId": "gt-2"},
				},
			})

		case r.URL.Path == "/gmail/v1/users/bob@acme.com/messages/gm-1":
			// Unread label + padded URL base64 to test both labelIds and padding tolerance
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           "gm-1",
				"threadId":     "gt-1",
				"labelIds":     []string{"INBOX", "UNREAD"},
				"internalDate": "1712000000000",
				"sizeEstimate": len(rawEML1),
				"raw":          base64.URLEncoding.EncodeToString([]byte(rawEML1)),
			})

		case r.URL.Path == "/gmail/v1/users/bob@acme.com/messages/gm-2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           "gm-2",
				"threadId":     "gt-2",
				"labelIds":     []string{"INBOX"},
				"internalDate": "1712005000000",
				"raw":          base64.RawURLEncoding.EncodeToString([]byte(rawEML2)),
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	drv := NewGmailAPIDriver(GmailAPIOptions{
		APIBaseURL:      srv.URL,
		AuthBaseURL:     srv.URL,
		AllowCustomBase: true,
	})
	acc := storage.MailAccount{
		EmailAddress: "bob@acme.com",
		DriverType:   "gmail_api",
	}
	creds := &TransientCreds{
		ClientID:     "gid-1",
		ClientSecret: "gsecret-1",
		RefreshToken: "rt-secret-999",
	}

	probe, err := drv.Probe(context.Background(), acc, creds)
	if err != nil || !probe.OK || !strings.Contains(probe.Message, "55000") {
		t.Fatalf("Probe failed: err=%v probe=%+v", err, probe)
	}

	folders, err := drv.DiscoverFolders(context.Background(), acc, creds)
	if err != nil || len(folders) != 4 {
		t.Fatalf("DiscoverFolders failed: err=%v folders=%+v", err, folders)
	}
	if folders[0].SpecialUse != "inbox" || folders[1].SpecialUse != "sent" || folders[2].SyncPolicy != "skip" {
		t.Fatalf("unexpected label classification: %+v", folders)
	}

	// 1. Normal incremental History API sync
	var body1 string
	var env1 RawMessageEnvelope
	res1, err := drv.SyncWindow(context.Background(), SyncWindowRequest{
		Account: acc,
		Folder:  storage.MailFolder{RemoteName: "INBOX", HistoryID: 50000},
		Mode:    "incremental",
	}, creds, func(_ context.Context, env RawMessageEnvelope, r io.Reader) error {
		b, rErr := io.ReadAll(r)
		if rErr != nil {
			return rErr
		}
		env1 = env
		body1 = string(b)
		return nil
	})
	if err != nil {
		t.Fatalf("incremental SyncWindow failed: %v", err)
	}
	if res1.HistoryID != 50200 || res1.FetchedCount != 1 {
		t.Fatalf("unexpected incremental result: %+v", res1)
	}
	if body1 != rawEML1 || env1.RemoteMsgID != "gm-1" || env1.InternalDate.UnixMilli() != 1712000000000 {
		t.Fatalf("unexpected streamed message 1: env=%+v body=%q", env1, body1)
	}

	// 2. Expired History ID (404) -> automatic 30-day hot fallback + cursor reset to 55000
	var body2 string
	var env2 RawMessageEnvelope
	res2, err := drv.SyncWindow(context.Background(), SyncWindowRequest{
		Account: acc,
		Folder:  storage.MailFolder{RemoteName: "INBOX", HistoryID: 100},
		Mode:    "incremental",
	}, creds, func(_ context.Context, env RawMessageEnvelope, r io.Reader) error {
		b, rErr := io.ReadAll(r)
		if rErr != nil {
			return rErr
		}
		env2 = env
		body2 = string(b)
		return nil
	})
	if err != nil {
		t.Fatalf("404 fallback SyncWindow failed: %v", err)
	}
	if res2.HistoryID != 55000 || res2.FetchedCount != 1 {
		t.Fatalf("expected HistoryID reset to 55000 and 1 hot message, got %+v", res2)
	}
	if body2 != rawEML2 || len(env2.Flags) != 1 || env2.Flags[0] != `\Seen` {
		t.Fatalf("unexpected fallback message 2: env=%+v body=%q", env2, body2)
	}
}

func TestGmailAPIDriver_RateLimitAndSecurityGuards(t *testing.T) {
	rlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "quota exceeded", http.StatusTooManyRequests)
	}))
	defer rlSrv.Close()

	drvRL := NewGmailAPIDriver(GmailAPIOptions{
		APIBaseURL:      rlSrv.URL,
		AuthBaseURL:     rlSrv.URL,
		AllowCustomBase: true,
	})
	res, err := drvRL.SyncWindow(context.Background(), SyncWindowRequest{
		Account: storage.MailAccount{EmailAddress: "bob@acme.com"},
		Folder:  storage.MailFolder{RemoteName: "INBOX", HistoryID: 999},
	}, &TransientCreds{AccessToken: "tok"}, nil)
	if err != nil || !res.RateLimited || res.RetryAfter != 60*time.Second {
		t.Fatalf("expected RateLimited=true RetryAfter=60s, got err=%v res=%+v", err, res)
	}

	// Production SSRF guard
	drvProd := NewGmailAPIDriver(GmailAPIOptions{APIBaseURL: "http://169.254.169.254"})
	if _, err := drvProd.Probe(context.Background(), storage.MailAccount{EmailAddress: "bob@acme.com"}, &TransientCreds{AccessToken: "tok"}); err == nil {
		t.Fatalf("expected metadata IP base URL rejection in production mode")
	}
}

func TestParseGmailPubSubPush(t *testing.T) {
	innerJSON := `{"emailAddress":"Bob@Acme.com","historyId":"987654321"}`
	pushBody, _ := json.Marshal(map[string]any{
		"message": map[string]any{
			"data":      base64.StdEncoding.EncodeToString([]byte(innerJSON)),
			"messageId": "pubsub-msg-1",
		},
		"subscription": "projects/fdb/subscriptions/gmail-watch",
	})

	// Fail-closed when expected token empty
	if _, err := ParseGmailPubSubPush("any", "", pushBody); !errors.Is(err, ErrGmailWebhookAuthFailed) {
		t.Fatalf("expected fail-closed ErrGmailWebhookAuthFailed, got %v", err)
	}
	// Wrong token
	if _, err := ParseGmailPubSubPush("Bearer wrong", "expected-secret", pushBody); !errors.Is(err, ErrGmailWebhookAuthFailed) {
		t.Fatalf("expected mismatch ErrGmailWebhookAuthFailed, got %v", err)
	}
	// Oversized body
	if _, err := ParseGmailPubSubPush("expected-secret", "expected-secret", make([]byte, maxWebhookBodyBytes+1)); !errors.Is(err, ErrGmailWebhookTooLarge) {
		t.Fatalf("expected ErrGmailWebhookTooLarge, got %v", err)
	}
	// Valid Bearer token -> normalized notification & P100 job
	notif, err := ParseGmailPubSubPush("Bearer expected-secret", "expected-secret", pushBody)
	if err != nil {
		t.Fatalf("ParseGmailPubSubPush failed: %v", err)
	}
	if notif.EmailAddress != "bob@acme.com" || notif.HistoryID != 987654321 {
		t.Fatalf("unexpected notification: %+v", notif)
	}
	job := BuildGmailSyncJob("org-1", "acct-gmail", "INBOX", notif, time.Unix(1700000000, 0).UTC())
	if job.Priority != storage.PriorityRealtime || job.JobType != "incremental" || job.ProviderBucket != "gmail_api" {
		t.Fatalf("unexpected gmail sync job: %+v", job)
	}
}

func TestGmailAPIDriver_TruncatedRawStreamFails(t *testing.T) {
	// Truncated JSON without closing quote on "raw" must return io.ErrUnexpectedEOF (never silently archive).
	validPrefix := base64.RawURLEncoding.EncodeToString([]byte("From: a@b.com\r\nSubject: Partial\r\n\r\nTruncated body"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gmail/v1/users/bob@acme.com/history":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"historyId": "60500",
				"history": []map[string]any{
					{"id": "60100", "messagesAdded": []map[string]any{{"message": map[string]any{"id": "gm-trunc", "threadId": "gt-1"}}}},
				},
			})
		case "/gmail/v1/users/bob@acme.com/messages/gm-trunc":
			// Write valid JSON prefix + base64url bytes, then abruptly close WITHOUT closing '"' or '}'
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"gm-trunc","raw":"`+validPrefix)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	drv := NewGmailAPIDriver(GmailAPIOptions{
		APIBaseURL:      srv.URL,
		AuthBaseURL:     srv.URL,
		AllowCustomBase: true,
	})
	res, err := drv.SyncWindow(context.Background(), SyncWindowRequest{
		Account: storage.MailAccount{EmailAddress: "bob@acme.com"},
		Folder:  storage.MailFolder{RemoteName: "INBOX", HistoryID: 60000},
		Mode:    "incremental",
	}, &TransientCreds{AccessToken: "tok"}, func(_ context.Context, _ RawMessageEnvelope, r io.Reader) error {
		_, rErr := io.ReadAll(r)
		return rErr
	})
	if err == nil || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected io.ErrUnexpectedEOF on truncated raw JSON stream, got err=%v", err)
	}
	if res.HistoryID != 60000 {
		t.Fatalf("HistoryID must NOT advance on truncated stream error, got %d", res.HistoryID)
	}
}

func TestGmailAPIDriver_NoPrematureHistoryAdvanceOnRateLimitOrTruncation(t *testing.T) {
	eml1 := base64.RawURLEncoding.EncodeToString([]byte("From: a@b.com\r\nSubject: 1\r\n\r\nOne"))
	var hit429OnMsg2 atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gmail/v1/users/bob@acme.com/history":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"historyId": "50999",
				"history": []map[string]any{
					{"id": "50100", "messagesAdded": []map[string]any{{"message": map[string]any{"id": "gm-1", "threadId": "gt-1"}}}},
					{"id": "50200", "messagesAdded": []map[string]any{{"message": map[string]any{"id": "gm-2", "threadId": "gt-2"}}}},
				},
			})
		case "/gmail/v1/users/bob@acme.com/messages/gm-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "gm-1", "raw": eml1})
		case "/gmail/v1/users/bob@acme.com/messages/gm-2":
			if hit429OnMsg2.Load() {
				w.Header().Set("Retry-After", "30")
				http.Error(w, "rate limited", http.StatusTooManyRequests)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "gm-2", "raw": eml1})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	drv := NewGmailAPIDriver(GmailAPIOptions{
		APIBaseURL:      srv.URL,
		AuthBaseURL:     srv.URL,
		AllowCustomBase: true,
	})
	acc := storage.MailAccount{EmailAddress: "bob@acme.com"}

	// Case 1: MaxMessages=1 truncates before h2 (50200) -> cursor advances ONLY to 50100, NEVER 50999!
	resTrunc, err := drv.SyncWindow(context.Background(), SyncWindowRequest{
		Account:     acc,
		Folder:      storage.MailFolder{RemoteName: "INBOX", HistoryID: 50000},
		Mode:        "incremental",
		MaxMessages: 1,
	}, &TransientCreds{AccessToken: "tok"}, func(_ context.Context, _ RawMessageEnvelope, r io.Reader) error {
		_, rErr := io.ReadAll(r)
		return rErr
	})
	if err != nil {
		t.Fatalf("truncated SyncWindow failed: %v", err)
	}
	if resTrunc.FetchedCount != 1 || resTrunc.HistoryID != 50100 || resTrunc.BackfillDone {
		t.Fatalf("expected HistoryID=50100 (not 50999), FetchedCount=1, BackfillDone=false; got %+v", resTrunc)
	}

	// Case 2: Mid-batch 429 on gm-2 -> RateLimited=true, HistoryID MUST remain 50000 (unchanged)!
	hit429OnMsg2.Store(true)
	resRL, err := drv.SyncWindow(context.Background(), SyncWindowRequest{
		Account:     acc,
		Folder:      storage.MailFolder{RemoteName: "INBOX", HistoryID: 50000},
		Mode:        "incremental",
		MaxMessages: 10,
	}, &TransientCreds{AccessToken: "tok"}, func(_ context.Context, _ RawMessageEnvelope, r io.Reader) error {
		_, rErr := io.ReadAll(r)
		return rErr
	})
	if err != nil {
		t.Fatalf("mid-batch 429 returned unexpected err: %v", err)
	}
	if !resRL.RateLimited || resRL.RetryAfter != 30*time.Second || resRL.HistoryID != 50000 {
		t.Fatalf("expected RateLimited=true RetryAfter=30s and unchanged HistoryID=50000, got %+v", resRL)
	}
}
