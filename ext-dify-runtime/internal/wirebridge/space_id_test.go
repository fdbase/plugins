// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package wirebridge

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/backcall"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/difypkg"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/runner"
)

const spaceIDProbePythonPlugin = `import json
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

def backcall(sid, btype, payload):
    global seq
    with pending_lock:
        seq += 1
        rid = f"sp-{seq}"
        ev = threading.Event()
        box = {"resps": [], "errs": []}
        pending[rid] = (ev, box)
    emit({
        "session_id": sid,
        "event": "session",
        "data": {"type": "invoke", "data": {"type": btype, "backwards_request_id": rid, "request": payload}},
    })
    if not ev.wait(timeout=10):
        raise RuntimeError("backcall timeout")
    if box["errs"]:
        raise RuntimeError(box["errs"][0])
    return box["resps"]

def handle(sid, data):
    try:
        action = data.get("action", "")
        backcall(sid, "storage", {"opt": "set", "key": "probe_key", "value": "6f6b"})
        if action == "fetch_parameter_options":
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {
                "options": [{"label": "Item A", "value": "a"}]
            }}})
        else:
            emit({"session_id": sid, "event": "session", "data": {"type": "stream", "data": {
                "type": "text", "message": {"text": "ok"}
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

func TestToolInvokeAndOptionsNeverSubstituteSpaceSlugForSpaceID(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}

	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		full := filepath.Join(dir, rel)
		_ = os.MkdirAll(filepath.Dir(full), 0o750)
		if err := os.WriteFile(full, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("main.py", spaceIDProbePythonPlugin)
	mustWrite("manifest.yaml", `author: langgenius
name: space_probe
version: 0.1.0
type: plugin
meta:
  version: 0.0.1
  runner: { language: python, version: "3.12", entrypoint: main }
resource:
  memory: 1048576
  permission:
    storage: { enabled: true, size: 1048576 }
plugins:
  tools: [provider/p.yaml]
`)
	mustWrite("provider/p.yaml", `identity: { name: probe, label: { en_US: Probe } }
tools: [tools/run.yaml]
`)
	mustWrite("tools/run.yaml", `identity: { name: run, label: { en_US: Run } }
description: { llm: Probe space_id propagation }
parameters:
  - name: item
    type: dynamic-select
    required: false
`)

	pkg, err := difypkg.ParseDir(dir)
	if err != nil {
		t.Fatalf("ParseDir: %v", err)
	}

	var mu sync.Mutex
	var capturedSpaceIDs []string
	var bridge *Bridge

	bc := backcall.NewBridge(
		testCallerFunc(func(_ context.Context, method string, params any, result any) error {
			raw, _ := json.Marshal(params)
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			if method == backcall.MethodHostKVSet {
				sid, _ := m["space_id"].(string)
				mu.Lock()
				capturedSpaceIDs = append(capturedSpaceIDs, sid)
				mu.Unlock()
			}
			if result != nil {
				_ = json.Unmarshal([]byte(`{"ok":true}`), result)
			}
			return nil
		}),
		func(pluginID string) *difypkg.PermissionSpec {
			return bridge.PermissionForPlugin(pluginID)
		},
	)

	pool := runner.NewPool(runner.PoolConfig{
		MaxWarmPlugins: 2,
		IdleTTL:        5 * time.Second,
		Backcall:       bc,
	})
	defer pool.Close()

	_ = pool.RegisterPlugin(runner.PluginRuntimeSpec{
		PluginID:     pkg.Manifest.PluginID(),
		WorkDir:      dir,
		PythonBinary: py,
		ScriptArgs:   []string{"main.py"},
	})

	bridge = NewBridge(Config{
		Slug:     "ext-dify-runtime",
		Version:  "0.1.0",
		Pool:     pool,
		Backcall: bc,
	})
	bridge.RegisterPackage(pkg)

	// 1. tool.invoke with empty SpaceID and non-empty SpaceSlug must send empty space_id (NEVER slug).
	p1, _ := json.Marshal(ToolInvokeParams{
		ToolName:  "dify__probe__run",
		RunToken:  "rt-slug-only",
		SpaceSlug: "engineering",
		Principal: extsdk.Principal{OrgID: "org-1", SpaceSlug: "engineering", UserID: "u-1"},
	})
	if res, rpcErr := bridge.Dispatch(context.Background(), MethodToolInvoke, p1); rpcErr != nil {
		t.Fatalf("tool.invoke rpcErr = %v", rpcErr)
	} else {
		var out ToolInvokeResult
		_ = json.Unmarshal(res, &out)
		if out.IsError {
			t.Fatalf("tool.invoke failed: %s", out.Content)
		}
	}

	// 2. tool.options with empty SpaceID and non-empty Principal.SpaceSlug must send empty space_id.
	p2, _ := json.Marshal(ToolOptionsParams{
		ToolName:  "dify__probe__run",
		FieldName: "item",
		RunToken:  "rt-opts-slug-only",
		Principal: extsdk.Principal{OrgID: "org-1", SpaceSlug: "engineering", UserID: "u-1"},
	})
	if _, rpcErr := bridge.Dispatch(context.Background(), MethodToolOptions, p2); rpcErr != nil {
		t.Fatalf("tool.options rpcErr = %v", rpcErr)
	}

	// 3. Explicit UUID SpaceID must be preserved verbatim (trimmed) alongside SpaceSlug.
	const wantUUID = "0195f000-0000-7000-8000-000000000042"
	p3, _ := json.Marshal(ToolInvokeParams{
		ToolName:  "dify__probe__run",
		RunToken:  "rt-uuid",
		SpaceID:   " " + wantUUID + " ",
		SpaceSlug: "engineering",
		Principal: extsdk.Principal{OrgID: "org-1", SpaceSlug: "engineering", UserID: "u-1"},
	})
	if _, rpcErr := bridge.Dispatch(context.Background(), MethodToolInvoke, p3); rpcErr != nil {
		t.Fatalf("tool.invoke UUID rpcErr = %v", rpcErr)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(capturedSpaceIDs) != 3 {
		t.Fatalf("expected 3 host.kv.set calls, got %d: %v", len(capturedSpaceIDs), capturedSpaceIDs)
	}
	if capturedSpaceIDs[0] != "" {
		t.Fatalf("tool.invoke substituted SpaceSlug into space_id: got %q, want empty", capturedSpaceIDs[0])
	}
	if capturedSpaceIDs[1] != "" {
		t.Fatalf("tool.options substituted SpaceSlug into space_id: got %q, want empty", capturedSpaceIDs[1])
	}
	if capturedSpaceIDs[2] != wantUUID {
		t.Fatalf("tool.invoke explicit SpaceID = %q, want %q", capturedSpaceIDs[2], wantUUID)
	}
}
