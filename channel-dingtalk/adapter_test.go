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
	"strconv"
	"strings"
	"sync/atomic"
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
	if m.Slug != "channel-dingtalk" || m.SchemaVersion != extsdk.SchemaVersionV2 {
		t.Fatalf("unexpected manifest: slug=%q schema=%q", m.Slug, m.SchemaVersion)
	}
	if m.Runtime.Endpoint != "ws://127.0.0.1:8080/api/v1/ext/wire/ws" {
		t.Fatalf("unexpected runtime endpoint: %q", m.Runtime.Endpoint)
	}

	var stdout, stderr bytes.Buffer
	code := channelkit.RunCLI(context.Background(), channelkit.CLISpec{
		Slug:         "channel-dingtalk",
		Version:      "0.10.0-test",
		ManifestJSON: embeddedManifest,
		NewAdapter:   newAdapter,
	}, []string{"--version"}, &stdout, &stderr)
	if code != 0 || strings.TrimSpace(stdout.String()) != "channel-dingtalk 0.10.0-test" {
		t.Fatalf("RunCLI --version: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestDingTalkAdapter_RenderSendUpdateAndWebhook(t *testing.T) {
	var webhookHits, oauthHits, cardUpdateHits atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/robot/send":
			webhookHits.Add(1)
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
		case "/v1.0/oauth2/accessToken":
			oauthHits.Add(1)
			_, _ = w.Write([]byte(`{"accessToken":"dt-tok-1","expireIn":7200}`))
		case "/v1.0/card/instances":
			cardUpdateHits.Add(1)
			_, _ = w.Write([]byte(`{"errcode":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	adp := newAdapter().(*dingtalkAdapter)
	if err := adp.Init(map[string]any{
		"app_key":           "dt-key",
		"app_secret":        "dt-app-secret",
		"api_base_url":      apiSrv.URL,
		"robot_webhook_url": apiSrv.URL + "/robot/send",
		"robot_sign_secret": "SEC-dingtalk-secret",
		"pwa_base_url":      "https://app.fdbase.example",
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	card := &extsdk.AbstractCardIR{
		CardID:       "apv_dt_1",
		Title:        "Budget Approval",
		FallbackText: "Budget Approval #1",
		Actions:      []extsdk.CardAction{{ID: "ok", Label: "Approve", CallbackToken: "tok_dt_ok"}},
	}
	res, err := adp.Send(context.Background(), apiSrv.Client(), channelkit.OutboundParams{Card: card})
	if err != nil || !res.OK || res.Rendered == nil || res.Rendered.Dialect != "dingtalk_action_card" {
		t.Fatalf("Send failed: res=%+v err=%v", res, err)
	}
	upd, err := adp.Send(context.Background(), apiSrv.Client(), channelkit.OutboundParams{Card: card, UpdateMessageID: "track-1"})
	if err != nil || !upd.OK || !upd.Updated {
		t.Fatalf("Update failed: res=%+v err=%v", upd, err)
	}
	if webhookHits.Load() != 1 || oauthHits.Load() != 1 || cardUpdateHits.Load() != 1 {
		t.Fatalf("unexpected hit counts: webhook=%d oauth=%d upd=%d", webhookHits.Load(), oauthHits.Load(), cardUpdateHits.Load())
	}

	ts := strconv.FormatInt(time.Now().UTC().UnixMilli(), 10)
	mac := hmac.New(sha256.New, []byte("SEC-dingtalk-secret"))
	mac.Write([]byte(ts + "\n" + "SEC-dingtalk-secret"))
	sign := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	body := []byte(`{"conversationId":"cid-1","userId":"u1","senderNick":"Lin","outTrackId":"track-1","action_id":"ok","callback_token":"tok_dt_ok"}`)
	in, err := adp.ParseWebhook(map[string]string{"timestamp": ts, "sign": sign}, body)
	if err != nil || in.Text != "tok_dt_ok" || in.ExternalUserID != "dingtalk:u1" {
		t.Fatalf("ParseWebhook failed: in=%+v err=%v", in, err)
	}
	if _, err := adp.ParseWebhook(map[string]string{"timestamp": ts, "sign": "bad"}, body); !errors.Is(err, channelkit.ErrUnauthorizedWebhook) {
		t.Fatalf("expected ErrUnauthorizedWebhook, got %v", err)
	}
}
