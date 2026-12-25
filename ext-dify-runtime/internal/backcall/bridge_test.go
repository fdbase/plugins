// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package backcall

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/fdbase/plugins/ext-dify-runtime/internal/difypkg"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/runner"
)

type mockResponder struct {
	mu       sync.Mutex
	messages []map[string]any
	errs     []error
	ended    bool
}

func (m *mockResponder) WriteResponse(msg string, data any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.messages = append(m.messages, map[string]any{"message": msg, "data": data})
	return nil
}

func (m *mockResponder) WriteError(err error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.errs = append(m.errs, err)
	return nil
}

func (m *mockResponder) End() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ended = true
	return nil
}

type mockHostCaller struct {
	mu      sync.Mutex
	methods []string
	handler func(method string, params map[string]any) (any, error)
}

func (c *mockHostCaller) CallHost(_ context.Context, method string, params any, result any) error {
	c.mu.Lock()
	c.methods = append(c.methods, method)
	c.mu.Unlock()

	raw, _ := json.Marshal(params)
	var pm map[string]any
	_ = json.Unmarshal(raw, &pm)
	out, err := c.handler(method, pm)
	if err != nil {
		return err
	}
	if result != nil && out != nil {
		b, _ := json.Marshal(out)
		return json.Unmarshal(b, result)
	}
	return nil
}

func TestBridgeStorageLLMAndFileSplit(t *testing.T) {
	kv := map[string]string{}
	var uploadedLarge []byte

	putServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		b, _ := io.ReadAll(r.Body)
		uploadedLarge = b
		w.WriteHeader(http.StatusOK)
	}))
	defer putServer.Close()

	caller := &mockHostCaller{
		handler: func(method string, params map[string]any) (any, error) {
			switch method {
			case MethodHostKVSet:
				kv[params["key"].(string)] = params["value_b64"].(string)
				return map[string]any{"ok": true}, nil
			case MethodHostKVGet:
				v, ok := kv[params["key"].(string)]
				return map[string]any{"found": ok, "value_b64": v}, nil
			case MethodHostKVDelete:
				_, ok := kv[params["key"].(string)]
				delete(kv, params["key"].(string))
				return map[string]any{"deleted": ok}, nil
			case MethodHostLLMInvoke:
				return map[string]any{"model": "gpt-4o-mini", "content": "host llm answer"}, nil
			case MethodHostFileUploadInline:
				return map[string]any{"uri": "fdb://blobs/inline-1", "url": "fdb://blobs/inline-1"}, nil
			case MethodHostFilePresignUpload:
				return map[string]any{"upload_id": "up-1", "upload_url": putServer.URL + "/upload", "method": "PUT"}, nil
			case MethodHostFileCommit:
				return map[string]any{"uri": "fdb://blobs/large-1", "url": "fdb://blobs/large-1"}, nil
			default:
				return nil, nil
			}
		},
	}

	perms := func(id string) *difypkg.PermissionSpec {
		if id == "langgenius/restricted" {
			return &difypkg.PermissionSpec{}
		}
		return &difypkg.PermissionSpec{
			Storage: &difypkg.StoragePermission{Enabled: true, Size: 1024},
			Model:   &difypkg.ModelPermission{Enabled: true, LLM: true},
		}
	}

	br := NewBridge(caller, perms, WithUploadHTTPClient(putServer.Client()))
	bctx := runner.BackcallContext{PluginID: "langgenius/demo", RunToken: "rt-1", OrgID: "org-1", SpaceID: "sp-1"}

	// 1. Storage set + get
	r1 := &mockResponder{}
	br.HandleBackcall(bctx, runner.BackwardsInvokePayload{
		Type: "storage", BackwardsRequestID: "req-1",
		Request: map[string]json.RawMessage{
			"opt":   json.RawMessage(`"set"`),
			"key":   json.RawMessage(`"cursor"`),
			"value": json.RawMessage(`"` + hex.EncodeToString([]byte("hello-kv")) + `"`),
		},
	}, r1)
	if len(r1.errs) > 0 || !r1.ended {
		t.Fatalf("storage set failed: errs=%v ended=%v", r1.errs, r1.ended)
	}

	r2 := &mockResponder{}
	br.HandleBackcall(bctx, runner.BackwardsInvokePayload{
		Type: "storage", BackwardsRequestID: "req-2",
		Request: map[string]json.RawMessage{
			"opt": json.RawMessage(`"get"`),
			"key": json.RawMessage(`"cursor"`),
		},
	}, r2)
	if len(r2.errs) > 0 || len(r2.messages) != 1 {
		t.Fatalf("storage get failed: errs=%v msgs=%v", r2.errs, r2.messages)
	}
	gotHex := r2.messages[0]["data"].(map[string]any)["data"].(string)
	gotBytes, _ := hex.DecodeString(gotHex)
	if string(gotBytes) != "hello-kv" {
		t.Fatalf("storage roundtrip = %q, want hello-kv", string(gotBytes))
	}

	// 2. Permission denied for restricted plugin
	rDenied := &mockResponder{}
	br.HandleBackcall(runner.BackcallContext{PluginID: "langgenius/restricted"}, runner.BackwardsInvokePayload{
		Type: "llm", BackwardsRequestID: "req-3",
		Request: map[string]json.RawMessage{"model": json.RawMessage(`"gpt-4o"`)},
	}, rDenied)
	if len(rDenied.errs) != 1 || !strings.Contains(rDenied.errs[0].Error(), "permission denied") {
		t.Fatalf("expected permission denied error, got %v", rDenied.errs)
	}

	// 3. Small file (<= 4 MiB) goes via upload_inline
	smallPayload := []byte("small-report-content")
	rSmall := &mockResponder{}
	br.HandleBackcall(bctx, runner.BackwardsInvokePayload{
		Type: "upload_file", BackwardsRequestID: "req-4",
		Request: map[string]json.RawMessage{
			"filename":    json.RawMessage(`"report.txt"`),
			"mimetype":    json.RawMessage(`"text/plain"`),
			"content_b64": json.RawMessage(`"` + base64.StdEncoding.EncodeToString(smallPayload) + `"`),
		},
	}, rSmall)
	if len(rSmall.errs) > 0 || rSmall.messages[0]["data"].(map[string]any)["mode"] != "inline" {
		t.Fatalf("small file upload failed: errs=%v msgs=%v", rSmall.errs, rSmall.messages)
	}

	// 4. Large file (> 4 MiB) goes via presign_upload -> HTTP PUT -> commit
	largePayload := bytes.Repeat([]byte("Z"), InlineFileMaxBytes+1024)
	rLarge := &mockResponder{}
	br.HandleBackcall(bctx, runner.BackwardsInvokePayload{
		Type: "upload_file", BackwardsRequestID: "req-5",
		Request: map[string]json.RawMessage{
			"filename":    json.RawMessage(`"big.bin"`),
			"mimetype":    json.RawMessage(`"application/octet-stream"`),
			"content_b64": json.RawMessage(`"` + base64.StdEncoding.EncodeToString(largePayload) + `"`),
		},
	}, rLarge)
	if len(rLarge.errs) > 0 || rLarge.messages[0]["data"].(map[string]any)["mode"] != "presigned" {
		t.Fatalf("large file upload failed: errs=%v msgs=%v", rLarge.errs, rLarge.messages)
	}
	wantSum := sha256.Sum256(largePayload)
	gotSum := sha256.Sum256(uploadedLarge)
	if wantSum != gotSum {
		t.Fatalf("uploaded large file SHA-256 mismatch")
	}

	// 5. Credential sanitization strips client_secret & refresh_token
	safe := SanitizeCredentialsForSubprocess(map[string]any{
		"access_token":  "short-lived-tok",
		"client_secret": "must-strip",
		"refresh_token": "must-strip",
	})
	if _, ok := safe["client_secret"]; ok {
		t.Fatal("client_secret was not stripped")
	}
	if _, ok := safe["refresh_token"]; ok {
		t.Fatal("refresh_token was not stripped")
	}
	if safe["access_token"] != "short-lived-tok" {
		t.Fatalf("access_token lost: %v", safe)
	}
}

func TestBridgeWireV2ContractDetails(t *testing.T) {
	var (
		gotLLM      HostLLMInvokeParams
		gotInline   HostFileUploadInlineParams
		gotRefresh  HostCredentialRefreshParams
		gotKVScope  string
	)
	caller := &mockHostCaller{
		handler: func(method string, params map[string]any) (any, error) {
			raw, _ := json.Marshal(params)
			switch method {
			case MethodHostKVSet:
				var p HostKVParams
				_ = json.Unmarshal(raw, &p)
				gotKVScope = p.ScopeKey
				return HostKVResult{Found: true, Key: p.Key}, nil
			case MethodHostLLMInvoke:
				_ = json.Unmarshal(raw, &gotLLM)
				return HostLLMInvokeResult{
					Content:      `{"ok":true,"items":["a"]}`,
					FinishReason: "stop",
					Usage:        HostLLMUsage{PromptTokens: 5, CompletionTokens: 7, TotalTokens: 12, Model: "claude-sonnet"},
				}, nil
			case MethodHostFileUploadInline:
				_ = json.Unmarshal(raw, &gotInline)
				return HostFileUploadResult{
					URI:       "fdb://sp-1/ext:ext-dify-runtime/blob/abc",
					BlobKey:   "cas/abc",
					Filename:  gotInline.Filename,
					MimeType:  gotInline.MimeType,
					SizeBytes: 4,
					SHA256:    gotInline.SHA256,
				}, nil
			case MethodHostCredentialRefresh:
				_ = json.Unmarshal(raw, &gotRefresh)
				return CredentialRefreshResult{
					CredentialID: gotRefresh.CredentialID,
					AccessToken:  "fresh-tok",
					TokenType:    "Bearer",
				}, nil
			default:
				return nil, nil
			}
		},
	}

	perms := func(string) *difypkg.PermissionSpec {
		return &difypkg.PermissionSpec{
			Storage: &difypkg.StoragePermission{Enabled: true, Size: 1024},
			Model:   &difypkg.ModelPermission{Enabled: true, LLM: true},
		}
	}
	br := NewBridge(caller, perms)

	// 1. Overly long plugin/space scope_key is safely bounded <= 128 bytes with no "..".
	longCtx := runner.BackcallContext{
		PluginID: "org/" + strings.Repeat("a", 120) + "..evil",
		RunToken: "rt-1",
		SpaceID:  "sp-1",
	}
	rKV := &mockResponder{}
	br.HandleBackcall(longCtx, runner.BackwardsInvokePayload{
		Type: "storage", BackwardsRequestID: "r-kv",
		Request: map[string]json.RawMessage{
			"opt":   json.RawMessage(`"set"`),
			"key":   json.RawMessage(`"k"`),
			"value": json.RawMessage(`"6869"`),
		},
	}, rKV)
	if len(rKV.errs) > 0 || len(gotKVScope) > MaxKVScopeKeyLen || strings.Contains(gotKVScope, "..") {
		t.Fatalf("invalid bounded scope_key=%q errs=%v", gotKVScope, rKV.errs)
	}

	// 2. LLM structured output maps completion_params -> max_tokens/temperature/json_mode and parses JSON content.
	rLLM := &mockResponder{}
	br.HandleBackcall(runner.BackcallContext{PluginID: "org/p", RunToken: "rt-2"}, runner.BackwardsInvokePayload{
		Type: "llm_structured_output", BackwardsRequestID: "r-llm",
		Request: map[string]json.RawMessage{
			"provider":               json.RawMessage(`"anthropic"`),
			"model":                  json.RawMessage(`"claude-sonnet"`),
			"prompt_messages":        json.RawMessage(`[{"role":"USER","content":"extract"}]`),
			"completion_params":      json.RawMessage(`{"max_tokens":512,"temperature":0.1}`),
			"structured_output_schema": json.RawMessage(`{"type":"object"}`),
		},
	}, rLLM)
	if len(rLLM.errs) > 0 || len(rLLM.messages) != 1 {
		t.Fatalf("llm_structured_output failed: errs=%v msgs=%v", rLLM.errs, rLLM.messages)
	}
	if !gotLLM.JSONMode || gotLLM.MaxTokens != 512 || gotLLM.Temperature == nil || *gotLLM.Temperature != 0.1 || gotLLM.Messages[0].Role != "user" {
		t.Fatalf("unexpected HostLLMInvokeParams: %+v", gotLLM)
	}
	llmData := rLLM.messages[0]["data"].(map[string]any)
	if llmData["model"] != "claude-sonnet" || llmData["structured_output"] == nil {
		t.Fatalf("expected model & parsed structured_output, got %+v", llmData)
	}

	// 3. File upload sanitizes path traversal filenames and strips MIME parameters.
	rFile := &mockResponder{}
	br.HandleBackcall(runner.BackcallContext{PluginID: "org/p", RunToken: "rt-3", SpaceID: "sp-1"}, runner.BackwardsInvokePayload{
		Type: "upload_file", BackwardsRequestID: "r-file",
		Request: map[string]json.RawMessage{
			"filename":    json.RawMessage(`"../../secret/doc.md"`),
			"mimetype":    json.RawMessage(`"Text/Markdown; charset=utf-8"`),
			"content_b64": json.RawMessage(`"` + base64.StdEncoding.EncodeToString([]byte("data")) + `"`),
		},
	}, rFile)
	if len(rFile.errs) > 0 || gotInline.Filename != "doc.md" || gotInline.MimeType != "text/markdown" {
		t.Fatalf("file sanitization failed: inline=%+v errs=%v", gotInline, rFile.errs)
	}

	// 4. RefreshCredential sets force_refresh=true.
	ref, err := br.RefreshCredential(context.Background(), runner.BackcallContext{RunToken: "rt-4"}, "cred-1", "slot-1")
	if err != nil || ref.AccessToken != "fresh-tok" || !gotRefresh.ForceRefresh {
		t.Fatalf("RefreshCredential failed: ref=%+v req=%+v err=%v", ref, gotRefresh, err)
	}
}

func TestPresignedUploadSecurityAndMimeValidation(t *testing.T) {
	// 1. 3xx redirect from presigned upload URL must NOT be followed.
	redirectHit := false
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/ssrf", http.StatusTemporaryRedirect)
	}))
	defer redirSrv.Close()

	largeB64 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("X"), InlineFileMaxBytes+64))

	runLarge := func(uploadURL, method string) *mockResponder {
		caller := &mockHostCaller{
			handler: func(m string, _ map[string]any) (any, error) {
				if m == MethodHostFilePresignUpload {
					return HostFilePresignResult{UploadID: "u1", UploadURL: uploadURL, Method: method}, nil
				}
				return nil, nil
			},
		}
		br := NewBridge(caller, nil, WithUploadHTTPClient(redirSrv.Client()))
		r := &mockResponder{}
		br.HandleBackcall(runner.BackcallContext{PluginID: "p/a", RunToken: "rt-1"}, runner.BackwardsInvokePayload{
			Type: "upload_file", BackwardsRequestID: "r1",
			Request: map[string]json.RawMessage{
				"filename":    json.RawMessage(`"big.bin"`),
				"mimetype":    json.RawMessage(`"application/octet-stream"`),
				"content_b64": json.RawMessage(`"` + largeB64 + `"`),
			},
		}, r)
		return r
	}

	rRedir := runLarge(redirSrv.URL+"/put", "PUT")
	if len(rRedir.errs) == 0 || redirectHit {
		t.Fatalf("expected 3xx redirect to be blocked without following: errs=%v redirectHit=%v", rRedir.errs, redirectHit)
	}
	rScheme := runLarge("file:///etc/passwd", "PUT")
	if len(rScheme.errs) == 0 {
		t.Fatalf("expected file:// upload_url to be rejected")
	}
	rMethod := runLarge(redirSrv.URL+"/put", "DELETE")
	if len(rMethod.errs) == 0 {
		t.Fatalf("expected DELETE upload method to be rejected")
	}

	// 2. Strict RFC 6838 MIME normalization parity with extsdk.ValidateWireMimeType.
	if got := normalizeWireMimeType("Text/Plain; charset=utf-8", ""); got != "text/plain" {
		t.Fatalf("mime normalize = %q, want text/plain", got)
	}
	for _, bad := range []string{"text/bad type", "text/\r\nevil", "-bad/type", "text/" + strings.Repeat("a", 130)} {
		if got := normalizeWireMimeType(bad, ""); got != "application/octet-stream" {
			t.Fatalf("bad mime %q normalized to %q, want application/octet-stream", bad, got)
		}
	}
}
