package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

type mockControlPlane struct {
	mu           sync.Mutex
	sessions     []CreateCaptureSessionRequest
	segments     []AppendSegmentRequest
	segmentSids  []string
	finalizes    []FinalizeCaptureSessionRequest
	finalizeSids []string
	nextSessNum  int
	nextSegNum   int
}

func (m *mockControlPlane) CreateCaptureSession(_ context.Context, req CreateCaptureSessionRequest) (*CaptureSessionResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextSessNum++
	m.sessions = append(m.sessions, req)
	return &CaptureSessionResponse{
		ID:            fmt.Sprintf("cs_%d", m.nextSessNum),
		Status:        "recording",
		SourceType:    req.SourceType,
		ChannelLayout: req.ChannelLayout,
		DeviceID:      req.DeviceID,
	}, nil
}

func (m *mockControlPlane) AppendSegment(_ context.Context, sessionID string, req AppendSegmentRequest) (*AudioSegmentResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextSegNum++
	m.segments = append(m.segments, req)
	m.segmentSids = append(m.segmentSids, sessionID)
	return &AudioSegmentResponse{
		ID:               fmt.Sprintf("seg_%d", m.nextSegNum),
		SessionID:        sessionID,
		SeqNo:            req.SeqNo,
		StartMS:          req.StartMS,
		EndMS:            req.EndMS,
		SHA256:           req.SHA256,
		AudioFingerprint: req.AudioFingerprint,
		DedupStatus:      "unique",
	}, nil
}

func (m *mockControlPlane) FinalizeCaptureSession(_ context.Context, sessionID string, req FinalizeCaptureSessionRequest) (*FinalizeCaptureSessionResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finalizes = append(m.finalizes, req)
	m.finalizeSids = append(m.finalizeSids, sessionID)
	return &FinalizeCaptureSessionResponse{
		CaptureSessionResponse: CaptureSessionResponse{
			ID:        sessionID,
			Status:    "finalized",
			MeetingID: "mtg_" + sessionID,
			IsPrimary: true,
		},
		DedupDecision: "primary",
	}, nil
}

func TestWebhookAuthHMACReplayAndBearer(t *testing.T) {
	fixedNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	hmacSecret := "super-secret-hmac-key-never-log"
	bearerToken := "super-secret-bearer-token-never-log"

	// 1. Fail-closed when RequireAuth=true and no secrets configured.
	unconfigured := NewIngestService(IngestServiceConfig{
		PluginSlug: defaultPluginSlug,
		Version:    "0.10.0",
		Auth:       AuthConfig{RequireAuth: true},
		Now:        func() time.Time { return fixedNow },
	})
	req0 := httptest.NewRequest(http.MethodPost, "/webhooks/generic/transcript", strings.NewReader(`{"segments":[{"text":"hi"}]}`))
	rec0 := httptest.NewRecorder()
	unconfigured.Handler().ServeHTTP(rec0, req0)
	if rec0.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 fail-closed when no creds configured, got %d", rec0.Code)
	}

	cp := &mockControlPlane{}
	svc := NewIngestService(IngestServiceConfig{
		PluginSlug:     defaultPluginSlug,
		Version:        "0.10.0",
		Auth:           AuthConfig{RequireAuth: true, HMACSecret: hmacSecret, BearerToken: bearerToken, ReplayWindowSeconds: 300},
		ControlPlane:   cp,
		Now:            func() time.Time { return fixedNow },
		SecretsToScrub: []string{hmacSecret, bearerToken},
	})

	body := []byte(`{"session_id":"omi-auth-1","segments":[{"text":"Hello Omi","speaker":"SPEAKER_00","start":0.0,"end":2.0,"is_user":true}]}`)
	tsOK := strconv.FormatInt(fixedNow.Unix(), 10)
	sigOK := ComputeWebhookHMAC(hmacSecret, tsOK, body)

	// 2. Valid X-FDBase-Signature + timestamp within +-300s -> 200.
	req := httptest.NewRequest(http.MethodPost, "/webhooks/omi/transcript", bytes.NewReader(body))
	req.Header.Set("X-FDBase-Timestamp", tsOK)
	req.Header.Set("X-FDBase-Signature", sigOK)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid X-FDBase-Signature, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Valid X-Omi-Signature (raw hex without sha256= prefix) -> 200.
	body2 := []byte(`{"session_id":"omi-auth-2","segments":[{"text":"Second msg","speaker":"SPEAKER_01","start":2.0,"end":4.0}]}`)
	sigOmi := strings.TrimPrefix(ComputeWebhookHMAC(hmacSecret, tsOK, body2), "sha256=")
	req2 := httptest.NewRequest(http.MethodPost, "/webhooks/omi/transcript", bytes.NewReader(body2))
	req2.Header.Set("X-FDBase-Timestamp", tsOK)
	req2.Header.Set("X-Omi-Signature", sigOmi)
	rec2 := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid X-Omi-Signature, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// 4. Replay protection: expired (-301s), future (+301s), missing timestamp, tampered timestamp.
	tsExpired := strconv.FormatInt(fixedNow.Unix()-301, 10)
	tsFuture := strconv.FormatInt(fixedNow.Unix()+301, 10)
	badAuthCases := []struct {
		name string
		hdrs map[string]string
	}{
		{"expired_301s", map[string]string{"X-FDBase-Timestamp": tsExpired, "X-FDBase-Signature": ComputeWebhookHMAC(hmacSecret, tsExpired, body)}},
		{"future_301s", map[string]string{"X-FDBase-Timestamp": tsFuture, "X-FDBase-Signature": ComputeWebhookHMAC(hmacSecret, tsFuture, body)}},
		{"missing_timestamp", map[string]string{"X-FDBase-Signature": sigOK}},
		{"tampered_timestamp", map[string]string{"X-FDBase-Timestamp": strconv.FormatInt(fixedNow.Unix()-1, 10), "X-FDBase-Signature": sigOK}},
		{"wrong_hmac", map[string]string{"X-FDBase-Timestamp": tsOK, "X-FDBase-Signature": ComputeWebhookHMAC("wrong-secret", tsOK, body)}},
		{"wrong_bearer", map[string]string{"Authorization": "Bearer wrong-token"}},
		{"no_auth", map[string]string{}},
	}
	for _, tc := range badAuthCases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/webhooks/omi/transcript", bytes.NewReader(body))
			for k, v := range tc.hdrs {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			svc.Handler().ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("%s: expected 401, got %d: %s", tc.name, w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), hmacSecret) || strings.Contains(w.Body.String(), bearerToken) {
				t.Fatalf("%s: secret leaked in HTTP response: %s", tc.name, w.Body.String())
			}
		})
	}

	// 5. Valid Bearer token -> 200.
	body3 := []byte(`{"session_id":"gen-bearer-1","segments":[{"text":"Bearer ok","start_ms":0,"end_ms":1500}]}`)
	req3 := httptest.NewRequest(http.MethodPost, "/webhooks/generic/transcript", bytes.NewReader(body3))
	req3.Header.Set("Authorization", "Bearer "+bearerToken)
	rec3 := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid Bearer token, got %d: %s", rec3.Code, rec3.Body.String())
	}
}

func TestWebhookOmiMemoryAndTranscriptFlowAndDedup(t *testing.T) {
	cp := &mockControlPlane{}
	svc := NewIngestService(IngestServiceConfig{
		PluginSlug:       defaultPluginSlug,
		Version:          "0.10.0",
		Auth:             AuthConfig{RequireAuth: false},
		DefaultSpaceSlug: "personal-default",
		ControlPlane:     cp,
	})

	// 1. POST /webhooks/omi/memory with structured + transcript_segments.
	memBody := []byte(`{
		"id": "mem-9001",
		"session_id": "omi-sess-9001",
		"device_id": "omi-ble-dev-01",
		"started_at": "2026-12-25T09:00:00Z",
		"finished_at": "2026-12-25T09:15:00Z",
		"structured": {
			"title": "Architecture Sync",
			"overview": "Confirmed ADR-0011 Step 2 webhook contract",
			"category": "work"
		},
		"transcript_segments": [
			{"text": "Let us lock env32 v1", "speaker": "SPEAKER_00", "start": 0.5, "end": 3.25, "is_user": true},
			{"text": "Agreed, pure software only", "speaker": "SPEAKER_01", "start": 3.5, "end": 6.0, "is_user": false}
		]
	}`)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/omi/memory", bytes.NewReader(memBody))
	req.Header.Set("X-FDBase-Delivery-ID", "dlv-omi-1")
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("omi/memory failed: %d %s", rec.Code, rec.Body.String())
	}
	var receipt IngestReceipt
	if err := json.Unmarshal(rec.Body.Bytes(), &receipt); err != nil {
		t.Fatalf("decode receipt: %v", err)
	}
	if receipt.SourceType != SourceTypeOmiBLE || receipt.SegmentsAccepted != 2 || !receipt.Finalized || receipt.Deduplicated {
		t.Fatalf("unexpected omi/memory receipt: %+v", receipt)
	}
	if len(receipt.PayloadSHA256) != 64 {
		t.Fatalf("expected 64-hex sha256, got %q", receipt.PayloadSHA256)
	}
	if len(cp.sessions) != 1 || cp.sessions[0].SourceType != SourceTypeOmiBLE || cp.sessions[0].SpaceSlug != "personal-default" {
		t.Fatalf("unexpected control plane session request: %+v", cp.sessions)
	}
	if len(cp.segments) != 2 || cp.segments[0].StartMS != 500 || cp.segments[0].EndMS != 3250 || len(cp.segments[0].SHA256) != 64 {
		t.Fatalf("unexpected control plane segments: %+v", cp.segments)
	}
	if len(cp.finalizes) != 1 || cp.finalizes[0].Title != "Architecture Sync" {
		t.Fatalf("unexpected finalize request: %+v", cp.finalizes)
	}

	// 2. Duplicate delivery_id -> deduplicated: true, control plane NOT called again!
	reqDup := httptest.NewRequest(http.MethodPost, "/webhooks/omi/memory", bytes.NewReader(memBody))
	reqDup.Header.Set("X-FDBase-Delivery-ID", "dlv-omi-1")
	recDup := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recDup, reqDup)
	if recDup.Code != http.StatusOK {
		t.Fatalf("dup request failed: %d", recDup.Code)
	}
	var dupReceipt IngestReceipt
	_ = json.Unmarshal(recDup.Body.Bytes(), &dupReceipt)
	if !dupReceipt.Deduplicated {
		t.Fatalf("expected deduplicated=true on repeat delivery_id, got %+v", dupReceipt)
	}
	if len(cp.sessions) != 1 {
		t.Fatalf("expected control plane not called again on dedup hit, got %d sessions", len(cp.sessions))
	}

	// 3. Incremental Omi realtime transcript reuse session + finalize on second chunk.
	live1 := []byte(`{"session_id":"omi-live-7","segments":[{"text":"Chunk one","start":0.0,"end":1.0,"is_user":true}]}`)
	w1 := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w1, httptest.NewRequest(http.MethodPost, "/webhooks/omi/transcript", bytes.NewReader(live1)))
	if w1.Code != http.StatusOK {
		t.Fatalf("live1 failed: %d %s", w1.Code, w1.Body.String())
	}
	live2 := []byte(`{"session_id":"omi-live-7","finalize":true,"segments":[{"text":"Chunk two","start":1.0,"end":2.5,"is_user":false}]}`)
	w2 := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/webhooks/omi/transcript", bytes.NewReader(live2)))
	if w2.Code != http.StatusOK {
		t.Fatalf("live2 failed: %d %s", w2.Code, w2.Body.String())
	}
	if len(cp.sessions) != 2 {
		t.Fatalf("expected live1+live2 to share 1 capture session (total 2), got %d", len(cp.sessions))
	}
	if cp.segments[2].SeqNo != 1 || cp.segments[3].SeqNo != 2 {
		t.Fatalf("expected monotonic seq_no 1,2 across live chunks, got %d,%d", cp.segments[2].SeqNo, cp.segments[3].SeqNo)
	}
	if len(cp.finalizes) != 2 {
		t.Fatalf("expected finalize called on live2, got %d finalizes", len(cp.finalizes))
	}
}

func TestWebhookGenericAudioMultipartAndMagicAndSizeLimits(t *testing.T) {
	cp := &mockControlPlane{}
	svc := NewIngestService(IngestServiceConfig{
		PluginSlug:    defaultPluginSlug,
		Version:       "0.10.0",
		Auth:          AuthConfig{RequireAuth: false},
		MaxJSONBytes:  256,
		MaxAudioBytes: 4096,
		ControlPlane:  cp,
	})

	// 1. Multipart WAV upload -> validates magic, computes SHA256 + env32:v1, delivers to control plane.
	samples := make([]int16, 640) // 40ms at 16kHz
	for i := 0; i < 320; i++ {
		samples[i] = 16384
	}
	for i := 320; i < 640; i++ {
		samples[i] = 8192
	}
	wavBytes := buildTestWAVPCM16(16000, 1, samples)

	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("session_id", "rec-wav-1")
	_ = mw.WriteField("device_id", "usb-bridge-01")
	_ = mw.WriteField("title", "Audio Sync")
	part, err := mw.CreateFormFile("audio", "clip.wav")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	_, _ = part.Write(wavBytes)
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/webhooks/generic/audio", &mpBuf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("multipart WAV failed: %d %s", rec.Code, rec.Body.String())
	}
	var receipt IngestReceipt
	_ = json.Unmarshal(rec.Body.Bytes(), &receipt)
	wantFP := "env32:v1:" + strings.Repeat("255,", 16) + strings.Repeat("128,", 15) + "128"
	if receipt.AudioFormat != "wav" || receipt.AudioFingerprint != wantFP || receipt.SourceType != SourceTypeWebhook {
		t.Fatalf("unexpected audio receipt: %+v", receipt)
	}
	if len(cp.segments) != 1 || cp.segments[0].AudioFingerprint != wantFP || cp.segments[0].SHA256 != ComputeSHA256Hex(wavBytes) {
		t.Fatalf("unexpected control plane audio segment: %+v", cp.segments)
	}

	// 2. Spoofed non-audio bytes uploaded as audio/wav -> 415 Unsupported Media Type.
	badReq := httptest.NewRequest(http.MethodPost, "/webhooks/generic/audio", strings.NewReader("<html>not audio</html>"))
	badReq.Header.Set("Content-Type", "audio/wav")
	badRec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for spoofed HTML audio upload, got %d: %s", badRec.Code, badRec.Body.String())
	}

	// 3. Oversized JSON payload (> 256 bytes configured cap) -> 413 Request Entity Too Large.
	bigJSON := fmt.Sprintf(`{"segments":[{"text":"%s"}]}`, strings.Repeat("a", 512))
	bigJSONReq := httptest.NewRequest(http.MethodPost, "/webhooks/generic/transcript", strings.NewReader(bigJSON))
	bigJSONRec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(bigJSONRec, bigJSONReq)
	if bigJSONRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized JSON payload, got %d: %s", bigJSONRec.Code, bigJSONRec.Body.String())
	}

	// 4. Oversized audio payload (> 4096 bytes configured cap) -> 413 Request Entity Too Large.
	bigAudio := append([]byte("fLaC"), bytes.Repeat([]byte{0x01}, 5000)...)
	bigAudioReq := httptest.NewRequest(http.MethodPost, "/webhooks/generic/audio", bytes.NewReader(bigAudio))
	bigAudioRec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(bigAudioRec, bigAudioReq)
	if bigAudioRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized audio payload, got %d: %s", bigAudioRec.Code, bigAudioRec.Body.String())
	}
}

func TestSSRFProtectionAndControlPlaneEndToEnd(t *testing.T) {
	policy := SSRFPolicy{
		AllowedDomains:      []string{"hooks.example.com", "*.partner.example.org"},
		TrustedControlPlane: "https://fdbase.internal.corp:8443",
	}

	blockedURLs := []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://[::ffff:169.254.169.254]/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://127.0.0.1:8080/admin",
		"http://localhost:8080/admin",
		"http://10.0.0.5/internal",
		"http://192.168.1.1/router",
		"https://evil.attacker.com/exfil",
		"http://hooks.example.com/plaintext-rejected",
		"file:///etc/passwd",
		"gopher://127.0.0.1:6379/_INFO",
		"https://user:pass@hooks.example.com/creds",
	}
	for _, u := range blockedURLs {
		if err := policy.ValidateOutboundURL(u); err == nil {
			t.Fatalf("expected SSRF policy to block %q", u)
		}
	}
	// Cloud metadata URLs must be rejected even if supplied as control_plane_base_url.
	for _, metaURL := range []string{"http://169.254.169.254", "http://100.100.100.200", "http://metadata.google.internal"} {
		if _, err := NewHTTPControlPlaneClient(metaURL, "tok", nil, false, time.Second); err == nil {
			t.Fatalf("expected NewHTTPControlPlaneClient to reject metadata URL %q", metaURL)
		}
	}

	// Cross-host redirect must be blocked by NewSSRFSafeHTTPClient.
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer redirectSrv.Close()
	redirClient := NewSSRFSafeHTTPClient(SSRFPolicy{TrustedControlPlane: redirectSrv.URL, AllowTestLoopback: true}, 5*time.Second)
	if resp, err := redirClient.Get(redirectSrv.URL + "/probe"); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected cross-host metadata redirect to be blocked")
	}

	// DedupCache bounded FIFO eviction test.
	cache := NewDedupCache(2, time.Hour, time.Now)
	cache.Put([]byte("a"), "k1")
	cache.Put([]byte("b"), "k2")
	cache.Put([]byte("c"), "k3")
	if cache.Len() != 2 {
		t.Fatalf("expected dedup cache bounded to 2, got %d", cache.Len())
	}
	if _, hit := cache.Get("k1"); hit {
		t.Fatalf("expected oldest key k1 to be evicted via FIFO")
	}
	if _, hit := cache.Get("k3"); !hit {
		t.Fatalf("expected newest key k3 to remain cached")
	}

	allowedURLs := []string{
		"https://hooks.example.com/v1/ok",
		"https://sub.partner.example.org/v1/ok",
		"https://fdbase.internal.corp:8443/api/v1/meetings/capture-sessions",
	}
	for _, u := range allowedURLs {
		if err := policy.ValidateOutboundURL(u); err != nil {
			t.Fatalf("expected SSRF policy to allow %q, got %v", u, err)
		}
	}

	// Untrusted webhook payload carrying cloud metadata audio_url MUST be rejected (400).
	svc := NewIngestService(IngestServiceConfig{
		PluginSlug: defaultPluginSlug,
		Version:    "0.10.0",
		Auth:       AuthConfig{RequireAuth: false},
	})
	ssrfPayload := []byte(`{"audio_url":"http://169.254.169.254/latest/meta-data/","segments":[{"text":"probe"}]}`)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/generic/transcript", bytes.NewReader(ssrfPayload)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 SSRF block for metadata audio_url, got %d: %s", rec.Code, rec.Body.String())
	}
	if svc.Stats().SSRFBlockedTotal != 1 {
		t.Fatalf("expected ssrf_blocked_total=1, got %d", svc.Stats().SSRFBlockedTotal)
	}

	// End-to-end HTTP control plane test using a local test server as TrustedControlPlane.
	var gotAuth string
	var gotPaths []string
	var mu sync.Mutex
	cpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotPaths = append(gotPaths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/meetings/capture-sessions":
			writeJSON(w, http.StatusCreated, CaptureSessionResponse{ID: "cs_e2e_1", Status: "recording"})
		case "/api/v1/meetings/capture-sessions/cs_e2e_1/segments":
			writeJSON(w, http.StatusCreated, AudioSegmentResponse{ID: "seg_e2e_1", SessionID: "cs_e2e_1", DedupStatus: "unique"})
		case "/api/v1/meetings/capture-sessions/cs_e2e_1/finalize":
			writeJSON(w, http.StatusOK, FinalizeCaptureSessionResponse{
				CaptureSessionResponse: CaptureSessionResponse{ID: "cs_e2e_1", Status: "finalized", MeetingID: "mtg_e2e_1"},
				DedupDecision:          "primary",
			})
		default:
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		}
	}))
	defer cpServer.Close()

	cpClient, err := NewHTTPControlPlaneClient(cpServer.URL, "cp-secret-token", nil, true, 5*time.Second)
	if err != nil {
		t.Fatalf("NewHTTPControlPlaneClient failed: %v", err)
	}
	e2eSvc := NewIngestService(IngestServiceConfig{
		PluginSlug:   defaultPluginSlug,
		Version:      "0.10.0",
		Auth:         AuthConfig{RequireAuth: false},
		ControlPlane: cpClient,
	})
	genBody := []byte(`{"session_id":"e2e-1","title":"E2E Call","segments":[{"text":"Hello FDBase","speaker":"Alice","start_ms":0,"end_ms":2000}]}`)
	e2eRec := httptest.NewRecorder()
	e2eSvc.Handler().ServeHTTP(e2eRec, httptest.NewRequest(http.MethodPost, "/webhooks/generic/transcript", bytes.NewReader(genBody)))
	if e2eRec.Code != http.StatusOK {
		t.Fatalf("E2E webhook failed: %d %s", e2eRec.Code, e2eRec.Body.String())
	}
	if gotAuth != "Bearer cp-secret-token" {
		t.Fatalf("expected Bearer auth header on control plane request, got %q", gotAuth)
	}
	wantPaths := []string{
		"POST /api/v1/meetings/capture-sessions",
		"POST /api/v1/meetings/capture-sessions/cs_e2e_1/segments",
		"POST /api/v1/meetings/capture-sessions/cs_e2e_1/finalize",
	}
	if strings.Join(gotPaths, "|") != strings.Join(wantPaths, "|") {
		t.Fatalf("control plane call sequence mismatch:\n got:  %v\n want: %v", gotPaths, wantPaths)
	}
}

func TestWireV2ToolsHealthAndConcurrentRace(t *testing.T) {
	cp := &mockControlPlane{}
	plug, err := NewPlugin(Config{
		Slug:                defaultPluginSlug,
		Version:             "0.10.0",
		WebhookEnabled:      false,
		RequireAuth:         true,
		HMACSecret:          "wire-tool-hmac-secret",
		BearerToken:         "wire-tool-bearer-secret",
		ControlPlaneBaseURL: "",
		ControlPlane:        cp,
	})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}
	defer plug.Close()

	// 1. Health endpoints (/healthz & /health).
	for _, path := range []string{"/healthz", "/health"} {
		rec := httptest.NewRecorder()
		plug.WebhookHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d", path, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "wire-tool-") {
			t.Fatalf("%s leaked secret!", path)
		}
	}

	// 2. webhook_ingest.status tool -> never leaks secrets.
	statusRes, err := plug.executeTool(context.Background(), extsdk.ToolInvocation{ToolName: ToolStatus})
	if err != nil || statusRes.IsError {
		t.Fatalf("status tool failed: res=%+v err=%v", statusRes, err)
	}
	if strings.Contains(string(statusRes.Data), "wire-tool-") {
		t.Fatalf("status tool leaked secret: %s", string(statusRes.Data))
	}

	// 2b. Verify ext/wire v2 JSON-RPC Dispatch for tool.list returns all 4 tools.
	listRPC, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodToolList, json.RawMessage(`{}`))
	if rpcErr != nil {
		t.Fatalf("wire tool.list failed: %+v", rpcErr)
	}
	if !strings.Contains(string(listRPC), ToolStatus) ||
		!strings.Contains(string(listRPC), ToolListDeviceCards) ||
		!strings.Contains(string(listRPC), ToolVerifyDeviceCard) ||
		!strings.Contains(string(listRPC), ToolIngestTestPayload) {
		t.Fatalf("wire tool.list missing expected tools: %s", string(listRPC))
	}

	// 3. webhook_ingest.list_device_cards tool.
	listRes, err := plug.executeTool(context.Background(), extsdk.ToolInvocation{ToolName: ToolListDeviceCards})
	if err != nil || listRes.IsError {
		t.Fatalf("list_device_cards failed: res=%+v err=%v", listRes, err)
	}
	var listMap struct {
		Count int                 `json:"count"`
		Cards []DeviceCardSummary `json:"cards"`
	}
	if err := json.Unmarshal(listRes.Data, &listMap); err != nil || listMap.Count < 1 {
		t.Fatalf("expected at least 1 device card, got %+v err=%v", listMap, err)
	}

	// 4. webhook_ingest.verify_device_card with freshly signed inline card.
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	loaded, _ := plug.cards.Get("omi-ble-v1")
	signedCard, err := SignDeviceCardJSON(loaded.RawJSON, priv, "wire-test-key", time.Now().UTC())
	if err != nil {
		t.Fatalf("SignDeviceCardJSON: %v", err)
	}
	verifyInput, _ := json.Marshal(map[string]any{
		"card_json":  json.RawMessage(signedCard),
		"public_key": hex.EncodeToString(pub),
	})
	verRes, err := plug.executeTool(context.Background(), extsdk.ToolInvocation{
		ToolName:  ToolVerifyDeviceCard,
		Arguments: verifyInput,
	})
	if err != nil || verRes.IsError {
		t.Fatalf("verify_device_card failed: res=%+v err=%v", verRes, err)
	}
	var ver DeviceCardVerification
	if err := json.Unmarshal(verRes.Data, &ver); err != nil || !ver.Valid || ver.Status != "signed_verified" {
		t.Fatalf("expected signed_verified from tool, got %+v err=%v", ver, err)
	}

	// 5. webhook_ingest.ingest_test_payload (generic_audio_wav dry-run + live).
	wav := buildTestWAVPCM16(16000, 1, []int16{16384, 16384, 16384, 16384})
	testInput, _ := json.Marshal(map[string]any{
		"kind":    "generic_audio_wav",
		"dry_run": false,
		"payload": map[string]any{
			"audio_base64": base64.StdEncoding.EncodeToString(wav),
			"session_id":   "tool-wav-1",
			"title":        "Tool WAV",
		},
	})
	ingestRes, err := plug.executeTool(context.Background(), extsdk.ToolInvocation{
		ToolName:  ToolIngestTestPayload,
		Arguments: testInput,
	})
	if err != nil || ingestRes.IsError {
		t.Fatalf("ingest_test_payload failed: res=%+v err=%v", ingestRes, err)
	}
	var rec IngestReceipt
	if err := json.Unmarshal(ingestRes.Data, &rec); err != nil || rec.AudioFormat != "wav" || !strings.HasPrefix(rec.AudioFingerprint, Env32Prefix) || rec.CaptureSessionID == "" {
		t.Fatalf("unexpected ingest_test_payload receipt: %+v err=%v", rec, err)
	}

	// 6. Concurrent webhook race stress check (verifies dedup cache, stats, and session map under -race).
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload := fmt.Sprintf(`{"session_id":"race-%d","segments":[{"text":"msg %d","start":0,"end":1}]}`, idx%4, idx)
			ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
			sig := ComputeWebhookHMAC("wire-tool-hmac-secret", ts, []byte(payload))
			r := httptest.NewRequest(http.MethodPost, "/webhooks/omi/transcript", strings.NewReader(payload))
			r.Header.Set("X-FDBase-Timestamp", ts)
			r.Header.Set("X-FDBase-Signature", sig)
			w := httptest.NewRecorder()
			plug.WebhookHandler().ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Errorf("concurrent request %d failed with %d: %s", idx, w.Code, w.Body.String())
			}
		}(i)
	}
	wg.Wait()
}
