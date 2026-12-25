package adapters

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
	"github.com/fdbase/plugins/ext-tencent-meeting/store"
)

func TestEnterpriseSignatureHexThenBase64(t *testing.T) {
	t.Parallel()

	const (
		secretID  = "test-secret-id-001"
		secretKey = "test-secret-key-super-confidential"
		nonce     = "123456789"
		ts        = "1710000000"
		uri       = "/v1/records?start_time=1700000000&end_time=1702592000"
		postBody  = `{"subject":"Weekly Sync"}`
	)

	// 1. Exact POST vector verification: HMAC-SHA256 -> lowercase 64-char hex -> 88-char base64.
	gotPost := SignEnterpriseRequest(http.MethodPost, uri, postBody, secretID, secretKey, nonce, ts)
	if len(gotPost) != 88 {
		t.Fatalf("expected 88-char base64(hex(hmac-sha256)) signature, got len=%d (%q)", len(gotPost), gotPost)
	}

	stringToSign := "POST\nX-TC-Key=" + secretID + "&X-TC-Nonce=" + nonce + "&X-TC-Timestamp=" + ts + "\n" + uri + "\n" + postBody
	mac := hmac.New(sha256.New, []byte(secretKey))
	mac.Write([]byte(stringToSign))
	rawSum := mac.Sum(nil)
	wantHex := hex.EncodeToString(rawSum)
	wantB64 := base64.StdEncoding.EncodeToString([]byte(wantHex))
	wrongRawB64 := base64.StdEncoding.EncodeToString(rawSum) // 44 chars: the classic bug!

	if gotPost != wantB64 {
		t.Fatalf("POST signature mismatch:\n got: %s\nwant: %s", gotPost, wantB64)
	}
	if gotPost == wrongRawB64 {
		t.Fatal("signature matched raw-binary base64 instead of hex-then-base64")
	}
	decodedHex, err := base64.StdEncoding.DecodeString(gotPost)
	if err != nil || len(decodedHex) != 64 || string(decodedHex) != strings.ToLower(string(decodedHex)) {
		t.Fatalf("decoded signature must be 64 lowercase hex chars, got %q (err=%v)", string(decodedHex), err)
	}

	// 2. GET must ALWAYS force reqBody="" even if caller passes a body string.
	sigGetEmpty := SignEnterpriseRequest(http.MethodGet, uri, "", secretID, secretKey, nonce, ts)
	sigGetWithBody := SignEnterpriseRequest(http.MethodGet, uri, `{"ignored":true}`, secretID, secretKey, nonce, ts)
	if sigGetEmpty != sigGetWithBody {
		t.Fatalf("GET signature must ignore request body: empty=%s vs withBody=%s", sigGetEmpty, sigGetWithBody)
	}
	if len(sigGetEmpty) != 88 {
		t.Fatalf("expected 88-char GET signature, got len=%d", len(sigGetEmpty))
	}

	// 3. multipart/form-data POST must also force reqBody="".
	sigMultipart := SignEnterpriseRequestWithContentType(http.MethodPost, "/v1/upload", "--boundary\r\ndata", "multipart/form-data; boundary=abc", secretID, secretKey, nonce, ts)
	sigEmptyPost := SignEnterpriseRequestWithContentType(http.MethodPost, "/v1/upload", "", "application/json", secretID, secretKey, nonce, ts)
	if sigMultipart != sigEmptyPost {
		t.Fatalf("multipart/form-data must sign with empty reqBody: got %s want %s", sigMultipart, sigEmptyPost)
	}

	// 4. End-to-end HTTP header verification including X-TC-Registered: 1.
	var capturedHeaders http.Header
	var capturedURI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedHeaders = r.Header.Clone()
		capturedURI = r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"record_file_id":"rf_01","view_address":"https://meeting.tencent.com/v2/cloud-record/share?id=rf_01"}`))
	}))
	defer srv.Close()

	client, err := NewEnterpriseClient(EnterpriseConfig{
		BaseURL:            srv.URL,
		AppID:              "200001234",
		SdkID:              "200009999",
		SecretID:           secretID,
		SecretKey:          secretKey,
		STSToken:           "sts-ephemeral-token",
		AllowInternalHosts: []string{"127.0.0.1"},
		NowFunc:            func() time.Time { return time.Unix(1710000000, 0).UTC() },
		NonceFunc:          func() string { return nonce },
	})
	if err != nil {
		t.Fatalf("NewEnterpriseClient: %v", err)
	}

	if _, err := client.RefreshRecordAddresses(context.Background(), "rf_01", OperatorOptions{}); err != nil {
		t.Fatalf("RefreshRecordAddresses: %v", err)
	}

	if got := capturedHeaders.Get("X-TC-Registered"); got != "1" {
		t.Fatalf("expected X-TC-Registered=1, got %q", got)
	}
	if got := capturedHeaders.Get("AppId"); got != "200001234" {
		t.Fatalf("expected AppId=200001234, got %q", got)
	}
	if got := capturedHeaders.Get("SdkId"); got != "200009999" {
		t.Fatalf("expected SdkId=200009999, got %q", got)
	}
	if got := capturedHeaders.Get("X-TC-Key"); got != secretID {
		t.Fatalf("expected X-TC-Key=%q, got %q", secretID, got)
	}
	if got := capturedHeaders.Get("X-TC-Timestamp"); got != ts {
		t.Fatalf("expected X-TC-Timestamp=%q, got %q", ts, got)
	}
	if got := capturedHeaders.Get("X-TC-Nonce"); got != nonce {
		t.Fatalf("expected X-TC-Nonce=%q, got %q", nonce, got)
	}
	if got := capturedHeaders.Get("STS-Token"); got != "sts-ephemeral-token" {
		t.Fatalf("expected STS-Token header, got %q", got)
	}
	expectedHTTPSig := SignEnterpriseRequest(http.MethodGet, capturedURI, "", secretID, secretKey, nonce, ts)
	if got := capturedHeaders.Get("X-TC-Signature"); got != expectedHTTPSig {
		t.Fatalf("HTTP X-TC-Signature mismatch:\n got: %s\nwant: %s", got, expectedHTTPSig)
	}
}

func TestEnterpriseWindowSlicingAndLegacyBase64(t *testing.T) {
	t.Parallel()

	// 1. Verify <= 30 day slicing over a 95-day span.
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(95 * 24 * time.Hour)
	windows := SliceRecordQueryWindows(start, end, 45*24*time.Hour) // attempt >30d -> must clamp to 30d
	if len(windows) != 4 {
		t.Fatalf("expected 4 windows for 95 days at <=30d cap, got %d", len(windows))
	}
	for i, w := range windows {
		dur := w.End.Sub(w.Start)
		if dur <= 0 || dur > MaxRecordQueryWindow {
			t.Fatalf("window %d violates <=30d cap: dur=%v", i, dur)
		}
		if i > 0 && !w.Start.Equal(windows[i-1].End) {
			t.Fatalf("window %d not contiguous with previous window", i)
		}
	}
	if !windows[0].Start.Equal(start) || !windows[len(windows)-1].End.Equal(end) {
		t.Fatalf("windows do not cover exact [start, end]")
	}

	// 2. Verify ListRecords invokes /v1/records per <=30d window and deduplicates record_file_id.
	var queriedWindows []time.Duration
	summaryB64 := base64.StdEncoding.EncodeToString([]byte("产品研发周会核心总结：完成插件上线准备。"))
	chapterTitleB64 := base64.StdEncoding.EncodeToString([]byte("第一章：架构评审"))
	chapterSummaryB64 := base64.StdEncoding.EncodeToString([]byte("确认五正零灰采集通道。"))
	topicB64 := base64.StdEncoding.EncodeToString([]byte("安全合规"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/records":
			sUnix, _ := strconv.ParseInt(r.URL.Query().Get("start_time"), 10, 64)
			eUnix, _ := strconv.ParseInt(r.URL.Query().Get("end_time"), 10, 64)
			dur := time.Unix(eUnix, 0).Sub(time.Unix(sUnix, 0))
			queriedWindows = append(queriedWindows, dur)
			if dur > MaxRecordQueryWindow {
				http.Error(w, "exceeds 31 day limit", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{
				"total_count": 1, "current_page": 1, "total_page": 1,
				"record_meetings": [{
					"meeting_id": "mtg_100",
					"meeting_code": "123456789",
					"meeting_record_id": "mrec_100",
					"subject": "Q1 产品评审会",
					"media_start_time": 1710000000000,
					"record_files": [{
						"record_file_id": "rf_100",
						"record_start_time": 1710000000000,
						"record_end_time": 1710003600000,
						"view_address": "https://meeting.tencent.com/cw/share_100",
						"sharing_id": "share_100"
					}]
				}]
			}`))
		case "/v1/smart/minutes/rf_100":
			// Simulate legacy tenant where /v1/smart/minutes returns 404 -> fallback to legacy Base64 endpoints.
			http.Error(w, `{"error_info":{"message":"not found"}}`, http.StatusNotFound)
		case "/v1/smart/fullsummary":
			_ = json.NewEncoder(w).Encode(map[string]any{"ai_summary": summaryB64})
		case "/v1/smart/chapters":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"chapter_list": []map[string]any{{
					"title":      chapterTitleB64,
					"summary":    chapterSummaryB64,
					"start_time": 0,
					"end_time":   600000,
				}},
			})
		case "/v1/smart/topics":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ai_smart_topics": []map[string]any{{"topic_name": topicB64, "topic_id": "t1"}},
			})
		case "/v1/records/transcripts/details":
			_, _ = w.Write([]byte(`{
				"minutes": {
					"paragraphs": [{
						"pid": "p1",
						"start_time": 1000,
						"end_time": 4200,
						"speaker": {"userid": "u1", "user_name": "张三"},
						"sentences": [{"start_time": 1000, "end_time": 4200, "text": "大家好，开始评审。"}]
					}]
				},
				"more": false
			}`))
		case "/v1/addresses/rf_100":
			_, _ = w.Write([]byte(`{
				"record_file_id": "rf_100",
				"view_address": "https://meeting.tencent.com/cw/share_100",
				"download_address": "https://signed.cos.ap-guangzhou.myqcloud.com/rf_100.mp4?sign=ephemeral6h",
				"audio_address": "https://signed.cos.ap-guangzhou.myqcloud.com/rf_100.m4a?sign=ephemeral6h"
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewEnterpriseClient(EnterpriseConfig{
		BaseURL:            srv.URL,
		AppID:              "app1",
		SdkID:              "sdk1",
		SecretID:           "sid1",
		SecretKey:          "skey1",
		AllowInternalHosts: []string{"127.0.0.1"},
	})
	if err != nil {
		t.Fatalf("NewEnterpriseClient: %v", err)
	}

	records, err := client.ListRecords(context.Background(), start, end, ListRecordsOptions{})
	if err != nil {
		t.Fatalf("ListRecords: %v", err)
	}
	if len(queriedWindows) != 4 {
		t.Fatalf("expected 4 sliced /v1/records API calls, got %d", len(queriedWindows))
	}
	if len(records) != 1 || records[0].RecordFileID != "rf_100" {
		t.Fatalf("expected deduplicated single record rf_100, got %+v", records)
	}

	// Verify legacy Base64 decoding and plaintext preservation.
	if got := DecodeTencentBase64Text("普通中文明文"); got != "普通中文明文" {
		t.Fatalf("plaintext should be preserved, got %q", got)
	}
	if got := DecodeTencentBase64Text(summaryB64); got != "产品研发周会核心总结：完成插件上线准备。" {
		t.Fatalf("legacy base64 decode failed, got %q", got)
	}

	payload, err := client.FetchMeetingCanonical(context.Background(), "eng", records[0], OperatorOptions{})
	if err != nil {
		t.Fatalf("FetchMeetingCanonical: %v", err)
	}
	if payload.SourceChannel != normalizer.ChannelEnterpriseAPI {
		t.Fatalf("expected source_channel=%s, got %s", normalizer.ChannelEnterpriseAPI, payload.SourceChannel)
	}
	if payload.QualityRank != normalizer.QualityOfficialAPI {
		t.Fatalf("expected quality_rank=%d, got %d", normalizer.QualityOfficialAPI, payload.QualityRank)
	}
	if payload.AISummary == nil || payload.AISummary.Overview != "产品研发周会核心总结：完成插件上线准备。" {
		t.Fatalf("unexpected decoded AISummary: %+v", payload.AISummary)
	}
	if len(payload.Chapters) != 1 || payload.Chapters[0].Title != "第一章：架构评审" {
		t.Fatalf("unexpected decoded chapters: %+v", payload.Chapters)
	}
	if len(payload.AISummary.Keywords) != 1 || payload.AISummary.Keywords[0] != "安全合规" {
		t.Fatalf("unexpected decoded topics: %+v", payload.AISummary.Keywords)
	}
	if len(payload.Segments) != 1 || payload.Segments[0].SpeakerName != "张三" {
		t.Fatalf("unexpected transcript segments: %+v", payload.Segments)
	}
	// Ensure signed ephemeral URLs are never persisted in payload.MediaRefs.
	for _, m := range payload.MediaRefs {
		if strings.Contains(m.URI, "sign=") || strings.Contains(m.StreamURL, "sign=") {
			t.Fatalf("signed media URL must never be persisted: %+v", m)
		}
	}

	// On-demand refresh returns fresh signed addresses.
	addr, err := client.RefreshRecordAddresses(context.Background(), "rf_100", OperatorOptions{})
	if err != nil {
		t.Fatalf("RefreshRecordAddresses: %v", err)
	}
	if addr.AudioAddress == "" || addr.ExpiresAt.Sub(addr.FetchedAt) != EnterpriseAddressTTL {
		t.Fatalf("unexpected refreshed addresses: %+v", addr)
	}
}

func TestEnterpriseCorpRateLimitAndSecretScrubbing(t *testing.T) {
	t.Parallel()

	const (
		secretID  = "AKID_SENSITIVE_123456"
		secretKey = "SECRET_KEY_TOP_SECRET_999"
		stsToken  = "STS_TOKEN_SUPER_PRIVATE"
	)

	var callCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callCount.Add(1)
		if r.URL.Path == "/v1/addresses/fail" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("auth error for key=" + secretKey + " id=" + secretID + " sts=" + stsToken))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"meeting_info_list":[{"meeting_id":"m` + strconv.Itoa(int(n)) + `","subject":"Corp Sync"}]}`))
	}))
	defer srv.Close()

	client, err := NewEnterpriseClient(EnterpriseConfig{
		BaseURL:              srv.URL,
		AppID:                "app1",
		SecretID:             secretID,
		SecretKey:            secretKey,
		STSToken:             stsToken,
		AllowInternalHosts:   []string{"127.0.0.1"},
		CorpMeetingsQPM:      3,
		CorpRateWindow:       time.Minute,
		NonBlockingRateLimit: true,
	})
	if err != nil {
		t.Fatalf("NewEnterpriseClient: %v", err)
	}

	for i := 0; i < 3; i++ {
		if _, err := client.ListCorpMeetings(context.Background(), time.Now().Add(-time.Hour), time.Now(), OperatorOptions{}); err != nil {
			t.Fatalf("call %d unexpectedly failed: %v", i, err)
		}
	}
	// 4th call within window must be blocked by rate limiter before hitting server.
	_, err = client.ListCorpMeetings(context.Background(), time.Now().Add(-time.Hour), time.Now(), OperatorOptions{})
	if !errors.Is(err, ErrEnterpriseRateLimited) {
		t.Fatalf("expected ErrEnterpriseRateLimited, got %v", err)
	}
	if callCount.Load() != 3 {
		t.Fatalf("rate-limited call must not hit upstream server, callCount=%d", callCount.Load())
	}

	// Verify secret scrubbing on API error.
	_, err = client.RefreshRecordAddresses(context.Background(), "fail", OperatorOptions{})
	if err == nil {
		t.Fatal("expected API error")
	}
	for _, secret := range []string{secretID, secretKey, stsToken} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("secret %q leaked into error: %s", secret, err.Error())
		}
	}
}

func TestWebhookChallengeAndExactPlaintextAck(t *testing.T) {
	t.Parallel()

	// 43-char Base64 key (32 raw bytes without trailing '=')
	rawKey := []byte("0123456789abcdef0123456789abcdef")
	encodingAESKey := strings.TrimRight(base64.StdEncoding.EncodeToString(rawKey), "=")
	if len(encodingAESKey) != 43 {
		t.Fatalf("expected 43-char encoding_aes_key, got %d", len(encodingAESKey))
	}
	const webhookToken = "wemeet_webhook_secret_token"

	memStore, err := store.NewMemoryStore("")
	if err != nil {
		t.Fatalf("NewMemoryStore: %v", err)
	}
	defer memStore.Close()

	var mu sync.Mutex
	var received []WebhookEnvelope

	handler := NewWebhookHandler(WebhookConfig{
		Token:          webhookToken,
		EncodingAESKey: encodingAESKey,
		AppID:          "200001234",
	}, memStore, func(_ context.Context, env WebhookEnvelope) error {
		mu.Lock()
		received = append(received, env)
		mu.Unlock()
		return nil
	})

	// 1. GET challenge: verify signature, Base64-decode check_str, return raw plaintext with NO quotes/JSON/newline.
	challengePlain := "wemeet-challenge-echo-987654"
	checkStr := base64.StdEncoding.EncodeToString([]byte(challengePlain))
	ts := "1710000100"
	nonce := "nonce123"
	sig := ComputeWebhookSignature(webhookToken, ts, nonce, checkStr)

	getReq := httptest.NewRequest(http.MethodGet, "/webhook/wemeet?check_str="+url.QueryEscape(checkStr), nil)
	getReq.Header.Set("timestamp", ts)
	getReq.Header.Set("nonce", nonce)
	getReq.Header.Set("signature", sig)
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)

	if getRec.Code != http.StatusOK {
		t.Fatalf("GET challenge expected 200, got %d (%s)", getRec.Code, getRec.Body.String())
	}
	if ct := getRec.Header().Get("Content-Type"); ct != "text/plain" {
		t.Fatalf("GET challenge expected Content-Type text/plain, got %q", ct)
	}
	if body := getRec.Body.String(); body != challengePlain {
		t.Fatalf("GET challenge body mismatch: got %q want %q (must have no quotes/JSON/newline)", body, challengePlain)
	}

	// 2. GET challenge with invalid signature -> 401.
	badGetReq := httptest.NewRequest(http.MethodGet, "/webhook/wemeet?check_str="+url.QueryEscape(checkStr), nil)
	badGetReq.Header.Set("timestamp", ts)
	badGetReq.Header.Set("nonce", nonce)
	badGetReq.Header.Set("signature", "deadbeef")
	badGetRec := httptest.NewRecorder()
	handler.ServeHTTP(badGetRec, badGetReq)
	if badGetRec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid GET signature expected 401, got %d", badGetRec.Code)
	}

	// Helper to send a signed & AES-256-CBC encrypted POST webhook.
	postEvent := func(eventJSON string, overrideSig string) *httptest.ResponseRecorder {
		encData, encErr := EncryptWebhookPayload(encodingAESKey, []byte(eventJSON), "200001234")
		if encErr != nil {
			t.Fatalf("EncryptWebhookPayload: %v", encErr)
		}
		reqBody, _ := json.Marshal(map[string]string{"data": encData})
		req := httptest.NewRequest(http.MethodPost, "/webhook/wemeet", strings.NewReader(string(reqBody)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("timestamp", ts)
		req.Header.Set("nonce", nonce)
		if overrideSig != "" {
			req.Header.Set("signature", overrideSig)
		} else {
			req.Header.Set("signature", ComputeWebhookSignature(webhookToken, ts, nonce, encData))
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 3. POST invalid signature -> 401.
	badPostRec := postEvent(`{"event":"meeting.end","trace_id":"tr_bad"}`, "invalid-sig-0000")
	if badPostRec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid POST signature expected 401, got %d", badPostRec.Code)
	}

	// 4. POST valid event (`recording.completed`) -> exact `successfully received callback` (no quotes, no newline).
	ev1 := `{"event":"recording.completed","trace_id":"tr_001","payload":[{"meeting_info":{"meeting_id":"m1","subject":"Design Sync"},"recording_files":[{"record_file_id":"rf_1"}]}]}`
	rec1 := postEvent(ev1, "")
	if rec1.Code != http.StatusOK {
		t.Fatalf("valid POST expected 200, got %d (%s)", rec1.Code, rec1.Body.String())
	}
	if ct := rec1.Header().Get("Content-Type"); ct != "text/plain" {
		t.Fatalf("POST ack expected Content-Type text/plain, got %q", ct)
	}
	rawAck, _ := io.ReadAll(rec1.Result().Body)
	if string(rawAck) != "successfully received callback" {
		t.Fatalf("POST ack MUST be exact 'successfully received callback' without quotes/newline, got %q", string(rawAck))
	}

	// 5. Replay same trace_id -> still 200 exact ack, but callback must NOT fire a second time.
	recReplay := postEvent(ev1, "")
	if recReplay.Code != http.StatusOK || recReplay.Body.String() != WebhookAckBody {
		t.Fatalf("replayed trace_id expected 200 exact ack, got %d %q", recReplay.Code, recReplay.Body.String())
	}

	// 6. Verify meeting.end vs meeting.ended, plus smart.transcripts and smart.minutes.
	if !IsSupportedWebhookEvent("meeting.end") {
		t.Fatal("meeting.end must be supported")
	}
	if IsSupportedWebhookEvent("meeting.ended") {
		t.Fatal("meeting.ended must NOT be supported (official event name is meeting.end)")
	}
	postEvent(`{"event":"meeting.ended","trace_id":"tr_wrong_name","payload":[]}`, "")
	postEvent(`{"event":"meeting.end","trace_id":"tr_002","payload":[{"meeting_info":{"meeting_id":"m2"}}]}`, "")
	postEvent(`{"event":"smart.transcripts","trace_id":"tr_003","payload":[{"recording_files":[{"record_file_id":"rf_1"}]}]}`, "")
	postEvent(`{"event":"smart.minutes","trace_id":"tr_004","payload":[{"recording_files":[{"record_file_id":"rf_1"}]}]}`, "")

	handler.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 4 {
		t.Fatalf("expected exactly 4 dispatched events (deduped replay + ignored meeting.ended), got %d: %+v", len(received), received)
	}
	seenEvents := map[string]bool{}
	for _, ev := range received {
		seenEvents[ev.Event] = true
	}
	for _, want := range []string{"recording.completed", "meeting.end", "smart.transcripts", "smart.minutes"} {
		if !seenEvents[want] {
			t.Fatalf("expected event %q to be dispatched, got %+v", want, seenEvents)
		}
	}
}
