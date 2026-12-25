package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/channelkit"
)

func TestManifestV2_And_CLI(t *testing.T) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		t.Fatalf("ParseManifestV2: %v", err)
	}
	if m.Slug != "channel-whatsapp-cloud" || m.SchemaVersion != extsdk.SchemaVersionV2 {
		t.Fatalf("unexpected manifest: slug=%q schema=%q", m.Slug, m.SchemaVersion)
	}
	if m.Runtime.Endpoint != "ws://127.0.0.1:8080/api/v1/ext/wire/ws" {
		t.Fatalf("unexpected runtime endpoint: %q", m.Runtime.Endpoint)
	}

	var stdout, stderr bytes.Buffer
	code := channelkit.RunCLI(context.Background(), channelkit.CLISpec{
		Slug:         "channel-whatsapp-cloud",
		Version:      "0.10.0-test",
		ManifestJSON: embeddedManifest,
		NewAdapter:   newAdapter,
	}, []string{"--version"}, &stdout, &stderr)
	if code != 0 || strings.TrimSpace(stdout.String()) != "channel-whatsapp-cloud 0.10.0-test" {
		t.Fatalf("RunCLI --version: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestWhatsAppCloudAdapter_RenderSendChallengeAndBatchWebhook(t *testing.T) {
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"messages":[{"id":"wamid.HBgM123"}]}`))
	}))
	defer apiSrv.Close()

	adp := newAdapter().(*whatsappCloudAdapter)
	if err := adp.Init(map[string]any{
		"access_token":      "wa-access-token",
		"app_secret":        "wa-app-secret",
		"verify_token":      "wa-verify-tok",
		"phone_number_id":   "5551234",
		"api_base_url":      apiSrv.URL,
		"default_recipient": "15550001111",
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	card := &extsdk.AbstractCardIR{
		CardID:       "apv_wa_1",
		Title:        "Order Approval",
		FallbackText: "Approve order #100",
		Actions:      []extsdk.CardAction{{ID: "ok", Label: "Approve", CallbackToken: "tok_wa_ok"}},
	}
	res, err := adp.Send(context.Background(), apiSrv.Client(), channelkit.OutboundParams{Card: card})
	if err != nil || !res.OK || res.ExternalMessageID != "wamid.HBgM123" || res.Rendered.Dialect != "whatsapp_interactive_buttons" {
		t.Fatalf("Send failed: res=%+v err=%v", res, err)
	}
	if _, err := adp.Send(context.Background(), apiSrv.Client(), channelkit.OutboundParams{Text: "x", UpdateMessageID: "wamid.1"}); !errors.Is(err, channelkit.ErrInvalidOutbound) {
		t.Fatalf("expected ErrInvalidOutbound for update, got %v", err)
	}

	reqOK := httptest.NewRequest(http.MethodGet, "/webhook?hub.mode=subscribe&hub.verify_token=wa-verify-tok&hub.challenge=hello-meta", nil)
	st, _, body, handled := adp.VerifyChallenge(reqOK)
	if !handled || st != http.StatusOK || string(body) != "hello-meta" {
		t.Fatalf("VerifyChallenge valid failed: st=%d body=%q handled=%v", st, body, handled)
	}

	hookBody := []byte(`{"object":"whatsapp_business_account","entry":[{"id":"e1","changes":[{"field":"messages","value":{"contacts":[{"wa_id":"15550001111","profile":{"name":"Ana"}}],"messages":[{"from":"15550001111","id":"wamid.1","type":"interactive","interactive":{"type":"button_reply","button_reply":{"id":"tok_wa_ok","title":"Approve"}}},{"from":"15550001111","id":"wamid.2","type":"text","text":{"body":"thanks"}}]}}]}]}`)
	mac := hmac.New(sha256.New, []byte("wa-app-secret"))
	mac.Write(hookBody)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	items, err := adp.ParseWebhookBatch(map[string]string{"X-Hub-Signature-256": sig}, hookBody)
	if err != nil || len(items) != 2 || items[0].Text != "tok_wa_ok" || items[1].Text != "thanks" {
		t.Fatalf("ParseWebhookBatch failed: items=%+v err=%v", items, err)
	}
	if _, err := adp.ParseWebhookBatch(map[string]string{"X-Hub-Signature-256": "sha256=bad"}, hookBody); !errors.Is(err, channelkit.ErrUnauthorizedWebhook) {
		t.Fatalf("expected ErrUnauthorizedWebhook, got %v", err)
	}
}
