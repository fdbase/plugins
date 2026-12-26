// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package wirebridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/backcall"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/difypkg"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/runner"
)

const fullE2EPythonPlugin = `import base64
import json
import sys
import threading

write_lock = threading.Lock()
pending_lock = threading.Lock()
pending = {}
seq = 0

def emit(obj):
    with write_lock:
        sys.stdout.write(json.dumps(obj) + "\n")
        sys.stdout.flush()

def backcall(session_id, btype, payload):
    global seq
    with pending_lock:
        seq += 1
        rid = f"r-{seq}"
        ev = threading.Event()
        box = {"resps": [], "errs": []}
        pending[rid] = (ev, box)
    emit({
        "session_id": session_id,
        "event": "session",
        "data": {"type": "invoke", "data": {"type": btype, "backwards_request_id": rid, "request": payload}},
    })
    if not ev.wait(timeout=20):
        raise RuntimeError("backcall timeout")
    if box["errs"]:
        raise RuntimeError(box["errs"][0])
    return box["resps"]

def handle(sid, data):
    try:
        action = data.get("action", "")
        tool = data.get("tool", "")
        params = data.get("tool_parameters") or {}
        creds = data.get("credentials") or {}

        if action == "fetch_parameter_options":
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {
                "options": [{"label": "General", "value": "C001"}, {"label": "Alerts", "value": "C002"}]
            }}})
        elif action == "subscribe_trigger":
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {"subscribed": True}}})
        elif action == "unsubscribe_trigger":
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {"unsubscribed": True}}})
        elif action == "dispatch_trigger_event":
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {
                "events": [{"event_type": "raw.issue.opened", "dedupe_key": "gh-101", "payload": {"number": 101}}],
                "next_cursor": {"last_id": "101"},
            }}})
        elif tool == "oauth_call":
            if "client_secret" in creds or "refresh_token" in creds:
                raise RuntimeError("FORBIDDEN_SECRET_LEAKED")
            if creds.get("access_token") != "fresh-token-v2":
                emit({"session_id": sid, "event": "session", "data": {"type": "error", "data": {
                    "message": "401 Unauthorized: token_expired", "error_type": "UnauthorizedError", "args": {"status_code": 401}
                }}})
                return
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {
                "type": "text", "message": {"text": "oauth-ok:fresh-token-v2"}
            }}})
        elif tool == "llm_summarize":
            resps = backcall(sid, "llm", {
                "provider": "openai",
                "model": "gpt-4o-mini",
                "mode": "chat",
                "prompt_messages": [{"role": "user", "content": params.get("text", "")}],
            })
            answer = resps[0]["delta"]["message"]["content"]
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {
                "type": "text", "message": {"text": answer}
            }}})
        elif tool == "upload_both":
            small = backcall(sid, "upload_file", {
                "filename": "tiny.txt",
                "mimetype": "text/plain",
                "content_b64": base64.b64encode(b"tiny-data").decode("ascii"),
            })[0]
            big_bytes = b"B" * (4 * 1024 * 1024 + 512)
            large = backcall(sid, "upload_file", {
                "filename": "large.bin",
                "mimetype": "application/octet-stream",
                "content_b64": base64.b64encode(big_bytes).decode("ascii"),
            })[0]
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {
                "type": "json", "message": {"json_object": {"small": small, "large": large}}
            }}})
        emit({"session_id": sid, "event": "session", "data": {"type": "end", "data": {}}})
    except Exception as exc:
        emit({"session_id": sid, "event": "session", "data": {"type": "error", "data": {"message": str(exc), "error_type": "RuntimeError"}}})

emit({"session_id": "", "event": "heartbeat", "data": {}})
for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    msg = json.loads(raw)
    ev = msg.get("event")
    sid = msg.get("session_id", "")
    data = msg.get("data") or {}
    if ev == "request":
        threading.Thread(target=handle, args=(sid, data), daemon=True).start()
    elif ev == "backwards_response":
        rid = data.get("backwards_request_id", "")
        with pending_lock:
            pair = pending.get(rid)
        if pair:
            e, box = pair
            if data.get("event") == "response":
                box["resps"].append(data.get("data"))
            elif data.get("event") == "error":
                box["errs"].append(data.get("message", "err"))
            elif data.get("event") == "end":
                e.set()
`

func writeE2EPluginPackage(t *testing.T) (*difypkg.Package, string) {
	t.Helper()
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		full := filepath.Join(dir, rel)
		_ = os.MkdirAll(filepath.Dir(full), 0o750)
		if err := os.WriteFile(full, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("main.py", fullE2EPythonPlugin)
	mustWrite("manifest.yaml", `author: langgenius
name: e2e_suite
version: 0.1.0
type: plugin
meta:
  version: 0.0.1
  runner:
    language: python
    version: "3.12"
    entrypoint: main
resource:
  memory: 1048576
  permission:
    storage:
      enabled: true
      size: 1048576
    model:
      enabled: true
      llm: true
plugins:
  tools:
    - provider/suite.yaml
  triggers:
    - provider/tr.yaml
`)
	mustWrite("provider/suite.yaml", `identity:
  name: suite
  label: { en_US: E2E Suite }
tools:
  - tools/oauth_call.yaml
  - tools/llm_summarize.yaml
  - tools/upload_both.yaml
`)
	mustWrite("tools/oauth_call.yaml", `identity: { name: oauth_call, label: { en_US: OAuth Call } }
description: { llm: Test OAuth 401 refresh }
parameters:
  - name: channel
    type: dynamic-select
    required: false
`)
	mustWrite("tools/llm_summarize.yaml", `identity: { name: llm_summarize, label: { en_US: LLM Summarize } }
description: { llm: Test LLM backcall }
parameters:
  - name: text
    type: string
    required: true
`)
	mustWrite("tools/upload_both.yaml", `identity: { name: upload_both, label: { en_US: Upload Both } }
description: { llm: Test small and large file uploads }
parameters: []
`)
	mustWrite("provider/tr.yaml", `identity: { name: gh_tr, label: { en_US: GH Trigger } }
events:
  - events/issue.yaml
`)
	mustWrite("events/issue.yaml", `identity: { name: issue_opened, label: { en_US: Issue Opened } }
description: { en_US: Issue opened event }
`)

	pkg, err := difypkg.ParseDir(dir)
	if err != nil {
		t.Fatalf("ParseDir: %v", err)
	}
	return pkg, dir
}

func TestWireBridgeFullDuplexReverseWSAndPythonE2E(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}

	pkg, pluginDir := writeE2EPluginPackage(t)

	var presignedBody []byte
	var presignedMu sync.Mutex
	putSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		presignedMu.Lock()
		presignedBody = b
		presignedMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer putSrv.Close()

	var (
		emittedEvents []EventEmitParams
		emittedMu     sync.Mutex
		refreshCalls  atomic.Int32
		hostMethods   []string
		methodsMu     sync.Mutex
		registeredCh  = make(chan struct{})
		regOnce       sync.Once
		serverConnCh  = make(chan *websocket.Conn, 1)
	)

	// Mock FDBase ext/wire v2 Host Reverse WS server handling full-duplex RPCs.
	hostWS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPluginToken) != "test-wire-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn.SetReadLimit(DefaultMaxFrameSize)
		serverConnCh <- conn
		<-r.Context().Done()
	}))
	defer hostWS.Close()

	var bridge *Bridge
	bc := backcall.NewBridge(
		testCallerFunc(func(ctx context.Context, method string, params any, result any) error {
			return bridge.CallHost(ctx, method, params, result)
		}),
		func(pluginID string) *difypkg.PermissionSpec {
			return bridge.PermissionForPlugin(pluginID)
		},
		backcall.WithUploadHTTPClient(putSrv.Client()),
	)

	pool := runner.NewPool(runner.PoolConfig{
		MaxWarmPlugins: 4,
		IdleTTL:        10 * time.Second,
		Backcall:       bc,
	})
	defer pool.Close()

	_ = pool.RegisterPlugin(runner.PluginRuntimeSpec{
		PluginID:     pkg.Manifest.PluginID(),
		WorkDir:      pluginDir,
		PythonBinary: py,
		ScriptArgs:   []string{"main.py"},
	})

	bridge = NewBridge(Config{
		Slug:      "ext-dify-runtime",
		Version:   "0.1.0",
		Transport: "reverse_ws",
		Pool:      pool,
		Backcall:  bc,
	})
	bridge.RegisterPackage(pkg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(hostWS.URL, "http")
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- bridge.RunReverseWS(ctx, wsURL, "test-wire-token")
	}()

	var srvConn *websocket.Conn
	select {
	case srvConn = <-serverConnCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Reverse WS connection")
	}

	// Host-side multiplexer reading plugin->host RPCs and dispatching host->plugin RPCs.
	var srvWriteMu sync.Mutex
	var srvPendingMu sync.Mutex
	srvPending := map[uint64]chan Frame{}
	var srvSeq atomic.Uint64

	callPlugin := func(method string, params any) Frame {
		id := srvSeq.Add(1)
		rawP, _ := json.Marshal(params)
		ch := make(chan Frame, 1)
		srvPendingMu.Lock()
		srvPending[id] = ch
		srvPendingMu.Unlock()

		f := Frame{JSONRPC: JSONRPCVersion, ID: id, Method: method, Params: rawP}
		raw, _ := json.Marshal(f)
		srvWriteMu.Lock()
		err := srvConn.Write(ctx, websocket.MessageText, raw)
		srvWriteMu.Unlock()
		if err != nil {
			t.Fatalf("host write %s: %v", method, err)
		}
		select {
		case resp := <-ch:
			return resp
		case <-time.After(15 * time.Second):
			t.Fatalf("host call %s timed out", method)
			return Frame{}
		}
	}

	go func() {
		for {
			_, raw, err := srvConn.Read(ctx)
			if err != nil {
				return
			}
			var f Frame
			if json.Unmarshal(raw, &f) != nil {
				continue
			}
			if f.Method == "" && f.ID != 0 {
				srvPendingMu.Lock()
				ch, ok := srvPending[f.ID]
				delete(srvPending, f.ID)
				srvPendingMu.Unlock()
				if ok {
					ch <- f
				}
				continue
			}
			// Handle Plugin -> Host RPCs
			methodsMu.Lock()
			hostMethods = append(hostMethods, f.Method)
			methodsMu.Unlock()

			var resObj any
			switch f.Method {
			case MethodPluginRegister:
				resObj = RegisterResult{Accepted: true, PluginSlug: "ext-dify-runtime", ProtocolVersion: WireProtocolVersion}
				regOnce.Do(func() { close(registeredCh) })
			case backcall.MethodHostLLMInvoke:
				resObj = map[string]any{"model": "gpt-4o-mini", "content": "summary:ok-from-host-llm"}
			case backcall.MethodHostFileUploadInline:
				resObj = map[string]any{"uri": "fdb://blobs/inline-tiny", "url": "fdb://blobs/inline-tiny"}
			case backcall.MethodHostFilePresignUpload:
				resObj = map[string]any{"upload_id": "up-large", "upload_url": putSrv.URL + "/put", "method": "PUT"}
			case backcall.MethodHostFileCommit:
				resObj = map[string]any{"uri": "fdb://blobs/large-committed", "url": "fdb://blobs/large-committed"}
			case backcall.MethodHostCredentialRefresh:
				refreshCalls.Add(1)
				resObj = map[string]any{"access_token": "fresh-token-v2", "token_field": "access_token", "expires_at": "2026-12-31T00:00:00Z"}
			case MethodEventEmit:
				var ev EventEmitParams
				_ = json.Unmarshal(f.Params, &ev)
				emittedMu.Lock()
				emittedEvents = append(emittedEvents, ev)
				emittedMu.Unlock()
				resObj = map[string]any{"accepted": true}
			default:
				resObj = map[string]any{"ok": true}
			}
			resBytes, _ := json.Marshal(resObj)
			reply, _ := json.Marshal(Frame{JSONRPC: JSONRPCVersion, ID: f.ID, Result: resBytes})
			srvWriteMu.Lock()
			_ = srvConn.Write(ctx, websocket.MessageText, reply)
			srvWriteMu.Unlock()
		}
	}()

	select {
	case <-registeredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("plugin.register handshake timed out")
	}

	// 1. tool.list
	listResp := callPlugin(MethodToolList, map[string]any{})
	var listOut ToolListResult
	if err := json.Unmarshal(listResp.Result, &listOut); err != nil || len(listOut.Tools) != 3 {
		t.Fatalf("tool.list failed: err=%v tools=%d", err, len(listOut.Tools))
	}

	// 2. tool.options
	optResp := callPlugin(MethodToolOptions, ToolOptionsParams{
		ToolName:  "dify__suite__oauth_call",
		FieldName: "channel",
	})
	var optOut ToolOptionsResult
	if err := json.Unmarshal(optResp.Result, &optOut); err != nil || len(optOut.Options) != 2 {
		t.Fatalf("tool.options failed: err=%v out=%+v", err, optOut)
	}

	// 3. OAuth2 401 refresh E2E (also verifies client_secret/refresh_token stripped!)
	oauthResp := callPlugin(MethodToolInvoke, ToolInvokeParams{
		ToolName:       "dify__suite__oauth_call",
		CredentialID:   "cred-1",
		CredentialSlot: "default",
		RunToken:       "rt-oauth",
		Credentials: map[string]any{
			"access_token":  "expired-token",
			"client_secret": "must-not-enter-python",
			"refresh_token": "must-not-enter-python",
		},
	})
	var oauthOut ToolInvokeResult
	_ = json.Unmarshal(oauthResp.Result, &oauthOut)
	if oauthOut.IsError || oauthOut.Content != "oauth-ok:fresh-token-v2" || refreshCalls.Load() != 1 {
		t.Fatalf("OAuth 401 refresh failed: out=%+v refreshCalls=%d", oauthOut, refreshCalls.Load())
	}

	// 4. LLM backcall E2E
	llmResp := callPlugin(MethodToolInvoke, ToolInvokeParams{
		ToolName:  "dify__suite__llm_summarize",
		RunToken:  "rt-llm",
		Arguments: json.RawMessage(`{"text":"hello world"}`),
	})
	var llmOut ToolInvokeResult
	_ = json.Unmarshal(llmResp.Result, &llmOut)
	if llmOut.IsError || llmOut.Content != "summary:ok-from-host-llm" {
		t.Fatalf("LLM backcall failed: %+v", llmOut)
	}

	// 5. File small (inline) + large (>4 MiB presign+PUT+commit) E2E
	fileResp := callPlugin(MethodToolInvoke, ToolInvokeParams{
		ToolName: "dify__suite__upload_both",
		RunToken: "rt-file",
	})
	var fileOut ToolInvokeResult
	_ = json.Unmarshal(fileResp.Result, &fileOut)
	if fileOut.IsError || !strings.Contains(string(fileOut.Data), "fdb://blobs/inline-tiny") || !strings.Contains(string(fileOut.Data), "fdb://blobs/large-committed") {
		t.Fatalf("file split upload failed: %+v data=%s", fileOut, string(fileOut.Data))
	}
	presignedMu.Lock()
	wantLarge := bytes.Repeat([]byte("B"), 4*1024*1024+512)
	if sha256.Sum256(presignedBody) != sha256.Sum256(wantLarge) {
		t.Fatalf("large file presigned PUT payload mismatch: got %d bytes", len(presignedBody))
	}
	presignedMu.Unlock()

	// 6. Trigger enable -> poll -> event.emit -> disable
	enResp := callPlugin(MethodTriggerEnable, TriggerLifecycleParams{
		WorkflowID:  "wf-1",
		TriggerID:   "tr-1",
		TriggerName: "dify__gh_tr__issue_opened",
		WebhookURL:  "https://fdbase.example/wh/1",
	})
	if enResp.Error != nil {
		t.Fatalf("trigger.enable error: %v", enResp.Error)
	}

	pollResp := callPlugin(MethodTriggerPoll, TriggerPollParams{
		WorkflowID:  "wf-1",
		TriggerID:   "tr-1",
		TriggerName: "dify__gh_tr__issue_opened",
		SpaceID:     "sp-1",
	})
	var pollOut TriggerPollResult
	if err := json.Unmarshal(pollResp.Result, &pollOut); err != nil || len(pollOut.Events) != 1 {
		t.Fatalf("trigger.poll failed: err=%v out=%+v", err, pollOut)
	}
	emittedMu.Lock()
	if len(emittedEvents) != 1 || !strings.HasPrefix(emittedEvents[0].EventType, "ext.ext-dify-runtime.") {
		t.Fatalf("expected emitted event with ext.ext-dify-runtime.* prefix, got %+v", emittedEvents)
	}
	emittedMu.Unlock()

	disResp := callPlugin(MethodTriggerDisable, TriggerLifecycleParams{
		WorkflowID: "wf-1",
		TriggerID:  "tr-1",
	})
	if disResp.Error != nil {
		t.Fatalf("trigger.disable error: %v", disResp.Error)
	}

	// 7. HTTP /healthz & /rpc check
	httpSrv := httptest.NewServer(bridge.HTTPHandler())
	defer httpSrv.Close()
	hzResp, err := http.Get(httpSrv.URL + "/healthz")
	if err != nil || hzResp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz failed: err=%v resp=%v", err, hzResp)
	}
	_ = hzResp.Body.Close()

	// 8. UDS length-prefixed framing check over net.Pipe
	c1, c2 := net.Pipe()
	udsCtx, udsCancel := context.WithCancel(context.Background())
	udsDone := make(chan error, 1)
	go func() {
		udsDone <- bridge.ServeUDSConn(udsCtx, c1, false)
	}()
	reqBytes, _ := json.Marshal(Frame{JSONRPC: JSONRPCVersion, ID: 99, Method: MethodHealth})
	if err := writeLengthPrefixedFrame(udsCtx, c2, reqBytes); err != nil {
		t.Fatalf("uds write: %v", err)
	}
	respBytes, err := readLengthPrefixedFrame(udsCtx, c2)
	if err != nil {
		t.Fatalf("uds read: %v", err)
	}
	var udsFrame Frame
	if err := json.Unmarshal(respBytes, &udsFrame); err != nil || udsFrame.ID != 99 || udsFrame.Error != nil {
		t.Fatalf("unexpected uds frame: %+v err=%v", udsFrame, err)
	}
	udsCancel()
	_ = c2.Close()
	<-udsDone

	cancel()
	<-runErrCh

	// Sanity check base64 helper import usage
	_ = base64.StdEncoding
}

type testCallerFunc func(ctx context.Context, method string, params any, result any) error

func (f testCallerFunc) CallHost(ctx context.Context, method string, params any, result any) error {
	return f(ctx, method, params, result)
}

func TestHTTPHandlerTransportGatingAndAuth(t *testing.T) {
	body := `{"jsonrpc":"2.0","id":1,"method":"plugin.health"}`

	// 1. reverse_ws and unix_socket modes must NOT expose /rpc (return 404), while /healthz returns 200.
	for _, tr := range []string{"reverse_ws", "unix_socket"} {
		b := NewBridge(Config{Slug: "ext-dify-runtime", Transport: tr, Token: "secret-tok"})
		srv := httptest.NewServer(b.HTTPHandler())
		hz, err := http.Get(srv.URL + "/healthz")
		if err != nil || hz.StatusCode != http.StatusOK {
			srv.Close()
			t.Fatalf("%s /healthz failed: err=%v resp=%v", tr, err, hz)
		}
		_ = hz.Body.Close()

		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/rpc", strings.NewReader(body))
		req.Header.Set(HeaderPluginToken, "secret-tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			srv.Close()
			t.Fatalf("%s /rpc request error: %v", tr, err)
		}
		_ = resp.Body.Close()
		srv.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s /rpc status = %d, want 404", tr, resp.StatusCode)
		}
	}

	// 2. streamable_http without configured token fails closed with 503.
	bNoTok := NewBridge(Config{Slug: "ext-dify-runtime", Transport: "streamable_http", Token: ""})
	srvNoTok := httptest.NewServer(bNoTok.HTTPHandler())
	defer srvNoTok.Close()
	respNoTok, err := http.Post(srvNoTok.URL+"/rpc", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = respNoTok.Body.Close()
	if respNoTok.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("empty token /rpc status = %d, want 503", respNoTok.StatusCode)
	}

	// 3. streamable_http with configured token rejects missing/wrong token (401) and accepts valid header/Bearer (200).
	bHTTP := NewBridge(Config{Slug: "ext-dify-runtime", Transport: "streamable_http", Token: "top-secret-123"})
	srvHTTP := httptest.NewServer(bHTTP.HTTPHandler())
	defer srvHTTP.Close()

	// Missing token -> 401
	rMiss, _ := http.Post(srvHTTP.URL+"/rpc", "application/json", strings.NewReader(body))
	_ = rMiss.Body.Close()
	if rMiss.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", rMiss.StatusCode)
	}

	// Wrong token -> 401
	reqWrong, _ := http.NewRequest(http.MethodPost, srvHTTP.URL+"/rpc", strings.NewReader(body))
	reqWrong.Header.Set(HeaderPluginToken, "wrong-tok")
	rWrong, _ := http.DefaultClient.Do(reqWrong)
	_ = rWrong.Body.Close()
	if rWrong.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", rWrong.StatusCode)
	}

	// Valid X-FDBase-Plugin-Token -> 200
	reqOK, _ := http.NewRequest(http.MethodPost, srvHTTP.URL+"/rpc", strings.NewReader(body))
	reqOK.Header.Set(HeaderPluginToken, "top-secret-123")
	rOK, err := http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	rawOK, _ := io.ReadAll(rOK.Body)
	_ = rOK.Body.Close()
	if rOK.StatusCode != http.StatusOK || !strings.Contains(string(rawOK), `"healthy":true`) {
		t.Fatalf("valid header /rpc failed: status=%d body=%s", rOK.StatusCode, string(rawOK))
	}

	// Valid Authorization: Bearer -> 200
	reqBearer, _ := http.NewRequest(http.MethodPost, srvHTTP.URL+"/rpc", strings.NewReader(body))
	reqBearer.Header.Set("Authorization", "Bearer top-secret-123")
	rBearer, err := http.DefaultClient.Do(reqBearer)
	if err != nil {
		t.Fatal(err)
	}
	_ = rBearer.Body.Close()
	if rBearer.StatusCode != http.StatusOK {
		t.Fatalf("valid bearer /rpc status = %d, want 200", rBearer.StatusCode)
	}
}

func TestWireBridgeHeartbeatBoundedConcurrencyAndRPCCancel(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}

	slowPlugin := `import json, sys, threading, time
write_lock = threading.Lock()
def emit(obj):
    with write_lock:
        sys.stdout.write(json.dumps(obj) + "\n")
        sys.stdout.flush()
emit({"session_id": "", "event": "heartbeat", "data": {}})
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    msg = json.loads(line)
    if msg.get("event") == "request":
        sid = msg.get("session_id", "")
        data = msg.get("data") or {}
        tool = data.get("tool", "")
        def handle(s, tl):
            if tl == "slow":
                time.sleep(0.08)
                emit({"session_id": s, "event": "session", "data": {"type": "stream", "data": {"type": "text", "message": {"text": "slow-done"}}}})
                emit({"session_id": s, "event": "session", "data": {"type": "end", "data": {}}})
            elif tl == "hang":
                time.sleep(30)
        threading.Thread(target=handle, args=(sid, tool), daemon=True).start()
`
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		full := filepath.Join(dir, rel)
		_ = os.MkdirAll(filepath.Dir(full), 0o750)
		if err := os.WriteFile(full, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("main.py", slowPlugin)
	mustWrite("manifest.yaml", `author: acme
name: conc
version: 0.1.0
type: plugin
meta:
  version: 0.0.1
  runner:
    language: python
    version: "3.12"
    entrypoint: main
plugins:
  tools:
    - provider/conc.yaml
`)
	mustWrite("provider/conc.yaml", `identity:
  name: conc
  label: { en_US: Conc }
tools:
  - tools/slow.yaml
  - tools/hang.yaml
`)
	mustWrite("tools/slow.yaml", `identity: { name: slow, label: { en_US: Slow } }
description: { llm: Slow tool }
parameters: []
`)
	mustWrite("tools/hang.yaml", `identity: { name: hang, label: { en_US: Hang } }
description: { llm: Hang tool }
parameters: []
`)
	pkg, err := difypkg.ParseDir(dir)
	if err != nil {
		t.Fatalf("ParseDir: %v", err)
	}

	pool := runner.NewPool(runner.PoolConfig{MaxWarmPlugins: 2, IdleTTL: 5 * time.Second})
	defer pool.Close()
	_ = pool.RegisterPlugin(runner.PluginRuntimeSpec{
		PluginID:     pkg.Manifest.PluginID(),
		WorkDir:      dir,
		PythonBinary: py,
		ScriptArgs:   []string{"main.py"},
		CancelGrace:  50 * time.Millisecond,
	})

	bridge := NewBridge(Config{
		Slug:              "ext-dify-runtime",
		Version:           "0.1.0",
		Transport:         "reverse_ws",
		HeartbeatInterval: 40 * time.Millisecond,
		MaxConcurrentRPCs: 2,
		Pool:              pool,
	})
	bridge.RegisterPackage(pkg)

	var (
		heartbeats   atomic.Int32
		registeredCh = make(chan struct{})
		regOnce      sync.Once
		srvConnCh    = make(chan *websocket.Conn, 1)
	)
	hostWS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		srvConnCh <- conn
		<-r.Context().Done()
	}))
	defer hostWS.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- bridge.RunReverseWS(ctx, "ws"+strings.TrimPrefix(hostWS.URL, "http"), "tok")
	}()

	srvConn := <-srvConnCh
	var srvWriteMu, srvPendingMu sync.Mutex
	srvPending := map[uint64]chan Frame{}

	sendFrame := func(f Frame) {
		raw, _ := json.Marshal(f)
		srvWriteMu.Lock()
		_ = srvConn.Write(ctx, websocket.MessageText, raw)
		srvWriteMu.Unlock()
	}

	go func() {
		for {
			_, raw, err := srvConn.Read(ctx)
			if err != nil {
				return
			}
			var f Frame
			if json.Unmarshal(raw, &f) != nil {
				continue
			}
			if f.Method == "" && f.ID != 0 {
				srvPendingMu.Lock()
				ch, ok := srvPending[f.ID]
				delete(srvPending, f.ID)
				srvPendingMu.Unlock()
				if ok {
					ch <- f
				}
				continue
			}
			var resObj any = map[string]any{"ok": true}
			switch f.Method {
			case MethodPluginRegister:
				resObj = RegisterResult{Accepted: true, PluginSlug: "ext-dify-runtime", ProtocolVersion: WireProtocolVersion}
				regOnce.Do(func() { close(registeredCh) })
			case MethodPluginHealth:
				heartbeats.Add(1)
			}
			resBytes, _ := json.Marshal(resObj)
			sendFrame(Frame{JSONRPC: JSONRPCVersion, ID: f.ID, Result: resBytes})
		}
	}()

	select {
	case <-registeredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("register timeout")
	}

	// 1. Verify periodic plugin.health heartbeats arrive.
	hbDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(hbDeadline) && heartbeats.Load() < 2 {
		time.Sleep(20 * time.Millisecond)
	}
	if heartbeats.Load() < 2 {
		t.Fatalf("expected >= 2 periodic plugin.health heartbeats, got %d", heartbeats.Load())
	}

	// 2. Verify bounded concurrent RPCs: 6 slow requests with MaxConcurrentRPCs=2 all complete.
	var wg sync.WaitGroup
	for i := uint64(10); i < 16; i++ {
		ch := make(chan Frame, 1)
		srvPendingMu.Lock()
		srvPending[i] = ch
		srvPendingMu.Unlock()
		pBytes, _ := json.Marshal(ToolInvokeParams{ToolName: "dify__conc__slow"})
		sendFrame(Frame{JSONRPC: JSONRPCVersion, ID: i, Method: MethodToolInvoke, Params: pBytes})
		wg.Add(1)
		go func(id uint64, c chan Frame) {
			defer wg.Done()
			select {
			case resp := <-c:
				if resp.Error != nil {
					t.Errorf("rpc %d failed: %v", id, resp.Error)
				}
			case <-time.After(10 * time.Second):
				t.Errorf("rpc %d timed out", id)
			}
		}(i, ch)
	}
	wg.Wait()

	// 3. Verify rpc.cancel aborts a hanging tool invocation promptly and returns CodeCanceled.
	hangCh := make(chan Frame, 1)
	srvPendingMu.Lock()
	srvPending[777] = hangCh
	srvPendingMu.Unlock()
	hangParams, _ := json.Marshal(ToolInvokeParams{ToolName: "dify__conc__hang"})
	sendFrame(Frame{JSONRPC: JSONRPCVersion, ID: 777, Method: MethodToolInvoke, Params: hangParams})

	time.Sleep(100 * time.Millisecond)
	cancelParams, _ := json.Marshal(RPCCancelParams{ID: 777})
	sendFrame(Frame{JSONRPC: JSONRPCVersion, Method: MethodRPCCancel, Params: cancelParams})

	select {
	case resp := <-hangCh:
		if resp.Error == nil || resp.Error.Code != CodeCanceled {
			t.Fatalf("expected CodeCanceled (-32800) after rpc.cancel, got resp=%+v", resp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("hanging RPC was not canceled promptly by rpc.cancel")
	}

	cancel()
	<-runDone
}

func TestWireBridgeStreamableHTTPHostCaller(t *testing.T) {
	var gotMethod string
	var gotToken string
	hostRPC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get(HeaderPluginToken)
		var f Frame
		_ = json.NewDecoder(r.Body).Decode(&f)
		gotMethod = f.Method
		resBytes, _ := json.Marshal(map[string]any{"accepted": true, "event_id": "ev-1"})
		writeHTTPJSONFrame(w, Frame{JSONRPC: JSONRPCVersion, ID: f.ID, Result: resBytes})
	}))
	defer hostRPC.Close()

	b := NewBridge(Config{
		Slug:            "ext-dify-runtime",
		Transport:       "streamable_http",
		HostRPCEndpoint: hostRPC.URL,
		Token:           "http-wire-tok",
	})
	var ack EventEmitResult
	if err := b.CallHost(context.Background(), MethodEventEmit, EventEmitParams{EventType: "ext.ext-dify-runtime.ping"}, &ack); err != nil {
		t.Fatalf("streamable_http CallHost failed: %v", err)
	}
	if !ack.Accepted || gotMethod != MethodEventEmit || gotToken != "http-wire-tok" {
		t.Fatalf("unexpected streamable_http host call result: ack=%+v method=%q tok=%q", ack, gotMethod, gotToken)
	}

	// Without HostRPCEndpoint, CallHost returns a clear actionable error.
	bUnwired := NewBridge(Config{Slug: "ext-dify-runtime", Transport: "streamable_http", Token: "tok"})
	if err := bUnwired.CallHost(context.Background(), MethodEventEmit, map[string]any{}, nil); err == nil || !strings.Contains(err.Error(), "streamable_http") {
		t.Fatalf("expected clear streamable_http hostCaller error, got %v", err)
	}
}
