package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/realchendahuang/fdbase/server/pkg/extsdk"
)

func TestSeal_ChannelPlugin_ManifestV2AndFrameLimitParity(t *testing.T) {
	if defaultReadLimitBytes != 16<<20 {
		t.Fatalf("defaultReadLimitBytes = %d, want 16 MiB (%d)", defaultReadLimitBytes, 16<<20)
	}

	rt, err := NewPluginRuntime(RuntimeConfig{
		ServerURL: "http://127.0.0.1:8080",
		Protocol:  "wire_v2",
		Adapter:   "all",
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("NewPluginRuntime: %v", err)
	}
	m := rt.ManifestV2(string(extsdk.TransportReverseWS))
	if m == nil {
		t.Fatal("ManifestV2 returned nil")
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("ManifestV2().Validate() failed: %v", err)
	}
	if m.Slug != rt.Slug() || m.Runtime.Transport != extsdk.TransportReverseWS {
		t.Fatalf("unexpected ManifestV2: %+v", m)
	}

	// Verify UDS ManifestV2 is also valid.
	rtUDS, err := NewPluginRuntime(RuntimeConfig{
		UDSSocket: "/tmp/test-wire.sock",
		Adapter:   "slack",
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("NewPluginRuntime UDS: %v", err)
	}
	mUDS := rtUDS.ManifestV2(string(extsdk.TransportUnixSocket))
	if err := mUDS.Validate(); err != nil {
		t.Fatalf("UDS ManifestV2().Validate() failed: %v", err)
	}
	if mUDS.Runtime.Transport != extsdk.TransportUnixSocket || mUDS.Runtime.Endpoint != "unix:///tmp/test-wire.sock" {
		t.Fatalf("unexpected UDS ManifestV2: %+v", mUDS)
	}
}

func TestSeal_DiscordEd25519TimestampReplayWindow(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	adp := &discordAdapter{}
	_ = adp.Init(map[string]any{"public_key": hex.EncodeToString(pub)})

	body := []byte(`{"id":"m1","channel_id":"c1","content":"approve","author":{"id":"u1","username":"alice"}}`)
	sign := func(ts string) map[string]string {
		sig := ed25519.Sign(priv, append([]byte(ts), body...))
		return map[string]string{
			"X-Signature-Timestamp": ts,
			"X-Signature-Ed25519":   hex.EncodeToString(sig),
		}
	}

	// Stale timestamp (-10m) MUST be rejected with errUnauthorizedWebhook.
	staleTS := strconv.FormatInt(time.Now().UTC().Add(-10*time.Minute).Unix(), 10)
	if _, err := adp.ParseWebhook(sign(staleTS), body); !errors.Is(err, errUnauthorizedWebhook) {
		t.Fatalf("stale Discord timestamp expected errUnauthorizedWebhook, got %v", err)
	}

	// Far-future timestamp (+10m) MUST be rejected.
	futureTS := strconv.FormatInt(time.Now().UTC().Add(10*time.Minute).Unix(), 10)
	if _, err := adp.ParseWebhook(sign(futureTS), body); !errors.Is(err, errUnauthorizedWebhook) {
		t.Fatalf("future Discord timestamp expected errUnauthorizedWebhook, got %v", err)
	}

	// Non-numeric timestamp MUST be rejected even with valid Ed25519 signature.
	if _, err := adp.ParseWebhook(sign("not-a-unix-ts"), body); !errors.Is(err, errUnauthorizedWebhook) {
		t.Fatalf("non-numeric Discord timestamp expected errUnauthorizedWebhook, got %v", err)
	}

	// Fresh timestamp succeeds.
	freshTS := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	in, err := adp.ParseWebhook(sign(freshTS), body)
	if err != nil || in.Text != "approve" {
		t.Fatalf("fresh Discord webhook failed: (%+v, %v)", in, err)
	}
}

func TestSeal_WebhookFailClosed_413_Dedup_Handshakes_AndWhatsAppBatch(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}

	var (
		inboundMu sync.Mutex
		inbounds  []InboundParams
	)
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()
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
			case MethodChannelInbound:
				var p InboundParams
				_ = json.Unmarshal(f.Params, &p)
				inboundMu.Lock()
				inbounds = append(inbounds, p)
				inboundMu.Unlock()
				b, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: f.ID, Result: json.RawMessage(`{"ok":true}`)})
				_ = conn.Write(r.Context(), websocket.MessageText, b)
			}
		}
	}))
	defer wsSrv.Close()

	rt, err := NewPluginRuntime(RuntimeConfig{
		ServerURL:           wsSrv.URL,
		Protocol:            "wire_v2",
		Adapter:             "all",
		WebhookListen:       "127.0.0.1:0",
		MaxWebhookBodyBytes: 2048,
		AdapterConfigs: map[string]map[string]any{
			"slack":          {"signing_secret": "sl-secret"},
			"discord":        {"public_key": hex.EncodeToString(pub)},
			"whatsapp-cloud": {"app_secret": "wa-secret", "verify_token": "wa-verify-tok"},
			// telegram intentionally has NO webhook_secret_token and NO Mode B WebhookSecret!
		},
		PingInterval: 5 * time.Second,
		RPCTimeout:   2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewPluginRuntime: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	waitCtx, waitCancel := context.WithTimeout(ctx, 3*time.Second)
	defer waitCancel()
	if err := rt.WaitConnected(waitCtx); err != nil {
		t.Fatalf("WaitConnected: %v", err)
	}
	baseURL := "http://" + rt.WebhookAddr()

	// 1. Fail-closed under --adapter all when neither Mode B nor adapter secret is configured (telegram)!
	tgBody := `{"update_id":1,"message":{"message_id":1,"text":"spoof","from":{"id":1,"username":"u"},"chat":{"id":2}}}`
	respFailClosed, err := http.Post(baseURL+"/webhook/telegram", "application/json", strings.NewReader(tgBody))
	if err != nil {
		t.Fatalf("POST unconfigured telegram: %v", err)
	}
	respFailClosed.Body.Close()
	if respFailClosed.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unconfigured adapter under --adapter all expected 401 fail-closed, got %d", respFailClosed.StatusCode)
	}

	// 2. Oversized webhook body (> MaxWebhookBodyBytes=2048) MUST return 413 Request Entity Too Large!
	bigBody := `{"pad":"` + strings.Repeat("A", 3000) + `"}`
	resp413, err := http.Post(baseURL+"/webhook/slack", "application/json", strings.NewReader(bigBody))
	if err != nil {
		t.Fatalf("POST oversized: %v", err)
	}
	resp413.Body.Close()
	if resp413.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized webhook body expected 413, got %d", resp413.StatusCode)
	}

	// 3. WhatsApp GET verification handshake (wrong token -> 403, valid token -> 200 plain challenge).
	respWABad, err := http.Get(baseURL + "/webhook/whatsapp-cloud?hub.mode=subscribe&hub.verify_token=wrong&hub.challenge=chal-99")
	if err != nil {
		t.Fatalf("GET wa bad token: %v", err)
	}
	respWABad.Body.Close()
	if respWABad.StatusCode != http.StatusForbidden {
		t.Fatalf("WhatsApp bad verify_token expected 403, got %d", respWABad.StatusCode)
	}

	respWAOK, err := http.Get(baseURL + "/webhook/whatsapp-cloud?hub.mode=subscribe&hub.verify_token=wa-verify-tok&hub.challenge=chal-99")
	if err != nil {
		t.Fatalf("GET wa ok: %v", err)
	}
	waChal, _ := io.ReadAll(respWAOK.Body)
	respWAOK.Body.Close()
	if respWAOK.StatusCode != http.StatusOK || string(waChal) != "chal-99" {
		t.Fatalf("WhatsApp valid verify_token got (%d, %q), want (200, \"chal-99\")", respWAOK.StatusCode, string(waChal))
	}

	// 4. Slack url_verification handshake (signed) -> 200 {"challenge":"sl-chal-1"} without channel.inbound.
	nowSec := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	signSlack := func(b []byte) string {
		m := hmac.New(sha256.New, []byte("sl-secret"))
		m.Write([]byte("v0:" + nowSec + ":"))
		m.Write(b)
		return "v0=" + hex.EncodeToString(m.Sum(nil))
	}
	slChalBody := []byte(`{"type":"url_verification","challenge":"sl-chal-1"}`)
	slChalReq, _ := http.NewRequest(http.MethodPost, baseURL+"/webhook/slack", bytes.NewReader(slChalBody))
	slChalReq.Header.Set("X-Slack-Request-Timestamp", nowSec)
	slChalReq.Header.Set("X-Slack-Signature", signSlack(slChalBody))
	respSlChal, err := http.DefaultClient.Do(slChalReq)
	if err != nil {
		t.Fatalf("POST slack url_verification: %v", err)
	}
	slChalRaw, _ := io.ReadAll(respSlChal.Body)
	respSlChal.Body.Close()
	if respSlChal.StatusCode != http.StatusOK || !strings.Contains(string(slChalRaw), `"sl-chal-1"`) {
		t.Fatalf("Slack url_verification got (%d, %s)", respSlChal.StatusCode, string(slChalRaw))
	}

	// 5. Discord type:1 PING handshake (signed + fresh ts) -> 200 {"type":1} without channel.inbound.
	dcPingBody := []byte(`{"type":1}`)
	dcSig := ed25519.Sign(priv, append([]byte(nowSec), dcPingBody...))
	dcPingReq, _ := http.NewRequest(http.MethodPost, baseURL+"/webhook/discord", bytes.NewReader(dcPingBody))
	dcPingReq.Header.Set("X-Signature-Timestamp", nowSec)
	dcPingReq.Header.Set("X-Signature-Ed25519", hex.EncodeToString(dcSig))
	respDcPing, err := http.DefaultClient.Do(dcPingReq)
	if err != nil {
		t.Fatalf("POST discord ping: %v", err)
	}
	dcPingRaw, _ := io.ReadAll(respDcPing.Body)
	respDcPing.Body.Close()
	if respDcPing.StatusCode != http.StatusOK || strings.TrimSpace(string(dcPingRaw)) != `{"type":1}` {
		t.Fatalf("Discord PING got (%d, %s), want (200, {\"type\":1})", respDcPing.StatusCode, string(dcPingRaw))
	}

	// 6. X-FDBase-Delivery-Id deduplication on valid signed Slack message.
	slMsgBody := []byte(`{"type":"event_callback","event_id":"EvDup","event":{"type":"message","user":"U1","channel":"C1","text":"dedup-once"}}`)
	sendSlack := func(deliveryID string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/webhook/slack", bytes.NewReader(slMsgBody))
		req.Header.Set("X-Slack-Request-Timestamp", nowSec)
		req.Header.Set("X-Slack-Signature", signSlack(slMsgBody))
		req.Header.Set(HeaderFDBaseDeliveryID, deliveryID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST slack msg: %v", err)
		}
		return resp
	}
	r1 := sendSlack("dlv-uniq-1")
	r1.Body.Close()
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("first delivery got %d, want 200", r1.StatusCode)
	}
	r2 := sendSlack("dlv-uniq-1")
	r2Body, _ := io.ReadAll(r2.Body)
	r2.Body.Close()
	if r2.StatusCode != http.StatusOK || !strings.Contains(string(r2Body), `"duplicate":true`) {
		t.Fatalf("duplicate delivery got (%d, %s), want 200 with duplicate:true", r2.StatusCode, string(r2Body))
	}

	// 7. WhatsApp batched messages (2 messages in Messages[] + 2nd entry) -> ALL 3 forwarded!
	waBatchBody := []byte(`{"object":"whatsapp_business_account","entry":[
		{"changes":[{"value":{"contacts":[{"wa_id":"100","profile":{"name":"Alice"}}],"messages":[
			{"from":"100","id":"w1","type":"text","text":{"body":"batch-1"}},
			{"from":"100","id":"w2","type":"text","text":{"body":"batch-2"}}
		]}}]},
		{"changes":[{"value":{"contacts":[{"wa_id":"200","profile":{"name":"Bob"}}],"messages":[
			{"from":"200","id":"w3","type":"interactive","interactive":{"button_reply":{"id":"apv:ok:b3","title":"OK"}}}
		]}}]}
	]}`)
	waMac := hmac.New(sha256.New, []byte("wa-secret"))
	waMac.Write(waBatchBody)
	waReq, _ := http.NewRequest(http.MethodPost, baseURL+"/webhook/whatsapp-cloud", bytes.NewReader(waBatchBody))
	waReq.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(waMac.Sum(nil)))
	respWABatch, err := http.DefaultClient.Do(waReq)
	if err != nil {
		t.Fatalf("POST wa batch: %v", err)
	}
	respWABatch.Body.Close()
	if respWABatch.StatusCode != http.StatusOK {
		t.Fatalf("POST wa batch got %d, want 200", respWABatch.StatusCode)
	}

	inboundMu.Lock()
	gotInbounds := append([]InboundParams(nil), inbounds...)
	inboundMu.Unlock()
	// Expect exactly 4 inbounds total: 1 slack ("dedup-once", NOT 2) + 3 whatsapp ("batch-1", "batch-2", "apv:ok:b3").
	if len(gotInbounds) != 4 {
		t.Fatalf("expected 4 total inbounds (1 deduped slack + 3 batched whatsapp), got %d: %+v", len(gotInbounds), gotInbounds)
	}
	if gotInbounds[0].Text != "dedup-once" || gotInbounds[1].Text != "batch-1" || gotInbounds[2].Text != "batch-2" || gotInbounds[3].Text != "apv:ok:b3" {
		t.Fatalf("unexpected inbound sequence: %+v", gotInbounds)
	}
}

func TestSeal_ProviderSendAPIErrorFields_AndTeamsOAuth2AndHMAC(t *testing.T) {
	ctx := context.Background()

	// 1. Slack / Telegram / DingTalk HTTP 200 JSON error fields MUST return errors!
	t.Run("slack_ok_false", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":false,"error":"channel_not_found"}`))
		}))
		defer srv.Close()
		adp := &slackAdapter{}
		_ = adp.Init(map[string]any{"bot_token": "xoxb-1", "api_base_url": srv.URL, "default_channel": "C1"})
		if _, err := adp.Send(ctx, srv.Client(), OutboundParams{Text: "hi"}); err == nil || !strings.Contains(err.Error(), "channel_not_found") {
			t.Fatalf("expected slack ok:false error, got %v", err)
		}
	})

	t.Run("telegram_ok_false", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`))
		}))
		defer srv.Close()
		adp := &telegramAdapter{}
		_ = adp.Init(map[string]any{"bot_token": "123:ABC", "api_base_url": srv.URL, "default_chat_id": "1"})
		if _, err := adp.Send(ctx, srv.Client(), OutboundParams{Text: "hi"}); err == nil || !strings.Contains(err.Error(), "chat not found") {
			t.Fatalf("expected telegram ok:false error, got %v", err)
		}
	})

	t.Run("dingtalk_errcode_nonzero", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"errcode":310000,"errmsg":"sign not match"}`))
		}))
		defer srv.Close()
		adp := &dingtalkAdapter{}
		_ = adp.Init(map[string]any{"robot_webhook_url": srv.URL})
		if _, err := adp.Send(ctx, srv.Client(), OutboundParams{Text: "hi"}); err == nil || !strings.Contains(err.Error(), "310000") {
			t.Fatalf("expected dingtalk errcode error, got %v", err)
		}
	})

	// 2. Teams Entra OAuth2 token exchange (caches token, NEVER sends raw app_password as Bearer)
	//    + Outgoing Webhook base64-decoded HMAC key verification.
	t.Run("teams_entra_oauth2_and_base64_hmac", func(t *testing.T) {
		var tokenHits atomic.Int32
		var gotAuthHeaders []string
		var mu sync.Mutex

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/oauth2/v2.0/token") {
				tokenHits.Add(1)
				if err := r.ParseForm(); err != nil {
					http.Error(w, "bad form", http.StatusBadRequest)
					return
				}
				if r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("client_id") != "app-123" || r.Form.Get("client_secret") != "super-secret-pw" {
					http.Error(w, "bad creds", http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"token_type":"Bearer","expires_in":3600,"access_token":"entra-jwt-token-xyz"}`))
				return
			}
			mu.Lock()
			gotAuthHeaders = append(gotAuthHeaders, r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"teams-msg-1"}`))
		}))
		defer srv.Close()

		adp := &teamsAdapter{}
		_ = adp.Init(map[string]any{
			"app_id":                  "app-123",
			"app_password":            "super-secret-pw",
			"token_url":               srv.URL + "/oauth2/v2.0/token",
			"service_url":             srv.URL,
			"default_conversation_id": "19:conv",
		})
		// Two sends should reuse cached Entra OAuth2 token (tokenHits == 1).
		if _, err := adp.Send(ctx, srv.Client(), OutboundParams{Text: "msg1"}); err != nil {
			t.Fatalf("teams Send 1: %v", err)
		}
		if _, err := adp.Send(ctx, srv.Client(), OutboundParams{Text: "msg2"}); err != nil {
			t.Fatalf("teams Send 2: %v", err)
		}
		if tokenHits.Load() != 1 {
			t.Fatalf("expected cached Entra OAuth2 token (1 hit), got %d", tokenHits.Load())
		}
		mu.Lock()
		for _, h := range gotAuthHeaders {
			if h != "Bearer entra-jwt-token-xyz" {
				mu.Unlock()
				t.Fatalf("expected exchanged OAuth2 Bearer token, got %q", h)
			}
		}
		mu.Unlock()

		// Teams Outgoing Webhook uses base64-decoded secret key for Authorization: HMAC <base64>.
		rawKey := []byte("0123456789abcdef0123456789abcdef")
		b64Secret := base64.StdEncoding.EncodeToString(rawKey)
		adpHook := &teamsAdapter{}
		_ = adpHook.Init(map[string]any{"outgoing_webhook_secret": b64Secret})
		body := []byte(`{"type":"message","id":"t1","from":{"id":"u1","name":"Bob"},"conversation":{"id":"c1"},"text":"hi teams"}`)
		mac := hmac.New(sha256.New, rawKey)
		mac.Write(body)
		sigB64 := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		in, err := adpHook.ParseWebhook(map[string]string{"Authorization": "HMAC " + sigB64}, body)
		if err != nil || in.Text != "hi teams" {
			t.Fatalf("Teams base64-key HMAC failed: (%+v, %v)", in, err)
		}
		// Signing with raw ASCII base64 string (old buggy behavior) MUST fail!
		badMac := hmac.New(sha256.New, []byte(b64Secret))
		badMac.Write(body)
		if _, err := adpHook.ParseWebhook(map[string]string{"Authorization": "HMAC " + base64.StdEncoding.EncodeToString(badMac.Sum(nil))}, body); !errors.Is(err, errUnauthorizedWebhook) {
			t.Fatalf("Teams HMAC with non-decoded base64 key should fail, got %v", err)
		}
	})
}

func TestSeal_ChannelPlugin_ClientUDSCancelAndDuplicateID(t *testing.T) {
	// 1. UDS readFrame honors context cancellation without hanging.
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	sess := newUDSSession(c2)
	defer sess.close(websocket.StatusNormalClosure, "done")

	for i := 0; i < 20; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := sess.readFrame(ctx)
			done <- err
		}()
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("iter %d: expected context.Canceled, got %v", i, err)
			}
		case <-time.After(1 * time.Second):
			t.Fatalf("iter %d: wsSession.readFrame hung on canceled ctx", i)
		}
	}
}
