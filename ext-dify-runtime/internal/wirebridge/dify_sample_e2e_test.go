// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package wirebridge

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/backcall"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/difypkg"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/runner"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/venv"
)

// authenticDifySampleWorker implements an offline-deterministic Python 3 worker
// matching the real langgenius/dify-official-plugins package layout (manifest.yaml,
// provider/*.yaml, tools/*.yaml, events/*.yaml, datasources/*.yaml, main.py) and
// the dify_plugin NDJSON stdin/stdout protocol with full-duplex backwards invocations.
const authenticDifySampleWorker = `import base64
import json
import os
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
        rid = f"sample-bc-{seq}"
        ev = threading.Event()
        box = {"resps": [], "errs": []}
        pending[rid] = (ev, box)
    emit({
        "session_id": session_id,
        "event": "session",
        "data": {
            "type": "invoke",
            "data": {
                "type": btype,
                "backwards_request_id": rid,
                "request": payload,
            },
        },
    })
    if not ev.wait(timeout=20):
        raise RuntimeError(f"backcall {btype} timeout")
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
            search = data.get("search", "")
            opts = [
                {"label": "Engineering", "value": 101, "description": "Core engineering repo"},
                {"label": "Docs", "value": "repo-docs", "description": "Documentation repo"},
            ]
            if search:
                opts = [o for o in opts if search.lower() in o["label"].lower()]
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {
                "options": opts,
                "next_cursor": "cur-2",
                "has_more": True,
            }}})
        elif action == "subscribe_trigger":
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {
                "subscription_id": "sub-github-99",
            }}})
        elif action == "unsubscribe_trigger":
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {
                "unsubscribed": True,
            }}})
        elif action == "dispatch_trigger_event":
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {
                "events": [
                    {
                        "event_type": "github.issue.opened",
                        "dedupe_key": "issue-42",
                        "payload": {"repo": params.get("repo", "fdbase/plugins"), "number": 42},
                    },
                    {
                        "event_type": "github.issue.opened",
                        "dedupe_key": "issue-43",
                        "payload": {"repo": params.get("repo", "fdbase/plugins"), "number": 43},
                    },
                ],
                "next_cursor": {"since_id": 43},
            }}})
        elif action == "invoke_online_document_datasource_get_pages":
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {
                "type": "json",
                "message": {"json_object": {"root_id": params.get("root_id", ""), "pages": ["p1", "p2"]}},
            }}})
        elif tool == "research_and_archive":
            # 1. Verify secret sanitization & proxy env injection
            if "client_secret" in creds or "refresh_token" in creds:
                raise RuntimeError("SECRET_LEAKED_TO_PYTHON")
            if creds.get("access_token") != "tok-refreshed-2":
                emit({"session_id": sid, "event": "session", "data": {"type": "error", "data": {
                    "message": "HTTP 401 Unauthorized: token_expired",
                    "error_type": "UnauthorizedError",
                    "args": {"status_code": 401},
                }}})
                return

            # 2. KV backcall roundtrip (set -> exist -> get -> del)
            key = "last_query"
            query = params.get("query", "fdbase")
            backcall(sid, "storage", {"opt": "set", "key": key, "value": query.encode("utf-8").hex(), "ttl_sec": 300})
            ex = backcall(sid, "storage", {"opt": "exist", "key": key})[0]
            got_hex = backcall(sid, "storage", {"opt": "get", "key": key})[0]["data"]
            got_val = bytes.fromhex(got_hex).decode("utf-8")
            deleted = backcall(sid, "storage", {"opt": "del", "key": key})[0]

            # 3. LLM structured output backcall
            llm_resp = backcall(sid, "llm_structured_output", {
                "provider": "openai",
                "model": "gpt-4o-mini",
                "mode": "chat",
                "prompt_messages": [{"role": "user", "content": f"Summarize {got_val}"}],
                "completion_params": {"max_tokens": 256, "temperature": 0.2},
                "structured_output_schema": {
                    "type": "object",
                    "properties": {"summary": {"type": "string"}},
                    "required": ["summary"],
                },
            })[0]

            # 4. File inline upload backcall (with path + charset mime to test sanitization)
            report_bytes = f"summary:{llm_resp['structured_output']['summary']}".encode("utf-8")
            uploaded = backcall(sid, "upload_file", {
                "filename": "../nested/report.txt",
                "mimetype": "text/plain; charset=utf-8",
                "content_b64": base64.b64encode(report_bytes).decode("ascii"),
            })[0]

            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {
                "type": "text",
                "message": {"text": llm_resp["structured_output"]["summary"]},
            }}})
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {
                "type": "json",
                "message": {"json_object": {
                    "kv_exist": ex.get("data"),
                    "kv_roundtrip": got_val,
                    "kv_deleted": deleted.get("deleted_num"),
                    "llm_model": llm_resp.get("model"),
                    "structured": llm_resp.get("structured_output"),
                    "file_uri": uploaded.get("uri"),
                    "http_proxy": os.environ.get("HTTP_PROXY", ""),
                }},
            }}})

        emit({"session_id": sid, "event": "session", "data": {"type": "end", "data": {}}})
    except Exception as exc:
        emit({"session_id": sid, "event": "session", "data": {"type": "error", "data": {
            "message": str(exc),
            "error_type": "RuntimeError",
        }}})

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

func buildSignedAuthenticDifyPkg(t *testing.T, priv *rsa.PrivateKey) []byte {
	t.Helper()
	files := []struct {
		name    string
		content string
	}{
		{
			name: "manifest.yaml",
			content: `version: 0.2.1
type: plugin
author: langgenius
name: github_research_sample
description:
  en_US: Official-style Dify sample plugin bundling Tool, Trigger, and Datasource.
  zh_Hans: 真实官方结构 Dify 样本插件（含工具、触发器与数据源）。
icon: icon.svg
label:
  en_US: GitHub Research Sample
  zh_Hans: GitHub 调研样本
tags:
  - productivity
  - search
resource:
  memory: 268435456
  permission:
    tool:
      enabled: true
    model:
      enabled: true
      llm: true
      text_embedding: false
    storage:
      enabled: true
      size: 1048576
plugins:
  tools:
    - provider/github_research.yaml
  triggers:
    - provider/github_trigger.yaml
  datasources:
    - provider/github_docs.yaml
meta:
  version: 0.0.1
  arch:
    - amd64
    - arm64
  minimum_dify_version: 1.0.0
  runner:
    language: python
    version: "3.12"
    entrypoint: main
`,
		},
		{
			name:    "requirements.txt",
			content: "dify_plugin>=0.2.0,<1.0.0\nhttpx>=0.27.0\n",
		},
		{
			name:    "_assets/icon.svg",
			content: `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><circle cx="12" cy="12" r="10"/></svg>`,
		},
		{
			name: "provider/github_research.yaml",
			content: `identity:
  author: langgenius
  name: github_research
  label:
    en_US: GitHub Research
    zh_Hans: GitHub 调研
  description:
    en_US: Research repositories and archive summaries
  icon: icon.svg
  tags:
    - productivity
credentials_for_provider:
  access_token:
    type: secret-input
    required: true
    label:
      en_US: Access Token
oauth_schema:
  client_schema:
    - name: client_id
      type: text-input
      required: true
    - name: client_secret
      type: secret-input
      required: true
  credentials_schema:
    - name: access_token
      type: secret-input
      required: true
tools:
  - tools/research_and_archive.yaml
extra:
  python:
    source: provider/github_research.py
`,
		},
		{
			name: "tools/research_and_archive.yaml",
			content: `identity:
  name: research_and_archive
  author: langgenius
  label:
    en_US: Research and Archive
    zh_Hans: 调研并归档
description:
  human:
    en_US: Summarize a topic using host LLM, cache cursor in KV, and archive a report file.
  llm: Summarize a topic via host LLM, store state in KV, and upload a summary artifact.
parameters:
  - name: query
    type: string
    required: true
    form: llm
    label:
      en_US: Query
    human_description:
      en_US: Topic to research
    llm_description: Search or summary query string
  - name: repo_id
    type: dynamic-select
    required: false
    form: form
    label:
      en_US: Repository
output_schema:
  type: object
  properties:
    file_uri:
      type: string
extra:
  python:
    source: tools/research_and_archive.py
`,
		},
		{
			name: "provider/github_trigger.yaml",
			content: `identity:
  author: langgenius
  name: github_trigger
  label:
    en_US: GitHub Trigger
subscription_constructor:
  credentials_schema:
    - name: personal_access_token
      type: secret-input
      required: true
  parameters:
    - name: repo
      type: dynamic-select
      required: true
events:
  - events/issue_opened.yaml
`,
		},
		{
			name: "events/issue_opened.yaml",
			content: `identity:
  name: issue_opened
  label:
    en_US: Issue Opened
description:
  en_US: Triggered when a new GitHub issue is opened
parameters:
  - name: repo
    type: string
    required: true
`,
		},
		{
			name: "provider/github_docs.yaml",
			content: `identity:
  author: langgenius
  name: github_docs
  label:
    en_US: GitHub Docs
credentials_schema:
  - name: api_token
    type: secret-input
    required: true
datasources:
  - datasources/repo_pages.yaml
`,
		},
		{
			name: "datasources/repo_pages.yaml",
			content: `identity:
  name: repo_pages
  label:
    en_US: Repository Pages
description:
  en_US: Read documentation pages from a repository
parameters:
  - name: root_id
    type: string
    required: true
`,
		},
		{
			name:    "main.py",
			content: authenticDifySampleWorker,
		},
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	h := sha256.New()
	for _, f := range files {
		hdr := &zip.FileHeader{Name: f.name, Method: zip.Deflate}
		hdr.SetMode(0o644)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("create entry %q: %v", f.name, err)
		}
		if _, err := w.Write([]byte(f.content)); err != nil {
			t.Fatalf("write entry %q: %v", f.name, err)
		}
		fh := sha256.Sum256([]byte(f.content))
		h.Write([]byte(f.name))
		h.Write([]byte{0})
		h.Write(fh[:])
	}
	if priv != nil {
		ts := time.Now().Unix()
		h.Write([]byte(strconv.FormatInt(ts, 10)))
		sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, h.Sum(nil))
		if err != nil {
			t.Fatalf("sign difypkg: %v", err)
		}
		comment, _ := json.Marshal(map[string]any{
			"signature": base64.StdEncoding.EncodeToString(sig),
			"time":      ts,
		})
		if err := zw.SetComment(string(comment)); err != nil {
			t.Fatalf("set zip comment: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

// TestAuthenticDifyPkgOfflineE2EAndWireV2ContractParity runs the complete offline lifecycle:
// RSA-signed .difypkg ZIP unpack -> manifest/provider/tool/trigger/datasource YAML parse ->
// air-gapped uv venv policy/command verification -> Python 3 worker NDJSON full-duplex bridge ->
// strict FDBase Phase 2 Wire v2 Host simulator verifying exact method names, payload schemas,
// ManifestV2 permissions/events.emits, KV/File/LLM backcalls, OAuth2 force_refresh, and triggers.
func TestAuthenticDifyPkgOfflineE2EAndWireV2ContractParity(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}

	// 1. Build & RSA-verify unpack an authentic official-structure .difypkg archive.
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pkgBytes := buildSignedAuthenticDifyPkg(t, privKey)
	unpackDir := filepath.Join(t.TempDir(), "unpacked")
	pkg, err := difypkg.UnpackAndParse(pkgBytes, unpackDir, difypkg.UnpackOptions{
		RequireSignature: true,
		PublicKeys:       []*rsa.PublicKey{&privKey.PublicKey},
	})
	if err != nil {
		t.Fatalf("UnpackAndParse signed .difypkg failed: %v", err)
	}

	// Verify parsed tools (1 tool + 1 datasource) and triggers (1 trigger event).
	if len(pkg.ToolSpecs()) != 2 || len(pkg.TriggerSpecs()) != 1 {
		t.Fatalf("unexpected specs: tools=%d triggers=%d", len(pkg.ToolSpecs()), len(pkg.TriggerSpecs()))
	}

	// 2. Verify air-gapped offline uv venv policy & command planning against unpacked package.
	wheelhouse := t.TempDir()
	vm, err := venv.NewManager(venv.Config{
		DataDir:       t.TempDir(),
		WheelhouseDir: wheelhouse,
		BlockURLDeps:  true,
	})
	if err != nil {
		t.Fatalf("venv.NewManager: %v", err)
	}
	if !vm.IsOffline() {
		t.Fatal("expected offline mode when wheelhouse dir is set")
	}
	if err := vm.CheckDependencyPolicy(unpackDir); err != nil {
		t.Fatalf("CheckDependencyPolicy failed: %v", err)
	}
	cmds := vm.PlanCommands(unpackDir)
	if len(cmds) != 2 || !strings.Contains(strings.Join(cmds[1], " "), "--offline --no-index --find-links "+wheelhouse) {
		t.Fatalf("expected offline wheelhouse pip install plan, got %v", cmds)
	}

	// 3. Load real embedded ManifestV2 from ext-dify-runtime/fdbase-extension.json.
	manifestRaw, err := os.ReadFile(filepath.Join("..", "..", "fdbase-extension.json"))
	if err != nil {
		t.Fatalf("read fdbase-extension.json: %v", err)
	}
	manifestV2, err := extsdk.ParseManifestV2(manifestRaw)
	if err != nil {
		t.Fatalf("ParseManifestV2: %v", err)
	}

	// 4. Spin up strict FDBase Phase 2 Wire v2 Host Reverse WS simulator enforcing host_rpc.go contracts.
	var (
		mu              sync.Mutex
		registeredMeta  RegisterParams
		kvStore         = map[string]string{}
		emittedEvents   []EventEmitParams
		llmLastParams   backcall.HostLLMInvokeParams
		fileLastParams  backcall.HostFileUploadInlineParams
		refreshLastReq  backcall.HostCredentialRefreshParams
		refreshCount    atomic.Int32
		registeredCh    = make(chan struct{})
		regOnce         sync.Once
		serverConnCh    = make(chan *websocket.Conn, 1)
	)

	hostWS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPluginToken) != "phase2-secret-tok" {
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
	)

	pool := runner.NewPool(runner.PoolConfig{
		MaxWarmPlugins: 2,
		IdleTTL:        5 * time.Second,
		Proxy: runner.ProxyConfig{
			HTTPProxy:  "http://127.0.0.1:3128",
			HTTPSProxy: "http://127.0.0.1:3128",
			NoProxy:    "localhost,127.0.0.1",
		},
		Backcall: bc,
	})
	defer pool.Close()

	if err := pool.RegisterPlugin(runner.PluginRuntimeSpec{
		PluginID:     pkg.Manifest.PluginID(),
		WorkDir:      unpackDir,
		PythonBinary: py,
		ScriptArgs:   []string{"main.py"},
	}); err != nil {
		t.Fatalf("RegisterPlugin: %v", err)
	}

	bridge = NewBridge(Config{
		Slug:      manifestV2.Slug,
		Version:   manifestV2.Version,
		Transport: "reverse_ws",
		Manifest:  manifestV2,
		Pool:      pool,
		Backcall:  bc,
	})
	bridge.RegisterPackage(pkg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(hostWS.URL, "http")
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- bridge.RunReverseWS(ctx, wsURL, "phase2-secret-tok")
	}()

	var srvConn *websocket.Conn
	select {
	case srvConn = <-serverConnCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Reverse WS connection")
	}

	var srvWriteMu, srvPendingMu sync.Mutex
	srvPending := map[uint64]chan Frame{}
	var srvSeq atomic.Uint64

	callPlugin := func(method string, params any) Frame {
		id := srvSeq.Add(1)
		rawP, _ := json.Marshal(params)
		ch := make(chan Frame, 1)
		srvPendingMu.Lock()
		srvPending[id] = ch
		srvPendingMu.Unlock()

		raw, _ := json.Marshal(Frame{JSONRPC: JSONRPCVersion, ID: id, Method: method, Params: rawP})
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

			var resObj any
			var rpcErr *RPCError

			switch f.Method {
			case MethodPluginRegister:
				var rp RegisterParams
				if err := json.Unmarshal(f.Params, &rp); err != nil {
					rpcErr = &RPCError{Code: CodeInvalidParams, Message: err.Error()}
				} else if rp.Manifest == nil || rp.Manifest.Validate() != nil {
					rpcErr = &RPCError{Code: CodeInvalidParams, Message: "invalid manifest v2"}
				} else {
					mu.Lock()
					registeredMeta = rp
					mu.Unlock()
					resObj = RegisterResult{Accepted: true, PluginSlug: rp.PluginSlug, ProtocolVersion: WireProtocolVersion}
					regOnce.Do(func() { close(registeredCh) })
				}

			case backcall.MethodHostKVSet:
				var p backcall.HostKVParams
				_ = json.Unmarshal(f.Params, &p)
				if p.RunToken == "" || p.Key == "" || len(p.ScopeKey) > backcall.MaxKVScopeKeyLen || strings.Contains(p.ScopeKey, "..") {
					rpcErr = &RPCError{Code: CodeInvalidParams, Message: "invalid kv set params"}
				} else {
					mu.Lock()
					kvStore[p.ScopeKey+":"+p.Key] = p.ValueB64
					mu.Unlock()
					now := time.Now().UTC()
					resObj = backcall.HostKVResult{Found: true, Key: p.Key, SizeBytes: len(p.ValueB64), UpdatedAt: &now}
				}

			case backcall.MethodHostKVGet:
				var p backcall.HostKVParams
				_ = json.Unmarshal(f.Params, &p)
				mu.Lock()
				val, ok := kvStore[p.ScopeKey+":"+p.Key]
				mu.Unlock()
				now := time.Now().UTC()
				resObj = backcall.HostKVResult{Found: ok, Key: p.Key, ValueB64: val, UpdatedAt: &now}

			case backcall.MethodHostKVDelete:
				var p backcall.HostKVParams
				_ = json.Unmarshal(f.Params, &p)
				mu.Lock()
				_, ok := kvStore[p.ScopeKey+":"+p.Key]
				delete(kvStore, p.ScopeKey+":"+p.Key)
				mu.Unlock()
				resObj = backcall.HostKVResult{Deleted: ok, Key: p.Key}

			case backcall.MethodHostLLMInvoke:
				var p backcall.HostLLMInvokeParams
				_ = json.Unmarshal(f.Params, &p)
				// Enforce HostRPCGateway.pluginHasLLMPermission check!
				mu.Lock()
				hasLLM := false
				if registeredMeta.Manifest != nil {
					for _, s := range registeredMeta.Manifest.Permissions.Scopes {
						if s == "model:llm" || s == "host:llm" {
							hasLLM = true
						}
					}
				}
				llmLastParams = p
				mu.Unlock()
				if !hasLLM {
					rpcErr = &RPCError{Code: CodeInvalidRequest, Message: "plugin lacks model:llm declaration"}
				} else if p.RunToken == "" || len(p.Messages) == 0 {
					rpcErr = &RPCError{Code: CodeInvalidParams, Message: "invalid host.llm.invoke params"}
				} else {
					// Return exact WireHostLLMInvokeResult shape (no top-level model/structured_output)
					resObj = backcall.HostLLMInvokeResult{
						Content:      `{"summary":"archived-report-for-fdbase-phase2"}`,
						FinishReason: "stop",
						Usage: backcall.HostLLMUsage{
							PromptTokens:     12,
							CompletionTokens: 8,
							TotalTokens:      20,
							Model:            "gpt-4o-mini-2026",
							ProviderSlug:     "openai",
						},
					}
				}

			case backcall.MethodHostFileUploadInline:
				var p backcall.HostFileUploadInlineParams
				_ = json.Unmarshal(f.Params, &p)
				// Enforce strict ValidateWireFilename & ValidateWireMimeType semantics!
				if strings.ContainsAny(p.Filename, `/\`) || strings.Contains(p.Filename, "..") {
					rpcErr = &RPCError{Code: CodeInvalidParams, Message: "invalid filename"}
				} else if strings.Contains(p.MimeType, ";") {
					rpcErr = &RPCError{Code: CodeInvalidParams, Message: "invalid mime_type with params"}
				} else {
					rawBytes, decErr := base64.StdEncoding.DecodeString(p.ContentB64)
					sum := sha256.Sum256(rawBytes)
					if decErr != nil || hex.EncodeToString(sum[:]) != p.SHA256 {
						rpcErr = &RPCError{Code: CodeInvalidParams, Message: "sha256 mismatch"}
					} else {
						mu.Lock()
						fileLastParams = p
						mu.Unlock()
						resObj = backcall.HostFileUploadResult{
							URI:       fmt.Sprintf("fdb://%s/ext:ext-dify-runtime/blob/%s", p.SpaceID, p.SHA256),
							BlobKey:   "cas/" + p.SHA256,
							Filename:  p.Filename,
							MimeType:  p.MimeType,
							SizeBytes: int64(len(rawBytes)),
							SHA256:    p.SHA256,
							CreatedAt: time.Now().UTC(),
						}
					}
				}

			case backcall.MethodHostCredentialRefresh:
				var p backcall.HostCredentialRefreshParams
				_ = json.Unmarshal(f.Params, &p)
				mu.Lock()
				refreshLastReq = p
				mu.Unlock()
				refreshCount.Add(1)
				resObj = backcall.CredentialRefreshResult{
					CredentialID: p.CredentialID,
					AccessToken:  "tok-refreshed-2",
					TokenType:    "Bearer",
					ExpiresAt:    time.Now().UTC().Add(time.Hour),
					Scope:        "repo:read",
				}

			case MethodEventEmit:
				var p EventEmitParams
				_ = json.Unmarshal(f.Params, &p)
				// Enforce HostRPCGateway manifest events.emits check!
				mu.Lock()
				allowed := false
				if registeredMeta.Manifest != nil && registeredMeta.Manifest.Events != nil {
					for _, pat := range registeredMeta.Manifest.Events.Emits {
						if extsdk.MatchEventPattern(pat, p.EventType) {
							allowed = true
							break
						}
					}
				}
				if allowed {
					emittedEvents = append(emittedEvents, p)
				}
				mu.Unlock()
				if !allowed {
					rpcErr = &RPCError{Code: CodeInvalidRequest, Message: fmt.Sprintf("event_type %q not in manifest events.emits", p.EventType)}
				} else {
					resObj = EventEmitResult{Accepted: true, EventID: "evt_1", EventType: p.EventType, EmittedAt: time.Now().UTC()}
				}

			default:
				rpcErr = &RPCError{Code: CodeMethodNotFound, Message: "unknown host rpc: " + f.Method}
			}

			respFrame := Frame{JSONRPC: JSONRPCVersion, ID: f.ID, Error: rpcErr}
			if rpcErr == nil {
				respFrame.Result, _ = json.Marshal(resObj)
			}
			reply, _ := json.Marshal(respFrame)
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

	// Verify tool.invoke full loop: 401 -> host.credential.refresh(force_refresh=true) ->
	// host.kv.{set,exist,get,delete} -> host.llm.invoke (structured_output) -> host.file.upload_inline.
	invResp := callPlugin(MethodToolInvoke, ToolInvokeParams{
		ToolName:       "dify__github_research__research_and_archive",
		Arguments:      json.RawMessage(`{"query":"fdbase-phase2"}`),
		CredentialID:   "cred-gh-1",
		CredentialSlot: "oauth",
		RunToken:       "rt-sample-1",
		OrgID:          "org-1",
		SpaceID:        "space-alpha",
		Credentials: map[string]any{
			"access_token":  "tok-expired-1",
			"client_secret": "must-strip-secret",
			"refresh_token": "must-strip-refresh",
		},
	})
	if invResp.Error != nil {
		t.Fatalf("tool.invoke RPC error: %v", invResp.Error)
	}
	var invOut ToolInvokeResult
	if err := json.Unmarshal(invResp.Result, &invOut); err != nil {
		t.Fatalf("unmarshal tool.invoke result: %v", err)
	}
	if invOut.IsError || invOut.Content != "archived-report-for-fdbase-phase2" {
		t.Fatalf("unexpected tool.invoke output: %+v data=%s", invOut, string(invOut.Data))
	}
	if refreshCount.Load() != 1 {
		t.Fatalf("expected 1 OAuth2 refresh call, got %d", refreshCount.Load())
	}

	mu.Lock()
	if !refreshLastReq.ForceRefresh || refreshLastReq.RunToken != "rt-sample-1" {
		t.Fatalf("expected host.credential.refresh force_refresh=true, got %+v", refreshLastReq)
	}
	if !llmLastParams.JSONMode || llmLastParams.MaxTokens != 256 || llmLastParams.Temperature == nil || *llmLastParams.Temperature != 0.2 {
		t.Fatalf("unexpected host.llm.invoke params: %+v", llmLastParams)
	}
	if fileLastParams.Filename != "report.txt" || fileLastParams.MimeType != "text/plain" {
		t.Fatalf("expected sanitized filename=report.txt mime_type=text/plain, got %+v", fileLastParams)
	}
	mu.Unlock()

	if !strings.Contains(string(invOut.Data), `"kv_roundtrip":"fdbase-phase2"`) ||
		!strings.Contains(string(invOut.Data), `"llm_model":"gpt-4o-mini-2026"`) ||
		!strings.Contains(string(invOut.Data), `"http_proxy":"http://127.0.0.1:3128"`) {
		t.Fatalf("missing expected E2E assertions in data: %s", string(invOut.Data))
	}

	// Verify tool.call legacy alias works identically on datasource tool.
	dsResp := callPlugin(MethodToolCall, ToolInvokeParams{
		ToolName:  "dify__github_docs__repo_pages",
		Arguments: json.RawMessage(`{"root_id":"docs-root"}`),
		RunToken:  "rt-ds-1",
	})
	var dsOut ToolInvokeResult
	if dsResp.Error != nil || json.Unmarshal(dsResp.Result, &dsOut) != nil || dsOut.IsError || !strings.Contains(string(dsOut.Data), `"docs-root"`) {
		t.Fatalf("datasource tool.call failed: err=%v out=%+v data=%s", dsResp.Error, dsOut, string(dsOut.Data))
	}

	// Verify tool.options strictly matches WireToolOptionsResult (string Value, Description, NextCursor, HasMore).
	optResp := callPlugin(MethodToolOptions, ToolOptionsParams{
		ToolName:  "dify__github_research__research_and_archive",
		FieldName: "repo_id",
		Search:    "Eng",
		Cursor:    "cur-1",
		RunToken:  "rt-opt-1",
	})
	var optOut ToolOptionsResult
	if optResp.Error != nil || json.Unmarshal(optResp.Result, &optOut) != nil {
		t.Fatalf("tool.options failed: err=%v raw=%s", optResp.Error, string(optResp.Result))
	}
	if len(optOut.Options) != 1 || optOut.Options[0].Value != "101" || optOut.Options[0].Description == "" || !optOut.HasMore || optOut.NextCursor != "cur-2" {
		t.Fatalf("unexpected tool.options output: %+v", optOut)
	}

	// Verify trigger.enable -> trigger.poll (with max_events cap + concrete event.emit) -> trigger.disable.
	enResp := callPlugin(MethodTriggerEnable, TriggerLifecycleParams{
		WorkflowID:  "wf-sample",
		TriggerID:   "tr-sample-1",
		TriggerName: "dify__github_trigger__issue_opened",
		Config:      map[string]any{"repo": "fdbase/plugins"},
		WebhookURL:  "https://fdbase.example/hooks/gh",
		RunToken:    "rt-tr-1",
	})
	var enOut TriggerLifecycleResult
	if enResp.Error != nil || json.Unmarshal(enResp.Result, &enOut) != nil {
		t.Fatalf("trigger.enable failed: err=%v raw=%s", enResp.Error, string(enResp.Result))
	}
	if !enOut.OK || enOut.SubscriptionID != "sub-github-99" || enOut.State["status"] != "enabled" {
		t.Fatalf("unexpected trigger.enable result: %+v", enOut)
	}

	pollResp := callPlugin(MethodTriggerPoll, TriggerPollParams{
		WorkflowID:  "wf-sample",
		TriggerID:   "tr-sample-1",
		TriggerName: "dify__github_trigger__issue_opened",
		OrgID:       "org-1",
		SpaceID:     "space-alpha",
		MaxEvents:   1,
		RunToken:    "rt-tr-1",
	})
	var pollOut TriggerPollResult
	if pollResp.Error != nil || json.Unmarshal(pollResp.Result, &pollOut) != nil {
		t.Fatalf("trigger.poll failed: err=%v raw=%s", pollResp.Error, string(pollResp.Result))
	}
	if len(pollOut.Events) != 1 || !pollOut.HasMore || pollOut.Events[0].EventType != "ext.ext-dify-runtime.github_trigger.issue_opened" {
		t.Fatalf("unexpected trigger.poll output: %+v", pollOut)
	}

	mu.Lock()
	if len(emittedEvents) != 1 || emittedEvents[0].EventType != "ext.ext-dify-runtime.github_trigger.issue_opened" || emittedEvents[0].RunToken != "rt-tr-1" {
		t.Fatalf("expected concrete manifest-validated event.emit, got %+v", emittedEvents)
	}
	mu.Unlock()

	disResp := callPlugin(MethodTriggerDisable, TriggerLifecycleParams{
		WorkflowID: "wf-sample",
		TriggerID:  "tr-sample-1",
		RunToken:   "rt-tr-1",
	})
	var disOut TriggerLifecycleResult
	if disResp.Error != nil || json.Unmarshal(disResp.Result, &disOut) != nil || !disOut.OK || disOut.State["status"] != "disabled" {
		t.Fatalf("trigger.disable failed: err=%v out=%+v", disResp.Error, disOut)
	}

	cancel()
	<-runErrCh
}
