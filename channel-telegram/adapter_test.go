package main

import (
	"bytes"
	"context"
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
	if m.Slug != "channel-telegram" || m.SchemaVersion != extsdk.SchemaVersionV2 {
		t.Fatalf("unexpected manifest: slug=%q schema=%q", m.Slug, m.SchemaVersion)
	}
	if m.Runtime.Endpoint != "ws://127.0.0.1:8080/api/v1/ext/wire/ws" {
		t.Fatalf("unexpected runtime endpoint: %q", m.Runtime.Endpoint)
	}

	var stdout, stderr bytes.Buffer
	code := channelkit.RunCLI(context.Background(), channelkit.CLISpec{
		Slug:         "channel-telegram",
		Version:      "0.10.0-test",
		ManifestJSON: embeddedManifest,
		NewAdapter:   newAdapter,
	}, []string{"--version"}, &stdout, &stderr)
	if code != 0 || strings.TrimSpace(stdout.String()) != "channel-telegram 0.10.0-test" {
		t.Fatalf("RunCLI --version: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestTelegramAdapter_RenderSendUpdateAndWebhook(t *testing.T) {
	var sendCount, editCount atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			sendCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":42}}`))
		case strings.HasSuffix(r.URL.Path, "/editMessageText"):
			editCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":42}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	adp := newAdapter().(*telegramAdapter)
	if err := adp.Init(map[string]any{
		"bot_token":            "123456:secret_tg_token",
		"webhook_secret_token": "tg-hook-secret",
		"api_base_url":         apiSrv.URL,
		"default_chat_id":      "999001",
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	card := &extsdk.AbstractCardIR{
		CardID:       "apv_tg_1",
		Title:        "Approve Expense",
		FallbackText: "Approve Expense #1",
		Actions:      []extsdk.CardAction{{ID: "ok", Label: "Approve", CallbackToken: "tok_tg_ok"}},
	}
	rendered, err := adp.RenderCard(card)
	if err != nil || rendered.Dialect != "telegram_inline_keyboard" {
		t.Fatalf("RenderCard failed: res=%+v err=%v", rendered, err)
	}

	res, err := adp.Send(context.Background(), apiSrv.Client(), channelkit.OutboundParams{Card: card})
	if err != nil || !res.OK || res.ExternalMessageID != "42" {
		t.Fatalf("Send failed: res=%+v err=%v", res, err)
	}
	upd, err := adp.Send(context.Background(), apiSrv.Client(), channelkit.OutboundParams{Text: "Done", UpdateMessageID: "42"})
	if err != nil || !upd.OK || !upd.Updated {
		t.Fatalf("Update failed: res=%+v err=%v", upd, err)
	}
	if sendCount.Load() != 1 || editCount.Load() != 1 {
		t.Fatalf("expected send=1 edit=1, got %d/%d", sendCount.Load(), editCount.Load())
	}

	cbBody := []byte(`{"update_id":10,"callback_query":{"id":"cq-1","data":"tok_tg_ok","from":{"id":7,"username":"bob"},"message":{"message_id":42,"chat":{"id":999001}}}}`)
	in, err := adp.ParseWebhook(map[string]string{"X-Telegram-Bot-Api-Secret-Token": "tg-hook-secret"}, cbBody)
	if err != nil || in.Text != "tok_tg_ok" || in.ExternalUserID != "telegram:7" {
		t.Fatalf("ParseWebhook callback failed: in=%+v err=%v", in, err)
	}
	if _, err := adp.ParseWebhook(map[string]string{"X-Telegram-Bot-Api-Secret-Token": "wrong"}, cbBody); !errors.Is(err, channelkit.ErrUnauthorizedWebhook) {
		t.Fatalf("expected ErrUnauthorizedWebhook, got %v", err)
	}
}
