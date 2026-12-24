package main

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

func TestBestPractices_AllSevenChannelManifests_Compliance(t *testing.T) {
	secretHints := []string{"secret", "token", "password", "passwd", "api_key", "apikey", "private_key", "access_key", "webhook_url"}

	expected := map[string]struct {
		driver       string
		minSecrets   []string
		minEgressCnt int
	}{
		"channel-slack":          {driver: "slack", minSecrets: []string{"bot_token", "signing_secret", "app_token", "webhook_url"}, minEgressCnt: 3},
		"channel-telegram":       {driver: "telegram", minSecrets: []string{"bot_token", "webhook_secret_token"}, minEgressCnt: 1},
		"channel-dingtalk":       {driver: "dingtalk", minSecrets: []string{"app_secret", "robot_sign_secret", "robot_webhook_url"}, minEgressCnt: 2},
		"channel-wechat-clawbot": {driver: "wechat_clawbot", minSecrets: []string{"clawbot_api_token", "webhook_signing_secret", "pwa_sign_secret"}, minEgressCnt: 2},
		"channel-discord":        {driver: "discord", minSecrets: []string{"bot_token", "public_key", "webhook_url"}, minEgressCnt: 3},
		"channel-whatsapp-cloud": {driver: "whatsapp_cloud", minSecrets: []string{"access_token", "app_secret", "verify_token"}, minEgressCnt: 1},
		"channel-teams":          {driver: "teams", minSecrets: []string{"app_password", "outgoing_webhook_secret", "webhook_url"}, minEgressCnt: 3},
	}

	repoRoot := filepath.Join("..", "..")
	for slug, want := range expected {
		t.Run(slug, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(repoRoot, slug, "fdbase-extension.json"))
			if err != nil {
				t.Fatalf("read manifest: %v", err)
			}
			m, err := extsdk.ParseManifest(raw)
			if err != nil {
				t.Fatalf("extsdk.ParseManifest(%s): %v", slug, err)
			}
			if m.Slug != slug {
				t.Fatalf("slug=%q, want %q", m.Slug, slug)
			}
			if m.Version != Version {
				t.Fatalf("version=%q, want aligned Version=%q", m.Version, Version)
			}
			if m.License != "Apache-2.0" {
				t.Fatalf("license=%q, want Apache-2.0", m.License)
			}
			if strings.TrimSpace(m.Name["en"]) == "" || strings.TrimSpace(m.Name["zh-CN"]) == "" {
				t.Fatalf("manifest %s missing bilingual name", slug)
			}
			if strings.TrimSpace(m.Description["en"]) == "" || strings.TrimSpace(m.Description["zh-CN"]) == "" {
				t.Fatalf("manifest %s missing bilingual description", slug)
			}
			if m.Runtime.Tier != extsdk.TierSidecar || m.Runtime.Transport != extsdk.TransportReverseWS || m.Runtime.Healthcheck != "/healthz" {
				t.Fatalf("unexpected runtime spec: %+v", m.Runtime)
			}
			expectedEndpointSuffix := "/api/v1/ext/channels/" + slug + "/ws"
			if !strings.HasSuffix(m.Runtime.Endpoint, expectedEndpointSuffix) {
				t.Fatalf("endpoint=%q must end with %q", m.Runtime.Endpoint, expectedEndpointSuffix)
			}
			if len(m.Contributes.Channels) != 1 || m.Contributes.Channels[0].Driver != want.driver || m.Contributes.Channels[0].Unofficial {
				t.Fatalf("unexpected channel contribution: %+v", m.Contributes.Channels)
			}
			if m.Contributes.Channels[0].MaxCallbackTokenBytes != extsdk.MaxCallbackTokenBytes {
				t.Fatalf("maxCallbackTokenBytes=%d, want %d", m.Contributes.Channels[0].MaxCallbackTokenBytes, extsdk.MaxCallbackTokenBytes)
			}
			if len(m.Permissions.EgressDomains) < want.minEgressCnt {
				t.Fatalf("egressDomains=%v, want >= %d domains", m.Permissions.EgressDomains, want.minEgressCnt)
			}
			for _, dom := range m.Permissions.EgressDomains {
				if strings.Contains(dom, "*") || strings.Contains(dom, "localhost") || strings.Contains(dom, "://") {
					t.Fatalf("egressDomain %q must be a strict least-privilege bare hostname (no wildcards/schemes/localhost)", dom)
				}
			}

			props, ok := m.ConfigSchema["properties"].(map[string]any)
			if !ok {
				t.Fatalf("configSchema.properties missing")
			}
			for _, reqSecret := range want.minSecrets {
				def, ok := props[reqSecret].(map[string]any)
				if !ok {
					t.Fatalf("missing expected secret configSchema property %q", reqSecret)
				}
				if isSec, _ := def["x-secret"].(bool); !isSec {
					t.Fatalf("property %q must declare x-secret: true", reqSecret)
				}
				if wo, _ := def["writeOnly"].(bool); !wo {
					t.Fatalf("property %q must declare writeOnly: true", reqSecret)
				}
			}
			for name, rawDef := range props {
				lower := strings.ToLower(name)
				for _, hint := range secretHints {
					if strings.Contains(lower, hint) {
						def, _ := rawDef.(map[string]any)
						if isSec, _ := def["x-secret"].(bool); !isSec {
							t.Fatalf("secret-like property %q missing x-secret: true", name)
						}
					}
				}
			}
		})
	}
}

func TestBestPractices_ReplayWindow_OverflowProof(t *testing.T) {
	now := int64(1735000000)
	if !withinReplayWindow(now, now, 300) {
		t.Fatal("exact timestamp should be within window")
	}
	if !withinReplayWindow(now, now-300, 300) || !withinReplayWindow(now, now+300, 300) {
		t.Fatal("exact boundary ±300s should be within window")
	}
	if withinReplayWindow(now, now-301, 300) || withinReplayWindow(now, now+301, 300) {
		t.Fatal("outside boundary ±301s must be rejected")
	}
	// Extreme int64 values must NEVER wrap/overflow into acceptance!
	if withinReplayWindow(now, math.MinInt64, 300) {
		t.Fatal("math.MinInt64 must be rejected without signed overflow")
	}
	if withinReplayWindow(now, math.MaxInt64, 300) {
		t.Fatal("math.MaxInt64 must be rejected without signed overflow")
	}
	if withinReplayWindow(now, now, -1) {
		t.Fatal("negative window must fail closed")
	}

	// Verify extreme timestamps fail across Mode B, Slack, DingTalk, WeChat ClawBot, and Discord.
	minTS := strconv.FormatInt(math.MinInt64, 10)
	body := []byte(`{"type":"event_callback","event":{"type":"message","user":"U1","channel":"C1","text":"hi"}}`)
	if err := VerifyModeBWebhook("sec", minTS, SignModeBWebhook("sec", minTS, body), body, time.Now().UTC(), DefaultReplayWindow); err == nil {
		t.Fatal("VerifyModeBWebhook must reject math.MinInt64 timestamp")
	}

	sl := &slackAdapter{}
	_ = sl.Init(map[string]any{"signing_secret": "sl-sec"})
	mSl := hmac.New(sha256.New, []byte("sl-sec"))
	mSl.Write([]byte("v0:" + minTS + ":"))
	mSl.Write(body)
	if _, err := sl.ParseWebhook(map[string]string{
		"X-Slack-Request-Timestamp": minTS,
		"X-Slack-Signature":         "v0=" + hex.EncodeToString(mSl.Sum(nil)),
	}, body); !errors.Is(err, errUnauthorizedWebhook) {
		t.Fatalf("slack must reject math.MinInt64 timestamp, got %v", err)
	}

	dt := &dingtalkAdapter{}
	_ = dt.Init(map[string]any{"robot_sign_secret": "dt-sec"})
	mDt := hmac.New(sha256.New, []byte("dt-sec"))
	mDt.Write([]byte(minTS + "\ndt-sec"))
	if _, err := dt.ParseWebhook(map[string]string{
		"timestamp": minTS,
		"sign":      base64.StdEncoding.EncodeToString(mDt.Sum(nil)),
	}, []byte(`{"msgtype":"text","text":{"content":"hi"}}`)); !errors.Is(err, errUnauthorizedWebhook) {
		t.Fatalf("dingtalk must reject math.MinInt64 timestamp, got %v", err)
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	dc := &discordAdapter{}
	_ = dc.Init(map[string]any{"public_key": hex.EncodeToString(pub)})
	dcSig := ed25519.Sign(priv, append([]byte(minTS), body...))
	if _, err := dc.ParseWebhook(map[string]string{
		"X-Signature-Timestamp": minTS,
		"X-Signature-Ed25519":   hex.EncodeToString(dcSig),
	}, body); !errors.Is(err, errUnauthorizedWebhook) {
		t.Fatalf("discord must reject math.MinInt64 timestamp, got %v", err)
	}
}

func TestBestPractices_ZeroSecretLeakage_AndRedirectBlocking(t *testing.T) {
	ctx := context.Background()

	// 1. sanitizeURLForError strips query params, userinfo, and secret path segments.
	cases := []struct {
		raw      string
		mustHide []string
		wantSub  string
	}{
		{
			raw:      "https://api.telegram.org/bot998877:SUPER_SECRET_TG_TOKEN/sendMessage?chat_id=1",
			mustHide: []string{"998877:SUPER_SECRET_TG_TOKEN", "chat_id=1"},
			wantSub:  "https://api.telegram.org/botREDACTED/sendMessage",
		},
		{
			raw:      "https://oapi.dingtalk.com/robot/send?access_token=DING_SECRET_TOK&timestamp=123&sign=SIGN_VAL",
			mustHide: []string{"DING_SECRET_TOK", "SIGN_VAL"},
			wantSub:  "https://oapi.dingtalk.com/robot/send",
		},
		{
			raw:      "https://hooks.slack.com/services/T000/B000/SLACK_HOOK_SECRET",
			mustHide: []string{"SLACK_HOOK_SECRET", "T000"},
			wantSub:  "https://hooks.slack.com/services/REDACTED",
		},
		{
			raw:      "https://discord.com/api/webhooks/123456/DISCORD_HOOK_SECRET",
			mustHide: []string{"DISCORD_HOOK_SECRET", "123456"},
			wantSub:  "https://discord.com/api/webhooks/REDACTED",
		},
		{
			raw:      "https://user:pass@prod.logic.azure.com/workflows/abc/triggers/manual/paths/invoke?sig=TEAMS_SIG_SECRET",
			mustHide: []string{"TEAMS_SIG_SECRET", "pass"},
			wantSub:  "https://prod.logic.azure.com/workflows/abc/triggers/REDACTED",
		},
		{
			raw:      "https://tenant.webhook.office.com/webhookb2/guid-1111/IncomingWebhook/TEAMS_HOOK_SECRET_ABC/guid-2222",
			mustHide: []string{"guid-1111", "TEAMS_HOOK_SECRET_ABC", "guid-2222"},
			wantSub:  "https://tenant.webhook.office.com/webhookb2/REDACTED",
		},
	}
	for _, tc := range cases {
		got := sanitizeURLForError(tc.raw)
		if got != tc.wantSub {
			t.Fatalf("sanitizeURLForError(%q) = %q, want %q", tc.raw, got, tc.wantSub)
		}
		for _, secret := range tc.mustHide {
			if strings.Contains(got, secret) {
				t.Fatalf("sanitizeURLForError leaked %q in %q", secret, got)
			}
		}
	}

	// 2. Closed server forces transport error -> Telegram bot_token & DingTalk secrets MUST NOT leak!
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	deadURL := deadSrv.URL
	deadSrv.Close()

	tg := &telegramAdapter{}
	const tgSecret = "123456789:TOP_SECRET_TG_BOT_TOKEN"
	_ = tg.Init(map[string]any{"bot_token": tgSecret, "api_base_url": deadURL, "default_chat_id": "1"})
	_, err := tg.Send(ctx, nil, OutboundParams{Text: "hello"})
	if err == nil {
		t.Fatal("expected transport error from closed server")
	}
	if strings.Contains(err.Error(), tgSecret) {
		t.Fatalf("Telegram transport error leaked bot_token: %v", err)
	}

	dt := &dingtalkAdapter{}
	const dtAccessTok = "DING_ACCESS_SECRET_999"
	const dtSignSec = "SEC_DING_SIGN_SECRET_888"
	_ = dt.Init(map[string]any{
		"robot_webhook_url": deadURL + "/robot/send?access_token=" + dtAccessTok,
		"robot_sign_secret": dtSignSec,
	})
	_, err = dt.Send(ctx, nil, OutboundParams{Text: "hello"})
	if err == nil {
		t.Fatal("expected transport error from closed server")
	}
	if strings.Contains(err.Error(), dtAccessTok) || strings.Contains(err.Error(), dtSignSec) {
		t.Fatalf("DingTalk transport error leaked secret: %v", err)
	}

	// 2b. Teams /webhookb2/.../IncomingWebhook/... & custom secret webhook URL MUST NOT leak on transport error!
	tmHook := &teamsAdapter{}
	const tmHookSecret = "TEAMS_INCOMING_WEBHOOK_SECRET_777"
	_ = tmHook.Init(map[string]any{
		"webhook_url": deadURL + "/webhookb2/guid-aaa/IncomingWebhook/" + tmHookSecret + "/guid-bbb",
	})
	_, err = tmHook.Send(ctx, nil, OutboundParams{Text: "hello"})
	if err == nil {
		t.Fatal("expected transport error from closed Teams webhook server")
	}
	if strings.Contains(err.Error(), tmHookSecret) || strings.Contains(err.Error(), "guid-aaa") {
		t.Fatalf("Teams IncomingWebhook transport error leaked secret: %v", err)
	}

	// Custom non-standard webhook path passed as webhook_url MUST also be scrubbed via scrubSecrets(safeURL, secrets...)!
	tmCustom := &teamsAdapter{}
	customHookURL := deadURL + "/custom-relay/OPAQUE_WEBHOOK_TOKEN_555"
	_ = tmCustom.Init(map[string]any{"webhook_url": customHookURL})
	_, err = tmCustom.Send(ctx, nil, OutboundParams{Text: "hello"})
	if err == nil {
		t.Fatal("expected transport error from closed custom webhook server")
	}
	if strings.Contains(err.Error(), "OPAQUE_WEBHOOK_TOKEN_555") {
		t.Fatalf("custom Teams webhook URL leaked secret in transport error: %v", err)
	}

	// 3. Echoed secrets & huge upstream HTTP 500 body are scrubbed and truncated to <=512B snippet!
	const teamsSecret = "ENTRA_CLIENT_SECRET_XYZ987"
	echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("invalid_client: secret=" + teamsSecret + " " + strings.Repeat("Z", 2048)))
	}))
	defer echoSrv.Close()

	tm := &teamsAdapter{}
	_ = tm.Init(map[string]any{
		"app_id":                  "app-1",
		"app_password":            teamsSecret,
		"token_url":               echoSrv.URL + "/oauth2/v2.0/token",
		"service_url":             echoSrv.URL,
		"default_conversation_id": "conv-1",
	})
	_, err = tm.Send(ctx, echoSrv.Client(), OutboundParams{Text: "hi"})
	if err == nil {
		t.Fatal("expected HTTP 500 error from Teams OAuth2 endpoint")
	}
	if strings.Contains(err.Error(), teamsSecret) {
		t.Fatalf("Teams OAuth2 error leaked app_password: %v", err)
	}
	if len(err.Error()) > 700 || !strings.Contains(err.Error(), "...[truncated]") {
		t.Fatalf("expected truncated error body snippet, got len=%d err=%q", len(err.Error()), err.Error())
	}

	// 4. Outbound HTTP redirects MUST be blocked fail-closed to prevent SSRF / credential forwarding!
	redirectTargetHit := false
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectTargetHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusFound)
	}))
	defer redirSrv.Close()

	sl := &slackAdapter{}
	_ = sl.Init(map[string]any{"bot_token": "xoxb-secret-redirect-test", "api_base_url": redirSrv.URL, "default_channel": "C1"})
	_, err = sl.Send(ctx, nil, OutboundParams{Text: "hi"})
	if !errors.Is(err, errOutboundRedirectBlocked) {
		t.Fatalf("expected errOutboundRedirectBlocked on 302 redirect, got %v", err)
	}
	if redirectTargetHit {
		t.Fatal("redirect target was contacted despite redirect protection")
	}
	if strings.Contains(err.Error(), "xoxb-secret-redirect-test") {
		t.Fatalf("redirect error leaked bot token: %v", err)
	}
}

func TestBestPractices_WeChatClawBotAndWhatsApp_HTTP200ErrorDetection(t *testing.T) {
	ctx := context.Background()

	t.Run("wechat_clawbot_errcode_nonzero", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"errcode":40001,"errmsg":"invalid credential"}`))
		}))
		defer srv.Close()

		adp := &wechatClawBotAdapter{}
		_ = adp.Init(map[string]any{"clawbot_api_token": "tok-1", "api_endpoint": srv.URL})
		if _, err := adp.Send(ctx, srv.Client(), OutboundParams{Text: "hi"}); err == nil || !strings.Contains(err.Error(), "40001") {
			t.Fatalf("expected wechat-clawbot errcode 40001 error, got %v", err)
		}
	})

	t.Run("wechat_clawbot_msgid_extracted", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","msgid":"wx_msg_888"}`))
		}))
		defer srv.Close()

		adp := &wechatClawBotAdapter{}
		_ = adp.Init(map[string]any{"clawbot_api_token": "tok-1", "api_endpoint": srv.URL})
		res, err := adp.Send(ctx, srv.Client(), OutboundParams{Text: "hi"})
		if err != nil || res.ExternalMessageID != "wx_msg_888" {
			t.Fatalf("expected wx_msg_888, got (%+v, %v)", res, err)
		}
	})

	t.Run("whatsapp_cloud_graph_api_error_in_200", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"error":{"message":"Invalid OAuth access token","code":190}}`))
		}))
		defer srv.Close()

		adp := &whatsappCloudAdapter{}
		_ = adp.Init(map[string]any{"access_token": "wa-tok", "phone_number_id": "123", "api_base_url": srv.URL})
		if _, err := adp.Send(ctx, srv.Client(), OutboundParams{Target: "8613800138000", Text: "hi"}); err == nil || !strings.Contains(err.Error(), "190") {
			t.Fatalf("expected whatsapp-cloud Graph API error 190, got %v", err)
		}
	})
}

func TestBestPractices_WebhookServerHardeningHeadersAndTimeouts(t *testing.T) {
	rt, err := NewPluginRuntime(RuntimeConfig{
		ServerURL: "http://127.0.0.1:8080",
		Adapter:   "whatsapp-cloud",
		AdapterConfigs: map[string]map[string]any{
			"whatsapp-cloud": {"app_secret": "wa-sec", "verify_token": "wa-vtok"},
		},
	})
	if err != nil {
		t.Fatalf("NewPluginRuntime: %v", err)
	}
	if err := rt.startWebhookServer("127.0.0.1:0"); err != nil {
		t.Fatalf("startWebhookServer: %v", err)
	}
	defer rt.stopWebhookServer()

	rt.webhookMu.Lock()
	srv := rt.webhookSrv
	rt.webhookMu.Unlock()
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 || srv.IdleTimeout <= 0 || srv.MaxHeaderBytes <= 0 {
		t.Fatalf("webhook http.Server missing hardening timeouts/limits: %+v", srv)
	}

	resp, err := http.Get("http://" + rt.WebhookAddr() + "/webhook/whatsapp-cloud?hub.mode=subscribe&hub.verify_token=wa-vtok&hub.challenge=chal-1")
	if err != nil {
		t.Fatalf("GET challenge: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET challenge status=%d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options=%q, want nosniff", got)
	}
}
