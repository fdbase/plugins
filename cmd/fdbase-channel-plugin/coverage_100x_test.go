package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/realchendahuang/fdbase/server/pkg/extsdk"
)

func TestChannelPlugin100x_WSSessionAndDedupCoverage(t *testing.T) {
	// 1. UDS wsSession readFrame/writeFrame edge paths (>128KB, deadline, nil ctx, canceled ctx, invalid size, truncated, close).
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	s1 := newUDSSession(c1)
	s2 := newUDSSession(c2)

	// Small frame with nil ctx and no deadline.
	doneSmall := make(chan error, 1)
	go func() {
		doneSmall <- s1.writeFrame(context.Background(), []byte(`{"ok":1}`))
	}()
	gotSmall, err := s2.readFrame(nil) //nolint:staticcheck
	if err != nil || string(gotSmall) != `{"ok":1}` {
		t.Fatalf("small UDS readFrame: got=%q err=%v", gotSmall, err)
	}
	if err := <-doneSmall; err != nil {
		t.Fatalf("small UDS writeFrame: %v", err)
	}

	// Large frame (> defaultUDSInlineThreshold) with deadline exercises bytes.Buffer slow path + SetReadDeadline/SetWriteDeadline.
	big := bytes.Repeat([]byte("B"), defaultUDSInlineThreshold+1024)
	doneBig := make(chan error, 1)
	go func() {
		wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer wcancel()
		doneBig <- s1.writeFrame(wctx, big)
	}()
	rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer rcancel()
	gotBig, err := s2.readFrame(rctx)
	if err != nil || !bytes.Equal(gotBig, big) {
		t.Fatalf("big UDS readFrame: len=%d err=%v", len(gotBig), err)
	}
	if err := <-doneBig; err != nil {
		t.Fatalf("big UDS writeFrame: %v", err)
	}

	// Pre-canceled ctx rejected immediately.
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if _, err := s2.readFrame(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from readFrame, got %v", err)
	}

	// Invalid frame length 0 rejected.
	go func() {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], 0)
		_, _ = c1.Write(hdr[:])
	}()
	if _, err := s2.readFrame(context.Background()); err == nil || !strings.Contains(err.Error(), "invalid uds frame size") {
		t.Fatalf("expected invalid uds frame size error, got %v", err)
	}

	// Truncated body rejected cleanly.
	c3, c4 := net.Pipe()
	s4 := newUDSSession(c4)
	go func() {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], 32)
		_, _ = c3.Write(append(hdr[:], []byte("short")...))
		_ = c3.Close()
	}()
	if _, err := s4.readFrame(context.Background()); err == nil {
		t.Fatal("expected truncated UDS body error")
	}

	// enqueue / tryEnqueue / call / close paths.
	inFlightCanceled := false
	s4.inFlight["k1"] = inFlightEntry{seq: 1, cancel: func() { inFlightCanceled = true }}
	pendCh := make(chan RPCFrame, 1)
	s4.pending["i:999"] = pendCh

	// Fill sendCh to test enqueue ctx cancel & tryEnqueue false.
	s4.sendCh = make(chan RPCFrame, 1)
	if !s4.tryEnqueue(RPCFrame{JSONRPC: JSONRPCVersion}) {
		t.Fatal("first tryEnqueue should succeed")
	}
	if s4.tryEnqueue(RPCFrame{JSONRPC: JSONRPCVersion}) {
		t.Fatal("second tryEnqueue on full channel should return false")
	}
	if err := s4.enqueue(cctx, RPCFrame{JSONRPC: JSONRPCVersion}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on full enqueue, got %v", err)
	}
	// call with unmarshalable params fails before queueing.
	if _, err := s4.call(context.Background(), "m", make(chan int)); err == nil {
		t.Fatal("expected marshal params error")
	}
	// Drain queue, test call ctx cancel.
	<-s4.sendCh
	callCtx, callCancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer callCancel()
	if _, err := s4.call(callCtx, "m", map[string]string{"a": "b"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on call, got %v", err)
	}

	// Close cancels in-flight, closes pending, and rejects subsequent enqueue/tryEnqueue/call.
	s4.close(websocket.StatusNormalClosure, "bye")
	if !inFlightCanceled {
		t.Fatal("expected in-flight cancel invoked on close")
	}
	if _, ok := <-pendCh; ok {
		t.Fatal("expected pending channel closed on close")
	}
	if err := s4.enqueue(context.Background(), RPCFrame{}); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("expected ErrNotConnected on closed enqueue, got %v", err)
	}
	if s4.tryEnqueue(RPCFrame{}) {
		t.Fatal("expected false on closed tryEnqueue")
	}
	if _, err := s4.call(context.Background(), "m", nil); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("expected ErrNotConnected on closed call, got %v", err)
	}
	// writeFrame on closed pipe returns error.
	if err := s4.writeFrame(context.Background(), []byte(`{}`)); err == nil {
		t.Fatal("expected writeFrame error on closed UDS pipe")
	}

	// 2. PluginRuntime dedup, resolveAdapter, dispatchOutbound, WaitConnected, ManifestV2.
	rt, err := NewPluginRuntime(RuntimeConfig{
		Adapter:   "telegram",
		UDSSocket: "/tmp/chan-test.sock",
	})
	if err != nil {
		t.Fatalf("NewPluginRuntime: %v", err)
	}
	m := rt.ManifestV2(string(extsdk.TransportUnixSocket))
	if m.Runtime.Transport != extsdk.TransportUnixSocket || m.Runtime.Endpoint != "unix:///tmp/chan-test.sock" {
		t.Fatalf("unexpected UDS ManifestV2: %+v", m.Runtime)
	}

	// WaitConnected: canceled when disconnected, nil when session present.
	if err := rt.WaitConnected(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from WaitConnected, got %v", err)
	}
	rt.sessMu.Lock()
	rt.session = s1
	rt.sessMu.Unlock()
	if err := rt.WaitConnected(context.Background()); err != nil {
		t.Fatalf("WaitConnected when connected: %v", err)
	}
	rt.sessMu.Lock()
	rt.session = nil
	rt.sessMu.Unlock()

	// resolveAdapter single-adapter empty hint & arbitrary UUID fallback.
	if adp, err := rt.resolveAdapter(""); err != nil || adp.AdapterKey() != "telegram" {
		t.Fatalf("resolveAdapter empty: adp=%v err=%v", adp, err)
	}
	if adp, err := rt.resolveAdapter("550e8400-e29b-41d4-a716-446655440000"); err != nil || adp.AdapterKey() != "telegram" {
		t.Fatalf("resolveAdapter UUID fallback: adp=%v err=%v", adp, err)
	}

	// dispatchOutbound validation errors (empty text & invalid card).
	if _, err := rt.dispatchOutbound(context.Background(), OutboundParams{}); !errors.Is(err, errInvalidOutbound) {
		t.Fatalf("expected errInvalidOutbound for empty text/card, got %v", err)
	}
	if _, err := rt.dispatchOutbound(context.Background(), OutboundParams{Card: &extsdk.AbstractCardIR{}}); !errors.Is(err, errInvalidOutbound) {
		t.Fatalf("expected errInvalidOutbound for invalid card, got %v", err)
	}

	// reserveDeliveryID & releaseDeliveryID: empty id, duplicate, expired eviction, cap eviction.
	now := time.Now().UTC()
	if !rt.reserveDeliveryID("", now) {
		t.Fatal("empty delivery id should be allowed")
	}
	rt.releaseDeliveryID("")
	if !rt.reserveDeliveryID("d-1", now) {
		t.Fatal("first reserve d-1 should succeed")
	}
	if rt.reserveDeliveryID("d-1", now.Add(time.Second)) {
		t.Fatal("duplicate reserve d-1 should fail")
	}
	rt.releaseDeliveryID("d-1")
	if !rt.reserveDeliveryID("d-1", now.Add(time.Second)) {
		t.Fatal("reserve after release should succeed")
	}
	// Expired eviction.
	if !rt.reserveDeliveryID("d-2", now.Add(defaultDedupTTL+time.Minute)) {
		t.Fatal("reserve after TTL expiry should evict old and succeed")
	}
	// Cap eviction.
	rt.dedupMu.Lock()
	rt.dedupSeen = make(map[string]time.Time, defaultDedupMaxEntries)
	rt.dedupOrder = make([]string, 0, defaultDedupMaxEntries)
	for i := 0; i < defaultDedupMaxEntries; i++ {
		k := "cap-" + string(rune('a'+(i%26))) + "-" + time.Duration(i).String()
		rt.dedupSeen[k] = now.Add(time.Hour)
		rt.dedupOrder = append(rt.dedupOrder, k)
	}
	rt.dedupMu.Unlock()
	if !rt.reserveDeliveryID("d-over-cap", now) {
		t.Fatal("expected cap eviction to allow new delivery id")
	}
}

func TestChannelPlugin100x_ProvidersEdgeCoverage(t *testing.T) {
	// webhookChallengeError.Error().
	if msg := (&webhookChallengeError{StatusCode: 200}).Error(); msg == "" {
		t.Fatal("expected non-empty webhookChallengeError.Error()")
	}

	// HasWebhookSecret on Slack, Discord, and Teams adapters.
	slAdp, err := newProviderAdapter("slack")
	if err != nil {
		t.Fatal(err)
	}
	if slAdp.HasWebhookSecret() {
		t.Fatal("slack should initially have no webhook secret")
	}
	_ = slAdp.Init(map[string]any{"signing_secret": "s1"})
	if !slAdp.HasWebhookSecret() {
		t.Fatal("slack should report HasWebhookSecret=true after Init")
	}

	dcAdp, err := newProviderAdapter("discord")
	if err != nil {
		t.Fatal(err)
	}
	if dcAdp.HasWebhookSecret() {
		t.Fatal("discord should initially have no webhook secret")
	}
	_ = dcAdp.Init(map[string]any{"public_key": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"})
	if !dcAdp.HasWebhookSecret() {
		t.Fatal("discord should report HasWebhookSecret=true after Init")
	}

	tmAdp, err := newProviderAdapter("teams")
	if err != nil {
		t.Fatal(err)
	}
	tm := tmAdp.(*teamsAdapter)
	if tm.HasWebhookSecret() {
		t.Fatal("teams should initially have no webhook secret")
	}
	_ = tm.Init(map[string]any{"outgoing_webhook_secret": "sec-1"})
	if !tm.HasWebhookSecret() {
		t.Fatal("teams should report HasWebhookSecret=true after Init")
	}

	// fetchBotFrameworkToken: bad URL, HTTP 500, missing access_token, valid token + cache hit.
	if _, err := tm.fetchBotFrameworkToken(context.Background(), nil, "app", "pw", "", "://bad-url"); err == nil {
		t.Fatal("expected bad URL error")
	}
	tokSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/err":
			http.Error(w, "denied", http.StatusUnauthorized)
		case "/empty":
			_, _ = w.Write([]byte(`{"expires_in":300}`))
		case "/ok":
			_, _ = w.Write([]byte(`{"access_token":"tok-abc","expires_in":3600}`))
		case "/ok-short":
			_, _ = w.Write([]byte(`{"access_token":"tok-short","expires_in":0}`))
		}
	}))
	defer tokSrv.Close()

	if _, err := tm.fetchBotFrameworkToken(context.Background(), tokSrv.Client(), "app", "pw", "", tokSrv.URL+"/err"); err == nil {
		t.Fatal("expected HTTP 401 error")
	}
	if _, err := tm.fetchBotFrameworkToken(context.Background(), tokSrv.Client(), "app", "pw", "", tokSrv.URL+"/empty"); err == nil {
		t.Fatal("expected missing access_token error")
	}
	tok, err := tm.fetchBotFrameworkToken(context.Background(), tokSrv.Client(), "app", "pw", "", tokSrv.URL+"/ok")
	if err != nil || tok != "tok-abc" {
		t.Fatalf("expected tok-abc, got %q err=%v", tok, err)
	}
	// Second call hits in-memory token cache (even if endpoint would fail).
	tok2, err := tm.fetchBotFrameworkToken(context.Background(), tokSrv.Client(), "app", "pw", "", tokSrv.URL+"/err")
	if err != nil || tok2 != "tok-abc" {
		t.Fatalf("expected cached tok-abc, got %q err=%v", tok2, err)
	}
	// Clear cache and test expires_in <= 0 default 5m TTL.
	tm.tokenMu.Lock()
	tm.cachedToken = ""
	tm.tokenMu.Unlock()
	tok3, err := tm.fetchBotFrameworkToken(context.Background(), tokSrv.Client(), "app", "pw", "", tokSrv.URL+"/ok-short")
	if err != nil || tok3 != "tok-short" {
		t.Fatalf("expected tok-short, got %q err=%v", tok3, err)
	}
}
