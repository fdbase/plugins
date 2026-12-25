package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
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

	"github.com/coder/websocket"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

func TestSlack_ChatUpdate_RPC_Outbound_DryRun_AndErrors(t *testing.T) {
	const (
		pluginToken = "tok-slack-upd"
		botSecret   = "xoxb-super-secret-update-token"
		appSecret   = "xapp-1-A0123-456789-super-secret-app-tok"
	)

	var (
		mu       sync.Mutex
		requests []struct {
			Method string
			Path   string
			Auth   string
			Body   map[string]any
		}
		failNextOKFalse atomic.Bool
	)

	slackAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(raw, &parsed)
		mu.Lock()
		requests = append(requests, struct {
			Method string
			Path   string
			Auth   string
			Body   map[string]any
		}{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: parsed})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if failNextOKFalse.Swap(false) {
			_, _ = w.Write([]byte(`{"ok":false,"error":"message_not_found for ` + botSecret + `"}`))
			return
		}
		ts := "1734400111.000200"
		if v, ok := parsed["ts"].(string); ok && v != "" {
			ts = v
		}
		_, _ = w.Write([]byte(`{"ok":true,"channel":"C01OPS","ts":"` + ts + `"}`))
	}))
	defer slackAPI.Close()

	cp := newMockControlPlane(t, "channel-slack", pluginToken)
	rt, err := NewPluginRuntime(RuntimeConfig{
		ServerURL: cp.srv.URL,
		Token:     pluginToken,
		Adapter:   "slack",
		AdapterConfigs: map[string]map[string]any{
			"slack": {
				"bot_token":       botSecret,
				"signing_secret":  "slack-sign-sec",
				"api_base_url":    slackAPI.URL,
				"default_channel": "C01OPS",
				"pwa_base_url":    "https://box.example.com",
			},
		},
		PingInterval: 5 * time.Second,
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

	select {
	case <-cp.registerCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for register")
	}

	card := sampleApprovalCard("upd001")

	// 1. channel.update RPC dispatches real /api/chat.update with ts & blocks (no thread_ts).
	updFrame, err := cp.callPlugin(ctx, MethodChannelUpdate, OutboundParams{
		DeliveryID:      "dlv-upd-1",
		ChannelID:       "slack",
		Target:          "C01OPS",
		Card:            card,
		UpdateMessageID: "1734400001.000100",
	})
	if err != nil || updFrame.Error != nil {
		t.Fatalf("channel.update failed: err=%v rpcErr=%+v", err, updFrame.Error)
	}
	var updRes OutboundResult
	if err := json.Unmarshal(updFrame.Result, &updRes); err != nil {
		t.Fatalf("unmarshal update result: %v", err)
	}
	if !updRes.OK || !updRes.Updated || updRes.ExternalMessageID != "1734400001.000100" || updRes.Rendered == nil {
		t.Fatalf("unexpected channel.update result: %+v", updRes)
	}

	// 2. channel.outbound with UpdateMessageID also dispatches /api/chat.update.
	outUpdFrame, err := cp.callPlugin(ctx, MethodChannelOutbound, OutboundParams{
		DeliveryID:      "dlv-upd-2",
		ChannelID:       "slack",
		Target:          "C01OPS",
		Text:            "Approved by Alice",
		UpdateMessageID: "1734400002.000200",
	})
	if err != nil || outUpdFrame.Error != nil {
		t.Fatalf("channel.outbound with update_message_id failed: err=%v rpcErr=%+v", err, outUpdFrame.Error)
	}
	var outUpdRes OutboundResult
	_ = json.Unmarshal(outUpdFrame.Result, &outUpdRes)
	if !outUpdRes.OK || !outUpdRes.Updated || outUpdRes.ExternalMessageID != "1734400002.000200" {
		t.Fatalf("unexpected outbound update result: %+v", outUpdRes)
	}

	// 3. channel.outbound with ReplyTo (no update flag) still calls /api/chat.postMessage with thread_ts.
	replyFrame, err := cp.callPlugin(ctx, MethodChannelOutbound, OutboundParams{
		DeliveryID: "dlv-reply-1",
		ChannelID:  "slack",
		Target:     "C01OPS",
		Text:       "Thread reply",
		ReplyTo:    "1734400001.000100",
	})
	if err != nil || replyFrame.Error != nil {
		t.Fatalf("channel.outbound reply failed: err=%v rpcErr=%+v", err, replyFrame.Error)
	}
	var replyRes OutboundResult
	_ = json.Unmarshal(replyFrame.Result, &replyRes)
	if !replyRes.OK || replyRes.Updated {
		t.Fatalf("expected non-update reply result, got %+v", replyRes)
	}

	// 4. channel.update missing message ID returns JSON-RPC -32602.
	badUpdFrame, err := cp.callPlugin(ctx, MethodChannelUpdate, OutboundParams{
		ChannelID: "slack",
		Target:    "C01OPS",
		Text:      "Missing ts",
	})
	if err != nil {
		t.Fatalf("call channel.update missing ts: %v", err)
	}
	if badUpdFrame.Error == nil || badUpdFrame.Error.Code != rpcCodeInvalidParams {
		t.Fatalf("expected -32602 for channel.update without message ID, got %+v", badUpdFrame)
	}

	// 5. Slack ok:false error on chat.update returns RPC error and scrubs bot_token!
	failNextOKFalse.Store(true)
	errUpdFrame, err := cp.callPlugin(ctx, MethodChannelUpdate, OutboundParams{
		ChannelID:       "slack",
		Target:          "C01OPS",
		Text:            "Will fail",
		UpdateMessageID: "1734400099.000001",
	})
	if err != nil {
		t.Fatalf("call channel.update ok:false: %v", err)
	}
	if errUpdFrame.Error == nil || !strings.Contains(errUpdFrame.Error.Message, "message_not_found") {
		t.Fatalf("expected slack ok:false error, got %+v", errUpdFrame)
	}
	if strings.Contains(errUpdFrame.Error.Message, botSecret) {
		t.Fatalf("slack chat.update error leaked bot_token: %q", errUpdFrame.Error.Message)
	}

	// 6. Verify dry_run on chat.update makes no upstream call and marks Updated=true.
	dryTrue := true
	dryFrame, err := cp.callPlugin(ctx, MethodChannelUpdate, OutboundParams{
		ChannelID:       "slack",
		Target:          "C01OPS",
		Card:            card,
		UpdateMessageID: "1734400777.000777",
		DryRun:          &dryTrue,
	})
	if err != nil || dryFrame.Error != nil {
		t.Fatalf("dry_run chat.update failed: err=%v rpcErr=%+v", err, dryFrame.Error)
	}
	var dryRes OutboundResult
	_ = json.Unmarshal(dryFrame.Result, &dryRes)
	if !dryRes.OK || !dryRes.DryRun || !dryRes.Updated || dryRes.ExternalMessageID != "1734400777.000777" {
		t.Fatalf("unexpected dry_run update result: %+v", dryRes)
	}

	// Inspect recorded upstream Slack API requests.
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 4 {
		t.Fatalf("expected 4 upstream Slack calls (2 updates + 1 reply + 1 ok:false), got %d", len(requests))
	}
	if requests[0].Path != "/api/chat.update" || requests[0].Body["ts"] != "1734400001.000100" || requests[0].Body["channel"] != "C01OPS" || requests[0].Auth != "Bearer "+botSecret {
		t.Fatalf("unexpected request[0]: %+v", requests[0])
	}
	if _, hasThread := requests[0].Body["thread_ts"]; hasThread {
		t.Fatalf("chat.update must not include thread_ts: %+v", requests[0].Body)
	}
	if requests[1].Path != "/api/chat.update" || requests[1].Body["ts"] != "1734400002.000200" {
		t.Fatalf("unexpected request[1]: %+v", requests[1])
	}
	if requests[2].Path != "/api/chat.postMessage" || requests[2].Body["thread_ts"] != "1734400001.000100" {
		t.Fatalf("unexpected request[2] (postMessage reply): %+v", requests[2])
	}

	// 7. Direct unit checks: missing bot_token / missing channel / secret scrubbing with app_token.
	slNoTok := &slackAdapter{}
	_ = slNoTok.Init(map[string]any{"webhook_url": slackAPI.URL, "app_token": appSecret})
	if _, err := slNoTok.Send(context.Background(), slackAPI.Client(), OutboundParams{
		Target: "C1", Text: "upd", UpdateMessageID: "1.2",
	}); err == nil || !strings.Contains(err.Error(), "bot_token") {
		t.Fatalf("expected bot_token requirement error on chat.update, got %v", err)
	}
	slNoCh := &slackAdapter{}
	_ = slNoCh.Init(map[string]any{"bot_token": botSecret, "api_base_url": slackAPI.URL})
	if _, err := slNoCh.Send(context.Background(), slackAPI.Client(), OutboundParams{
		Text: "upd", UpdateMessageID: "1.2",
	}); err == nil || !strings.Contains(err.Error(), "channel") {
		t.Fatalf("expected channel requirement error on chat.update, got %v", err)
	}
}

func TestSlack_SocketMode_EndToEnd_Ack_Disconnect_Reconnect_AndWebhookParity(t *testing.T) {
	const (
		pluginToken = "tok-slack-sm"
		appToken    = "xapp-1-A01234567-9999999-secretSocketTokenXYZ"
		signSecret  = "slack-webhook-sign-secret"
	)

	var (
		openCalls atomic.Int32
		wsConns   atomic.Int32
		ackMu     sync.Mutex
		acks      []string
	)

	recordAck := func(id string) {
		ackMu.Lock()
		acks = append(acks, id)
		ackMu.Unlock()
	}

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/apps.connections.open", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+appToken {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_auth"}`))
			return
		}
		n := openCalls.Add(1)
		wsBase := strings.Replace(srvURL, "http://", "ws://", 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"url":"` + wsBase + `/socket-mode?ticket=secret_ticket_` + strconv.Itoa(int(n)) + `"}`))
	})

	mux.HandleFunc("/socket-mode", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		connNum := wsConns.Add(1)
		ctx := r.Context()

		writeJSON := func(v any) error {
			b, _ := json.Marshal(v)
			wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			return conn.Write(wctx, websocket.MessageText, b)
		}
		readAck := func() (string, error) {
			rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, raw, err := conn.Read(rctx)
			if err != nil {
				return "", err
			}
			var ack slackSocketAck
			if err := json.Unmarshal(raw, &ack); err != nil {
				return "", err
			}
			recordAck(ack.EnvelopeID)
			return ack.EnvelopeID, nil
		}

		// Send hello on every connection.
		if err := writeJSON(map[string]any{"type": "hello", "num_connections": connNum}); err != nil {
			return
		}

		switch connNum {
		case 1:
			// 1) events_api message
			_ = writeJSON(map[string]any{
				"envelope_id": "env-msg-1",
				"type":        "events_api",
				"payload": map[string]any{
					"type":     "event_callback",
					"event_id": "EvSM1",
					"event": map[string]any{
						"type":    "message",
						"user":    "U100",
						"channel": "C100",
						"text":    "Socket Mode hello",
						"ts":      "1734401001.000100",
					},
				},
			})
			_, _ = readAck()

			// 2) Duplicate envelope_id (must be ACKed again, NOT forwarded twice!)
			_ = writeJSON(map[string]any{
				"envelope_id": "env-msg-1",
				"type":        "events_api",
				"payload": map[string]any{
					"type":     "event_callback",
					"event_id": "EvSM1",
					"event": map[string]any{
						"type":    "message",
						"user":    "U100",
						"channel": "C100",
						"text":    "Socket Mode hello",
						"ts":      "1734401001.000100",
					},
				},
			})
			_, _ = readAck()

			// 3) Bot self-message (must be ACKed and silently ignored, NOT forwarded)
			_ = writeJSON(map[string]any{
				"envelope_id": "env-bot-1",
				"type":        "events_api",
				"payload": map[string]any{
					"type":     "event_callback",
					"event_id": "EvBot1",
					"event": map[string]any{
						"type":    "message",
						"subtype": "bot_message",
						"bot_id":  "B999",
						"channel": "C100",
						"text":    "bot echo",
						"ts":      "1734401001.000101",
					},
				},
			})
			_, _ = readAck()

			// 4) interactive block_actions approval button
			_ = writeJSON(map[string]any{
				"envelope_id": "env-act-1",
				"type":        "interactive",
				"payload": map[string]any{
					"type":       "block_actions",
					"trigger_id": "trig_001",
					"user":       map[string]any{"id": "U200", "name": "Alice Approver"},
					"channel":    map[string]any{"id": "C100"},
					"message":    map[string]any{"ts": "1734401002.000200"},
					"actions": []map[string]any{
						{"action_id": "approve", "block_id": "apv_sm01", "value": "apv:ok:sm01"},
					},
				},
			})
			_, _ = readAck()

			// 5) Graceful disconnect envelope (Slack routine rotation) -> triggers reconnect #2!
			_ = writeJSON(map[string]any{"type": "disconnect", "reason": "refresh_requested"})
			return

		case 2:
			// Deliver an app_mention on connection #2, then abruptly drop to test backoff reconnect #3!
			_ = writeJSON(map[string]any{
				"envelope_id": "env-mention-2",
				"type":        "events_api",
				"payload": map[string]any{
					"type":     "event_callback",
					"event_id": "EvSM2",
					"event": map[string]any{
						"type":    "app_mention",
						"user":    "U300",
						"channel": "C200",
						"text":    "<@UBOT> status report",
						"ts":      "1734401003.000300",
					},
				},
			})
			_, _ = readAck()
			_ = conn.Close(websocket.StatusGoingAway, "simulated network drop")
			return

		case 3:
			// Deliver final message on connection #3 and keep open until client shuts down.
			_ = writeJSON(map[string]any{
				"envelope_id": "env-after-drop-3",
				"type":        "events_api",
				"payload": map[string]any{
					"type":     "event_callback",
					"event_id": "EvSM3",
					"event": map[string]any{
						"type":    "message",
						"user":    "U400",
						"channel": "C300",
						"text":    "recovered after drop",
						"ts":      "1734401004.000400",
					},
				},
			})
			_, _ = readAck()
			// Wait until context cancelled.
			<-ctx.Done()
			return
		}
	})

	slackSrv := httptest.NewServer(mux)
	srvURL = slackSrv.URL
	defer slackSrv.Close()

	cp := newMockControlPlane(t, "channel-slack", pluginToken)
	rt, err := NewPluginRuntime(RuntimeConfig{
		ServerURL:     cp.srv.URL,
		Token:         pluginToken,
		Adapter:       "slack",
		WebhookListen: "127.0.0.1:0",
		AdapterConfigs: map[string]map[string]any{
			"slack": {
				"bot_token":                      "xoxb-test-sm",
				"signing_secret":                 signSecret,
				"app_token":                      appToken,
				"api_base_url":                   slackSrv.URL,
				"socket_mode_initial_backoff_ms": 20,
				"socket_mode_max_backoff_ms":     80,
			},
		},
		PingInterval:   5 * time.Second,
		InitialBackoff: 20 * time.Millisecond,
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

	select {
	case <-cp.registerCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for control plane register")
	}

	// Collect the 4 expected Socket Mode inbounds (order across goroutines may vary slightly, so collect as a map).
	gotByText := make(map[string]InboundParams)
	deadline := time.After(5 * time.Second)
	for len(gotByText) < 4 {
		select {
		case in := <-cp.inboundCh:
			if _, dup := gotByText[in.Text]; dup {
				t.Fatalf("duplicate inbound forwarded for text %q", in.Text)
			}
			gotByText[in.Text] = in
		case <-deadline:
			t.Fatalf("timed out waiting for 4 socket mode inbounds; got %d: %+v", len(gotByText), gotByText)
		}
	}

	// Verify interactive block_actions preserved external_message_id (message.ts) and callback_token!
	actIn, ok := gotByText["apv:ok:sm01"]
	if !ok || actIn.ExternalThreadID != "C100" || actIn.ExternalUserID != "slack:U200" {
		t.Fatalf("unexpected block_actions inbound: %+v", actIn)
	}
	var rawMeta struct {
		EventType         string `json:"event_type"`
		CallbackToken     string `json:"callback_token"`
		ExternalMessageID string `json:"external_message_id"`
	}
	if err := json.Unmarshal(actIn.RawEvent, &rawMeta); err != nil {
		t.Fatalf("unmarshal RawEvent: %v", err)
	}
	if rawMeta.EventType != "card_action" || rawMeta.CallbackToken != "apv:ok:sm01" || rawMeta.ExternalMessageID != "1734401002.000200" {
		t.Fatalf("unexpected block_actions RawEvent metadata: %+v", rawMeta)
	}

	if _, ok := gotByText["Socket Mode hello"]; !ok {
		t.Fatal("missing events_api message inbound")
	}
	if _, ok := gotByText["<@UBOT> status report"]; !ok {
		t.Fatal("missing events_api app_mention inbound after graceful disconnect reconnect")
	}
	if _, ok := gotByText["recovered after drop"]; !ok {
		t.Fatal("missing events_api message inbound after abnormal drop reconnect")
	}
	if openCalls.Load() < 3 || wsConns.Load() < 3 {
		t.Fatalf("expected >= 3 socket mode opens & ws connections, got open=%d ws=%d", openCalls.Load(), wsConns.Load())
	}

	// Verify all envelopes were ACKed (wait briefly for the final WS ACK frame to be read by the mock server).
	wantAcks := []string{"env-msg-1", "env-bot-1", "env-act-1", "env-mention-2", "env-after-drop-3"}
	ackDeadline := time.Now().Add(2 * time.Second)
	var ackJoined string
	for {
		ackMu.Lock()
		ackJoined = strings.Join(acks, ",")
		ackMu.Unlock()
		allFound := true
		for _, wantAck := range wantAcks {
			if !strings.Contains(ackJoined, wantAck) {
				allFound = false
				break
			}
		}
		if allFound || time.Now().After(ackDeadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, wantAck := range wantAcks {
		if !strings.Contains(ackJoined, wantAck) {
			t.Fatalf("missing ACK for %q in %q", wantAck, ackJoined)
		}
	}

	// Verify Webhook mode STILL works simultaneously alongside Socket Mode!
	whBody := []byte(`{"type":"event_callback","event_id":"EvWH1","event":{"type":"message","user":"U900","channel":"C900","text":"webhook alongside socket mode","ts":"1734401999.000001"}}`)
	nowSec := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(signSecret))
	mac.Write([]byte("v0:" + nowSec + ":"))
	mac.Write(whBody)
	whReq, _ := http.NewRequest(http.MethodPost, "http://"+rt.WebhookAddr()+"/webhook/slack", strings.NewReader(string(whBody)))
	whReq.Header.Set("Content-Type", "application/json")
	whReq.Header.Set("X-Slack-Request-Timestamp", nowSec)
	whReq.Header.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
	whResp, err := http.DefaultClient.Do(whReq)
	if err != nil {
		t.Fatalf("POST webhook alongside socket mode: %v", err)
	}
	whResp.Body.Close()
	if whResp.StatusCode != http.StatusOK {
		t.Fatalf("webhook alongside socket mode status=%d, want 200", whResp.StatusCode)
	}
	select {
	case in := <-cp.inboundCh:
		if in.Text != "webhook alongside socket mode" {
			t.Fatalf("unexpected webhook inbound: %+v", in)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for webhook inbound alongside socket mode")
	}
}

func TestSlack_SocketMode_SSRF_Redirects_AndSecretScrubbing(t *testing.T) {
	// 1. validateSocketModeURL SSRF & scheme matrix.
	badCases := []struct {
		name    string
		wsURL   string
		apiBase string
	}{
		{"empty", "", "https://slack.com"},
		{"non_wss_prod", "ws://wss-primary.slack.com/link/?ticket=abc", "https://slack.com"},
		{"evil_domain", "wss://evil.example.com/link", "https://slack.com"},
		{"loopback_ip_prod", "wss://127.0.0.1/link", "https://slack.com"},
		{"metadata_ip_prod", "wss://169.254.169.254/latest/meta-data", "https://slack.com"},
		{"embedded_userinfo", "wss://user:pass@wss-primary.slack.com/link", "https://slack.com"},
		{"custom_cross_host_ssrf", "ws://169.254.169.254/steal", "http://127.0.0.1:18080"},
		{"custom_https_downgrade", "ws://proxy.internal/link", "https://proxy.internal"},
	}
	for _, tc := range badCases {
		if err := validateSocketModeURL(tc.wsURL, tc.apiBase); err == nil {
			t.Errorf("validateSocketModeURL(%s: %q, %q) should have failed", tc.name, tc.wsURL, tc.apiBase)
		}
	}

	goodCases := []struct {
		wsURL   string
		apiBase string
	}{
		{"wss://wss-primary.slack.com/link/?ticket=t1", "https://slack.com"},
		{"wss://wss-backup.slack.com/link/?ticket=t2", "https://slack.com"},
		{"ws://127.0.0.1:18080/ws?ticket=t3", "http://127.0.0.1:18080"},
	}
	for _, tc := range goodCases {
		if err := validateSocketModeURL(tc.wsURL, tc.apiBase); err != nil {
			t.Errorf("validateSocketModeURL(%q, %q) unexpected error: %v", tc.wsURL, tc.apiBase, err)
		}
	}

	// 2. apps.connections.open 302 redirect MUST be blocked & app_token scrubbed!
	const appTok = "xapp-1-A999-SECRET-SOCKET-TOKEN"
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/steal?tok="+appTok, http.StatusFound)
	}))
	defer redirSrv.Close()

	_, err := openSlackSocketModeURL(context.Background(), redirSrv.Client(), redirSrv.URL, appTok)
	if !errors.Is(err, errOutboundRedirectBlocked) {
		t.Fatalf("expected errOutboundRedirectBlocked on apps.connections.open 302, got %v", err)
	}
	if strings.Contains(err.Error(), appTok) {
		t.Fatalf("apps.connections.open redirect error leaked app_token: %v", err)
	}

	// 3. apps.connections.open ok:false error scrubs app_token.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_auth for ` + appTok + `"}`))
	}))
	defer errSrv.Close()
	_, err = openSlackSocketModeURL(context.Background(), errSrv.Client(), errSrv.URL, appTok)
	if err == nil || !strings.Contains(err.Error(), "invalid_auth") || strings.Contains(err.Error(), appTok) {
		t.Fatalf("expected scrubbed invalid_auth error, got %v", err)
	}

	// 4. WebSocket dial 302 redirect MUST be blocked & ticket query param scrubbed!
	wsRedirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/evil", http.StatusFound)
	}))
	defer wsRedirSrv.Close()
	wsURL := strings.Replace(wsRedirSrv.URL, "http://", "ws://", 1) + "/link?ticket=SUPER_SECRET_WS_TICKET"
	_, _, err = dialSlackSocketModeWS(context.Background(), wsURL, wsRedirSrv.URL, appTok)
	if err == nil {
		t.Fatal("expected WS redirect dial to fail")
	}
	if strings.Contains(err.Error(), "SUPER_SECRET_WS_TICKET") || strings.Contains(err.Error(), appTok) {
		t.Fatalf("WS dial error leaked secret/ticket: %v", err)
	}
}

func TestAllChannels_UpdateCapability_AndConfigSchemaParity(t *testing.T) {
	ctx := context.Background()
	card := sampleApprovalCard("allupd1")

	// 1. Telegram editMessageText
	t.Run("telegram_editMessageText", func(t *testing.T) {
		var gotPath string
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &gotBody)
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":88}}`))
		}))
		defer srv.Close()

		adp := &telegramAdapter{}
		_ = adp.Init(map[string]any{"bot_token": "123:TG_SEC", "api_base_url": srv.URL, "default_chat_id": "-1001"})
		res, err := adp.Send(ctx, srv.Client(), OutboundParams{
			Card:            card,
			UpdateMessageID: "88",
		})
		if err != nil || !res.OK || !res.Updated || res.ExternalMessageID != "88" {
			t.Fatalf("telegram editMessageText failed: (%+v, %v)", res, err)
		}
		if !strings.HasSuffix(gotPath, "/editMessageText") {
			t.Fatalf("expected /editMessageText path, got %q", gotPath)
		}
		if gotBody["message_id"] != float64(88) || gotBody["chat_id"] != "-1001" {
			t.Fatalf("unexpected telegram edit body: %+v", gotBody)
		}
	})

	// 2. DingTalk PUT /v1.0/card/instances with cached OAuth2 token
	t.Run("dingtalk_card_update_oauth2", func(t *testing.T) {
		var tokenHits atomic.Int32
		var gotMethod, gotPath, gotTokenHdr string
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1.0/oauth2/accessToken" {
				tokenHits.Add(1)
				_, _ = w.Write([]byte(`{"accessToken":"dt-live-token-xyz","expireIn":7200}`))
				return
			}
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotTokenHdr = r.Header.Get("x-acs-dingtalk-access-token")
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &gotBody)
			_, _ = w.Write([]byte(`{"success":true}`))
		}))
		defer srv.Close()

		adp := &dingtalkAdapter{}
		_ = adp.Init(map[string]any{
			"app_key":      "ding-key",
			"app_secret":   "ding-secret-xyz",
			"api_base_url": srv.URL,
		})
		res1, err := adp.Send(ctx, srv.Client(), OutboundParams{Card: card, UpdateMessageID: "out_track_1"})
		if err != nil || !res1.OK || !res1.Updated || res1.ExternalMessageID != "out_track_1" {
			t.Fatalf("dingtalk update 1 failed: (%+v, %v)", res1, err)
		}
		if _, err := adp.Send(ctx, srv.Client(), OutboundParams{Text: "done", UpdateMessageID: "out_track_2"}); err != nil {
			t.Fatalf("dingtalk update 2 failed: %v", err)
		}
		if tokenHits.Load() != 1 {
			t.Fatalf("expected cached dingtalk oauth2 token (1 hit), got %d", tokenHits.Load())
		}
		if gotMethod != http.MethodPut || gotPath != "/v1.0/card/instances" || gotTokenHdr != "dt-live-token-xyz" {
			t.Fatalf("unexpected dingtalk update request: %s %s tok=%q", gotMethod, gotPath, gotTokenHdr)
		}
		if gotBody["outTrackId"] != "out_track_2" {
			t.Fatalf("unexpected dingtalk outTrackId: %+v", gotBody)
		}
	})

	// 3. Discord PATCH (Bot API + Incoming Webhook URL preserving query string)
	t.Run("discord_patch_bot_and_webhook", func(t *testing.T) {
		var gotMethod, gotPath, gotQuery, gotAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotQuery = r.URL.RawQuery
			gotAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"id":"msg_5566"}`))
		}))
		defer srv.Close()

		adp := &discordAdapter{}
		_ = adp.Init(map[string]any{"bot_token": "dc-bot-tok", "api_base_url": srv.URL + "/api/v10", "default_channel_id": "ch_1"})
		res, err := adp.Send(ctx, srv.Client(), OutboundParams{Card: card, UpdateMessageID: "msg_5566"})
		if err != nil || !res.OK || !res.Updated || res.ExternalMessageID != "msg_5566" {
			t.Fatalf("discord bot PATCH failed: (%+v, %v)", res, err)
		}
		if gotMethod != http.MethodPatch || gotPath != "/api/v10/channels/ch_1/messages/msg_5566" || gotAuth != "Bot dc-bot-tok" {
			t.Fatalf("unexpected discord bot PATCH: %s %s auth=%q", gotMethod, gotPath, gotAuth)
		}

		adpHook := &discordAdapter{}
		_ = adpHook.Init(map[string]any{"webhook_url": srv.URL + "/api/webhooks/123/tok?wait=true"})
		res2, err := adpHook.Send(ctx, srv.Client(), OutboundParams{Text: "edited", UpdateMessageID: "msg_5566"})
		if err != nil || !res2.OK || !res2.Updated {
			t.Fatalf("discord webhook PATCH failed: (%+v, %v)", res2, err)
		}
		if gotMethod != http.MethodPatch || gotPath != "/api/webhooks/123/tok/messages/msg_5566" || gotQuery != "wait=true" {
			t.Fatalf("unexpected discord webhook PATCH: %s %s?%s", gotMethod, gotPath, gotQuery)
		}
	})

	// 4. Teams PUT /v3/conversations/{conv}/activities/{id}
	t.Run("teams_put_activity", func(t *testing.T) {
		var gotMethod, gotPath string
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/oauth2/v2.0/token") {
				_, _ = w.Write([]byte(`{"access_token":"entra-tok-upd","expires_in":3600}`))
				return
			}
			gotMethod = r.Method
			gotPath = r.URL.Path
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &gotBody)
			_, _ = w.Write([]byte(`{"id":"act_999"}`))
		}))
		defer srv.Close()

		adp := &teamsAdapter{}
		_ = adp.Init(map[string]any{
			"app_id":                  "app-1",
			"app_password":            "pw-1",
			"token_url":               srv.URL + "/oauth2/v2.0/token",
			"service_url":             srv.URL,
			"default_conversation_id": "19:conv",
		})
		res, err := adp.Send(ctx, srv.Client(), OutboundParams{Card: card, UpdateMessageID: "act_999"})
		if err != nil || !res.OK || !res.Updated || res.ExternalMessageID != "act_999" {
			t.Fatalf("teams PUT update failed: (%+v, %v)", res, err)
		}
		if gotMethod != http.MethodPut || gotPath != "/v3/conversations/19:conv/activities/act_999" || gotBody["id"] != "act_999" {
			t.Fatalf("unexpected teams PUT update: %s %s body=%+v", gotMethod, gotPath, gotBody)
		}
	})

	// 5. WeChat ClawBot: pwa_sign_secret HMAC signing + clawbot_app_id + update rejection
	t.Run("wechat_clawbot_pwa_sign_secret_and_no_update", func(t *testing.T) {
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &gotBody)
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","msgid":"cb_99"}`))
		}))
		defer srv.Close()

		const pwaSecret = "clawbot-pwa-hmac-secret-123"
		adp := &wechatClawBotAdapter{}
		_ = adp.Init(map[string]any{
			"clawbot_app_id":    "cb_app_77",
			"clawbot_api_token": "cb_tok_77",
			"pwa_sign_secret":   pwaSecret,
			"pwa_base_url":      "https://box.example.com",
			"api_endpoint":      srv.URL,
		})

		unsignedCard := &extsdk.AbstractCardIR{
			CardID:       "apv_xyz123",
			Title:        "Approve Discount",
			FallbackText: "Approve? Reply /批准 xyz123",
			Actions: []extsdk.CardAction{
				{ID: "approve", Label: "Approve", CallbackToken: "apv:ok:xyz123"},
			},
		}
		res, err := adp.Send(ctx, srv.Client(), OutboundParams{Target: "wx_u1", Card: unsignedCard})
		if err != nil || !res.OK || res.Rendered == nil {
			t.Fatalf("wechat-clawbot Send failed: (%+v, %v)", res, err)
		}
		if gotBody["app_id"] != "cb_app_77" {
			t.Fatalf("expected clawbot app_id in outbound payload, got %+v", gotBody)
		}
		// Verify HMAC signature on FallbackURL matches upstream fdbase:pwa-approval:v1:<id>:<exp>.
		u, err := url.Parse(res.Rendered.FallbackURL)
		if err != nil {
			t.Fatalf("parse signed FallbackURL: %v", err)
		}
		q := u.Query()
		aid, exp, sig := q.Get("aid"), q.Get("exp"), q.Get("sig")
		if aid != "xyz123" || exp == "" || len(sig) != 32 {
			t.Fatalf("invalid signed PWA URL query params: %q", res.Rendered.FallbackURL)
		}
		mac := hmac.New(sha256.New, []byte(pwaSecret))
		mac.Write([]byte("fdbase:pwa-approval:v1:" + aid + ":" + exp))
		wantSig := hex.EncodeToString(mac.Sum(nil)[:16])
		if sig != wantSig {
			t.Fatalf("PWA HMAC sig=%q, want %q", sig, wantSig)
		}

		// Update request MUST fail cleanly with errInvalidOutbound (no "update" capability).
		if _, err := adp.Send(ctx, srv.Client(), OutboundParams{Text: "edit", UpdateMessageID: "cb_99"}); !errors.Is(err, errInvalidOutbound) {
			t.Fatalf("expected errInvalidOutbound for wechat-clawbot update, got %v", err)
		}
	})

	// 6. WhatsApp Cloud rejects explicit update cleanly.
	t.Run("whatsapp_cloud_no_update", func(t *testing.T) {
		adp := &whatsappCloudAdapter{}
		_ = adp.Init(map[string]any{"dry_run": true})
		if _, err := adp.Send(ctx, nil, OutboundParams{Text: "edit", UpdateMessageID: "wamid.1"}); !errors.Is(err, errInvalidOutbound) {
			t.Fatalf("expected errInvalidOutbound for whatsapp-cloud update, got %v", err)
		}
	})

	// 7. Pooled default HTTP client: ensureSafeHTTPClient(nil) MUST return shared singleton (zero Transport leaks).
	c1 := ensureSafeHTTPClient(nil)
	c2 := ensureSafeHTTPClient(nil)
	if c1 == nil || c1 != c2 {
		t.Fatalf("ensureSafeHTTPClient(nil) must return shared pooled singleton client, got %p vs %p", c1, c2)
	}
}
