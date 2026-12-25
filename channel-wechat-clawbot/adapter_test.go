package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/channelkit"
)

func TestManifestV2_And_CLI(t *testing.T) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		t.Fatalf("ParseManifestV2: %v", err)
	}
	if m.Slug != "channel-wechat-clawbot" || m.SchemaVersion != extsdk.SchemaVersionV2 {
		t.Fatalf("unexpected manifest: slug=%q schema=%q", m.Slug, m.SchemaVersion)
	}
	if m.Runtime.Endpoint != "ws://127.0.0.1:8080/api/v1/ext/wire/ws" {
		t.Fatalf("unexpected runtime endpoint: %q", m.Runtime.Endpoint)
	}

	var stdout, stderr bytes.Buffer
	code := channelkit.RunCLI(context.Background(), channelkit.CLISpec{
		Slug:         "channel-wechat-clawbot",
		Version:      "0.10.0-test",
		ManifestJSON: embeddedManifest,
		NewAdapter:   newAdapter,
	}, []string{"--version"}, &stdout, &stderr)
	if code != 0 || strings.TrimSpace(stdout.String()) != "channel-wechat-clawbot 0.10.0-test" {
		t.Fatalf("RunCLI --version: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestWeChatClawBotAdapter_RenderSendAndWebhook(t *testing.T) {
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"msgid":"cb-msg-1"}`))
	}))
	defer apiSrv.Close()

	adp := newAdapter().(*wechatClawBotAdapter)
	if err := adp.Init(map[string]any{
		"clawbot_app_id":         "cb-app-1",
		"clawbot_api_token":      "cb-api-token",
		"webhook_signing_secret": "cb-hook-secret",
		"pwa_sign_secret":        "pwa-hmac-secret",
		"pwa_base_url":           "https://app.fdbase.example",
		"api_endpoint":           apiSrv.URL + "/send",
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	card := &extsdk.AbstractCardIR{
		CardID:       "apv_cb_1",
		Title:        "1v1 Approval",
		FallbackText: "Reply YES to approve",
		Actions:      []extsdk.CardAction{{ID: "ok", Label: "Approve", CallbackToken: "tok_cb_ok"}},
	}
	res, err := adp.Send(context.Background(), apiSrv.Client(), channelkit.OutboundParams{Target: "wx-u1", Card: card})
	if err != nil || !res.OK || res.ExternalMessageID != "cb-msg-1" || res.Rendered == nil || !strings.Contains(res.Rendered.FallbackURL, "sig=") {
		t.Fatalf("Send failed: res=%+v err=%v", res, err)
	}

	// Update must return ErrInvalidOutbound.
	if _, err := adp.Send(context.Background(), apiSrv.Client(), channelkit.OutboundParams{Text: "x", UpdateMessageID: "m1"}); !errors.Is(err, channelkit.ErrInvalidOutbound) {
		t.Fatalf("expected ErrInvalidOutbound for update, got %v", err)
	}

	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	body := []byte(`{"msg_id":"m-1","from_user":"wx-u1","sender_name":"Wei","callback_token":"tok_cb_ok","card_id":"apv_cb_1","action_id":"ok"}`)
	sig := channelkit.SignModeBWebhook("cb-hook-secret", ts, body)
	in, err := adp.ParseWebhook(map[string]string{
		"X-ClawBot-Timestamp": ts,
		"X-ClawBot-Signature": sig,
	}, body)
	if err != nil || in.Text != "tok_cb_ok" || in.ExternalUserID != "wechat_clawbot:wx-u1" {
		t.Fatalf("ParseWebhook failed: in=%+v err=%v", in, err)
	}
	if _, err := adp.ParseWebhook(map[string]string{
		"X-ClawBot-Timestamp": ts,
		"X-ClawBot-Signature": "sha256=bad",
	}, body); !errors.Is(err, channelkit.ErrUnauthorizedWebhook) {
		t.Fatalf("expected ErrUnauthorizedWebhook, got %v", err)
	}
}
