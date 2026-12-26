package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/channelkit"
)

func sampleApprovalCard() *extsdk.AbstractCardIR {
	return &extsdk.AbstractCardIR{
		CardID:       "apv_slack_01",
		Title:        "Deploy Production",
		Summary:      "Release v2.1.0 to cluster",
		FallbackText: "Deploy Production: Release v2.1.0",
		FallbackURL:  "/approvals/slack_01",
		Sections: []extsdk.CardSection{
			{
				Heading:  "Metadata",
				Markdown: "Reviewed by SRE",
				Fields:   map[string]string{"Env": "prod", "Owner": "alice"},
			},
		},
		Actions: []extsdk.CardAction{
			{ID: "approve", Label: "Approve", Style: "primary", CallbackToken: "tok_approve_01"},
			{ID: "reject", Label: "Reject", Style: "danger", CallbackToken: "tok_reject_01"},
		},
	}
}

func TestManifestV2_And_CLI(t *testing.T) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		t.Fatalf("ParseManifestV2: %v", err)
	}
	if m.Slug != "channel-slack" || m.SchemaVersion != extsdk.SchemaVersionV2 {
		t.Fatalf("unexpected manifest: slug=%q schema=%q", m.Slug, m.SchemaVersion)
	}
	if m.Runtime.Endpoint != "ws://127.0.0.1:8080/api/v1/ext/wire/ws" {
		t.Fatalf("unexpected runtime endpoint: %q", m.Runtime.Endpoint)
	}

	var stdout, stderr bytes.Buffer
	code := channelkit.RunCLI(context.Background(), channelkit.CLISpec{
		Slug:         "channel-slack",
		Version:      "0.10.0-test",
		ManifestJSON: embeddedManifest,
		NewAdapter:   newAdapter,
	}, []string{"--version"}, &stdout, &stderr)
	if code != 0 || strings.TrimSpace(stdout.String()) != "channel-slack 0.10.0-test" {
		t.Fatalf("RunCLI --version: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestSlackAdapter_RenderSendUpdateAndWebhook(t *testing.T) {
	var postCount, updateCount atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/chat.postMessage":
			postCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"ts":"1700000001.000100"}`))
		case "/api/chat.update":
			updateCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"ts":"1700000001.000100"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	adp := newAdapter().(*slackAdapter)
	if err := adp.Init(map[string]any{
		"bot_token":       "xoxb-" + "test-token",
		"signing_secret":  "slack-sign-secret",
		"api_base_url":    apiSrv.URL,
		"default_channel": "C12345",
		"pwa_base_url":    "https://app.fdbase.example",
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	rendered, err := adp.RenderCard(sampleApprovalCard())
	if err != nil {
		t.Fatalf("RenderCard: %v", err)
	}
	if rendered.Dialect != "slack_block_kit" || rendered.Tier != channelkit.TierNativeCard {
		t.Fatalf("unexpected rendered card: %+v", rendered)
	}

	res, err := adp.Send(context.Background(), apiSrv.Client(), channelkit.OutboundParams{
		DeliveryID: "d1",
		Card:       sampleApprovalCard(),
	})
	if err != nil || !res.OK || res.ExternalMessageID != "1700000001.000100" {
		t.Fatalf("Send failed: res=%+v err=%v", res, err)
	}

	updRes, err := adp.Send(context.Background(), apiSrv.Client(), channelkit.OutboundParams{
		DeliveryID:      "d2",
		Text:            "Approved by alice",
		UpdateMessageID: "1700000001.000100",
	})
	if err != nil || !updRes.OK || !updRes.Updated {
		t.Fatalf("Update failed: res=%+v err=%v", updRes, err)
	}
	if postCount.Load() != 1 || updateCount.Load() != 1 {
		t.Fatalf("expected post=1 update=1, got post=%d update=%d", postCount.Load(), updateCount.Load())
	}

	// Signed url_verification challenge.
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	chalBody := []byte(`{"type":"url_verification","challenge":"chal-xyz"}`)
	mac := hmac.New(sha256.New, []byte("slack-sign-secret"))
	mac.Write([]byte("v0:" + ts + ":"))
	mac.Write(chalBody)
	sig := "v0=" + hex.EncodeToString(mac.Sum(nil))

	_, err = adp.ParseWebhook(map[string]string{
		"X-Slack-Request-Timestamp": ts,
		"X-Slack-Signature":         sig,
	}, chalBody)
	var chalErr *channelkit.WebhookChallengeError
	if !errors.As(err, &chalErr) || !strings.Contains(string(chalErr.Body), "chal-xyz") {
		t.Fatalf("expected url_verification challenge error, got %v", err)
	}

	// Signed block_actions callback.
	actBody := []byte(`{"type":"block_actions","trigger_id":"trig-1","user":{"id":"U1","name":"Alice"},"channel":{"id":"C12345"},"message":{"ts":"1700000001.000100"},"actions":[{"action_id":"approve","block_id":"apv_slack_01","value":"tok_approve_01"}]}`)
	mac2 := hmac.New(sha256.New, []byte("slack-sign-secret"))
	mac2.Write([]byte("v0:" + ts + ":"))
	mac2.Write(actBody)
	sig2 := "v0=" + hex.EncodeToString(mac2.Sum(nil))
	in, err := adp.ParseWebhook(map[string]string{
		"X-Slack-Request-Timestamp": ts,
		"X-Slack-Signature":         sig2,
	}, actBody)
	if err != nil || in.Text != "tok_approve_01" || in.ExternalUserID != "slack:U1" {
		t.Fatalf("ParseWebhook block_actions failed: in=%+v err=%v", in, err)
	}

	// Invalid signature rejected.
	if _, err := adp.ParseWebhook(map[string]string{
		"X-Slack-Request-Timestamp": ts,
		"X-Slack-Signature":         "v0=deadbeef",
	}, actBody); !errors.Is(err, channelkit.ErrUnauthorizedWebhook) {
		t.Fatalf("expected ErrUnauthorizedWebhook, got %v", err)
	}
}

func TestSlackAdapter_SocketMode_SecurityAndIngress(t *testing.T) {
	// SSRF validation on default slack.com api base.
	if err := validateSocketModeURL("ws://wss-primary.slack.com/link", "https://slack.com"); err == nil {
		t.Fatal("expected non-wss scheme rejected")
	}
	if err := validateSocketModeURL("wss://169.254.169.254/latest", "https://slack.com"); err == nil {
		t.Fatal("expected raw metadata IP rejected")
	}
	if err := validateSocketModeURL("wss://evil.example.com/link", "https://slack.com"); err == nil {
		t.Fatal("expected non-slack host rejected")
	}
	if err := validateSocketModeURL("wss://wss-primary.slack.com/link/?ticket=abc", "https://slack.com"); err != nil {
		t.Fatalf("expected valid slack wss url accepted, got %v", err)
	}
	if !isBlockedSocketIP(netip.MustParseAddr("127.0.0.1")) || !isBlockedSocketIP(netip.MustParseAddr("169.254.169.254")) {
		t.Fatal("expected loopback and metadata IPs blocked")
	}

	// Live mock Socket Mode end-to-end.
	ackCh := make(chan string, 2)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/apps.connections.open":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "url": wsURL})
		case "/ws":
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"hello"}`))
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"envelope_id":"env-1","type":"events_api","payload":{"type":"event_callback","event_id":"Ev1","event":{"type":"app_mention","user":"U99","channel":"C99","text":"hi bot","ts":"1700.1"}}}`))
			_, rawAck, err := conn.Read(r.Context())
			if err == nil {
				var ack slackSocketAck
				if json.Unmarshal(rawAck, &ack) == nil {
					ackCh <- ack.EnvelopeID
				}
			}
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	adp := newAdapter().(*slackAdapter)
	_ = adp.Init(map[string]any{
		"app_token":                      "xapp-1-test",
		"api_base_url":                   srv.URL,
		"socket_mode_initial_backoff_ms": 20,
		"socket_mode_max_backoff_ms":     50,
	})
	if !adp.HasBackgroundIngress() {
		t.Fatal("expected HasBackgroundIngress=true when app_token is set")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inboundCh := make(chan channelkit.InboundParams, 1)
	go func() {
		_ = adp.RunIngress(ctx, srv.Client(), func(_ context.Context, in channelkit.InboundParams) error {
			inboundCh <- in
			return nil
		}, nil)
	}()

	select {
	case ack := <-ackCh:
		if ack != "env-1" {
			t.Fatalf("unexpected ack envelope_id %q", ack)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for socket mode ack")
	}

	select {
	case in := <-inboundCh:
		if in.Text != "hi bot" || in.ExternalUserID != "slack:U99" {
			t.Fatalf("unexpected socket mode inbound: %+v", in)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for socket mode inbound")
	}
	cancel()
}
