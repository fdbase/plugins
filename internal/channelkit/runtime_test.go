package channelkit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/wireenv"
)

type stubAdapter struct {
	key        string
	slug       string
	driver     string
	hasSecret  bool
	sendFn     func(ctx context.Context, client *http.Client, params OutboundParams) (*OutboundResult, error)
	parseFn    func(headers map[string]string, body []byte) (*InboundParams, error)
	batchFn    func(headers map[string]string, body []byte) ([]InboundParams, error)
	challenge  func(r *http.Request) (int, string, []byte, bool)
	initConfig map[string]any
}

func (s *stubAdapter) AdapterKey() string { return s.key }
func (s *stubAdapter) Slug() string       { return s.slug }
func (s *stubAdapter) Driver() string     { return s.driver }
func (s *stubAdapter) Capabilities() []string {
	return []string{"outbound", "inbound", "update", "cards"}
}
func (s *stubAdapter) Init(cfg map[string]any) error {
	s.initConfig = cfg
	return nil
}
func (s *stubAdapter) HasWebhookSecret() bool { return s.hasSecret }
func (s *stubAdapter) RenderCard(card *extsdk.AbstractCardIR) (*RenderCardResult, error) {
	return &RenderCardResult{
		Adapter:               s.key,
		Tier:                  TierNativeCard,
		Dialect:               "stub",
		CardID:                card.CardID,
		MaxCallbackTokenBytes: extsdk.MaxCallbackTokenBytes,
		NativePayload:         json.RawMessage(`{"ok":true}`),
		Text:                  card.Title,
	}, nil
}
func (s *stubAdapter) Send(ctx context.Context, client *http.Client, params OutboundParams) (*OutboundResult, error) {
	if s.sendFn != nil {
		return s.sendFn(ctx, client, params)
	}
	return &OutboundResult{
		OK:                true,
		ExternalMessageID: "stub-msg-1",
		DeliveryID:        params.DeliveryID,
		Adapter:           s.key,
		DryRun:            BoolFromConfig(s.initConfig, "dry_run"),
		Updated:           params.Update || ResolveUpdateMessageID(params) != "",
	}, nil
}
func (s *stubAdapter) ParseWebhook(headers map[string]string, body []byte) (*InboundParams, error) {
	if s.parseFn != nil {
		return s.parseFn(headers, body)
	}
	return &InboundParams{
		ChannelID:        s.key,
		ExternalThreadID: "thread-1",
		ExternalUserID:   "user-1",
		Text:             string(body),
	}, nil
}
func (s *stubAdapter) VerifyChallenge(r *http.Request) (int, string, []byte, bool) {
	if s.challenge != nil {
		return s.challenge(r)
	}
	return 0, "", nil, false
}

func TestBuildWSEndpoint_WireV2Only(t *testing.T) {
	ep, err := BuildWSEndpoint("http://127.0.0.1:8080", "channel-slack")
	if err != nil {
		t.Fatalf("BuildWSEndpoint: %v", err)
	}
	if ep != "ws://127.0.0.1:8080/api/v1/ext/wire/ws?slug=channel-slack" {
		t.Fatalf("unexpected endpoint: %q", ep)
	}

	ep2, err := BuildWSEndpoint("wss://api.example.com/api/v1/ext/wire/ws", "channel-slack")
	if err != nil {
		t.Fatalf("BuildWSEndpoint explicit: %v", err)
	}
	if ep2 != "wss://api.example.com/api/v1/ext/wire/ws?slug=channel-slack" {
		t.Fatalf("unexpected explicit endpoint: %q", ep2)
	}

	if _, err := BuildWSEndpoint("ws://127.0.0.1:8080/api/v1/ext/channels/channel-slack/ws", "channel-slack"); err == nil {
		t.Fatal("expected legacy /api/v1/ext/channels/{slug}/ws endpoint to be rejected")
	}
}

func TestRuntime_WireV2_ReverseWS_NoLegacyMethods(t *testing.T) {
	var (
		regSeen       atomic.Int32
		healthSeen    atomic.Int32
		inboundCh     = make(chan InboundParams, 1)
		outResCh      = make(chan OutboundResult, 1)
		updResCh      = make(chan OutboundResult, 1)
		probeCh       = make(chan extsdk.HealthStatus, 1)
		legacyErrCh   = make(chan *RPCError, 1)
		cancelErrCh   = make(chan *RPCError, 1)
		slowStartedCh = make(chan struct{}, 1)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/ext/wire/ws" {
			http.Error(w, "wrong path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Header.Get(HeaderPluginToken) != "tok-v2" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		ctx := r.Context()
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var frame RPCFrame
			if err := json.Unmarshal(raw, &frame); err != nil {
				continue
			}
			switch frame.Method {
			case MethodPluginRegister:
				var p RegisterParams
				_ = json.Unmarshal(frame.Params, &p)
				if p.PluginSlug == "channel-stub" && p.Manifest != nil && p.Manifest.SchemaVersion == extsdk.SchemaVersionV2 {
					regSeen.Add(1)
				}
				ack, _ := json.Marshal(map[string]any{
					"accepted":         true,
					"plugin_slug":      p.PluginSlug,
					"protocol_version": WireProtocolVersion,
				})
				b, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: frame.ID, Result: ack})
				_ = conn.Write(ctx, websocket.MessageText, b)

				// 1. Canonical plugin.health probe.
				hReq, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: json.RawMessage(`9001`), Method: MethodPluginHealth})
				_ = conn.Write(ctx, websocket.MessageText, hReq)

				// 2. Legacy channel.health MUST return -32601 method not found.
				legReq, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: json.RawMessage(`9002`), Method: "channel.health"})
				_ = conn.Write(ctx, websocket.MessageText, legReq)

				// 3. Canonical channel.outbound.
				outParams, _ := json.Marshal(OutboundParams{DeliveryID: "d-1", ChannelID: "channel-stub", Target: "C1", Text: "hello"})
				oReq, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: json.RawMessage(`9003`), Method: MethodChannelOutbound, Params: outParams})
				_ = conn.Write(ctx, websocket.MessageText, oReq)

				// 4. Canonical channel.update.
				updParams, _ := json.Marshal(OutboundParams{DeliveryID: "d-2", ChannelID: "channel-stub", Target: "C1", Text: "updated", UpdateMessageID: "m-1"})
				uReq, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: json.RawMessage(`9004`), Method: MethodChannelUpdate, Params: updParams})
				_ = conn.Write(ctx, websocket.MessageText, uReq)

				// 5. Slow outbound + rpc.cancel.
				slowParams, _ := json.Marshal(OutboundParams{DeliveryID: "d-slow", ChannelID: "channel-stub", Target: "C1", Text: "slow"})
				sReq, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: json.RawMessage(`9005`), Method: MethodChannelOutbound, Params: slowParams})
				_ = conn.Write(ctx, websocket.MessageText, sReq)
				go func() {
					select {
					case <-slowStartedCh:
						cp, _ := json.Marshal(CancelParams{ID: json.RawMessage(`9005`), Reason: "client timeout"})
						cReq, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, Method: MethodRPCCancel, Params: cp})
						_ = conn.Write(ctx, websocket.MessageText, cReq)
					case <-ctx.Done():
					}
				}()

			case MethodPluginHealth:
				healthSeen.Add(1)
				ack, _ := json.Marshal(map[string]any{"ok": true})
				b, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: frame.ID, Result: ack})
				_ = conn.Write(ctx, websocket.MessageText, b)

			case MethodChannelInbound:
				var p InboundParams
				_ = json.Unmarshal(frame.Params, &p)
				inboundCh <- p
				ack, _ := json.Marshal(map[string]any{"ok": true})
				b, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: frame.ID, Result: ack})
				_ = conn.Write(ctx, websocket.MessageText, b)

			case "":
				switch strings.TrimSpace(string(frame.ID)) {
				case "9001":
					var st extsdk.HealthStatus
					_ = json.Unmarshal(frame.Result, &st)
					probeCh <- st
				case "9002":
					legacyErrCh <- frame.Error
				case "9003":
					var res OutboundResult
					_ = json.Unmarshal(frame.Result, &res)
					outResCh <- res
				case "9004":
					var res OutboundResult
					_ = json.Unmarshal(frame.Result, &res)
					updResCh <- res
				case "9005":
					cancelErrCh <- frame.Error
				}
			}
		}
	}))
	defer srv.Close()

	adp := &stubAdapter{
		key:    "stub",
		slug:   "channel-stub",
		driver: "stub",
		sendFn: func(ctx context.Context, _ *http.Client, params OutboundParams) (*OutboundResult, error) {
			if params.DeliveryID == "d-slow" {
				select {
				case slowStartedCh <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &OutboundResult{
				OK:                true,
				ExternalMessageID: "ext-1",
				DeliveryID:        params.DeliveryID,
				Adapter:           "stub",
				DryRun:            true,
				Updated:           params.Update,
			}, nil
		},
	}

	rt, err := NewRuntime(RuntimeConfig{
		Version:      "0.10.0",
		Adapter:      adp,
		Endpoint:     srv.URL,
		Token:        "tok-v2",
		DryRun:       true,
		PingInterval: 35 * time.Millisecond,
		RPCTimeout:   2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()

	waitCtx, waitCancel := context.WithTimeout(ctx, 3*time.Second)
	defer waitCancel()
	if err := rt.WaitConnected(waitCtx); err != nil {
		t.Fatalf("WaitConnected: %v", err)
	}

	if st := <-probeCh; !st.Healthy || st.State != "ready" {
		t.Fatalf("unexpected plugin.health: %+v", st)
	}
	if legErr := <-legacyErrCh; legErr == nil || legErr.Code != RPCCodeMethodNotFound {
		t.Fatalf("expected channel.health to fail with -32601, got %+v", legErr)
	}
	if out := <-outResCh; !out.OK || out.Adapter != "stub" {
		t.Fatalf("unexpected channel.outbound: %+v", out)
	}
	if upd := <-updResCh; !upd.OK || !upd.Updated {
		t.Fatalf("unexpected channel.update: %+v", upd)
	}
	if cErr := <-cancelErrCh; cErr == nil || cErr.Code != RPCCodeCanceled {
		t.Fatalf("expected rpc.cancel to return -32800, got %+v", cErr)
	}

	if _, err := rt.SendInbound(waitCtx, InboundParams{
		ChannelID:        "channel-stub",
		ExternalThreadID: "t1",
		ExternalUserID:   "u1",
		Text:             "hello inbound",
	}); err != nil {
		t.Fatalf("SendInbound: %v", err)
	}
	if in := <-inboundCh; in.Text != "hello inbound" {
		t.Fatalf("unexpected inbound: %+v", in)
	}

	deadline := time.Now().Add(2 * time.Second)
	for healthSeen.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if regSeen.Load() != 1 || healthSeen.Load() == 0 {
		t.Fatalf("expected regSeen=1 healthSeen>=1, got reg=%d health=%d", regSeen.Load(), healthSeen.Load())
	}

	cancel()
	<-done
}

func TestRuntime_WireV2_UDS(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "fdbck-")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "w.sock")

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()

	outResCh := make(chan OutboundResult, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		rd := bufio.NewReader(conn)
		wr := bufio.NewWriter(conn)
		writeUDS := func(f RPCFrame) {
			raw, _ := json.Marshal(f)
			var hdr [4]byte
			binary.BigEndian.PutUint32(hdr[:], uint32(len(raw)))
			_, _ = wr.Write(hdr[:])
			_, _ = wr.Write(raw)
			_ = wr.Flush()
		}
		for {
			var hdr [4]byte
			if _, err := io.ReadFull(rd, hdr[:]); err != nil {
				return
			}
			buf := make([]byte, binary.BigEndian.Uint32(hdr[:]))
			if _, err := io.ReadFull(rd, buf); err != nil {
				return
			}
			var f RPCFrame
			if json.Unmarshal(buf, &f) != nil {
				continue
			}
			switch f.Method {
			case MethodPluginRegister:
				writeUDS(RPCFrame{JSONRPC: JSONRPCVersion, ID: f.ID, Result: json.RawMessage(`{"accepted":true}`)})
				params, _ := json.Marshal(OutboundParams{DeliveryID: "uds-1", ChannelID: "channel-stub", Target: "ch-1", Text: "hello uds"})
				writeUDS(RPCFrame{JSONRPC: JSONRPCVersion, ID: json.RawMessage(`77`), Method: MethodChannelOutbound, Params: params})
			case MethodPluginHealth:
				writeUDS(RPCFrame{JSONRPC: JSONRPCVersion, ID: f.ID, Result: json.RawMessage(`{"ok":true}`)})
			case "":
				if strings.TrimSpace(string(f.ID)) == "77" {
					var res OutboundResult
					_ = json.Unmarshal(f.Result, &res)
					outResCh <- res
				}
			}
		}
	}()

	rt, err := NewRuntime(RuntimeConfig{
		Adapter:      &stubAdapter{key: "stub", slug: "channel-stub", driver: "stub"},
		UDSSocket:    sock,
		DryRun:       true,
		PingInterval: 100 * time.Millisecond,
		RPCTimeout:   2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewRuntime UDS: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()

	waitCtx, waitCancel := context.WithTimeout(ctx, 3*time.Second)
	defer waitCancel()
	if err := rt.WaitConnected(waitCtx); err != nil {
		t.Fatalf("WaitConnected UDS: %v", err)
	}

	select {
	case res := <-outResCh:
		if !res.OK || res.Adapter != "stub" || !res.DryRun {
			t.Fatalf("unexpected UDS outbound: %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for UDS outbound")
	}

	cancel()
	<-done
}

func TestWebhook_SecurityHardening(t *testing.T) {
	adp := &stubAdapter{
		key:    "stub",
		slug:   "channel-stub",
		driver: "stub",
		challenge: func(r *http.Request) (int, string, []byte, bool) {
			if r.URL.Query().Get("hub.mode") == "subscribe" {
				return http.StatusOK, "text/plain", []byte(r.URL.Query().Get("hub.challenge")), true
			}
			return 0, "", nil, false
		},
	}

	// 1. Fail closed when neither Mode B nor adapter webhook secret is configured.
	rtNoSecret, err := NewRuntime(RuntimeConfig{
		Adapter:             adp,
		Endpoint:            "http://127.0.0.1:8080",
		MaxWebhookBodyBytes: 64,
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	handler := rtNoSecret.WebhookHandler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader("hello")))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 fail-closed without secret, got %d", rec.Code)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}

	// 2. Max body bytes rejected with 413.
	recBig := httptest.NewRecorder()
	handler.ServeHTTP(recBig, httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(strings.Repeat("x", 128))))
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized body, got %d", recBig.Code)
	}

	// 3. GET challenge handled cleanly.
	recGet := httptest.NewRecorder()
	handler.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/webhook?hub.mode=subscribe&hub.challenge=abc123", nil))
	if recGet.Code != http.StatusOK || recGet.Body.String() != "abc123" {
		t.Fatalf("unexpected GET challenge response: %d %q", recGet.Code, recGet.Body.String())
	}

	// 4. Mode B HMAC verification & replay window overflow safety.
	now := time.Now().UTC()
	ts := strconv.FormatInt(now.Unix(), 10)
	body := []byte(`{"text":"hi"}`)
	sig := SignModeBWebhook("modeb-secret", ts, body)
	if err := VerifyModeBWebhook("modeb-secret", ts, sig, body, now, DefaultReplayWindow); err != nil {
		t.Fatalf("VerifyModeBWebhook valid: %v", err)
	}
	if err := VerifyModeBWebhook("modeb-secret", strconv.FormatInt(math.MinInt64, 10), sig, body, now, DefaultReplayWindow); err == nil {
		t.Fatal("expected MinInt64 timestamp to fail replay window")
	}
}

func TestSecurityHelpers_And_CLI(t *testing.T) {
	if got := SanitizeURLForError("https://api.telegram.org/bot123456:SECRET_TOKEN/sendMessage?chat_id=1"); strings.Contains(got, "SECRET_TOKEN") || strings.Contains(got, "chat_id") {
		t.Fatalf("url not sanitized: %q", got)
	}
	if got := ScrubSecrets("err with supersecret123", "supersecret123"); strings.Contains(got, "supersecret123") {
		t.Fatalf("secret not scrubbed: %q", got)
	}

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/", http.StatusFound)
	}))
	defer redirectSrv.Close()
	// Default client blocks loopback/private/IMDS SSRF before dialing.
	if _, _, ssrfErr := PostJSON(context.Background(), nil, redirectSrv.URL, "tok-secret-1234", []byte(`{}`)); ssrfErr == nil {
		t.Fatalf("expected default HTTP client to block loopback SSRF")
	}
	if _, _, imdsErr := PostJSON(context.Background(), nil, "http://169.254.169.254/latest/meta-data/", "tok-secret-1234", []byte(`{}`)); imdsErr == nil {
		t.Fatalf("expected default HTTP client to block cloud metadata SSRF")
	}
	// Provided loopback test client wrapped by EnsureSafeHTTPClient blocks redirects.
	_, _, err := PostJSON(context.Background(), redirectSrv.Client(), redirectSrv.URL, "tok-secret-1234", []byte(`{}`))
	if !errors.Is(err, ErrOutboundRedirectBlocked) {
		t.Fatalf("expected ErrOutboundRedirectBlocked, got %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := RunCLI(context.Background(), CLISpec{
		Slug:       "channel-stub",
		Version:    "0.10.0-test",
		NewAdapter: func() ProviderAdapter { return &stubAdapter{key: "stub", slug: "channel-stub", driver: "stub"} },
	}, []string{"--version"}, &stdout, &stderr)
	if code != 0 || strings.TrimSpace(stdout.String()) != "channel-stub 0.10.0-test" {
		t.Fatalf("RunCLI --version: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestResolveCLIWireTarget_RespectsReverseWSOverride(t *testing.T) {
	t.Run("FDBASE_WIRE_SOCKET alone selects unix_socket", func(t *testing.T) {
		t.Setenv(wireenv.EnvWireSocket, "/tmp/fdbase-host.sock")
		t.Setenv(wireenv.EnvWireTransport, "")
		t.Setenv(wireenv.EnvWireURL, "")
		t.Setenv(wireenv.EnvWireEndpoint, "")

		fs := flag.NewFlagSet("channel-test", flag.ContinueOnError)
		wf := wireenv.RegisterFlags(fs, wireenv.TransportReverseWS)
		if err := fs.Parse(nil); err != nil {
			t.Fatalf("parse: %v", err)
		}
		_, sock := resolveCLIWireTarget(fs, wf.Resolve(), "", "", os.Getenv)
		if sock != "/tmp/fdbase-host.sock" {
			t.Fatalf("expected UDS socket /tmp/fdbase-host.sock, got %q", sock)
		}
	})

	t.Run("explicit --transport reverse_ws ignores FDBASE_WIRE_SOCKET", func(t *testing.T) {
		t.Setenv(wireenv.EnvWireSocket, "/tmp/fdbase-host.sock")
		t.Setenv(wireenv.EnvWireTransport, "")
		t.Setenv(wireenv.EnvWireURL, "")
		t.Setenv(wireenv.EnvWireEndpoint, "")

		fs := flag.NewFlagSet("channel-test", flag.ContinueOnError)
		wf := wireenv.RegisterFlags(fs, wireenv.TransportReverseWS)
		if err := fs.Parse([]string{"--transport", "reverse_ws", "--endpoint", "ws://127.0.0.1:8080/api/v1/ext/wire/ws"}); err != nil {
			t.Fatalf("parse: %v", err)
		}
		ep, sock := resolveCLIWireTarget(fs, wf.Resolve(), "http://127.0.0.1:9999", "", os.Getenv)
		if sock != "" {
			t.Fatalf("expected empty UDS socket when --transport=reverse_ws, got %q", sock)
		}
		if ep != "ws://127.0.0.1:8080/api/v1/ext/wire/ws" {
			t.Fatalf("expected explicit --endpoint to win over --server-url, got %q", ep)
		}
	})

	t.Run("explicit --uds-socket still wins when passed", func(t *testing.T) {
		t.Setenv(wireenv.EnvWireSocket, "")
		t.Setenv(wireenv.EnvWireTransport, "reverse_ws")

		fs := flag.NewFlagSet("channel-test", flag.ContinueOnError)
		wf := wireenv.RegisterFlags(fs, wireenv.TransportReverseWS)
		if err := fs.Parse(nil); err != nil {
			t.Fatalf("parse: %v", err)
		}
		_, sock := resolveCLIWireTarget(fs, wf.Resolve(), "", "/tmp/explicit.sock", os.Getenv)
		if sock != "/tmp/explicit.sock" {
			t.Fatalf("expected explicit --uds-socket /tmp/explicit.sock, got %q", sock)
		}
	})
}

type emptyBatchStubAdapter struct {
	*stubAdapter
}

func (e *emptyBatchStubAdapter) ParseWebhookBatch(_ map[string]string, _ []byte) ([]InboundParams, error) {
	return nil, nil
}

func TestHandleWebhookHTTP_EmptyBatchReturnsZeroCount(t *testing.T) {
	adp := &emptyBatchStubAdapter{
		stubAdapter: &stubAdapter{
			key:       "empty",
			slug:      "channel-empty",
			driver:    "empty",
			hasSecret: true,
		},
	}
	rt, err := NewRuntime(RuntimeConfig{
		Version:  "0.10.0-test",
		Adapter:  adp,
		Endpoint: "ws://127.0.0.1:8080/api/v1/ext/wire/ws",
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(`{"entry":[]}`))
	rt.WebhookHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for empty webhook batch, got %d (%s)", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp["ok"] != true || resp["count"] != float64(0) {
		t.Fatalf("unexpected response body: %v", resp)
	}
}
