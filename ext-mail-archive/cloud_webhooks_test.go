package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/ext-mail-archive/driver"
	"github.com/fdbase/plugins/ext-mail-archive/storage"
)

func TestPlugin_DriverFactoryAndCloudWebhooks(t *testing.T) {
	store := storage.NewMemStore()
	fixedNow := time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC)

	p, err := NewPlugin(Config{
		Store:                  store,
		LocalCASDir:            t.TempDir(),
		M365WebhookClientState: "m365-secret-state-42",
		GmailWebhookToken:      "gmail-pubsub-secret-99",
		OfflineImportRoot:      t.TempDir(),
		Now:                    func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}
	defer p.Close()

	// 1. Driver factory covers all 5 driver types
	for _, dt := range []string{"imap", "m365_graph", "gmail_api", "smtp_journal", "offline_import"} {
		drv, dErr := p.NewDriverForAccount(storage.MailAccount{DriverType: dt})
		if dErr != nil {
			t.Fatalf("NewDriverForAccount(%q) failed: %v", dt, dErr)
		}
		if drv.Name() != dt {
			t.Fatalf("expected driver name %q, got %q", dt, drv.Name())
		}
	}
	if _, err := p.NewDriverForAccount(storage.MailAccount{DriverType: "pop3_legacy"}); err == nil {
		t.Fatalf("expected unsupported driver_type error")
	}

	ctx := context.Background()

	// 2. M365 Webhook Handshake (?validationToken=...)
	hsRes, err := p.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   routeAPIPrefix + "/webhooks/m365",
		Query:  "validationToken=graph-verify-xyz",
	})
	if err != nil || hsRes.StatusCode != http.StatusOK {
		t.Fatalf("unexpected M365 handshake status: status=%d headers=%v body=%s err=%v", hsRes.StatusCode, hsRes.Headers, string(hsRes.Body), err)
	}
	var txt string
	if json.Unmarshal(hsRes.Body, &txt) != nil || txt != "graph-verify-xyz" {
		t.Fatalf("unexpected M365 handshake body: headers=%v body=%s", hsRes.Headers, string(hsRes.Body))
	}
	if hsRes.Headers["X-Content-Type-Options"] != "nosniff" {
		t.Fatalf("expected nosniff header on handshake, got %v", hsRes.Headers)
	}

	// 3. M365 Webhook Bad clientState -> 401
	badM365, _ := p.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   routeAPIPrefix + "/webhooks/m365",
		Body:   json.RawMessage(`{"value":[{"subscriptionId":"sub-1","changeType":"created","clientState":"wrong"}]}`),
	})
	if badM365.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong M365 clientState, got %d", badM365.StatusCode)
	}

	// 3b. M365 Webhook > 1 MiB -> 413
	bigPayload := json.RawMessage(`{"pad":"` + strings.Repeat("a", (1<<20)+64) + `"}`)
	bigM365, _ := p.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   routeAPIPrefix + "/webhooks/m365",
		Body:   bigPayload,
	})
	if bigM365.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on oversized M365 webhook, got %d", bigM365.StatusCode)
	}

	// 4. M365 Webhook Valid -> 202 + enqueues P100 realtime job
	okM365, _ := p.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   routeAPIPrefix + "/webhooks/m365",
		Query:  "org_id=org-cloud&account_id=acct-m365&folder_id=fld-inbox",
		Body:   json.RawMessage(`{"value":[{"subscriptionId":"sub-1","changeType":"created","resource":"Users/u1/Messages/m1","clientState":"m365-secret-state-42","resourceData":{"id":"m1"}}]}`),
	})
	if okM365.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 on valid M365 webhook, got %d body=%s", okM365.StatusCode, string(okM365.Body))
	}

	job1, err := store.DequeueJob(ctx, storage.PriorityRealtime, "worker-1", time.Minute, fixedNow)
	if err != nil || job1 == nil || job1.ProviderBucket != "m365_graph" || job1.Priority != storage.PriorityRealtime || job1.OrgID != "org-cloud" {
		t.Fatalf("expected dequeued P100 m365_graph job, got err=%v job=%+v", err, job1)
	}

	// 5. Gmail Pub/Sub Push Webhook Bad token -> 401
	inner := base64.StdEncoding.EncodeToString([]byte(`{"emailAddress":"bob@acme.com","historyId":"778899"}`))
	gmailBody := json.RawMessage(`{"message":{"data":"` + inner + `","messageId":"pm-1"},"subscription":"projects/p/subscriptions/s"}`)

	badGmail, _ := p.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:  http.MethodPost,
		Path:    routeAPIPrefix + "/webhooks/gmail",
		Headers: map[string]string{"Authorization": "Bearer wrong-token"},
		Body:    gmailBody,
	})
	if badGmail.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong Gmail webhook token, got %d", badGmail.StatusCode)
	}

	// 5b. Gmail Webhook > 1 MiB -> 413
	bigGmail, _ := p.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:  http.MethodPost,
		Path:    routeAPIPrefix + "/webhooks/gmail",
		Headers: map[string]string{"Authorization": "Bearer gmail-pubsub-secret-99"},
		Body:    bigPayload,
	})
	if bigGmail.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on oversized Gmail webhook, got %d", bigGmail.StatusCode)
	}

	// 6. Gmail Pub/Sub Push Valid -> 202 + enqueues P100 realtime job
	okGmail, _ := p.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:  http.MethodPost,
		Path:    routeAPIPrefix + "/webhooks/gmail",
		Query:   "org_id=org-cloud&account_id=acct-gmail&folder_id=INBOX",
		Headers: map[string]string{"Authorization": "Bearer gmail-pubsub-secret-99"},
		Body:    gmailBody,
	})
	if okGmail.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 on valid Gmail webhook, got %d body=%s", okGmail.StatusCode, string(okGmail.Body))
	}

	job2, err := store.DequeueJob(ctx, storage.PriorityRealtime, "worker-2", time.Minute, fixedNow)
	if err != nil || job2 == nil || job2.ProviderBucket != "gmail_api" || job2.Priority != storage.PriorityRealtime || job2.AccountID != "acct-gmail" {
		t.Fatalf("expected dequeued P100 gmail_api job, got err=%v job=%+v", err, job2)
	}

	// 7. IngestFromDriverEnvelope bridges SMTP Journal BCC recipients cleanly into isolated table
	rawEML := "From: sales@acme.com\r\nTo: buyer@client.com\r\nSubject: Journal Test\r\nMessage-ID: <j-env-1@acme.com>\r\n\r\nBody text\r\n"
	ingRes, err := p.IngestFromDriverEnvelope(ctx, "org-cloud", "space-1", "acct-journal", "fld-journal", "", driver.RawMessageEnvelope{
		RemoteMsgID:        "smtp-j-1",
		InternalDate:       fixedNow,
		EnvelopeSender:     "sales@acme.com",
		EnvelopeRecipients: []string{"buyer@client.com", "secret-audit@acme.com"},
		IsJournalWrapper:   true,
	}, strings.NewReader(rawEML))
	if err != nil {
		t.Fatalf("IngestFromDriverEnvelope failed: %v", err)
	}
	bccs, err := store.ListBCCSecrets(ctx, "org-cloud", ingRes.MessageID)
	if err != nil || len(bccs) != 1 || bccs[0].BCCAddress != "secret-audit@acme.com" {
		t.Fatalf("expected isolated BCC secret-audit@acme.com, got err=%v bccs=%+v", err, bccs)
	}
}
