package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func testWeComEncodingAESKey() string {
	key := []byte("0123456789abcdef0123456789abcdef") // 32 bytes -> 43 base64 chars without '='
	return strings.TrimRight(base64.StdEncoding.EncodeToString(key), "=")
}

func TestWeComTokenCacheSendAndUpdateCard(t *testing.T) {
	var tokenCalls atomic.Int32
	var sendCalls atomic.Int32
	var updateCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			n := tokenCalls.Add(1)
			tok := "wc-tok-1"
			if n > 1 {
				tok = "wc-tok-2"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errcode":      0,
				"errmsg":       "ok",
				"access_token": tok,
				"expires_in":   7200,
			})
		case "/cgi-bin/message/send":
			n := sendCalls.Add(1)
			if n == 1 && r.URL.Query().Get("access_token") == "wc-tok-1" {
				_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 42001, "errmsg": "access_token expired"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errcode":       0,
				"errmsg":        "ok",
				"msgid":         "wc_msg_99",
				"response_code": "rc_99",
			})
		case "/cgi-bin/message/update_template_card":
			updateCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 0, "errmsg": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	p, err := NewPlugin(Config{
		CorpID:          "ww_corp_001",
		AgentID:         "1000002",
		Secret:          "wecom_app_secret_xyz",
		APIBaseURL:      srv.URL,
		PWABaseURL:      "https://app.fdbase.com",
		AllowCustomBase: true,
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}

	res, err := p.Send(context.Background(), OutboundParams{
		Target: "zhangsan",
		Card: &extsdk.AbstractCardIR{
			CardID:       "apv_99",
			Title:        "Expense Claim",
			Summary:      "Travel reimbursement ¥2,400",
			FallbackText: "Approve apv_99",
			Sections:     []extsdk.CardSection{{Fields: map[string]string{"Amount": "¥2,400"}}},
			Actions: []extsdk.CardAction{
				{ID: "approve", Label: "Approve", Style: "primary", CallbackToken: "wc_cb_ok_99"},
				{ID: "reject", Label: "Reject", Style: "danger", CallbackToken: "wc_cb_no_99"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Send card: %v", err)
	}
	if !res.OK || res.ExternalMessageID != "wc_msg_99" {
		t.Fatalf("unexpected send result: %+v", res)
	}
	if tokenCalls.Load() != 2 || sendCalls.Load() != 2 {
		t.Fatalf("expected token refresh retry (tokenCalls=%d sendCalls=%d)", tokenCalls.Load(), sendCalls.Load())
	}

	// Update template card via RPC Dispatch.
	updPayload, _ := json.Marshal(OutboundParams{
		UpdateMessageID: "rc_99",
		Card: &extsdk.AbstractCardIR{
			CardID:       "apv_99",
			Title:        "Expense Approved",
			FallbackText: "Approved",
		},
	})
	rawOut, rpcErr := p.Dispatch(context.Background(), MethodChannelUpdate, updPayload)
	if rpcErr != nil {
		t.Fatalf("Dispatch update: %v", rpcErr)
	}
	var updRes OutboundResult
	if err := json.Unmarshal(rawOut, &updRes); err != nil || !updRes.Updated || updateCalls.Load() != 1 {
		t.Fatalf("unexpected update result: %s calls=%d", string(rawOut), updateCalls.Load())
	}
}

func TestWeComAESCryptoEchoAndEncryptedXMLCallback(t *testing.T) {
	aesKey := testWeComEncodingAESKey()
	corpID := "ww_corp_001"
	cbToken := "wecom_cb_token_123"

	p, err := NewPlugin(Config{
		CorpID:         corpID,
		Secret:         "wecom_secret",
		CallbackToken:  cbToken,
		EncodingAESKey: aesKey,
		Now:            func() time.Time { return time.Unix(1735100001, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}

	// 1. GET echostr URL verification handshake.
	echoPlain := "echo_verify_2026"
	echoCipher, err := EncryptWeComPayload(aesKey, corpID, []byte(echoPlain))
	if err != nil {
		t.Fatalf("EncryptWeComPayload: %v", err)
	}
	ts, nonce := "1735100001", "n-42"
	sig := ComputeWeComSignature(cbToken, ts, nonce, echoCipher)

	q := url.Values{}
	q.Set("msg_signature", sig)
	q.Set("timestamp", ts)
	q.Set("nonce", nonce)
	q.Set("echostr", echoCipher)
	getReq := httptest.NewRequest(http.MethodGet, "/webhook?"+q.Encode(), nil)
	getRR := httptest.NewRecorder()
	p.WebhookHandler().ServeHTTP(getRR, getReq)
	if getRR.Code != http.StatusOK || getRR.Body.String() != echoPlain {
		t.Fatalf("echostr verify failed: status=%d body=%q", getRR.Code, getRR.Body.String())
	}

	// 2. Wrong corp_id in ciphertext MUST be rejected.
	wrongCorpCipher, _ := EncryptWeComPayload(aesKey, "ww_attacker_corp", []byte(echoPlain))
	if _, _, err := DecryptWeComPayload(aesKey, corpID, wrongCorpCipher); err == nil {
		t.Fatal("expected corp_id mismatch error")
	}

	// 3. Encrypted XML template_card_event callback.
	cardXML := `<xml>
		<ToUserName><![CDATA[ww_corp_001]]></ToUserName>
		<FromUserName><![CDATA[lisi]]></FromUserName>
		<MsgType><![CDATA[event]]></MsgType>
		<Event><![CDATA[template_card_event]]></Event>
		<EventKey><![CDATA[wc_cb_ok_99]]></EventKey>
		<TaskId><![CDATA[apv_99]]></TaskId>
		<ResponseCode><![CDATA[rc_99]]></ResponseCode>
	</xml>`
	encXMLCipher, err := EncryptWeComPayload(aesKey, corpID, []byte(cardXML))
	if err != nil {
		t.Fatalf("encrypt xml: %v", err)
	}
	xmlEnvelope := []byte(fmt.Sprintf("<xml><ToUserName><![CDATA[%s]]></ToUserName><Encrypt><![CDATA[%s]]></Encrypt></xml>", corpID, encXMLCipher))
	postSig := ComputeWeComSignature(cbToken, ts, nonce, encXMLCipher)

	in, err := p.ParseCallback(postSig, ts, nonce, xmlEnvelope)
	if err != nil {
		t.Fatalf("ParseCallback xml template_card_event: %v", err)
	}
	if in.ExternalUserID != "lisi" || in.Text != "wc_cb_ok_99" {
		t.Fatalf("unexpected inbound: %+v", in)
	}

	// 4. Overlong >32B EventKey callback token MUST be rejected.
	badCardXML := strings.ReplaceAll(cardXML, "wc_cb_ok_99", strings.Repeat("a", 33))
	badCipher, _ := EncryptWeComPayload(aesKey, corpID, []byte(badCardXML))
	badEnv := []byte(fmt.Sprintf("<xml><Encrypt><![CDATA[%s]]></Encrypt></xml>", badCipher))
	badSig := ComputeWeComSignature(cbToken, ts, nonce, badCipher)
	if _, err := p.ParseCallback(badSig, ts, nonce, badEnv); err == nil {
		t.Fatal("expected error for >32B callback token")
	}

	// 5. Tampered signature -> 401 on HTTP handler.
	pq := url.Values{}
	pq.Set("msg_signature", "deadbeef")
	pq.Set("timestamp", ts)
	pq.Set("nonce", nonce)
	postReq := httptest.NewRequest(http.MethodPost, "/webhook?"+pq.Encode(), bytes.NewReader(xmlEnvelope))
	postRR := httptest.NewRecorder()
	p.WebhookHandler().ServeHTTP(postRR, postReq)
	if postRR.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad msg_signature, got %d", postRR.Code)
	}
}

func TestWeComSSRFAndSecretScrubbing(t *testing.T) {
	p, err := NewPlugin(Config{
		CorpID:     "ww_corp_001",
		Secret:     "wecom_ultra_secret_999",
		APIBaseURL: "http://127.0.0.1:9000",
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	if _, err := p.AccessToken(context.Background()); err == nil {
		t.Fatal("expected SSRF block for loopback api_base_url")
	}

	scrubbed := scrubSecrets("GET https://qyapi.weixin.qq.com/cgi-bin/gettoken?corpsecret=wecom_ultra_secret_999&access_token=abc123", "wecom_ultra_secret_999")
	if strings.Contains(scrubbed, "wecom_ultra_secret_999") || strings.Contains(scrubbed, "abc123") {
		t.Fatalf("secret leaked after scrub: %q", scrubbed)
	}
}

func TestWeComFailClosedPlaintextDowngradeReplayAndConcurrentRace(t *testing.T) {
	baseUnix := int64(1735100001)
	aesKey := testWeComEncodingAESKey()
	corpID := "ww_corp_001"
	cbToken := "wecom_cb_token_123"
	ts := strconv.FormatInt(baseUnix, 10)
	nonce := "n-99"

	plainCardXML := []byte(`<xml><FromUserName>attacker</FromUserName><MsgType>event</MsgType><Event>template_card_event</Event><EventKey>wc_cb_ok_99</EventKey></xml>`)
	plainCardJSON := []byte(`{"msgtype":"event","event":"template_card_event","event_key":"wc_cb_ok_99","from_user":"attacker"}`)

	// 1. Fail-Closed when CallbackToken is empty.
	pNoTok, err := NewPlugin(Config{CorpID: corpID, Secret: "sec", EncodingAESKey: aesKey, Now: func() time.Time { return time.Unix(baseUnix, 0).UTC() }})
	if err != nil {
		t.Fatalf("NewPlugin no token: %v", err)
	}
	if _, err := pNoTok.ParseCallback("", ts, nonce, plainCardXML); !errors.Is(err, ErrWeComSignatureInvalid) {
		t.Fatalf("expected ErrWeComSignatureInvalid when CallbackToken empty, got %v", err)
	}

	// 2. Fail-Closed when EncodingAESKey is empty.
	pNoAES, err := NewPlugin(Config{CorpID: corpID, Secret: "sec", CallbackToken: cbToken, Now: func() time.Time { return time.Unix(baseUnix, 0).UTC() }})
	if err != nil {
		t.Fatalf("NewPlugin no aes: %v", err)
	}
	if _, err := pNoAES.ParseCallback(ComputeWeComSignature(cbToken, ts, nonce, ""), ts, nonce, plainCardXML); !errors.Is(err, ErrWeComCryptoInvalid) {
		t.Fatalf("expected ErrWeComCryptoInvalid when EncodingAESKey empty, got %v", err)
	}

	// 3. Plaintext XML and JSON downgrade attacks MUST be rejected even with valid SHA1(token, ts, nonce).
	pFull, err := NewPlugin(Config{
		CorpID:         corpID,
		Secret:         "sec",
		CallbackToken:  cbToken,
		EncodingAESKey: aesKey,
		Now:            func() time.Time { return time.Unix(baseUnix, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("NewPlugin full: %v", err)
	}
	downgradeSig := ComputeWeComSignature(cbToken, ts, nonce, "")
	for _, body := range [][]byte{plainCardXML, plainCardJSON} {
		if _, err := pFull.ParseCallback(downgradeSig, ts, nonce, body); !errors.Is(err, ErrWeComCryptoInvalid) {
			t.Fatalf("expected plaintext downgrade rejection, got %v", err)
		}
		pq := url.Values{}
		pq.Set("msg_signature", downgradeSig)
		pq.Set("timestamp", ts)
		pq.Set("nonce", nonce)
		req := httptest.NewRequest(http.MethodPost, "/webhook?"+pq.Encode(), bytes.NewReader(body))
		rr := httptest.NewRecorder()
		pFull.WebhookHandler().ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for plaintext downgrade, got %d", rr.Code)
		}
	}

	// 4. Replay window rejection on both VerifyURLChallenge and ParseCallback (including math.MinInt64).
	encCipher, err := EncryptWeComPayload(aesKey, corpID, plainCardXML)
	if err != nil {
		t.Fatalf("EncryptWeComPayload: %v", err)
	}
	encEnv := []byte(fmt.Sprintf("<xml><Encrypt><![CDATA[%s]]></Encrypt></xml>", encCipher))
	for _, badTS := range []string{
		strconv.FormatInt(baseUnix-301, 10),
		strconv.FormatInt(baseUnix+301, 10),
		strconv.FormatInt(math.MinInt64, 10),
		strconv.FormatInt(math.MaxInt64, 10),
		"invalid",
	} {
		sig := ComputeWeComSignature(cbToken, badTS, nonce, encCipher)
		if _, err := pFull.VerifyURLChallenge(sig, badTS, nonce, encCipher); !errors.Is(err, ErrWeComSignatureInvalid) {
			t.Fatalf("VerifyURLChallenge expected replay rejection for ts=%q, got %v", badTS, err)
		}
		if _, err := pFull.ParseCallback(sig, badTS, nonce, encEnv); !errors.Is(err, ErrWeComSignatureInvalid) {
			t.Fatalf("ParseCallback expected replay rejection for ts=%q, got %v", badTS, err)
		}
	}

	// 5. Concurrency (-race): AccessToken + InvalidateToken + secrets() + SetClock + HandleHealth.
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errcode":      0,
			"errmsg":       "ok",
			"access_token": "wc-race-" + strconv.Itoa(int(n)),
			"expires_in":   7200,
		})
	}))
	defer srv.Close()

	pRace, err := NewPlugin(Config{
		CorpID:          corpID,
		Secret:          "sec_race",
		APIBaseURL:      srv.URL,
		AllowCustomBase: true,
		Now:             func() time.Time { return time.Unix(baseUnix, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("NewPlugin race: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 15; j++ {
				_, _ = pRace.AccessToken(context.Background())
				_ = pRace.secrets()
				pRace.SetClock(func() time.Time { return time.Unix(baseUnix+int64(id+j), 0).UTC() })
				_, _ = pRace.Dispatch(context.Background(), wireclient.MethodPluginHealth, nil)
				if j%3 == 0 {
					pRace.InvalidateToken()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestManifestV2_And_NoLegacyChannelHealth(t *testing.T) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		t.Fatalf("ParseManifestV2: %v", err)
	}
	if m.SchemaVersion != extsdk.SchemaVersionV2 || m.Runtime.Endpoint != "ws://127.0.0.1:8080/api/v1/ext/wire/ws" {
		t.Fatalf("unexpected manifest v2: schema=%q endpoint=%q", m.SchemaVersion, m.Runtime.Endpoint)
	}
	p, err := NewPlugin(Config{DryRun: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	if _, rpcErr := p.Dispatch(context.Background(), wireclient.MethodPluginHealth, nil); rpcErr != nil {
		t.Fatalf("plugin.health failed: %v", rpcErr)
	}
	if _, rpcErr := p.Dispatch(context.Background(), "channel.health", nil); rpcErr == nil || rpcErr.Code != wireclient.CodeMethodNotFound {
		t.Fatalf("expected legacy channel.health to fail with -32601, got %+v", rpcErr)
	}
}
