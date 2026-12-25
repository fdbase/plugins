package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/channelkit"
)

func TestManifestV2_And_CLI(t *testing.T) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		t.Fatalf("ParseManifestV2: %v", err)
	}
	if m.Slug != "channel-teams" || m.SchemaVersion != extsdk.SchemaVersionV2 {
		t.Fatalf("unexpected manifest: slug=%q schema=%q", m.Slug, m.SchemaVersion)
	}
	if m.Runtime.Endpoint != "ws://127.0.0.1:8080/api/v1/ext/wire/ws" {
		t.Fatalf("unexpected runtime endpoint: %q", m.Runtime.Endpoint)
	}

	var stdout, stderr bytes.Buffer
	code := channelkit.RunCLI(context.Background(), channelkit.CLISpec{
		Slug:         "channel-teams",
		Version:      "0.10.0-test",
		ManifestJSON: embeddedManifest,
		NewAdapter:   newAdapter,
	}, []string{"--version"}, &stdout, &stderr)
	if code != 0 || strings.TrimSpace(stdout.String()) != "channel-teams 0.10.0-test" {
		t.Fatalf("RunCLI --version: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestTeamsAdapter_RenderSendUpdateAndWebhook(t *testing.T) {
	var oauthHits, postHits, putHits atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/oauth2/token":
			oauthHits.Add(1)
			_, _ = w.Write([]byte(`{"access_token":"bf-tok-1","expires_in":3600}`))
		case r.Method == http.MethodPost:
			postHits.Add(1)
			_, _ = w.Write([]byte(`{"id":"teams-act-1"}`))
		case r.Method == http.MethodPut:
			putHits.Add(1)
			_, _ = w.Write([]byte(`{"id":"teams-act-1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	rawKey := []byte("0123456789abcdef0123456789abcdef")
	b64Secret := base64.StdEncoding.EncodeToString(rawKey)

	adp := newAdapter().(*teamsAdapter)
	if err := adp.Init(map[string]any{
		"app_id":                  "teams-app-id",
		"app_password":            "teams-app-secret",
		"token_url":               apiSrv.URL + "/oauth2/token",
		"service_url":             apiSrv.URL,
		"default_conversation_id": "conv-1",
		"outgoing_webhook_secret": b64Secret,
		"pwa_base_url":            "https://app.fdbase.example",
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	card := &extsdk.AbstractCardIR{
		CardID:       "apv_teams_1",
		Title:        "Contract Review",
		FallbackText: "Review contract #1",
		Actions:      []extsdk.CardAction{{ID: "ok", Label: "Approve", Style: "primary", CallbackToken: "tok_teams_ok"}},
	}
	res, err := adp.Send(context.Background(), apiSrv.Client(), channelkit.OutboundParams{Card: card})
	if err != nil || !res.OK || res.ExternalMessageID != "teams-act-1" || res.Rendered.Dialect != "teams_adaptive_card_1_5" {
		t.Fatalf("Send failed: res=%+v err=%v", res, err)
	}
	upd, err := adp.Send(context.Background(), apiSrv.Client(), channelkit.OutboundParams{Text: "Approved", UpdateMessageID: "teams-act-1"})
	if err != nil || !upd.OK || !upd.Updated {
		t.Fatalf("Update failed: res=%+v err=%v", upd, err)
	}
	if oauthHits.Load() != 1 || postHits.Load() != 1 || putHits.Load() != 1 {
		t.Fatalf("unexpected hit counts: oauth=%d post=%d put=%d", oauthHits.Load(), postHits.Load(), putHits.Load())
	}

	body := []byte(`{"type":"message","id":"act-2","replyToId":"teams-act-1","from":{"aadObjectId":"aad-1","name":"Carol"},"conversation":{"id":"conv-1"},"value":{"action_id":"ok","card_id":"apv_teams_1","callback_token":"tok_teams_ok"}}`)
	mac := hmac.New(sha256.New, rawKey)
	mac.Write(body)
	authHdr := "HMAC " + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	in, err := adp.ParseWebhook(map[string]string{"Authorization": authHdr}, body)
	if err != nil || in.Text != "tok_teams_ok" || in.ExternalUserID != "teams:aad-1" {
		t.Fatalf("ParseWebhook failed: in=%+v err=%v", in, err)
	}
	if _, err := adp.ParseWebhook(map[string]string{"Authorization": "HMAC invalid"}, body); !errors.Is(err, channelkit.ErrUnauthorizedWebhook) {
		t.Fatalf("expected ErrUnauthorizedWebhook, got %v", err)
	}
}
