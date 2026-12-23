package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/realchendahuang/fdbase/server/pkg/extsdk"
)

func TestProtocolHelpersAndMainCLI(t *testing.T) {
	// 1. RPCError.Error()
	var nilRPC *RPCError
	if nilRPC.Error() != "" {
		t.Fatalf("nil RPCError = %q", nilRPC.Error())
	}
	if s := (&RPCError{Code: rpcCodeCanceled, Message: "aborted"}).Error(); !strings.Contains(s, "-32800") {
		t.Fatalf("RPCError.Error() = %q", s)
	}

	// 2. VerifyModeBWebhook exhaustive error branches
	body := []byte(`{"ok":true}`)
	now := time.Now().UTC()
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := SignModeBWebhook("sec", ts, body)
	if err := VerifyModeBWebhook("", ts, sig, body, now, time.Minute); err == nil {
		t.Fatal("expected error for empty secret")
	}
	if err := VerifyModeBWebhook("sec", "", sig, body, now, time.Minute); err == nil {
		t.Fatal("expected error for missing timestamp")
	}
	if err := VerifyModeBWebhook("sec", "not-a-num", sig, body, now, time.Minute); err == nil {
		t.Fatal("expected error for invalid timestamp")
	}
	if err := VerifyModeBWebhook("sec", ts, "", body, now, time.Minute); err == nil {
		t.Fatal("expected error for missing signature")
	}
	if err := VerifyModeBWebhook("sec", ts, "md5=abc", body, now, time.Minute); err == nil {
		t.Fatal("expected error for missing sha256= prefix")
	}
	if err := VerifyModeBWebhook("sec", ts, "sha256=0000", body, now, time.Minute); err == nil {
		t.Fatal("expected error for bad HMAC")
	}
	if err := VerifyModeBWebhook("sec", ts, sig, body, time.Time{}, 0); err != nil {
		t.Fatalf("default now/window VerifyModeBWebhook failed: %v", err)
	}

	// 3. resolveFallbackURL
	if got := resolveFallbackURL(&extsdk.AbstractCardIR{CardID: "apv_abc"}, "https://pwa.local/"); got != "https://pwa.local/approvals/abc" {
		t.Fatalf("resolveFallbackURL empty fallback = %q", got)
	}
	if got := resolveFallbackURL(&extsdk.AbstractCardIR{FallbackURL: "/approvals/xyz"}, "https://pwa.local/"); got != "https://pwa.local/approvals/xyz" {
		t.Fatalf("resolveFallbackURL relative = %q", got)
	}

	// 4. truncateRunes & stripTeamsAtMentions
	if truncateRunes("hello", 0) != "" || truncateRunes("hello", 1) != "h" || truncateRunes("hello world", 5) != "hell…" {
		t.Fatalf("truncateRunes unexpected results")
	}
	if got := stripTeamsAtMentions("<at>Bot</at> hi <at>unclosed"); got != "hi <at>unclosed" {
		t.Fatalf("stripTeamsAtMentions = %q", got)
	}

	// 5. envOrDefault, envBool, loadAdapterConfigs
	t.Setenv("TEST_CH_ENV", "val1")
	t.Setenv("TEST_CH_BOOL", "true")
	if envOrDefault("TEST_CH_ENV", "fb") != "val1" || envOrDefault("TEST_CH_MISSING", "fb") != "fb" {
		t.Fatal("envOrDefault mismatch")
	}
	if !envBool("TEST_CH_BOOL") || envBool("TEST_CH_MISSING") {
		t.Fatal("envBool mismatch")
	}

	if cfg, err := loadAdapterConfigs(""); err != nil || cfg != nil {
		t.Fatalf("loadAdapterConfigs empty = (%v, %v)", cfg, err)
	}
	if _, err := loadAdapterConfigs("/nonexistent/config.json"); err == nil {
		t.Fatal("expected error for missing config file")
	}
	if _, err := loadAdapterConfigs("{bad json"); err == nil {
		t.Fatal("expected error for invalid inline JSON")
	}
	nested, err := loadAdapterConfigs(`{"slack":{"bot_token":"xoxb"}}`)
	if err != nil || nested["slack"]["bot_token"] != "xoxb" {
		t.Fatalf("nested config = (%v, %v)", nested, err)
	}
	flat, err := loadAdapterConfigs(`{"bot_token":"flat-tok"}`)
	if err != nil || len(flat) != len(allAdapterKeys) || flat["telegram"]["bot_token"] != "flat-tok" {
		t.Fatalf("flat config = (%v, %v)", flat, err)
	}
	cfgFile := filepath.Join(t.TempDir(), "cfg.json")
	_ = os.WriteFile(cfgFile, []byte(`{"discord":{"bot_token":"d1"}}`), 0o600)
	fromFile, err := loadAdapterConfigs(cfgFile)
	if err != nil || fromFile["discord"]["bot_token"] != "d1" {
		t.Fatalf("file config = (%v, %v)", fromFile, err)
	}

	// 6. runCLI flags/version/error paths
	var stdout, stderr bytes.Buffer
	if code := runCLI(context.Background(), []string{"--version"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "fdbase-channel-plugin") {
		t.Fatalf("runCLI --version = (%d, %q, %q)", code, stdout.String(), stderr.String())
	}
	if code := runCLI(context.Background(), []string{"--bad-flag"}, &stdout, &stderr); code != 2 {
		t.Fatalf("runCLI bad flag = %d, want 2", code)
	}
	if code := runCLI(context.Background(), []string{"--config", "/missing/file.json"}, &stdout, &stderr); code != 2 {
		t.Fatalf("runCLI bad config = %d, want 2", code)
	}
	if code := runCLI(context.Background(), []string{"--adapter", ""}, &stdout, &stderr); code != 2 {
		t.Fatalf("runCLI missing adapter = %d, want 2", code)
	}
	ctxDone, cancel := context.WithCancel(context.Background())
	cancel()
	if code := runCLI(ctxDone, []string{"--adapter", "slack", "--server-url", "http://127.0.0.1:8080", "--dry-run"}, &stdout, &stderr); code != 0 {
		t.Fatalf("runCLI canceled ctx = %d, want 0", code)
	}
}

func TestAllSevenProviders_WebhookSignatureVerification(t *testing.T) {
	nowSec := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	staleSec := strconv.FormatInt(time.Now().UTC().Add(-10*time.Minute).Unix(), 10)
	nowMillis := strconv.FormatInt(time.Now().UTC().UnixMilli(), 10)
	staleMillis := strconv.FormatInt(time.Now().UTC().Add(-2*time.Hour).UnixMilli(), 10)

	// 1. Slack: X-Slack-Signature v0=HMAC-SHA256 + X-Slack-Request-Timestamp
	t.Run("slack", func(t *testing.T) {
		adp := &slackAdapter{}
		_ = adp.Init(map[string]any{"signing_secret": "slack-sec-123"})
		body := []byte(`{"type":"event_callback","event_id":"e1","event":{"type":"message","user":"U1","channel":"C1","text":"hi"}}`)
		signSlack := func(sec, ts string, b []byte) string {
			m := hmac.New(sha256.New, []byte(sec))
			m.Write([]byte("v0:" + ts + ":"))
			m.Write(b)
			return "v0=" + hex.EncodeToString(m.Sum(nil))
		}
		if _, err := adp.ParseWebhook(map[string]string{}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("missing sig expected errUnauthorizedWebhook, got %v", err)
		}
		if _, err := adp.ParseWebhook(map[string]string{
			"X-Slack-Request-Timestamp": staleSec,
			"X-Slack-Signature":         signSlack("slack-sec-123", staleSec, body),
		}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("stale ts expected errUnauthorizedWebhook, got %v", err)
		}
		if _, err := adp.ParseWebhook(map[string]string{
			"X-Slack-Request-Timestamp": nowSec,
			"X-Slack-Signature":         signSlack("wrong-sec", nowSec, body),
		}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("wrong sig expected errUnauthorizedWebhook, got %v", err)
		}
		in, err := adp.ParseWebhook(map[string]string{
			"x-slack-request-timestamp": nowSec,
			"x-slack-signature":         signSlack("slack-sec-123", nowSec, body),
		}, body)
		if err != nil || in.Text != "hi" {
			t.Fatalf("valid slack sig failed: (%+v, %v)", in, err)
		}
	})

	// 2. Telegram: X-Telegram-Bot-Api-Secret-Token
	t.Run("telegram", func(t *testing.T) {
		adp := &telegramAdapter{}
		_ = adp.Init(map[string]any{"webhook_secret_token": "tg-sec-xyz"})
		body := []byte(`{"update_id":1,"message":{"message_id":2,"text":"hello tg","from":{"id":10,"username":"bob"},"chat":{"id":99}}}`)
		if _, err := adp.ParseWebhook(map[string]string{}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("missing tg secret expected errUnauthorizedWebhook, got %v", err)
		}
		if _, err := adp.ParseWebhook(map[string]string{"X-Telegram-Bot-Api-Secret-Token": "wrong"}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("wrong tg secret expected errUnauthorizedWebhook, got %v", err)
		}
		in, err := adp.ParseWebhook(map[string]string{"X-Telegram-Bot-Api-Secret-Token": "tg-sec-xyz"}, body)
		if err != nil || in.Text != "hello tg" {
			t.Fatalf("valid tg secret failed: (%+v, %v)", in, err)
		}
	})

	// 3. DingTalk: timestamp + sign (base64 HMAC-SHA256)
	t.Run("dingtalk", func(t *testing.T) {
		adp := &dingtalkAdapter{}
		_ = adp.Init(map[string]any{"app_secret": "dt-sec-789"})
		body := []byte(`{"msgtype":"text","msgId":"m1","conversationId":"c1","senderStaffId":"u1","senderNick":"Lin","text":{"content":"hi dt"}}`)
		signDT := func(sec, ts string) string {
			m := hmac.New(sha256.New, []byte(sec))
			m.Write([]byte(ts + "\n" + sec))
			return base64.StdEncoding.EncodeToString(m.Sum(nil))
		}
		if _, err := adp.ParseWebhook(map[string]string{}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("missing dt sign expected errUnauthorizedWebhook, got %v", err)
		}
		if _, err := adp.ParseWebhook(map[string]string{"timestamp": staleMillis, "sign": signDT("dt-sec-789", staleMillis)}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("stale dt ts expected errUnauthorizedWebhook, got %v", err)
		}
		if _, err := adp.ParseWebhook(map[string]string{"timestamp": nowMillis, "sign": signDT("wrong", nowMillis)}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("wrong dt sign expected errUnauthorizedWebhook, got %v", err)
		}
		in, err := adp.ParseWebhook(map[string]string{"timestamp": nowMillis, "sign": signDT("dt-sec-789", nowMillis)}, body)
		if err != nil || in.Text != "hi dt" {
			t.Fatalf("valid dt sign failed: (%+v, %v)", in, err)
		}
	})

	// 4. WeChat ClawBot: X-ClawBot-Timestamp + X-ClawBot-Signature
	t.Run("wechat-clawbot", func(t *testing.T) {
		adp := &wechatClawBotAdapter{}
		_ = adp.Init(map[string]any{"webhook_signing_secret": "cb-sec-456"})
		body := []byte(`{"msgtype":"text","msg_id":"m1","openid":"wx1","text":{"content":"hi wx"}}`)
		if _, err := adp.ParseWebhook(map[string]string{}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("missing clawbot sig expected errUnauthorizedWebhook, got %v", err)
		}
		sig := SignModeBWebhook("cb-sec-456", nowSec, body)
		in, err := adp.ParseWebhook(map[string]string{"X-ClawBot-Timestamp": nowSec, "X-ClawBot-Signature": sig}, body)
		if err != nil || in.Text != "hi wx" || in.ExternalThreadID != "wx1" {
			t.Fatalf("valid clawbot sig failed: (%+v, %v)", in, err)
		}
	})

	// 5. Discord: Ed25519 X-Signature-Ed25519 + X-Signature-Timestamp
	t.Run("discord", func(t *testing.T) {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("generate ed25519: %v", err)
		}
		adp := &discordAdapter{}
		_ = adp.Init(map[string]any{"public_key": hex.EncodeToString(pub)})
		body := []byte(`{"id":"m1","channel_id":"c1","content":"hi discord","author":{"id":"u1","username":"disc_user"}}`)
		if _, err := adp.ParseWebhook(map[string]string{}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("missing discord ed25519 expected errUnauthorizedWebhook, got %v", err)
		}
		badSig := ed25519.Sign(priv, append([]byte(nowSec), []byte("tampered")...))
		if _, err := adp.ParseWebhook(map[string]string{
			"X-Signature-Timestamp": nowSec,
			"X-Signature-Ed25519":   hex.EncodeToString(badSig),
		}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("tampered discord ed25519 expected errUnauthorizedWebhook, got %v", err)
		}
		goodSig := ed25519.Sign(priv, append([]byte(nowSec), body...))
		in, err := adp.ParseWebhook(map[string]string{
			"X-Signature-Timestamp": nowSec,
			"X-Signature-Ed25519":   hex.EncodeToString(goodSig),
		}, body)
		if err != nil || in.Text != "hi discord" || in.SenderName != "disc_user" {
			t.Fatalf("valid discord ed25519 failed: (%+v, %v)", in, err)
		}
	})

	// 6. WhatsApp Cloud: X-Hub-Signature-256
	t.Run("whatsapp-cloud", func(t *testing.T) {
		adp := &whatsappCloudAdapter{}
		_ = adp.Init(map[string]any{"app_secret": "wa-app-sec"})
		body := []byte(`{"object":"whatsapp_business_account","entry":[{"changes":[{"value":{"contacts":[{"wa_id":"100","profile":{"name":"WA User"}}],"messages":[{"from":"100","id":"w1","type":"text","text":{"body":"hi wa"}}]}}]}]}`)
		if _, err := adp.ParseWebhook(map[string]string{}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("missing wa sig expected errUnauthorizedWebhook, got %v", err)
		}
		if _, err := adp.ParseWebhook(map[string]string{"X-Hub-Signature-256": "sha256=bad"}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("bad wa sig expected errUnauthorizedWebhook, got %v", err)
		}
		m := hmac.New(sha256.New, []byte("wa-app-sec"))
		m.Write(body)
		goodSig := "sha256=" + hex.EncodeToString(m.Sum(nil))
		in, err := adp.ParseWebhook(map[string]string{"X-Hub-Signature-256": goodSig}, body)
		if err != nil || in.Text != "hi wa" {
			t.Fatalf("valid wa sig failed: (%+v, %v)", in, err)
		}
	})

	// 7. Microsoft Teams: Authorization: HMAC <base64(HMAC-SHA256(base64Decode(secret), body))> and X-Teams-Signature: sha256=<hex>
	t.Run("teams", func(t *testing.T) {
		rawKey := []byte("teams-outgoing-webhook-secret-key")
		b64Secret := base64.StdEncoding.EncodeToString(rawKey)
		adp := &teamsAdapter{}
		_ = adp.Init(map[string]any{"outgoing_webhook_secret": b64Secret})
		body := []byte(`{"type":"message","id":"t1","from":{"id":"u1","name":"Bob"},"conversation":{"id":"c1"},"text":"hi teams"}`)
		if _, err := adp.ParseWebhook(map[string]string{}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("missing teams sig expected errUnauthorizedWebhook, got %v", err)
		}
		m1 := hmac.New(sha256.New, rawKey)
		m1.Write(body)
		in1, err := adp.ParseWebhook(map[string]string{"Authorization": "HMAC " + base64.StdEncoding.EncodeToString(m1.Sum(nil))}, body)
		if err != nil || in1.Text != "hi teams" {
			t.Fatalf("valid teams HMAC auth failed: (%+v, %v)", in1, err)
		}
		m2 := hmac.New(sha256.New, []byte(b64Secret))
		m2.Write(body)
		in2, err := adp.ParseWebhook(map[string]string{"X-Teams-Signature": "sha256=" + hex.EncodeToString(m2.Sum(nil))}, body)
		if err != nil || in2.Text != "hi teams" {
			t.Fatalf("valid teams X-Teams-Signature failed: (%+v, %v)", in2, err)
		}
	})

	// Also verify forged X-FDBase-Signature cannot bypass ParseWebhook across ALL 7 adapters!
	t.Run("forged_mode_b_header_rejected_all_7_adapters", func(t *testing.T) {
		pub, _, _ := ed25519.GenerateKey(rand.Reader)
		cfgs := map[string]map[string]any{
			"slack":          {"signing_secret": "s1"},
			"telegram":       {"webhook_secret_token": "s2"},
			"dingtalk":       {"robot_sign_secret": "s3"},
			"wechat-clawbot": {"webhook_signing_secret": "s4"},
			"discord":        {"public_key": hex.EncodeToString(pub)},
			"whatsapp-cloud": {"app_secret": "s6"},
			"teams":          {"app_password": "s7"},
		}
		forgedHeaders := map[string]string{
			HeaderFDBaseSignature: "sha256=forged_bypass_attempt",
		}
		for _, key := range allAdapterKeys {
			adp, err := newProviderAdapter(key)
			if err != nil {
				t.Fatalf("newProviderAdapter(%s): %v", key, err)
			}
			_ = adp.Init(cfgs[key])
			if _, err := adp.ParseWebhook(forgedHeaders, []byte(`{}`)); !errors.Is(err, errUnauthorizedWebhook) {
				t.Fatalf("%s: forged X-FDBase-Signature bypassed verification! got err=%v", key, err)
			}
		}
	})
}

func TestAllSevenProviders_EdgeCasesErrorsAndFallbacks(t *testing.T) {
	ctx := context.Background()

	// Unknown adapter + aliases
	if _, err := newProviderAdapter("unknown-im"); err == nil {
		t.Fatal("expected error for unknown adapter")
	}
	if normalizeAdapterKey("ms_teams") != "teams" || normalizeAdapterKey("wechat_clawbot") != "wechat-clawbot" || normalizeAdapterKey("whatsapp_cloud") != "whatsapp-cloud" {
		t.Fatal("normalizeAdapterKey alias mismatch")
	}
	fBool := false
	tBool := true
	if effectiveDryRun(&fBool, true) || !effectiveDryRun(&tBool, false) || !effectiveDryRun(nil, true) {
		t.Fatal("effectiveDryRun mismatch")
	}

	// postJSONWithAuth error paths: nil client, bad URL, HTTP 500
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream exploded", http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	if _, _, err := postJSONWithAuth(ctx, nil, "://bad-url", "", []byte(`{}`)); err == nil {
		t.Fatal("expected error for invalid URL")
	}
	if status, _, err := postJSONWithAuth(ctx, nil, errSrv.URL, "Bearer x", []byte(`{}`)); err == nil || status != http.StatusInternalServerError {
		t.Fatalf("expected HTTP 500 error, got (%d, %v)", status, err)
	}

	// Invalid card for RenderCard & Send across all 7 adapters, missing text/card, missing creds, upstream 500
	badCard := &extsdk.AbstractCardIR{} // fails Validate()
	richCard := sampleApprovalCard("abc123456789")
	richCard.Sections[0].Markdown = "Extra section markdown body"
	richCard.Actions = append(richCard.Actions,
		extsdk.CardAction{ID: "a3", Label: "Third", CallbackToken: "apv:3:abc"},
		extsdk.CardAction{ID: "a4", Label: "Fourth", CallbackToken: "apv:4:abc"},
	)

	for _, key := range allAdapterKeys {
		adp, err := newProviderAdapter(key)
		if err != nil {
			t.Fatalf("newProviderAdapter(%s): %v", key, err)
		}
		_ = adp.Init(map[string]any{}) // no creds, default base URLs
		if _, err := adp.RenderCard(badCard); err == nil {
			t.Fatalf("%s: RenderCard(badCard) expected error", key)
		}
		if res, err := adp.RenderCard(richCard); err != nil || len(res.NativePayload) == 0 {
			t.Fatalf("%s: RenderCard(richCard) failed: (%+v, %v)", key, res, err)
		}
		if _, err := adp.Send(ctx, nil, OutboundParams{Card: badCard}); err == nil {
			t.Fatalf("%s: Send(badCard) expected error", key)
		}
		if _, err := adp.Send(ctx, nil, OutboundParams{}); err == nil {
			t.Fatalf("%s: Send(empty) expected error", key)
		}
		// Missing credentials when dry_run=false
		if _, err := adp.Send(ctx, nil, OutboundParams{Text: "hi"}); err == nil {
			t.Fatalf("%s: Send(missing creds) expected error", key)
		}
		// Dry-run card + text succeeds
		if res, err := adp.Send(ctx, nil, OutboundParams{Card: richCard, DryRun: &tBool}); err != nil || !res.DryRun {
			t.Fatalf("%s: Send(dryRun card) = (%+v, %v)", key, res, err)
		}
		// Upstream 500 failure path
		_ = adp.Init(map[string]any{
			"bot_token":               "tok",
			"api_base_url":            errSrv.URL,
			"robot_webhook_url":       errSrv.URL + "/hook?k=1",
			"robot_sign_secret":       "sec",
			"api_endpoint":            errSrv.URL,
			"access_token":            "tok",
			"phone_number_id":         "123",
			"service_url":             errSrv.URL,
			"default_channel":         "ch1",
			"default_channel_id":      "ch1",
			"default_chat_id":         "ch1",
			"default_recipient":       "100",
			"default_conversation_id": "conv1",
		})
		if _, err := adp.Send(ctx, errSrv.Client(), OutboundParams{Text: "hi", ReplyTo: "r1"}); err == nil {
			t.Fatalf("%s: expected upstream HTTP 500 error", key)
		}
		// ParseWebhook invalid JSON + empty body
		_ = adp.Init(map[string]any{})
		if _, err := adp.ParseWebhook(nil, nil); err == nil {
			t.Fatalf("%s: ParseWebhook(empty) expected error", key)
		}
		if _, err := adp.ParseWebhook(nil, []byte(`{bad`)); err == nil {
			t.Fatalf("%s: ParseWebhook(bad json) expected error", key)
		}
	}

	// Provider-specific ParseWebhook fallback & error branches
	// Slack: form-encoded payload=, empty actions, >32B token, username fallback, non-message event, unknown type
	sl := &slackAdapter{}
	formBody := []byte("payload=" + url.QueryEscape(`{"type":"block_actions","user":{"id":"U1","username":"uname"},"channel":{"id":"C1"},"actions":[{"action_id":"a","block_id":"b","value":"apv:ok:1"}]}`))
	if in, err := sl.ParseWebhook(nil, formBody); err != nil || in.SenderName != "uname" {
		t.Fatalf("slack form-encoded failed: (%+v, %v)", in, err)
	}
	for _, raw := range []string{
		`{"type":"block_actions","actions":[]}`,
		`{"type":"block_actions","actions":[{"value":"` + strings.Repeat("x", 40) + `"}]}`,
		`{"type":"event_callback","event":{"type":"reaction_added"}}`,
		`{"type":"url_verification"}`,
	} {
		if _, err := sl.ParseWebhook(nil, []byte(raw)); err == nil {
			t.Fatalf("slack expected error for %s", raw)
		}
	}

	// Telegram: callback_query FirstName fallback, >32B data, empty update
	tg := &telegramAdapter{}
	if in, err := tg.ParseWebhook(nil, []byte(`{"callback_query":{"id":"1","data":"apv:ok:1","from":{"id":1,"first_name":"Ann"},"message":{"chat":{"id":2}}}}`)); err != nil || in.SenderName != "Ann" {
		t.Fatalf("telegram FirstName fallback failed: (%+v, %v)", in, err)
	}
	if _, err := tg.ParseWebhook(nil, []byte(`{"callback_query":{"data":"`+strings.Repeat("x", 40)+`"}}`)); err == nil {
		t.Fatal("telegram >32B callback_data should fail")
	}
	if _, err := tg.ParseWebhook(nil, []byte(`{"update_id":1}`)); err == nil {
		t.Fatal("telegram empty update should fail")
	}

	// DingTalk: top-level callback_token with SenderStaffID fallback, >32B token, empty payload
	dt := &dingtalkAdapter{}
	if in, err := dt.ParseWebhook(nil, []byte(`{"senderStaffId":"s1","callback_token":"apv:ok:1"}`)); err != nil || in.ExternalUserID != "dingtalk:s1" {
		t.Fatalf("dingtalk top-level callback_token failed: (%+v, %v)", in, err)
	}
	if _, err := dt.ParseWebhook(nil, []byte(`{"callback_token":"`+strings.Repeat("x", 40)+`"}`)); err == nil {
		t.Fatal("dingtalk >32B callback_token should fail")
	}
	if _, err := dt.ParseWebhook(nil, []byte(`{"msgtype":"image"}`)); err == nil {
		t.Fatal("dingtalk unknown msgtype should fail")
	}

	// WeChat ClawBot: >32B token, empty content
	wc := &wechatClawBotAdapter{}
	if _, err := wc.ParseWebhook(nil, []byte(`{"callback_token":"`+strings.Repeat("x", 40)+`"}`)); err == nil {
		t.Fatal("wechat-clawbot >32B token should fail")
	}
	if _, err := wc.ParseWebhook(nil, []byte(`{"msgtype":"image"}`)); err == nil {
		t.Fatal("wechat-clawbot missing content should fail")
	}

	// Discord: missing custom_id, envelope.User fallback (no Member), empty envelope
	dc := &discordAdapter{}
	if in, err := dc.ParseWebhook(nil, []byte(`{"type":3,"id":"i1","channel_id":"c1","user":{"id":"u2","username":"dm_user"},"data":{"custom_id":"apv:ok:1"}}`)); err != nil || in.SenderName != "dm_user" {
		t.Fatalf("discord DM user fallback failed: (%+v, %v)", in, err)
	}
	if _, err := dc.ParseWebhook(nil, []byte(`{"type":3,"data":{}}`)); err == nil {
		t.Fatal("discord missing custom_id should fail")
	}
	if _, err := dc.ParseWebhook(nil, []byte(`{"type":1}`)); err == nil {
		t.Fatal("discord unknown interaction type should fail")
	}

	// WhatsApp Cloud: list_reply, empty entry
	wa := &whatsappCloudAdapter{}
	if in, err := wa.ParseWebhook(nil, []byte(`{"entry":[{"changes":[{"value":{"messages":[]}},{"value":{"contacts":[{"wa_id":"other","profile":{"name":"Fallback"}}],"messages":[{"from":"200","id":"m1","type":"interactive","interactive":{"list_reply":{"id":"apv:ok:1"}}}]}}]}]}`)); err != nil || in.Text != "apv:ok:1" {
		t.Fatalf("whatsapp list_reply failed: (%+v, %v)", in, err)
	}
	if _, err := wa.ParseWebhook(nil, []byte(`{"entry":[]}`)); err == nil {
		t.Fatal("whatsapp empty entry should fail")
	}

	// Teams: nested value.action.data callback_token, >32B, empty activity
	tm := &teamsAdapter{}
	if in, err := tm.ParseWebhook(nil, []byte(`{"type":"invoke","id":"t1","from":{"id":"u1","name":"T"},"conversation":{"id":"c1"},"value":{"action":{"data":{"action_id":"a1","card_id":"c1","callback_token":"apv:ok:1"}}}}`)); err != nil || in.Text != "apv:ok:1" {
		t.Fatalf("teams nested action.data failed: (%+v, %v)", in, err)
	}
	if _, err := tm.ParseWebhook(nil, []byte(`{"type":"event"}`)); err == nil {
		t.Fatal("teams unsupported activity should fail")
	}
}

func TestRuntimeEdgeCases_SessionFramingRPCCancelAndWebhooks(t *testing.T) {
	ctx := context.Background()

	// 1. NewPluginRuntime & buildWSEndpoint edge cases
	if _, err := NewPluginRuntime(RuntimeConfig{Adapter: "slack"}); err == nil {
		t.Fatal("expected error when both server-url and uds-socket are empty")
	}
	if _, err := NewPluginRuntime(RuntimeConfig{ServerURL: "http://127.0.0.1:8080"}); err == nil {
		t.Fatal("expected error when adapter is empty")
	}
	if _, err := NewPluginRuntime(RuntimeConfig{ServerURL: "http://127.0.0.1:8080", Adapter: "bogus"}); err == nil {
		t.Fatal("expected error for unknown adapter")
	}
	if _, err := buildWSEndpoint("ftp://example.com", "slug"); err == nil {
		t.Fatal("expected error for unsupported scheme")
	}
	if _, err := buildWSEndpoint("://bad", "slug"); err == nil {
		t.Fatal("expected error for invalid URL")
	}
	if ep, err := buildWSEndpoint("https://box.local", "channel-slack"); err != nil || ep != "wss://box.local/api/v1/ext/channels/channel-slack/ws" {
		t.Fatalf("buildWSEndpoint https = (%q, %v)", ep, err)
	}
	if ep, err := buildWSEndpointForMode("wss://box.local", "channel-slack", true); err != nil || !strings.Contains(ep, "/api/v1/ext/wire/ws?slug=channel-slack") {
		t.Fatalf("buildWSEndpointForMode wireV2 = (%q, %v)", ep, err)
	}

	// 2. canonicalRPCID all types
	if canonicalRPCID(nil) != "" || canonicalRPCID(json.RawMessage("null")) != "" {
		t.Fatal("canonicalRPCID empty/null mismatch")
	}
	if canonicalRPCID(json.RawMessage(`"abc"`)) != "s:abc" || canonicalRPCID(json.RawMessage(`42`)) != "i:42" || canonicalRPCID(json.RawMessage(`1.5`)) != "r:1.5" {
		t.Fatal("canonicalRPCID value mismatch")
	}

	// 3. wsSession UDS framing errors, enqueue/call on closed & canceled ctx
	c1, c2 := net.Pipe()
	s1 := newUDSSession(c1)
	s2 := newUDSSession(c2)
	go func() {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], 0)
		_, _ = c1.Write(hdr[:])
	}()
	if _, err := s2.readFrame(ctx); err == nil {
		t.Fatal("expected invalid UDS frame size 0 error")
	}
	wCtx, cancelW := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancelW()
	_ = s1.writeFrame(wCtx, []byte(`{"ok":true}`))
	s1.close(websocket.StatusNormalClosure, "done")
	s2.close(websocket.StatusNormalClosure, "done")
	if err := s1.enqueue(ctx, RPCFrame{}); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("enqueue on closed session = %v", err)
	}
	if _, err := s1.call(ctx, MethodChannelPing, nil); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("call on closed session = %v", err)
	}
	// call marshal error
	c3, c4 := net.Pipe()
	s3 := newUDSSession(c3)
	defer func() { s3.close(websocket.StatusNormalClosure, ""); _ = c4.Close() }()
	if _, err := s3.call(ctx, MethodChannelPing, make(chan int)); err == nil {
		t.Fatal("expected marshal error for chan param")
	}
	// call timeout
	shortCtx, cancelShort := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancelShort()
	if _, err := s3.call(shortCtx, MethodChannelPing, map[string]any{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on unanswered call, got %v", err)
	}

	// 4. Live runtime: rpc.cancel aborts slow outbound, malformed JSON -> -32700, invalid jsonrpc -> -32600,
	// unknown method -> -32601, bad outbound JSON -> -32602, notification ignored, and webhook HTTP error statuses (405/400/401/503/502)
	slowHit := make(chan struct{}, 1)
	slowStop := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case slowHit <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-slowStop:
		}
	}))
	defer func() {
		close(slowStop)
		slowSrv.Close()
	}()

	var (
		gotParseErr  atomic.Int32
		gotInvReq    atomic.Int32
		gotNotFound  atomic.Int32
		gotBadParams atomic.Int32
		gotCanceled  atomic.Int32
	)
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		var wmu sync.Mutex
		writeF := func(f RPCFrame) {
			b, _ := json.Marshal(f)
			wmu.Lock()
			defer wmu.Unlock()
			_ = conn.Write(r.Context(), websocket.MessageText, b)
		}
		for {
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var f RPCFrame
			if json.Unmarshal(raw, &f) != nil {
				continue
			}
			if f.Method == MethodPluginRegister {
				writeF(RPCFrame{JSONRPC: JSONRPCVersion, ID: f.ID, Result: json.RawMessage(`{"accepted":true}`)})
				// 1) Malformed JSON -> -32700
				wmu.Lock()
				_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{broken`))
				wmu.Unlock()
				// 2) Invalid jsonrpc version -> -32600
				writeF(RPCFrame{JSONRPC: "1.0", ID: json.RawMessage(`101`), Method: MethodChannelHealth})
				// 3) Unknown method -> -32601
				writeF(RPCFrame{JSONRPC: JSONRPCVersion, ID: json.RawMessage(`102`), Method: "bogus.method"})
				// 4) Bad outbound JSON -> -32602
				writeF(RPCFrame{JSONRPC: JSONRPCVersion, ID: json.RawMessage(`103`), Method: MethodChannelOutbound, Params: json.RawMessage(`"bad"`)})
				// 5) Notification (no ID) + empty frame (no method)
				writeF(RPCFrame{JSONRPC: JSONRPCVersion, Method: MethodChannelHealth})
				writeF(RPCFrame{JSONRPC: JSONRPCVersion})
				// 6) Slow outbound + rpc.cancel -> -32800
				op, _ := json.Marshal(OutboundParams{ChannelID: "slack", Target: "C1", Text: "slow"})
				writeF(RPCFrame{JSONRPC: JSONRPCVersion, ID: json.RawMessage(`104`), Method: MethodChannelOutbound, Params: op})
				go func() {
					select {
					case <-slowHit:
						cp, _ := json.Marshal(CancelParams{ID: json.RawMessage(`104`), Reason: "cancel test"})
						writeF(RPCFrame{JSONRPC: JSONRPCVersion, Method: MethodRPCCancel, Params: cp})
					case <-time.After(2 * time.Second):
					}
				}()
				continue
			}
			if f.Method == MethodChannelInbound {
				writeF(RPCFrame{JSONRPC: JSONRPCVersion, ID: f.ID, Error: &RPCError{Code: rpcCodeInternalError, Message: "inbound boom"}})
				continue
			}
			if f.Error != nil {
				switch f.Error.Code {
				case rpcCodeParseError:
					gotParseErr.Add(1)
				case rpcCodeInvalidRequest:
					gotInvReq.Add(1)
				case rpcCodeMethodNotFound:
					gotNotFound.Add(1)
				case rpcCodeInvalidParams:
					gotBadParams.Add(1)
				case rpcCodeCanceled:
					gotCanceled.Add(1)
				}
			}
		}
	}))
	defer wsSrv.Close()

	rt, err := NewPluginRuntime(RuntimeConfig{
		ServerURL:     wsSrv.URL,
		Protocol:      "wire_v2",
		Adapter:       "all",
		WebhookListen: "127.0.0.1:0",
		AdapterConfigs: map[string]map[string]any{
			"slack":    {"webhook_url": slowSrv.URL, "signing_secret": "sl-sec"},
			"telegram": {"webhook_secret_token": "tg-sec"},
		},
		PingInterval: 5 * time.Second,
		RPCTimeout:   2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewPluginRuntime: %v", err)
	}
	if rt.Slug() != "channel-all" {
		t.Fatalf("Slug() = %q", rt.Slug())
	}
	// SendInbound while disconnected -> ErrNotConnected
	if _, err := rt.SendInbound(ctx, InboundParams{}); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("SendInbound offline = %v", err)
	}
	// matchAdapterHint prefix:id and prefix/id
	if _, ok := rt.matchAdapterHint("slack:C01"); !ok {
		t.Fatal("matchAdapterHint slack:C01 failed")
	}
	if _, ok := rt.matchAdapterHint(""); ok {
		t.Fatal("matchAdapterHint empty should be false")
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- rt.Run(runCtx) }()

	waitCtx, cancelWait := context.WithTimeout(ctx, 3*time.Second)
	defer cancelWait()
	if err := rt.WaitConnected(waitCtx); err != nil {
		t.Fatalf("WaitConnected: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for (gotParseErr.Load() == 0 || gotInvReq.Load() == 0 || gotNotFound.Load() == 0 || gotBadParams.Load() == 0 || gotCanceled.Load() == 0) && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if gotParseErr.Load() == 0 || gotInvReq.Load() == 0 || gotNotFound.Load() == 0 || gotBadParams.Load() == 0 || gotCanceled.Load() == 0 {
		t.Fatalf("missing expected JSON-RPC errors: parse=%d invReq=%d notFound=%d badParams=%d canceled=%d",
			gotParseErr.Load(), gotInvReq.Load(), gotNotFound.Load(), gotBadParams.Load(), gotCanceled.Load())
	}

	baseURL := "http://" + rt.WebhookAddr()
	// 405 GET /webhook/slack
	if resp, err := http.Get(baseURL + "/webhook/slack"); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /webhook expected 405, got (%v, %v)", resp, err)
	} else {
		resp.Body.Close()
	}
	// 400 unknown adapter
	if resp, err := http.Post(baseURL+"/webhook/unknown", "application/json", strings.NewReader(`{}`)); err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST unknown adapter expected 400, got (%v, %v)", resp, err)
	} else {
		resp.Body.Close()
	}
	// 401 unauthorized provider signature (no Mode B, slack signing_secret configured!)
	if resp, err := http.Post(baseURL+"/webhook/slack", "application/json", strings.NewReader(`{"type":"event_callback"}`)); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST unsigned slack webhook expected 401, got (%v, %v)", resp, err)
	} else {
		resp.Body.Close()
	}
	// Regression: forged X-FDBase-Signature header when WebhookSecret=="" MUST NOT bypass provider signature check (401)!
	forgedReq, _ := http.NewRequest(http.MethodPost, baseURL+"/webhook/slack", strings.NewReader(`{"type":"event_callback","event_id":"e1","event":{"type":"message","user":"U1","channel":"C1","text":"forged"}}`))
	forgedReq.Header.Set("Content-Type", "application/json")
	forgedReq.Header.Set(HeaderFDBaseSignature, "sha256=forged")
	if resp, err := http.DefaultClient.Do(forgedReq); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST forged X-FDBase-Signature without WebhookSecret expected 401, got (%v, %v)", resp, err)
	} else {
		resp.Body.Close()
	}
	// 502 when control plane returns error on channel.inbound (via X-FDBase-Adapter header with configured adapter secret!)
	req502, _ := http.NewRequest(http.MethodPost, baseURL+"/webhook", strings.NewReader(`{"update_id":1,"message":{"message_id":1,"text":"hi","from":{"id":1,"username":"u"},"chat":{"id":2}}}`))
	req502.Header.Set("X-FDBase-Adapter", "telegram")
	req502.Header.Set("X-Telegram-Bot-Api-Secret-Token", "tg-sec")
	if resp, err := http.DefaultClient.Do(req502); err != nil || resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("POST /webhook expected 502 on inbound RPC error, got (%v, %v)", resp, err)
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	cancelRun()
	<-runDone
}

func TestRuntime_HeartbeatFailuresAndTerminal4403(t *testing.T) {
	// Test wire_v2 plugin.health invalid ack recycling + 4403 terminal close stops reconnect!
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		n := hits.Add(1)
		for {
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var f RPCFrame
			if json.Unmarshal(raw, &f) != nil {
				continue
			}
			switch f.Method {
			case MethodPluginRegister:
				b, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: f.ID, Result: json.RawMessage(`{"accepted":true}`)})
				_ = conn.Write(r.Context(), websocket.MessageText, b)
				if n >= 2 {
					_ = conn.Close(wsClosePluginBanned, "banned")
					return
				}
			case MethodPluginHealth:
				// Return ok:false to trigger session recycle
				b, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: f.ID, Result: json.RawMessage(`{"ok":false}`)})
				_ = conn.Write(r.Context(), websocket.MessageText, b)
			}
		}
	}))
	defer srv.Close()

	rt, err := NewPluginRuntime(RuntimeConfig{
		ServerURL:      srv.URL,
		Protocol:       "wire_v2",
		Adapter:        "slack",
		DryRun:         true,
		PingInterval:   30 * time.Millisecond,
		InitialBackoff: 20 * time.Millisecond,
		MaxBackoff:     40 * time.Millisecond,
		RPCTimeout:     time.Second,
	})
	if err != nil {
		t.Fatalf("NewPluginRuntime: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err = rt.Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "4403") {
		t.Fatalf("expected terminal 4403 error, got %v", err)
	}
}
