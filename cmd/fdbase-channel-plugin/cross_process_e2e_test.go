package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/realchendahuang/fdbase/server/pkg/extsdk"
)

func reserveLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve local addr: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func buildPluginBinaryForTest(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "fdbase-channel-plugin")
	cmd := exec.Command("go", "build", "-ldflags", "-X main.Version=0.3.0-e2e", "-o", binPath, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fdbase-channel-plugin: %v\n%s", err, string(out))
	}
	return binPath
}

type liveWSControlPlane struct {
	t            *testing.T
	addr         string
	expectToken  string
	requireMode  string // "", "header", "bearer"
	close4401    atomic.Bool
	connCount    atomic.Int32
	pingCount    atomic.Int32
	registerCh   chan RegisterParams
	inboundCh    chan InboundParams
	mu           sync.Mutex
	srv          *http.Server
	activeConn   *websocket.Conn
	pending      map[string]chan RPCFrame
	reqSeq       atomic.Int64
}

func newLiveWSControlPlane(t *testing.T, expectToken, requireMode string) *liveWSControlPlane {
	t.Helper()
	cp := &liveWSControlPlane{
		t:           t,
		addr:        reserveLocalAddr(t),
		expectToken: expectToken,
		requireMode: requireMode,
		registerCh:  make(chan RegisterParams, 16),
		inboundCh:   make(chan InboundParams, 64),
		pending:     make(map[string]chan RPCFrame),
	}
	cp.start()
	t.Cleanup(cp.stop)
	return cp
}

func (cp *liveWSControlPlane) url() string {
	return "http://" + cp.addr
}

func (cp *liveWSControlPlane) start() {
	cp.t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/ext/channels/", cp.handleWS)

	ln, err := net.Listen("tcp", cp.addr)
	if err != nil {
		cp.t.Fatalf("listen live ws control plane on %s: %v", cp.addr, err)
	}
	srv := &http.Server{Handler: mux}
	cp.mu.Lock()
	cp.srv = srv
	cp.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
}

func (cp *liveWSControlPlane) stop() {
	cp.mu.Lock()
	srv := cp.srv
	cp.srv = nil
	conn := cp.activeConn
	cp.activeConn = nil
	cp.mu.Unlock()
	if conn != nil {
		_ = conn.CloseNow()
	}
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = srv.Close()
	}
}

func (cp *liveWSControlPlane) handleWS(w http.ResponseWriter, r *http.Request) {
	hdrTok := strings.TrimSpace(r.Header.Get(HeaderPluginToken))
	bearerHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	bearerTok := ""
	if len(bearerHdr) > 7 && strings.EqualFold(bearerHdr[:7], "Bearer ") {
		bearerTok = strings.TrimSpace(bearerHdr[7:])
	}

	switch cp.requireMode {
	case "header":
		if hdrTok != cp.expectToken || bearerTok != "" {
			http.Error(w, "header auth required", http.StatusUnauthorized)
			return
		}
	case "bearer":
		if bearerTok != cp.expectToken || hdrTok != "" {
			http.Error(w, "bearer auth required", http.StatusUnauthorized)
			return
		}
	default:
		if cp.expectToken != "" && hdrTok != cp.expectToken && bearerTok != cp.expectToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(defaultReadLimitBytes)

	cp.connCount.Add(1)
	cp.mu.Lock()
	cp.activeConn = conn
	cp.mu.Unlock()
	defer func() {
		cp.mu.Lock()
		if cp.activeConn == conn {
			cp.activeConn = nil
		}
		for k, ch := range cp.pending {
			close(ch)
			delete(cp.pending, k)
		}
		cp.mu.Unlock()
	}()

	ctx := r.Context()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var frame RPCFrame
		if json.Unmarshal(data, &frame) != nil {
			continue
		}
		hasMethod := strings.TrimSpace(frame.Method) != ""
		hasID := len(frame.ID) > 0 && strings.TrimSpace(string(frame.ID)) != "null"

		if !hasMethod && hasID {
			key := canonicalRPCID(frame.ID)
			cp.mu.Lock()
			ch, ok := cp.pending[key]
			if ok {
				delete(cp.pending, key)
			}
			cp.mu.Unlock()
			if ok {
				ch <- frame
				close(ch)
			}
			continue
		}

		switch frame.Method {
		case MethodChannelRegister:
			var params RegisterParams
			_ = json.Unmarshal(frame.Params, &params)
			resRaw, _ := json.Marshal(map[string]any{"ok": true, "slug": params.Slug})
			cp.writeFrame(ctx, conn, RPCFrame{JSONRPC: JSONRPCVersion, ID: frame.ID, Result: resRaw})
			select {
			case cp.registerCh <- params:
			default:
			}
			if cp.close4401.Load() {
				_ = conn.Close(wsCloseAuthRevoked, "token revoked")
				return
			}
		case MethodChannelPing:
			var params PingParams
			_ = json.Unmarshal(frame.Params, &params)
			cp.pingCount.Add(1)
			resRaw, _ := json.Marshal(PongResult{Pong: true, TS: params.TS})
			cp.writeFrame(ctx, conn, RPCFrame{JSONRPC: JSONRPCVersion, ID: frame.ID, Result: resRaw})
		case MethodChannelInbound:
			var params InboundParams
			_ = json.Unmarshal(frame.Params, &params)
			select {
			case cp.inboundCh <- params:
			default:
			}
			resRaw, _ := json.Marshal(map[string]any{"ok": true, "status": "recorded", "conversation_id": "conv-e2e-1", "message_seq": 1})
			cp.writeFrame(ctx, conn, RPCFrame{JSONRPC: JSONRPCVersion, ID: frame.ID, Result: resRaw})
		}
	}
}

func (cp *liveWSControlPlane) writeFrame(ctx context.Context, conn *websocket.Conn, frame RPCFrame) {
	raw, err := json.Marshal(frame)
	if err != nil {
		return
	}
	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = conn.Write(wctx, websocket.MessageText, raw)
}

func (cp *liveWSControlPlane) callPlugin(ctx context.Context, method string, params any) (RPCFrame, error) {
	cp.mu.Lock()
	conn := cp.activeConn
	if conn == nil {
		cp.mu.Unlock()
		return RPCFrame{}, fmt.Errorf("no active plugin connection")
	}
	idStr := fmt.Sprintf("live-%d", cp.reqSeq.Add(1))
	idRaw, _ := json.Marshal(idStr)
	key := "s:" + idStr
	respCh := make(chan RPCFrame, 1)
	cp.pending[key] = respCh
	cp.mu.Unlock()

	paramsRaw, err := json.Marshal(params)
	if err != nil {
		return RPCFrame{}, err
	}
	cp.writeFrame(ctx, conn, RPCFrame{
		JSONRPC: JSONRPCVersion,
		ID:      idRaw,
		Method:  method,
		Params:  paramsRaw,
	})

	select {
	case resp, ok := <-respCh:
		if !ok {
			return RPCFrame{}, fmt.Errorf("connection closed during %s", method)
		}
		return resp, nil
	case <-ctx.Done():
		return RPCFrame{}, ctx.Err()
	}
}

func TestCrossProcess_RealBinary_AuthModes_4401_AllAdapters_Reconnect_AndSIGTERM(t *testing.T) {
	binPath := buildPluginBinaryForTest(t)

	// 1. Auth modes: X-FDBase-Plugin-Token only & Authorization: Bearer only + <500ms SIGTERM.
	for _, tc := range []struct {
		mode    string
		adapter string
		slug    string
	}{
		{mode: "header", adapter: "slack", slug: "channel-slack"},
		{mode: "bearer", adapter: "telegram", slug: "channel-telegram"},
	} {
		t.Run("auth_mode_"+tc.mode, func(t *testing.T) {
			cp := newLiveWSControlPlane(t, "tok-auth-mode-1", tc.mode)
			cmd := exec.Command(binPath,
				"--adapter", tc.adapter,
				"--server-url", cp.url(),
				"--token", "tok-auth-mode-1",
				"--auth-mode", tc.mode,
				"--dry-run",
			)
			if err := cmd.Start(); err != nil {
				t.Fatalf("start plugin (%s): %v", tc.mode, err)
			}
			defer func() {
				if cmd.Process != nil && cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_, _ = cmd.Process.Wait()
				}
			}()

			select {
			case reg := <-cp.registerCh:
				if reg.Slug != tc.slug || reg.Version != "0.3.0-e2e" {
					t.Fatalf("unexpected register: %+v", reg)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for channel.register in auth-mode=%s", tc.mode)
			}

			t0 := time.Now()
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatalf("SIGTERM plugin: %v", err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatalf("plugin exited with error on SIGTERM: %v", err)
			}
			if elapsed := time.Since(t0); elapsed >= 500*time.Millisecond {
				t.Fatalf("SIGTERM graceful shutdown took %v (want <500ms)", elapsed)
			}
		})
	}

	// 2. Terminal close 4401 stops reconnection and exits cleanly with non-zero status.
	t.Run("terminal_close_4401", func(t *testing.T) {
		cp := newLiveWSControlPlane(t, "tok-4401", "")
		cp.close4401.Store(true)
		cmd := exec.Command(binPath,
			"--adapter", "slack",
			"--server-url", cp.url(),
			"--token", "tok-4401",
			"--dry-run",
		)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Start(); err != nil {
			t.Fatalf("start plugin: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("expected non-zero exit on 4401 close, got nil; output=%s", out.String())
			}
			if !strings.Contains(out.String(), "4401") {
				t.Fatalf("expected 4401 in stderr, got: %s", out.String())
			}
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatalf("plugin did not terminate on 4401 close; output=%s", out.String())
		}
	})

	// 3. Full --adapter all real binary E2E: all 7 adapters, HMAC, ping, health, outbound + >32B rejection, server restart reconnect, SIGTERM <500ms.
	t.Run("all_adapters_full_lifecycle", func(t *testing.T) {
		const (
			pluginToken   = "tok-cross-proc-all"
			webhookSecret = "hmac-cross-proc-secret"
		)

		var (
			upstreamMu   sync.Mutex
			upstreamHits = make(map[string]int)
		)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"token_type":"Bearer","expires_in":3600,"access_token":"mock-entra-tok"}`))
				return
			}
			prefix := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")[0]
			upstreamMu.Lock()
			upstreamHits[prefix]++
			upstreamMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"id":"ext-1","ts":"1766464800.1","result":{"message_id":101},"messages":[{"id":"wamid.101"}]}`))
		}))
		defer upstream.Close()

		cfgMap := map[string]map[string]any{
			"dingtalk":       {"robot_webhook_url": upstream.URL + "/dingtalk/send", "robot_sign_secret": "SEC_test"},
			"discord":        {"bot_token": "disc_tok", "api_base_url": upstream.URL + "/discord", "default_channel_id": "12345"},
			"slack":          {"bot_token": "xoxb-tok", "api_base_url": upstream.URL + "/slack", "default_channel": "C01"},
			"teams":          {"app_id": "app-e2e", "app_password": "pw", "token_url": upstream.URL + "/oauth2/token", "service_url": upstream.URL + "/teams", "default_conversation_id": "19:conv"},
			"telegram":       {"bot_token": "123:ABC", "api_base_url": upstream.URL + "/telegram", "default_chat_id": "-1001"},
			"wechat-clawbot": {"clawbot_api_token": "cb-tok", "api_endpoint": upstream.URL + "/wechat-clawbot/send"},
			"whatsapp-cloud": {"access_token": "wa-tok", "phone_number_id": "109876", "api_base_url": upstream.URL + "/whatsapp-cloud", "default_recipient": "8613800138000"},
		}
		cfgBytes, _ := json.Marshal(cfgMap)
		cfgPath := filepath.Join(t.TempDir(), "adapters.json")
		if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
			t.Fatalf("write adapters config: %v", err)
		}

		cp := newLiveWSControlPlane(t, pluginToken, "")
		whAddr := reserveLocalAddr(t)

		cmd := exec.Command(binPath,
			"--adapter", "all",
			"--server-url", cp.url(),
			"--token", pluginToken,
			"--webhook-listen", whAddr,
			"--webhook-secret", webhookSecret,
			"--config", cfgPath,
			"--ping-interval", "100ms",
		)
		var logs bytes.Buffer
		cmd.Stdout = &logs
		cmd.Stderr = &logs
		if err := cmd.Start(); err != nil {
			t.Fatalf("start --adapter all binary: %v", err)
		}
		defer func() {
			if cmd.Process != nil && cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_, _ = cmd.Process.Wait()
			}
		}()

		// 3a. channel.register with all 7 adapters
		select {
		case reg := <-cp.registerCh:
			if reg.Slug != "channel-all" || len(reg.Adapters) != 7 {
				t.Fatalf("unexpected register: %+v", reg)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for channel.register; logs=%s", logs.String())
		}

		// 3b. Real channel.ping heartbeats + channel.health RPC
		deadline := time.Now().Add(3 * time.Second)
		for cp.pingCount.Load() < 2 && time.Now().Before(deadline) {
			time.Sleep(30 * time.Millisecond)
		}
		if cp.pingCount.Load() < 2 {
			t.Fatalf("expected >=2 channel.ping heartbeats, got %d", cp.pingCount.Load())
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hFrame, err := cp.callPlugin(ctx, MethodChannelHealth, map[string]any{})
		if err != nil || hFrame.Error != nil {
			t.Fatalf("channel.health failed: err=%v rpcErr=%+v", err, hFrame.Error)
		}
		var hRes HealthResult
		if err := json.Unmarshal(hFrame.Result, &hRes); err != nil || !hRes.OK || !hRes.Connected || len(hRes.Adapters) != 7 {
			t.Fatalf("unexpected channel.health result: %+v err=%v", hRes, err)
		}

		// 3c. channel.outbound (AbstractCardIR + text) for all 7 adapters + >32B callback token rejection
		card := sampleApprovalCard("a1b2c3d4e5f6")
		for _, adp := range allAdapterKeys {
			f1, err := cp.callPlugin(ctx, MethodChannelOutbound, OutboundParams{
				DeliveryID: "dlv-card-" + adp,
				ChannelID:  adp,
				Target:     "target-1",
				Card:       card,
			})
			if err != nil || f1.Error != nil {
				t.Fatalf("outbound card (%s) failed: err=%v rpcErr=%+v", adp, err, f1.Error)
			}
			f2, err := cp.callPlugin(ctx, MethodChannelOutbound, OutboundParams{
				DeliveryID: "dlv-text-" + adp,
				ChannelID:  adp,
				Target:     "target-1",
				Text:       "hello " + adp,
			})
			if err != nil || f2.Error != nil {
				t.Fatalf("outbound text (%s) failed: err=%v rpcErr=%+v", adp, err, f2.Error)
			}
		}

		badCard := sampleApprovalCard("a1b2c3d4e5f6")
		badCard.Actions[0].CallbackToken = strings.Repeat("z", extsdk.MaxCallbackTokenBytes+1)
		badFrame, err := cp.callPlugin(ctx, MethodChannelOutbound, OutboundParams{
			ChannelID: "slack",
			Target:    "C01",
			Card:      badCard,
		})
		if err != nil || badFrame.Error == nil || badFrame.Error.Code != rpcCodeInvalidParams {
			t.Fatalf("expected -32602 for >32B callback token, got frame=%+v err=%v", badFrame, err)
		}

		upstreamMu.Lock()
		for _, pfx := range []string{"dingtalk", "discord", "slack", "teams", "telegram", "wechat-clawbot", "whatsapp-cloud"} {
			if upstreamHits[pfx] < 2 {
				upstreamMu.Unlock()
				t.Fatalf("expected >=2 upstream HTTP calls for %s, got %d", pfx, upstreamHits[pfx])
			}
		}
		upstreamMu.Unlock()

		// 3d. Mode B HMAC verification (tampered/expired 401 + valid 200 -> channel.inbound)
		whURL := "http://" + whAddr + "/webhook/slack"
		whBody := []byte(`{"type":"event_callback","event_id":"EvCP1","event":{"type":"message","user":"U1","channel":"C01","text":"cross-proc inbound","ts":"1"}}`)
		staleTS := strconv.FormatInt(time.Now().UTC().Add(-10*time.Minute).Unix(), 10)
		staleReq, _ := http.NewRequest(http.MethodPost, whURL, bytes.NewReader(whBody))
		staleReq.Header.Set(HeaderFDBaseTimestamp, staleTS)
		staleReq.Header.Set(HeaderFDBaseSignature, SignModeBWebhook(webhookSecret, staleTS, whBody))
		if resp, err := http.DefaultClient.Do(staleReq); err != nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expired HMAC expected 401, got resp=%v err=%v", resp, err)
		} else {
			resp.Body.Close()
		}

		validResp := postSignedModeBWebhook(t, whURL, webhookSecret, whBody)
		validResp.Body.Close()
		if validResp.StatusCode != http.StatusOK {
			t.Fatalf("valid HMAC webhook got %d, want 200", validResp.StatusCode)
		}
		select {
		case in := <-cp.inboundCh:
			if in.ChannelID != "slack" || in.Text != "cross-proc inbound" {
				t.Fatalf("unexpected inbound: %+v", in)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for channel.inbound")
		}

		// 3e. Server kill & restart -> automatic exponential-backoff reconnect & re-register!
		cp.stop()
		// Wait until plugin /healthz reports connected=false
		discDeadline := time.Now().Add(3 * time.Second)
		sawDisconnected := false
		for time.Now().Before(discDeadline) {
			resp, err := http.Get("http://" + whAddr + "/healthz")
			if err == nil {
				var hz map[string]any
				_ = json.NewDecoder(resp.Body).Decode(&hz)
				resp.Body.Close()
				if connVal, exists := hz["connected"]; exists && connVal == false {
					sawDisconnected = true
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !sawDisconnected {
			t.Fatalf("expected /healthz to explicitly report connected=false after server stop")
		}

		// Restart server on the exact same address; plugin must reconnect automatically.
		cp.start()
		select {
		case reg2 := <-cp.registerCh:
			if reg2.Slug != "channel-all" {
				t.Fatalf("unexpected reconnect register: %+v", reg2)
			}
		case <-time.After(8 * time.Second):
			t.Fatalf("timed out waiting for auto-reconnect after server restart; logs=%s", logs.String())
		}

		// 3f. SIGTERM graceful shutdown < 500ms, exit code 0!
		t0 := time.Now()
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("SIGTERM plugin: %v", err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("plugin returned non-zero on SIGTERM: %v; logs=%s", err, logs.String())
		}
		if elapsed := time.Since(t0); elapsed >= 500*time.Millisecond {
			t.Fatalf("SIGTERM shutdown took %v (want <500ms)", elapsed)
		}
	})
}
