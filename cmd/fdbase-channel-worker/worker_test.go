package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/netsec"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	internalchannelkit "github.com/fdbase/plugins/internal/channelkit"
	"github.com/fdbase/plugins/internal/wireenv"
)

// inMemPipe simulates a full-duplex framed Wire v2 connection between a host harness and a slot client.
type inMemPipe struct {
	c2h chan []byte
	h2c chan []byte

	closeOnce sync.Once
	closed    chan struct{}
}

func newInMemPipe() *inMemPipe {
	return &inMemPipe{
		c2h:    make(chan []byte, 64),
		h2c:    make(chan []byte, 64),
		closed: make(chan struct{}),
	}
}

func (p *inMemPipe) Kind() extsdk.TransportType { return extsdk.TransportUnixSocket }

func (p *inMemPipe) ReadFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.closed:
		return nil, io.EOF
	case b := <-p.h2c:
		return b, nil
	}
}

func (p *inMemPipe) WriteFrame(ctx context.Context, payload []byte) error {
	cp := slices.Clone(payload)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.closed:
		return io.EOF
	case p.c2h <- cp:
		return nil
	}
}

func (p *inMemPipe) Close() error {
	p.closeOnce.Do(func() { close(p.closed) })
	return nil
}

// hostSession drives the host side of one inMemPipe for testing wireclient sessions.
type hostSession struct {
	pipe     *inMemPipe
	nextID   atomic.Uint64
	regReady chan wireclient.RegisterParams

	mu       sync.Mutex
	pending  map[uint64]chan wireclient.Frame
	vaultGet func(extsdk.WireHostVaultParams) extsdk.WireHostVaultResult
}

func newHostSession(pipe *inMemPipe) *hostSession {
	hs := &hostSession{
		pipe:     pipe,
		regReady: make(chan wireclient.RegisterParams, 1),
		pending:  make(map[uint64]chan wireclient.Frame),
	}
	go hs.readLoop()
	return hs
}

func (h *hostSession) readLoop() {
	for {
		select {
		case <-h.pipe.closed:
			return
		case raw := <-h.pipe.c2h:
			var f wireclient.Frame
			if err := json.Unmarshal(raw, &f); err != nil {
				continue
			}
			// Outbound request from plugin -> host.
			if f.Method != "" {
				h.handlePluginRequest(f)
				continue
			}
			// Response to a host -> plugin request.
			h.mu.Lock()
			ch := h.pending[f.ID]
			delete(h.pending, f.ID)
			h.mu.Unlock()
			if ch != nil {
				ch <- f
			}
		}
	}
}

func (h *hostSession) handlePluginRequest(f wireclient.Frame) {
	var resp wireclient.Frame
	resp.JSONRPC = wireclient.JSONRPCVersion
	resp.ID = f.ID

	switch f.Method {
	case wireclient.MethodPluginRegister:
		var rp wireclient.RegisterParams
		_ = json.Unmarshal(f.Params, &rp)
		resBytes, _ := json.Marshal(wireclient.RegisterResult{
			Accepted:        true,
			PluginSlug:      rp.PluginSlug,
			ProtocolVersion: wireclient.WireProtocolVersion,
		})
		resp.Result = resBytes
		select {
		case h.regReady <- rp:
		default:
		}
	case wireclient.MethodPluginHealth:
		resBytes, _ := json.Marshal(wireclient.HealthAckResult{OK: true, ReceivedAt: time.Now().UTC()})
		resp.Result = resBytes
	case wireclient.MethodHostVaultGet:
		var vp extsdk.WireHostVaultParams
		_ = json.Unmarshal(f.Params, &vp)
		var vr extsdk.WireHostVaultResult
		if h.vaultGet != nil {
			vr = h.vaultGet(vp)
		}
		resBytes, _ := json.Marshal(vr)
		resp.Result = resBytes
	default:
		resp.Error = &wireclient.RPCError{Code: wireclient.CodeMethodNotFound, Message: "unknown host method: " + f.Method}
	}
	if f.ID == 0 {
		return
	}
	b, _ := json.Marshal(resp)
	select {
	case <-h.pipe.closed:
	case h.pipe.h2c <- b:
	}
}

func (h *hostSession) Call(ctx context.Context, method string, params any) (wireclient.Frame, error) {
	id := h.nextID.Add(1)
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return wireclient.Frame{}, err
		}
		rawParams = b
	}
	ch := make(chan wireclient.Frame, 1)
	h.mu.Lock()
	h.pending[id] = ch
	h.mu.Unlock()

	frameBytes, _ := json.Marshal(wireclient.Frame{
		JSONRPC: wireclient.JSONRPCVersion,
		ID:      id,
		Method:  method,
		Params:  rawParams,
	})
	select {
	case <-ctx.Done():
		return wireclient.Frame{}, ctx.Err()
	case <-h.pipe.closed:
		return wireclient.Frame{}, io.EOF
	case h.pipe.h2c <- frameBytes:
	}

	select {
	case <-ctx.Done():
		return wireclient.Frame{}, ctx.Err()
	case <-h.pipe.closed:
		return wireclient.Frame{}, io.EOF
	case resp := <-ch:
		return resp, nil
	}
}

func (h *hostSession) SendCancel(id uint64, reason string) error {
	p, _ := json.Marshal(wireclient.CancelParams{ID: id, Reason: reason})
	frameBytes, _ := json.Marshal(wireclient.Frame{
		JSONRPC: wireclient.JSONRPCVersion,
		Method:  wireclient.MethodRPCCancel,
		Params:  p,
	})
	select {
	case <-h.pipe.closed:
		return io.EOF
	case h.pipe.h2c <- frameBytes:
		return nil
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSelectChannelSpecsAndFailClosed(t *testing.T) {
	allSpecs, err := SelectChannelSpecs("all")
	if err != nil {
		t.Fatalf("SelectChannelSpecs(all) failed: %v", err)
	}
	if len(allSpecs) != 10 {
		t.Fatalf("expected 10 official channels, got %d", len(allSpecs))
	}

	subSpecs, err := SelectChannelSpecs("channel-slack, channel-telegram")
	if err != nil {
		t.Fatalf("SelectChannelSpecs subset failed: %v", err)
	}
	if len(subSpecs) != 2 || subSpecs[0].Slug != "channel-slack" || subSpecs[1].Slug != "channel-telegram" {
		t.Fatalf("unexpected subset: %+v", subSpecs)
	}

	for _, bad := range []string{"channel-unknown", "channel-slack,channel-bogus", "channel-slack,channel-slack", "channel-slack,", ","} {
		if _, err := SelectChannelSpecs(bad); err == nil {
			t.Fatalf("expected fail-closed error for %q, got nil", bad)
		}
	}
}

func TestCLIVersionAndFailClosedFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := RunCLI(context.Background(), []string{"--version"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "fdbase-channel-worker ") {
		t.Fatalf("unexpected --version result: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := RunCLI(context.Background(), []string{"--plugins=channel-does-not-exist"}, &stdout, &stderr); code != 2 {
		t.Fatalf("expected exit 2 for unknown plugin, got %d (stderr=%q)", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := RunCLI(context.Background(), []string{"--tokens-json=not-json"}, &stdout, &stderr); code != 2 {
		t.Fatalf("expected exit 2 for invalid --tokens-json, got %d", code)
	}
}

func TestChannelSlotDefaultsTokensAndEgressIsolation(t *testing.T) {
	worker, err := NewMultiplexWorker(WorkerConfig{
		Version:    "0.12.0",
		Plugins:    "channel-slack,channel-telegram",
		Transport:  wireenv.TransportUnixSocket,
		SocketPath: "/tmp/fdbase-wire-test.sock",
		Token:      "default-tok",
		TokensJSON: `{"channel-telegram":"tg-only-tok"}`,
	})
	if err != nil {
		t.Fatalf("NewMultiplexWorker failed: %v", err)
	}
	defer worker.Close()

	slackSlot, ok := worker.Slot("channel-slack")
	if !ok {
		t.Fatal("missing channel-slack slot")
	}
	tgSlot, ok := worker.Slot("channel-telegram")
	if !ok {
		t.Fatal("missing channel-telegram slot")
	}

	// Verify wireclient.DefaultConfig reconnect invariant and per-slug token isolation.
	if !slackSlot.WireConfig.Reconnect || !tgSlot.WireConfig.Reconnect {
		t.Fatalf("expected Reconnect=true from wireclient.DefaultConfig, got slack=%v tg=%v",
			slackSlot.WireConfig.Reconnect, tgSlot.WireConfig.Reconnect)
	}
	if slackSlot.WireConfig.Token != "default-tok" {
		t.Fatalf("expected slack token default-tok, got %q", slackSlot.WireConfig.Token)
	}
	if tgSlot.WireConfig.Token != "tg-only-tok" {
		t.Fatalf("expected telegram token tg-only-tok, got %q", tgSlot.WireConfig.Token)
	}

	// Verify per-slot egressDomains isolation and SSRF hardening.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Telegram slot MUST block Slack's domain and IMDS.
	reqToSlack, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://slack.com/api/auth.test", nil)
	if _, err := tgSlot.HTTPClient.Do(reqToSlack); !errors.Is(err, netsec.ErrEgressDenied) {
		t.Fatalf("expected ErrEgressDenied when telegram slot requests slack.com, got %v", err)
	}
	reqToIMDS, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://169.254.169.254/latest/meta-data", nil)
	if _, err := tgSlot.HTTPClient.Do(reqToIMDS); !errors.Is(err, netsec.ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked when telegram slot requests IMDS, got %v", err)
	}

	// Slack slot MUST block Telegram's domain and loopback.
	reqToTG, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.telegram.org/bot123/getMe", nil)
	if _, err := slackSlot.HTTPClient.Do(reqToTG); !errors.Is(err, netsec.ErrEgressDenied) {
		t.Fatalf("expected ErrEgressDenied when slack slot requests api.telegram.org, got %v", err)
	}
	reqToLoopback, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:8080/healthz", nil)
	if _, err := slackSlot.HTTPClient.Do(reqToLoopback); !errors.Is(err, netsec.ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked when slack slot requests loopback, got %v", err)
	}
}

func TestMultiplexChannelPipesIsolatedRoutingAndGracefulDrain(t *testing.T) {
	fixedNow := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)

	pipes := map[string]*inMemPipe{
		"channel-slack":    newInMemPipe(),
		"channel-telegram": newInMemPipe(),
		"channel-feishu":   newInMemPipe(),
	}
	hosts := map[string]*hostSession{
		"channel-slack":    newHostSession(pipes["channel-slack"]),
		"channel-telegram": newHostSession(pipes["channel-telegram"]),
		"channel-feishu":   newHostSession(pipes["channel-feishu"]),
	}
	var vaultHitsOnSpoof atomic.Int32
	hosts["channel-slack"].vaultGet = func(vp extsdk.WireHostVaultParams) extsdk.WireHostVaultResult {
		if vp.OrgID != "org-1" {
			vaultHitsOnSpoof.Add(1)
			return extsdk.WireHostVaultResult{Found: false}
		}
		if vp.Key == "slack_webhook_secret" {
			return extsdk.WireHostVaultResult{Found: true, Key: vp.Key, Value: "transient-vault-webhook-sec"}
		}
		return extsdk.WireHostVaultResult{Found: false}
	}

	// Custom RoundTripper only for verifying secret scrubbing on upstream errors (still uses slack.com allowlisted host).
	ephemeralSlackTok := "xoxb-" + "ephemeral-secret-9999"
	secretErrTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Body:       io.NopCloser(strings.NewReader("upstream rejected Bearer " + ephemeralSlackTok)),
			Header:     make(http.Header),
		}, nil
	})

	worker, err := NewMultiplexWorker(WorkerConfig{
		Version:         "0.12.0",
		Plugins:         "channel-slack,channel-telegram,channel-feishu",
		Transport:       wireenv.TransportUnixSocket,
		SocketPath:      "/tmp/fdbase-chan-mux.sock",
		Token:           "worker-shared-token",
		ShutdownTimeout: 3 * time.Second,
		DryRun:          false,
		Now:             func() time.Time { return fixedNow },
		HTTPTransport:   secretErrTransport,
		DialerFactory: func(slug string) func(ctx context.Context) (wireclient.Transport, error) {
			var dialed atomic.Bool
			return func(ctx context.Context) (wireclient.Transport, error) {
				if dialed.Swap(true) {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return pipes[slug], nil
			}
		},
	})
	if err != nil {
		t.Fatalf("NewMultiplexWorker failed: %v", err)
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- worker.Run(runCtx)
	}()

	// 1. Wait for all 3 slots to complete plugin.register concurrently over their isolated pipes.
	for slug, host := range hosts {
		select {
		case reg := <-host.regReady:
			if reg.PluginSlug != slug {
				t.Fatalf("pipe %s registered wrong slug %q", slug, reg.PluginSlug)
			}
			if reg.Manifest == nil || !slices.Contains(reg.Manifest.Provides, "cap.channel.driver/v1") {
				t.Fatalf("pipe %s missing cap.channel.driver/v1 in manifest", slug)
			}
			spec, _ := LookupChannelSpec(slug)
			if !slices.Equal(reg.Manifest.Permissions.EgressDomains, spec.EgressDomains) {
				t.Fatalf("pipe %s egressDomains=%v, want %v", slug, reg.Manifest.Permissions.EgressDomains, spec.EgressDomains)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s plugin.register", slug)
		}
	}

	callCtx, cancelCall := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelCall()

	// 2. Callback token <= 32B enforcement: 32 bytes passes, 33 bytes fails closed!
	validCard := &extsdk.AbstractCardIR{
		CardID:       "apv_100",
		Title:        "Deploy Approval",
		FallbackText: "Approve deploy #100",
		Actions: []extsdk.CardAction{
			{ID: "approve", Label: "Approve", Style: "primary", CallbackToken: strings.Repeat("a", extsdk.MaxCallbackTokenBytes)},
		},
	}
	res32, err := hosts["channel-slack"].Call(callCtx, MethodChannelRenderCard, map[string]any{"card": validCard})
	if err != nil || res32.Error != nil {
		t.Fatalf("expected 32B callback token to pass, err=%v rpcErr=%v", err, res32.Error)
	}
	var rendered internalchannelkit.RenderCardResult
	if err := json.Unmarshal(res32.Result, &rendered); err != nil {
		t.Fatalf("unmarshal render result: %v", err)
	}
	if rendered.Adapter != "slack" || rendered.MaxCallbackTokenBytes != 32 {
		t.Fatalf("unexpected rendered card: %+v", rendered)
	}

	oversizedCard := &extsdk.AbstractCardIR{
		CardID:       "apv_101",
		Title:        "Deploy Approval",
		FallbackText: "Approve deploy #101",
		Actions: []extsdk.CardAction{
			{ID: "approve", Label: "Approve", CallbackToken: strings.Repeat("b", extsdk.MaxCallbackTokenBytes+1)},
		},
	}
	res33, err := hosts["channel-telegram"].Call(callCtx, MethodChannelSendCard, map[string]any{
		"thread_key": "tg-chat-1",
		"card":       oversizedCard,
	})
	if err != nil {
		t.Fatalf("transport error: %v", err)
	}
	if res33.Error == nil {
		t.Fatalf("expected 33B callback token to fail closed, got result=%s", string(res33.Result))
	}

	// 3. Isolated send_card + update_card on channel-slack; verify channel-feishu remains at 0 requests.
	sendRes, err := hosts["channel-slack"].Call(callCtx, MethodChannelSendCard, map[string]any{
		"thread_key": "C123",
		"card":       validCard,
		"dry_run":    true,
	})
	if err != nil || sendRes.Error != nil {
		t.Fatalf("slack send_card failed: err=%v rpcErr=%v", err, sendRes.Error)
	}
	var sendOut channelSendResponse
	_ = json.Unmarshal(sendRes.Result, &sendOut)
	if !sendOut.OK || sendOut.Slug != "channel-slack" || sendOut.ExternalMessageID == "" {
		t.Fatalf("unexpected slack send_card response: %+v", sendOut)
	}

	updRes, err := hosts["channel-slack"].Call(callCtx, MethodChannelUpdateCard, map[string]any{
		"thread_key":          "C123",
		"external_message_id": sendOut.ExternalMessageID,
		"card":                validCard,
		"dry_run":             true,
	})
	if err != nil || updRes.Error != nil {
		t.Fatalf("slack update_card failed: err=%v rpcErr=%v", err, updRes.Error)
	}
	var updOut channelSendResponse
	_ = json.Unmarshal(updRes.Result, &updOut)
	if !updOut.Updated || updOut.ExternalMessageID != sendOut.ExternalMessageID {
		t.Fatalf("unexpected slack update_card response: %+v", updOut)
	}

	// Verify isolation via plugin.health on channel-feishu vs channel-slack.
	feishuHealth, err := hosts["channel-feishu"].Call(callCtx, wireclient.MethodPluginHealth, nil)
	if err != nil || feishuHealth.Error != nil {
		t.Fatalf("feishu health failed: %v %v", err, feishuHealth.Error)
	}
	var fh extsdk.HealthStatus
	_ = json.Unmarshal(feishuHealth.Result, &fh)
	if fh.Details["slug"] != "channel-feishu" || fh.Details["requests_handled"] != "0" || fh.Details["persistent_state"] != "none" {
		t.Fatalf("channel-feishu isolation violated: %+v", fh.Details)
	}

	// 4. Zero persistent secrets + secret scrubbing on upstream error.
	scrubRes, err := hosts["channel-slack"].Call(callCtx, MethodChannelOutbound, map[string]any{
		"target":       "C123",
		"text":         "hello",
		"endpoint_url": "https://slack.com/api/chat.postMessage",
		"secrets":      map[string]string{"bot_token": ephemeralSlackTok},
	})
	if err != nil {
		t.Fatalf("transport error: %v", err)
	}
	if scrubRes.Error == nil {
		t.Fatal("expected upstream 401 error")
	}
	if strings.Contains(scrubRes.Error.Message, ephemeralSlackTok) {
		t.Fatalf("transient secret leaked into RPC error: %q", scrubRes.Error.Message)
	}

	// 5. http.invoke fail-closed webhook verification using transient host.vault.get secret.
	webhookBody := []byte(`{"type":"event_callback","callback_token":"ok_short_tok"}`)
	ts := strconv.FormatInt(fixedNow.Unix(), 10)
	mac := hmac.New(sha256.New, []byte("transient-vault-webhook-sec"))
	mac.Write([]byte("v0:" + ts + ":"))
	mac.Write(webhookBody)
	slackSig := "v0=" + hex.EncodeToString(mac.Sum(nil))

	whOK, err := hosts["channel-slack"].Call(callCtx, wireclient.MethodHTTPInvoke, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/webhook/slack",
		Principal: extsdk.Principal{
			UserID:    "host-webhook-relay",
			OrgID:     "org-1",
			SpaceSlug: "sp-1",
		},
		Headers: map[string]string{
			"X-Slack-Request-Timestamp":  ts,
			"X-Slack-Signature":          slackSig,
			"X-FDBase-Vault-Webhook-Key": "slack_webhook_secret",
			"X-FDBase-Run-Token":         "rt_1",
		},
		Body: webhookBody,
	})
	if err != nil || whOK.Error != nil {
		t.Fatalf("verified slack webhook failed: %v %v", err, whOK.Error)
	}
	var httpRes wireclient.HTTPInvokeResult
	_ = json.Unmarshal(whOK.Result, &httpRes)
	if httpRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for verified slack webhook, got %d (%s)", httpRes.StatusCode, string(httpRes.Body))
	}

	// Regression: unauthenticated webhook injecting X-FDBase-Transient-Webhook-Secret with attacker-signed HMAC MUST fail closed!
	attackerSecret := "attacker-forged-secret"
	attMac := hmac.New(sha256.New, []byte(attackerSecret))
	attMac.Write([]byte("v0:" + ts + ":"))
	attMac.Write(webhookBody)
	attSig := "v0=" + hex.EncodeToString(attMac.Sum(nil))

	whForgedHeader, err := hosts["channel-slack"].Call(callCtx, wireclient.MethodHTTPInvoke, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/webhook/slack",
		Headers: map[string]string{
			"X-Slack-Request-Timestamp":         ts,
			"X-Slack-Signature":                 attSig,
			"X-FDBase-Transient-Webhook-Secret": attackerSecret,
		},
		Body: webhookBody,
	})
	if err != nil || whForgedHeader.Error != nil {
		t.Fatalf("forged-secret webhook rpc call failed: %v %v", err, whForgedHeader.Error)
	}
	var httpForged wireclient.HTTPInvokeResult
	_ = json.Unmarshal(whForgedHeader.Result, &httpForged)
	if httpForged.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when unauthenticated webhook injects X-FDBase-Transient-Webhook-Secret, got %d (%s)", httpForged.StatusCode, string(httpForged.Body))
	}

	// Regression: unauthenticated webhook spoofing X-FDBase-Org-ID + X-FDBase-Vault-Webhook-Key MUST fail closed with 0 Vault calls!
	whSpoofOrg, err := hosts["channel-slack"].Call(callCtx, wireclient.MethodHTTPInvoke, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/webhook/slack",
		Headers: map[string]string{
			"X-Slack-Request-Timestamp":  ts,
			"X-Slack-Signature":          slackSig,
			"X-FDBase-Org-ID":            "org-victim",
			"X-FDBase-Space-ID":          "sp-victim",
			"X-FDBase-Vault-Webhook-Key": "slack_webhook_secret",
		},
		Body: webhookBody,
	})
	if err != nil || whSpoofOrg.Error != nil {
		t.Fatalf("spoofed-org webhook rpc call failed: %v %v", err, whSpoofOrg.Error)
	}
	var httpSpoof wireclient.HTTPInvokeResult
	_ = json.Unmarshal(whSpoofOrg.Result, &httpSpoof)
	if httpSpoof.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated webhook with spoofed X-FDBase-Org-ID, got %d (%s)", httpSpoof.StatusCode, string(httpSpoof.Body))
	}
	if vaultHitsOnSpoof.Load() != 0 {
		t.Fatalf("expected 0 host.vault.get calls for unauthenticated spoofed webhook, got %d", vaultHitsOnSpoof.Load())
	}

	// Authenticated principal with invalid signature MUST still fail closed with 401.
	whBad, err := hosts["channel-slack"].Call(callCtx, wireclient.MethodHTTPInvoke, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/webhook/slack",
		Principal: extsdk.Principal{OrgID: "org-1", SpaceSlug: "sp-1"},
		Headers:   map[string]string{"X-Slack-Request-Timestamp": ts, "X-Slack-Signature": "v0=deadbeef"},
		Body:      webhookBody,
	})
	if err != nil || whBad.Error != nil {
		t.Fatalf("invalid webhook rpc call failed: %v %v", err, whBad.Error)
	}
	var httpBad wireclient.HTTPInvokeResult
	_ = json.Unmarshal(whBad.Result, &httpBad)
	if httpBad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unverified webhook, got %d", httpBad.StatusCode)
	}

	// 6. rpc.cancel notification aborts an in-flight RPC cleanly.
	feishuSlot, _ := worker.Slot("channel-feishu")
	started := make(chan struct{})
	canceled := make(chan struct{})
	feishuSlot.Client.HandleMethod("test.slow_op", func(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return nil, ctx.Err()
	})

	slowDone := make(chan wireclient.Frame, 1)
	go func() {
		f, _ := hosts["channel-feishu"].Call(callCtx, "test.slow_op", nil)
		slowDone <- f
	}()
	<-started
	slowID := hosts["channel-feishu"].nextID.Load()
	if err := hosts["channel-feishu"].SendCancel(slowID, "client_timeout"); err != nil {
		t.Fatalf("SendCancel failed: %v", err)
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for rpc.cancel to abort in-flight handler")
	}
	select {
	case resp := <-slowDone:
		if resp.Error == nil || resp.Error.Code != wireclient.CodeCanceled {
			t.Fatalf("expected rpc.cancel CodeCanceled, got %+v", resp.Error)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for canceled RPC response")
	}

	// 7. Graceful drain on ctx cancel completes cleanly within ShutdownTimeout.
	cancelRun()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("expected clean graceful drain, got error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not drain within timeout")
	}

	// Verify every slot reports stopped state after drain.
	for _, sl := range worker.Slots() {
		raw, rpcErr := sl.Client.Dispatch(context.Background(), wireclient.MethodPluginHealth, nil)
		if rpcErr != nil {
			t.Fatalf("health dispatch after close failed: %v", rpcErr)
		}
		var hs extsdk.HealthStatus
		_ = json.Unmarshal(raw, &hs)
		if hs.Healthy || hs.State != "stopped" {
			t.Fatalf("expected slot %s stopped after drain, got %+v", sl.Spec.Slug, hs)
		}
	}
}

func TestChannelWorkerAll10ManifestsValid(t *testing.T) {
	worker, err := NewMultiplexWorker(WorkerConfig{
		Version:   "0.12.0",
		Plugins:   "all",
		Transport: wireenv.TransportReverseWS,
		Endpoint:  wireenv.DefaultEndpoint,
	})
	if err != nil {
		t.Fatalf("NewMultiplexWorker(all) failed: %v", err)
	}
	defer worker.Close()

	if got := len(worker.Slots()); got != 10 {
		t.Fatalf("expected 10 slots for --plugins=all, got %d", got)
	}
	for _, sl := range worker.Slots() {
		if err := sl.Manifest.Validate(); err != nil {
			t.Fatalf("manifest invalid for %s: %v", sl.Spec.Slug, err)
		}
		if len(sl.EgressDomains) == 0 {
			t.Fatalf("expected non-empty egressDomains for %s", sl.Spec.Slug)
		}
		if !sl.WireConfig.Reconnect {
			t.Fatalf("expected Reconnect=true for %s", sl.Spec.Slug)
		}
		// Ensure each slot's health reports its exact slug and no cross-slot leakage.
		raw, rpcErr := sl.Client.Dispatch(context.Background(), wireclient.MethodPluginHealth, nil)
		if rpcErr != nil {
			t.Fatalf("health failed for %s: %v", sl.Spec.Slug, rpcErr)
		}
		var hs extsdk.HealthStatus
		_ = json.Unmarshal(raw, &hs)
		if hs.Details["slug"] != sl.Spec.Slug {
			t.Fatalf("expected health slug %s, got %s", sl.Spec.Slug, hs.Details["slug"])
		}
	}
}
