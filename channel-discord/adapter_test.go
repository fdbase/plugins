package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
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
	if m.Slug != "channel-discord" || m.SchemaVersion != extsdk.SchemaVersionV2 {
		t.Fatalf("unexpected manifest: slug=%q schema=%q", m.Slug, m.SchemaVersion)
	}
	if m.Runtime.Endpoint != "ws://127.0.0.1:8080/api/v1/ext/wire/ws" {
		t.Fatalf("unexpected runtime endpoint: %q", m.Runtime.Endpoint)
	}

	var stdout, stderr bytes.Buffer
	code := channelkit.RunCLI(context.Background(), channelkit.CLISpec{
		Slug:         "channel-discord",
		Version:      "0.10.0-test",
		ManifestJSON: embeddedManifest,
		NewAdapter:   newAdapter,
	}, []string{"--version"}, &stdout, &stderr)
	if code != 0 || strings.TrimSpace(stdout.String()) != "channel-discord 0.10.0-test" {
		t.Fatalf("RunCLI --version: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestDiscordAdapter_RenderSendUpdateAndWebhook(t *testing.T) {
	var postHits, patchHits atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			postHits.Add(1)
			_, _ = w.Write([]byte(`{"id":"disc-msg-1"}`))
		case http.MethodPatch:
			patchHits.Add(1)
			_, _ = w.Write([]byte(`{"id":"disc-msg-1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	adp := newAdapter().(*discordAdapter)
	if err := adp.Init(map[string]any{
		"bot_token":          "disc-bot-secret",
		"public_key":         hex.EncodeToString(pub),
		"api_base_url":       apiSrv.URL,
		"default_channel_id": "100200300",
		"pwa_base_url":       "https://app.fdbase.example",
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	card := &extsdk.AbstractCardIR{
		CardID:       "apv_disc_1",
		Title:        "PR Merge Approval",
		FallbackText: "Approve PR merge",
		Actions:      []extsdk.CardAction{{ID: "ok", Label: "Approve", Style: "primary", CallbackToken: "tok_disc_ok"}},
	}
	res, err := adp.Send(context.Background(), apiSrv.Client(), channelkit.OutboundParams{Card: card})
	if err != nil || !res.OK || res.ExternalMessageID != "disc-msg-1" || res.Rendered.Dialect != "discord_embed_components" {
		t.Fatalf("Send failed: res=%+v err=%v", res, err)
	}
	upd, err := adp.Send(context.Background(), apiSrv.Client(), channelkit.OutboundParams{Text: "Merged", UpdateMessageID: "disc-msg-1"})
	if err != nil || !upd.OK || !upd.Updated {
		t.Fatalf("Update failed: res=%+v err=%v", upd, err)
	}
	if postHits.Load() != 1 || patchHits.Load() != 1 {
		t.Fatalf("expected post=1 patch=1, got %d/%d", postHits.Load(), patchHits.Load())
	}

	signDiscord := func(body []byte) map[string]string {
		ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
		sig := ed25519.Sign(priv, append([]byte(ts), body...))
		return map[string]string{
			"X-Signature-Timestamp": ts,
			"X-Signature-Ed25519":   hex.EncodeToString(sig),
		}
	}

	// PING challenge.
	pingBody := []byte(`{"type":1}`)
	_, err = adp.ParseWebhook(signDiscord(pingBody), pingBody)
	var chalErr *channelkit.WebhookChallengeError
	if !errors.As(err, &chalErr) || string(chalErr.Body) != `{"type":1}` {
		t.Fatalf("expected Discord PING challenge, got %v", err)
	}

	// MESSAGE_COMPONENT interaction.
	compBody := []byte(`{"type":3,"id":"int-1","channel_id":"100200300","member":{"user":{"id":"u77","username":"dev"}},"message":{"id":"disc-msg-1"},"data":{"component_type":2,"custom_id":"tok_disc_ok"}}`)
	in, err := adp.ParseWebhook(signDiscord(compBody), compBody)
	if err != nil || in.Text != "tok_disc_ok" || in.ExternalUserID != "discord:u77" {
		t.Fatalf("ParseWebhook component failed: in=%+v err=%v", in, err)
	}

	if _, err := adp.ParseWebhook(map[string]string{
		"X-Signature-Timestamp": strconv.FormatInt(time.Now().UTC().Unix(), 10),
		"X-Signature-Ed25519":   strings.Repeat("00", 64),
	}, compBody); !errors.Is(err, channelkit.ErrUnauthorizedWebhook) {
		t.Fatalf("expected ErrUnauthorizedWebhook, got %v", err)
	}
}
