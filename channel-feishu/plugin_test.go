package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

func encryptFeishuTestPayload(t *testing.T, encryptKey string, plaintext []byte) string {
	t.Helper()
	key := sha256.Sum256([]byte(encryptKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatalf("new aes cipher: %v", err)
	}
	pad := aes.BlockSize - (len(plaintext) % aes.BlockSize)
	padded := append(append([]byte(nil), plaintext...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	iv := []byte("0123456789abcdef")
	out := make([]byte, aes.BlockSize+len(padded))
	copy(out[:aes.BlockSize], iv)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out[aes.BlockSize:], padded)
	return base64.StdEncoding.EncodeToString(out)
}

func TestFeishuTokenCacheExpiryAndSendPatch(t *testing.T) {
	var tokenCalls atomic.Int32
	var sendCalls atomic.Int32
	var patchCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			n := tokenCalls.Add(1)
			tok := "t-token-1"
			if n > 1 {
				tok = "t-token-2"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":                0,
				"tenant_access_token": tok,
				"expire":              3600,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/open-apis/im/v1/messages":
			n := sendCalls.Add(1)
			if n == 1 && r.Header.Get("Authorization") == "Bearer t-token-1" {
				// Simulate expired token on first attempt -> triggers auto-refresh retry.
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 99991663, "msg": "token expired"})
				return
			}
			if got := r.URL.Query().Get("receive_id_type"); got != "chat_id" {
				t.Errorf("expected receive_id_type=chat_id, got %q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"message_id": "om_msg_100"},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/open-apis/im/v1/messages/om_msg_100":
			patchCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	p, err := NewPlugin(Config{
		AppID:           "cli_test_app",
		AppSecret:       "sec_super_secret_feishu",
		APIBaseURL:      srv.URL,
		PWABaseURL:      "https://app.fdbase.com",
		AllowCustomBase: true,
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}

	card := &extsdk.AbstractCardIR{
		CardID:       "apv_42",
		Title:        "Discount Approval",
		Summary:      "Approve 15% discount for ACME Corp",
		FallbackText: "Approve apv_42",
		Sections: []extsdk.CardSection{{
			Heading: "Details",
			Fields:  map[string]string{"Customer": "ACME", "Discount": "15%"},
		}},
		Actions: []extsdk.CardAction{
			{ID: "approve", Label: "Approve", Style: "primary", CallbackToken: "tok_ok_42"},
			{ID: "reject", Label: "Reject", Style: "danger", CallbackToken: "tok_no_42"},
		},
	}

	res, err := p.Send(context.Background(), OutboundParams{
		Target: "oc_group_123",
		Card:   card,
	})
	if err != nil {
		t.Fatalf("Send card: %v", err)
	}
	if !res.OK || res.ExternalMessageID != "om_msg_100" {
		t.Fatalf("unexpected send result: %+v", res)
	}
	if tokenCalls.Load() != 2 || sendCalls.Load() != 2 {
		t.Fatalf("expected token retry (tokenCalls=%d sendCalls=%d)", tokenCalls.Load(), sendCalls.Load())
	}

	// Second call reuses cached t-token-2.
	if _, err := p.Send(context.Background(), OutboundParams{Target: "oc_group_123", Text: "hello"}); err != nil {
		t.Fatalf("Send text: %v", err)
	}
	if tokenCalls.Load() != 2 {
		t.Fatalf("expected cached token reuse, got %d token calls", tokenCalls.Load())
	}

	// Update existing card via RPC Dispatch.
	updRaw, _ := json.Marshal(OutboundParams{
		UpdateMessageID: "om_msg_100",
		Card: &extsdk.AbstractCardIR{
			CardID:       "apv_42",
			Title:        "Discount Approved",
			FallbackText: "Approved",
		},
	})
	respRaw, rpcErr := p.Dispatch(context.Background(), MethodChannelUpdate, updRaw)
	if rpcErr != nil {
		t.Fatalf("Dispatch channel.update: %v", rpcErr)
	}
	var updRes OutboundResult
	if err := json.Unmarshal(respRaw, &updRes); err != nil || !updRes.Updated {
		t.Fatalf("unexpected update result: %s (%v)", string(respRaw), err)
	}
	if patchCalls.Load() != 1 {
		t.Fatalf("expected 1 patch call, got %d", patchCalls.Load())
	}
}

func TestFeishuCallbackSignatureDecryptAndApprovalTokenLimit(t *testing.T) {
	encKey := "feishu-encrypt-key-secret"
	verTok := "feishu-verify-token-secret"

	p, err := NewPlugin(Config{
		AppID:             "cli_test",
		AppSecret:         "sec_test",
		EncryptKey:        encKey,
		VerificationToken: verTok,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}

	// 1. Encrypted url_verification challenge with valid X-Lark-Signature.
	plainChallenge := []byte(`{"type":"url_verification","challenge":"ch_abc123","token":"feishu-verify-token-secret"}`)
	encPayload, _ := json.Marshal(map[string]string{"encrypt": encryptFeishuTestPayload(t, encKey, plainChallenge)})
	ts, nonce := "1735100000", "nonce-1"
	sig := ComputeFeishuSignature(ts, nonce, encKey, encPayload)

	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(encPayload))
	req.Header.Set("X-Lark-Request-Timestamp", ts)
	req.Header.Set("X-Lark-Request-Nonce", nonce)
	req.Header.Set("X-Lark-Signature", sig)
	rr := httptest.NewRecorder()
	p.WebhookHandler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"ch_abc123"`) {
		t.Fatalf("expected challenge response, got status=%d body=%s", rr.Code, rr.Body.String())
	}

	// 2. Tampered signature -> 401 Unauthorized.
	badReq := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(encPayload))
	badReq.Header.Set("X-Lark-Request-Timestamp", ts)
	badReq.Header.Set("X-Lark-Request-Nonce", nonce)
	badReq.Header.Set("X-Lark-Signature", "0000bad")
	badRR := httptest.NewRecorder()
	p.WebhookHandler().ServeHTTP(badRR, badReq)
	if badRR.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad signature, got %d", badRR.Code)
	}

	// 3. card.action.trigger with <= 32B token succeeds.
	cardEvent := []byte(`{
		"header":{"event_id":"ev_1","event_type":"card.action.trigger","token":"feishu-verify-token-secret"},
		"event":{
			"operator":{"open_id":"ou_alice"},
			"action":{"value":{"card_id":"apv_42","action_id":"approve","callback_token":"tok_ok_42"}},
			"context":{"open_message_id":"om_1","open_chat_id":"oc_chat_1"}
		}
	}`)
	hdrs := map[string]string{
		"X-Lark-Request-Timestamp": ts,
		"X-Lark-Request-Nonce":     nonce,
		"X-Lark-Signature":         ComputeFeishuSignature(ts, nonce, encKey, cardEvent),
	}
	in, _, err := p.ParseCallback(hdrs, cardEvent)
	if err != nil {
		t.Fatalf("ParseCallback card.action.trigger: %v", err)
	}
	if in.ExternalUserID != "ou_alice" || in.ExternalThreadID != "oc_chat_1" || in.Text != "approve" {
		t.Fatalf("unexpected inbound: %+v", in)
	}

	// 4. card.action.trigger with > 32B callback_token MUST be rejected.
	longTokEvent := bytes.ReplaceAll(cardEvent, []byte("tok_ok_42"), []byte(strings.Repeat("x", 33)))
	hdrs["X-Lark-Signature"] = ComputeFeishuSignature(ts, nonce, encKey, longTokEvent)
	if _, _, err := p.ParseCallback(hdrs, longTokEvent); err == nil {
		t.Fatal("expected error for >32B callback_token")
	}

	// 5. im.message.receive_v1 rich post extraction.
	postEvent := []byte(`{
		"header":{"event_id":"ev_2","event_type":"im.message.receive_v1","token":"feishu-verify-token-secret"},
		"event":{
			"sender":{"sender_id":{"open_id":"ou_bob"}},
			"message":{"message_id":"om_2","chat_id":"oc_group_9","chat_type":"group","message_type":"post","content":"{\"title\":\"Q4 Report\",\"content\":[[{\"tag\":\"text\",\"text\":\"Revenue up 20%\"}]]}"}
		}
	}`)
	hdrs["X-Lark-Signature"] = ComputeFeishuSignature(ts, nonce, encKey, postEvent)
	inPost, _, err := p.ParseCallback(hdrs, postEvent)
	if err != nil {
		t.Fatalf("ParseCallback post: %v", err)
	}
	if !strings.Contains(inPost.Text, "Q4 Report") || !strings.Contains(inPost.Text, "Revenue up 20%") {
		t.Fatalf("unexpected post text: %q", inPost.Text)
	}
}

func TestFeishuSSRFAndSecretScrubbing(t *testing.T) {
	p, err := NewPlugin(Config{
		AppID:      "cli_test",
		AppSecret:  "sec_very_sensitive_value",
		APIBaseURL: "http://169.254.169.254/latest/meta-data",
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	if _, err := p.TenantAccessToken(context.Background()); err == nil {
		t.Fatal("expected SSRF block for metadata IP")
	}

	pEvil, _ := NewPlugin(Config{
		AppID:      "cli_test",
		AppSecret:  "sec_very_sensitive_value",
		APIBaseURL: "https://evil.example.com/open-apis",
	})
	if _, err := pEvil.TenantAccessToken(context.Background()); err == nil || !strings.Contains(err.Error(), "egressDomains") {
		t.Fatalf("expected egressDomains rejection, got %v", err)
	}

	scrubbed := scrubSecrets("Bearer tok123 failed with app_secret=sec_very_sensitive_value and https://user:pass@open.feishu.cn?token=abc", "sec_very_sensitive_value")
	if strings.Contains(scrubbed, "sec_very_sensitive_value") || strings.Contains(scrubbed, "tok123") || strings.Contains(scrubbed, "pass@") {
		t.Fatalf("secret leaked after scrub: %q", scrubbed)
	}
}
