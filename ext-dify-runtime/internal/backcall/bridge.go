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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/fdbase/plugins/ext-dify-runtime/internal/difypkg"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/runner"
)

const (
	// InlineFileMaxBytes is the hard 4 MiB threshold separating inline uploads from
	// two-stage presigned uploads, protecting the 16 MiB ext/wire v2 frame limit.
	InlineFileMaxBytes = 4 << 20

	// MaxKVValueBytes matches extsdk.WireMaxKVValueBytes (1 MiB single KV entry ceiling).
	MaxKVValueBytes = 1 << 20

	// MaxKVScopeKeyLen matches host_rpc.go maxHostKVScopeKeyLen (128 bytes).
	MaxKVScopeKeyLen = 128

	// Canonical FDBase ext/wire v2 Host-RPC method names.
	MethodHostKVGet             = "host.kv.get"
	MethodHostKVSet             = "host.kv.set"
	MethodHostKVDelete          = "host.kv.delete"
	MethodHostFileUploadInline  = "host.file.upload_inline"
	MethodHostFilePresignUpload = "host.file.presign_upload"
	MethodHostFileCommit        = "host.file.commit"
	MethodHostLLMInvoke         = "host.llm.invoke"
	MethodHostCredentialRefresh = "host.credential.refresh"
)

// Typed Host-RPC wire payloads mirroring fdbase/server/pkg/extsdk/wire_v2.go.

// HostKVParams carries plugin -> host host.kv.{get,set,delete} requests.
type HostKVParams struct {
	RunToken string `json:"run_token"`
	SpaceID  string `json:"space_id,omitempty"`
	ScopeKey string `json:"scope_key,omitempty"`
	Key      string `json:"key"`
	ValueB64 string `json:"value_b64,omitempty"`
	TTLSec   int64  `json:"ttl_sec,omitempty"`
}

// HostKVResult is returned by host.kv.{get,set,delete}.
type HostKVResult struct {
	Found     bool       `json:"found,omitempty"`
	Deleted   bool       `json:"deleted,omitempty"`
	Key       string     `json:"key,omitempty"`
	ValueB64  string     `json:"value_b64,omitempty"`
	SizeBytes int        `json:"size_bytes,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// HostFileUploadInlineParams carries host.file.upload_inline (<= 4 MiB decoded).
type HostFileUploadInlineParams struct {
	RunToken   string `json:"run_token"`
	SpaceID    string `json:"space_id,omitempty"`
	Filename   string `json:"filename"`
	MimeType   string `json:"mime_type"`
	ContentB64 string `json:"content_b64"`
	SHA256     string `json:"sha256,omitempty"`
}

// HostFilePresignParams carries host.file.presign_upload (> 4 MiB step 1).
type HostFilePresignParams struct {
	RunToken  string `json:"run_token"`
	SpaceID   string `json:"space_id,omitempty"`
	Filename  string `json:"filename"`
	MimeType  string `json:"mime_type"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256,omitempty"`
	TTLSec    int64  `json:"ttl_sec,omitempty"`
}

// HostFilePresignResult is returned by host.file.presign_upload.
type HostFilePresignResult struct {
	UploadID  string            `json:"upload_id"`
	UploadURL string            `json:"upload_url"`
	Method    string            `json:"method"`
	Headers   map[string]string `json:"headers,omitempty"`
	BlobKey   string            `json:"blob_key,omitempty"`
	ExpiresAt time.Time         `json:"expires_at,omitempty"`
}

// HostFileCommitParams carries host.file.commit (> 4 MiB step 2).
type HostFileCommitParams struct {
	RunToken  string `json:"run_token"`
	UploadID  string `json:"upload_id"`
	SHA256    string `json:"sha256,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
}

// HostFileUploadResult is returned by host.file.upload_inline and host.file.commit.
type HostFileUploadResult struct {
	URI       string    `json:"uri"`
	BlobKey   string    `json:"blob_key,omitempty"`
	Filename  string    `json:"filename,omitempty"`
	MimeType  string    `json:"mime_type"`
	SizeBytes int64     `json:"size_bytes"`
	SHA256    string    `json:"sha256"`
	CreatedAt time.Time `json:"created_at,omitempty"`
	// Optional legacy/extended fields tolerated if host returns them.
	URL       string `json:"url,omitempty"`
	StreamURL string `json:"stream_url,omitempty"`
}

// HostLLMMessage is a single chat message for host.llm.invoke.
type HostLLMMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	Name    string `json:"name,omitempty"`
}

// HostLLMInvokeParams carries plugin -> host host.llm.invoke.
type HostLLMInvokeParams struct {
	RunToken       string           `json:"run_token"`
	ModelHint      string           `json:"model_hint,omitempty"`
	Messages       []HostLLMMessage `json:"messages"`
	ResponseSchema map[string]any   `json:"response_schema,omitempty"`
	JSONMode       bool             `json:"json_mode,omitempty"`
	MaxTokens      int              `json:"max_tokens,omitempty"`
	Temperature    *float64         `json:"temperature,omitempty"`
	Depth          int              `json:"depth,omitempty"`
}

// HostLLMUsage reports token accounting from host.llm.invoke.
type HostLLMUsage struct {
	PromptTokens     int    `json:"prompt_tokens,omitempty"`
	CompletionTokens int    `json:"completion_tokens,omitempty"`
	TotalTokens      int    `json:"total_tokens,omitempty"`
	Model            string `json:"model,omitempty"`
	ProviderSlug     string `json:"provider_slug,omitempty"`
}

// HostLLMInvokeResult is returned by host.llm.invoke.
type HostLLMInvokeResult struct {
	Content      string       `json:"content"`
	FinishReason string       `json:"finish_reason,omitempty"`
	Usage        HostLLMUsage `json:"usage,omitempty"`
	// Optional extended fields tolerated for backward compatibility.
	Model            string         `json:"model,omitempty"`
	StructuredOutput map[string]any `json:"structured_output,omitempty"`
}

// HostCredentialRefreshParams carries plugin -> host host.credential.refresh.
type HostCredentialRefreshParams struct {
	RunToken       string `json:"run_token"`
	CredentialID   string `json:"credential_id,omitempty"`
	CredentialSlot string `json:"credential_slot,omitempty"`
	ForceRefresh   bool   `json:"force_refresh,omitempty"`
}

var (
	ErrPermissionDenied = errors.New("backcall: permission denied by plugin manifest")
	ErrQuotaExceeded    = errors.New("backcall: plugin storage quota exceeded")
)

// HostCaller invokes FDBase L1 host.* RPC methods over ext/wire v2.
type HostCaller interface {
	CallHost(ctx context.Context, method string, params any, result any) error
}

// PermissionLookup resolves a plugin's manifest.yaml permission declaration.
type PermissionLookup func(pluginID string) *difypkg.PermissionSpec

// Bridge implements runner.BackcallHandler by translating Dify SDK backwards
// invocations (session.storage, session.model, session.file) into FDBase ext/wire v2 Host-RPC calls.
type Bridge struct {
	caller       HostCaller
	perms        PermissionLookup
	uploadClient *http.Client
	callTimeout  time.Duration
}

// BridgeOption customizes a Bridge.
type BridgeOption func(*Bridge)

// WithUploadHTTPClient configures the HTTP client used for >4 MiB presigned PUT uploads.
// Redirects are always disabled on the cloned client to prevent SSRF redirect bounces.
func WithUploadHTTPClient(c *http.Client) BridgeOption {
	return func(b *Bridge) {
		if c != nil {
			cp := *c
			cp.CheckRedirect = noRedirectsPolicy
			b.uploadClient = &cp
		}
	}
}

func noRedirectsPolicy(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// WithCallTimeout sets the default per-backcall timeout.
func WithCallTimeout(d time.Duration) BridgeOption {
	return func(b *Bridge) {
		if d > 0 {
			b.callTimeout = d
		}
	}
}

// NewBridge creates a Dify-to-FDBase Host-RPC backwards invocation bridge.
func NewBridge(caller HostCaller, perms PermissionLookup, opts ...BridgeOption) *Bridge {
	b := &Bridge{
		caller: caller,
		perms:  perms,
		uploadClient: &http.Client{
			Timeout:       60 * time.Second,
			CheckRedirect: noRedirectsPolicy,
		},
		callTimeout: 45 * time.Second,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

// HandleBackcall dispatches a single Dify plugin backwards invocation and always
// terminates the stream with an End() frame.
func (b *Bridge) HandleBackcall(bctx runner.BackcallContext, req runner.BackwardsInvokePayload, resp runner.BackwardsResponder) {
	defer func() { _ = resp.End() }()

	if b.caller == nil {
		_ = resp.WriteError(errors.New("backcall: host rpc caller unavailable"))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), b.callTimeout)
	defer cancel()

	var perm *difypkg.PermissionSpec
	if b.perms != nil {
		perm = b.perms(bctx.PluginID)
	}

	switch strings.ToLower(strings.TrimSpace(req.Type)) {
	case "storage":
		b.handleStorage(ctx, bctx, perm, req.Request, resp)
	case "llm", "llm_structured_output":
		b.handleLLM(ctx, bctx, perm, req.Type, req.Request, resp)
	case "upload_file":
		b.handleUploadFile(ctx, bctx, req.Request, resp)
	default:
		_ = resp.WriteError(fmt.Errorf("backcall: unsupported backwards invocation type %q", req.Type))
	}
}

func (b *Bridge) handleStorage(ctx context.Context, bctx runner.BackcallContext, perm *difypkg.PermissionSpec, raw map[string]json.RawMessage, resp runner.BackwardsResponder) {
	if !perm.AllowStorage() {
		_ = resp.WriteError(fmt.Errorf("%w: storage access is not enabled in manifest.yaml", ErrPermissionDenied))
		return
	}

	var payload struct {
		Opt    string `json:"opt"`
		Key    string `json:"key"`
		Value  string `json:"value"` // Dify SDK encodes raw bytes as hex string
		TTLSec int64  `json:"ttl_sec,omitempty"`
	}
	if err := decodeRawMap(raw, &payload); err != nil {
		_ = resp.WriteError(fmt.Errorf("backcall: decode storage request: %w", err))
		return
	}
	payload.Opt = strings.ToLower(strings.TrimSpace(payload.Opt))
	payload.Key = strings.TrimSpace(payload.Key)
	if payload.Key == "" {
		_ = resp.WriteError(errors.New("backcall: storage key is required"))
		return
	}

	scopeKey := buildKVScopeKey(bctx.PluginID, bctx.SpaceID)

	switch payload.Opt {
	case "get":
		var out HostKVResult
		err := b.caller.CallHost(ctx, MethodHostKVGet, HostKVParams{
			RunToken: bctx.RunToken,
			SpaceID:  bctx.SpaceID,
			ScopeKey: scopeKey,
			Key:      payload.Key,
		}, &out)
		if err != nil {
			_ = resp.WriteError(fmt.Errorf("host.kv.get failed: %w", err))
			return
		}
		if !out.Found {
			_ = resp.WriteError(fmt.Errorf("key %q not found", payload.Key))
			return
		}
		valBytes, err := base64.StdEncoding.DecodeString(out.ValueB64)
		if err != nil {
			_ = resp.WriteError(fmt.Errorf("decode host.kv.get value: %w", err))
			return
		}
		_ = resp.WriteResponse("struct", map[string]any{
			"data": hex.EncodeToString(valBytes),
		})

	case "set":
		valBytes, err := hex.DecodeString(payload.Value)
		if err != nil {
			_ = resp.WriteError(fmt.Errorf("decode hex storage value: %w", err))
			return
		}
		if len(valBytes) > MaxKVValueBytes {
			_ = resp.WriteError(fmt.Errorf("%w: value size %d exceeds wire limit %d", ErrQuotaExceeded, len(valBytes), MaxKVValueBytes))
			return
		}
		if maxBytes := perm.StorageMaxBytes(); maxBytes > 0 && int64(len(valBytes)) > maxBytes {
			_ = resp.WriteError(fmt.Errorf("%w: value size %d exceeds manifest limit %d", ErrQuotaExceeded, len(valBytes), maxBytes))
			return
		}
		ttlSec := payload.TTLSec
		if ttlSec < 0 {
			ttlSec = 0
		}
		var out HostKVResult
		err = b.caller.CallHost(ctx, MethodHostKVSet, HostKVParams{
			RunToken: bctx.RunToken,
			SpaceID:  bctx.SpaceID,
			ScopeKey: scopeKey,
			Key:      payload.Key,
			ValueB64: base64.StdEncoding.EncodeToString(valBytes),
			TTLSec:   ttlSec,
		}, &out)
		if err != nil {
			_ = resp.WriteError(fmt.Errorf("host.kv.set failed: %w", err))
			return
		}
		_ = resp.WriteResponse("struct", map[string]any{"data": "ok"})

	case "del", "delete":
		var out HostKVResult
		err := b.caller.CallHost(ctx, MethodHostKVDelete, HostKVParams{
			RunToken: bctx.RunToken,
			SpaceID:  bctx.SpaceID,
			ScopeKey: scopeKey,
			Key:      payload.Key,
		}, &out)
		if err != nil {
			_ = resp.WriteError(fmt.Errorf("host.kv.delete failed: %w", err))
			return
		}
		delNum := 0
		if out.Deleted {
			delNum = 1
		}
		_ = resp.WriteResponse("struct", map[string]any{
			"data":        "ok",
			"deleted_num": delNum,
		})

	case "exist":
		var out HostKVResult
		err := b.caller.CallHost(ctx, MethodHostKVGet, HostKVParams{
			RunToken: bctx.RunToken,
			SpaceID:  bctx.SpaceID,
			ScopeKey: scopeKey,
			Key:      payload.Key,
		}, &out)
		if err != nil {
			_ = resp.WriteError(fmt.Errorf("host.kv.get (exist) failed: %w", err))
			return
		}
		existNum := 0
		if out.Found {
			existNum = 1
		}
		_ = resp.WriteResponse("struct", map[string]any{
			"data":      out.Found,
			"exist_num": existNum,
		})

	default:
		_ = resp.WriteError(fmt.Errorf("backcall: unsupported storage opt %q", payload.Opt))
	}
}

func (b *Bridge) handleLLM(ctx context.Context, bctx runner.BackcallContext, perm *difypkg.PermissionSpec, invokeType string, raw map[string]json.RawMessage, resp runner.BackwardsResponder) {
	if !perm.AllowLLM() {
		_ = resp.WriteError(fmt.Errorf("%w: model.llm access is not enabled in manifest.yaml", ErrPermissionDenied))
		return
	}

	var payload struct {
		Provider               string           `json:"provider"`
		Model                  string           `json:"model"`
		Mode                   string           `json:"mode"`
		PromptMessages         []map[string]any `json:"prompt_messages"`
		Messages               []map[string]any `json:"messages"`
		CompletionParams       map[string]any   `json:"completion_params"`
		StructuredOutputSchema map[string]any   `json:"structured_output_schema"`
		Stream                 bool             `json:"stream"`
		Depth                  int              `json:"depth,omitempty"`
	}
	if err := decodeRawMap(raw, &payload); err != nil {
		_ = resp.WriteError(fmt.Errorf("backcall: decode llm request: %w", err))
		return
	}
	rawMsgs := payload.PromptMessages
	if len(rawMsgs) == 0 {
		rawMsgs = payload.Messages
	}
	wireMsgs := normalizeLLMMessages(rawMsgs)
	if len(wireMsgs) == 0 {
		_ = resp.WriteError(errors.New("backcall: llm messages must not be empty"))
		return
	}

	modelHint := strings.TrimSpace(payload.Model)
	if payload.Provider != "" && modelHint != "" && !strings.Contains(modelHint, "/") {
		modelHint = payload.Provider + "/" + modelHint
	}

	rpcParams := HostLLMInvokeParams{
		RunToken:       bctx.RunToken,
		ModelHint:      modelHint,
		Messages:       wireMsgs,
		ResponseSchema: payload.StructuredOutputSchema,
		JSONMode:       invokeType == "llm_structured_output" || len(payload.StructuredOutputSchema) > 0,
		Depth:          payload.Depth,
	}
	if payload.CompletionParams != nil {
		if mt, ok := asInt(payload.CompletionParams["max_tokens"]); ok && mt > 0 {
			rpcParams.MaxTokens = mt
		}
		if temp, ok := asFloat64(payload.CompletionParams["temperature"]); ok {
			rpcParams.Temperature = &temp
		}
		if rf, ok := payload.CompletionParams["response_format"]; ok {
			if strings.Contains(strings.ToLower(fmt.Sprint(rf)), "json") {
				rpcParams.JSONMode = true
			}
		}
	}

	var llmOut HostLLMInvokeResult
	if err := b.caller.CallHost(ctx, MethodHostLLMInvoke, rpcParams, &llmOut); err != nil {
		_ = resp.WriteError(fmt.Errorf("host.llm.invoke failed: %w", err))
		return
	}

	modelName := llmOut.Model
	if modelName == "" {
		modelName = llmOut.Usage.Model
	}
	if modelName == "" {
		modelName = payload.Model
	}
	finishReason := llmOut.FinishReason
	if finishReason == "" {
		finishReason = "stop"
	}

	usageMap := map[string]any{
		"prompt_tokens":     llmOut.Usage.PromptTokens,
		"completion_tokens": llmOut.Usage.CompletionTokens,
		"total_tokens":      llmOut.Usage.TotalTokens,
	}
	if llmOut.Usage.Model != "" {
		usageMap["model"] = llmOut.Usage.Model
	}
	if llmOut.Usage.ProviderSlug != "" {
		usageMap["provider_slug"] = llmOut.Usage.ProviderSlug
	}

	chunk := map[string]any{
		"model":           modelName,
		"prompt_messages": rawMsgs,
		"delta": map[string]any{
			"index": 0,
			"message": map[string]any{
				"role":    "assistant",
				"content": llmOut.Content,
			},
			"finish_reason": finishReason,
			"usage":         usageMap,
		},
	}

	structured := llmOut.StructuredOutput
	if len(structured) == 0 && (invokeType == "llm_structured_output" || len(payload.StructuredOutputSchema) > 0) {
		var parsed map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(llmOut.Content)), &parsed) == nil && len(parsed) > 0 {
			structured = parsed
		}
	}
	if len(structured) > 0 || invokeType == "llm_structured_output" {
		chunk["structured_output"] = structured
	}
	_ = resp.WriteResponse("stream", chunk)
}

func (b *Bridge) handleUploadFile(ctx context.Context, bctx runner.BackcallContext, raw map[string]json.RawMessage, resp runner.BackwardsResponder) {
	var payload struct {
		Filename   string `json:"filename"`
		MimeType   string `json:"mimetype"`
		MimeTypeUS string `json:"mime_type"`
		ContentB64 string `json:"content_b64"`
		DataHex    string `json:"data_hex"`
	}
	if err := decodeRawMap(raw, &payload); err != nil {
		_ = resp.WriteError(fmt.Errorf("backcall: decode upload_file request: %w", err))
		return
	}
	mimeType := normalizeWireMimeType(payload.MimeType, payload.MimeTypeUS)
	filename := sanitizeWireFilename(payload.Filename)

	var data []byte
	var err error
	switch {
	case payload.ContentB64 != "":
		data, err = base64.StdEncoding.DecodeString(payload.ContentB64)
	case payload.DataHex != "":
		data, err = hex.DecodeString(payload.DataHex)
	default:
		err = errors.New("upload_file requires content_b64 or data_hex")
	}
	if err != nil {
		_ = resp.WriteError(fmt.Errorf("backcall: decode upload_file payload: %w", err))
		return
	}

	sum := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sum[:])

	// Small file path (<= 4 MiB): inline RPC upload.
	if len(data) <= InlineFileMaxBytes {
		var out HostFileUploadResult
		err := b.caller.CallHost(ctx, MethodHostFileUploadInline, HostFileUploadInlineParams{
			RunToken:   bctx.RunToken,
			SpaceID:    bctx.SpaceID,
			Filename:   filename,
			MimeType:   mimeType,
			ContentB64: base64.StdEncoding.EncodeToString(data),
			SHA256:     shaHex,
		}, &out)
		if err != nil {
			_ = resp.WriteError(fmt.Errorf("host.file.upload_inline failed: %w", err))
			return
		}
		targetURL := out.URL
		if targetURL == "" {
			targetURL = out.URI
		}
		_ = resp.WriteResponse("struct", map[string]any{
			"url":        targetURL,
			"uri":        out.URI,
			"blob_key":   out.BlobKey,
			"stream_url": out.StreamURL,
			"mime_type":  mimeType,
			"size_bytes": len(data),
			"sha256":     shaHex,
			"mode":       "inline",
		})
		return
	}

	// Large file path (> 4 MiB): two-stage presign_upload -> HTTP PUT -> commit.
	var presign HostFilePresignResult
	err = b.caller.CallHost(ctx, MethodHostFilePresignUpload, HostFilePresignParams{
		RunToken:  bctx.RunToken,
		SpaceID:   bctx.SpaceID,
		Filename:  filename,
		MimeType:  mimeType,
		SizeBytes: int64(len(data)),
		SHA256:    shaHex,
	}, &presign)
	if err != nil {
		_ = resp.WriteError(fmt.Errorf("host.file.presign_upload failed: %w", err))
		return
	}
	uploadURL := strings.TrimSpace(presign.UploadURL)
	if uploadURL == "" {
		_ = resp.WriteError(errors.New("host.file.presign_upload returned empty upload_url"))
		return
	}
	parsedURL, err := url.Parse(uploadURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		_ = resp.WriteError(fmt.Errorf("host.file.presign_upload returned invalid upload_url %q", uploadURL))
		return
	}

	httpMethod := strings.ToUpper(strings.TrimSpace(presign.Method))
	if httpMethod == "" {
		httpMethod = http.MethodPut
	}
	if httpMethod != http.MethodPut && httpMethod != http.MethodPost {
		_ = resp.WriteError(fmt.Errorf("host.file.presign_upload returned forbidden HTTP method %q", httpMethod))
		return
	}
	httpReq, err := http.NewRequestWithContext(ctx, httpMethod, uploadURL, bytes.NewReader(data))
	if err != nil {
		_ = resp.WriteError(fmt.Errorf("build presigned upload request: %w", err))
		return
	}
	httpReq.ContentLength = int64(len(data))
	httpReq.Header.Set("Content-Type", mimeType)
	for k, v := range presign.Headers {
		httpReq.Header.Set(k, v)
	}
	httpResp, err := b.uploadClient.Do(httpReq)
	if err != nil {
		_ = resp.WriteError(fmt.Errorf("execute presigned upload: %w", err))
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(httpResp.Body, 4096))
	_ = httpResp.Body.Close()
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		_ = resp.WriteError(fmt.Errorf("presigned upload returned HTTP %d", httpResp.StatusCode))
		return
	}

	var commit HostFileUploadResult
	err = b.caller.CallHost(ctx, MethodHostFileCommit, HostFileCommitParams{
		RunToken:  bctx.RunToken,
		UploadID:  presign.UploadID,
		SHA256:    shaHex,
		SizeBytes: int64(len(data)),
	}, &commit)
	if err != nil {
		_ = resp.WriteError(fmt.Errorf("host.file.commit failed: %w", err))
		return
	}
	targetURL := commit.URL
	if targetURL == "" {
		targetURL = commit.URI
	}
	_ = resp.WriteResponse("struct", map[string]any{
		"url":        targetURL,
		"uri":        commit.URI,
		"blob_key":   commit.BlobKey,
		"stream_url": commit.StreamURL,
		"mime_type":  mimeType,
		"size_bytes": len(data),
		"sha256":     shaHex,
		"mode":       "presigned",
	})
}

// CredentialRefreshResult carries a freshly minted short-lived OAuth2 access token from L1.
// Mirrors fdbase/server/pkg/extsdk.WireHostCredentialRefreshResult.
type CredentialRefreshResult struct {
	CredentialID string    `json:"credential_id,omitempty"`
	AccessToken  string    `json:"access_token"`
	TokenType    string    `json:"token_type,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	TokenField   string    `json:"token_field,omitempty"`
}

// RefreshCredential requests L1 to perform a singleflight OAuth2 refresh.
// Sidecar never receives or stores client_secret or refresh_token.
func (b *Bridge) RefreshCredential(ctx context.Context, bctx runner.BackcallContext, credentialID, credentialSlot string) (*CredentialRefreshResult, error) {
	if b.caller == nil {
		return nil, errors.New("backcall: host rpc caller unavailable")
	}
	var out CredentialRefreshResult
	err := b.caller.CallHost(ctx, MethodHostCredentialRefresh, HostCredentialRefreshParams{
		RunToken:       bctx.RunToken,
		CredentialID:   credentialID,
		CredentialSlot: credentialSlot,
		ForceRefresh:   true,
	}, &out)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return nil, errors.New("host.credential.refresh returned empty access_token")
	}
	return &out, nil
}

// SanitizeCredentialsForSubprocess clones credentials while stripping client_secret
// and refresh_token so long-lived OAuth secrets NEVER enter UID 10002 Python subprocesses.
func SanitizeCredentialsForSubprocess(creds map[string]any) map[string]any {
	if len(creds) == 0 {
		return nil
	}
	out := make(map[string]any, len(creds))
	for k, v := range creds {
		lower := strings.ToLower(strings.TrimSpace(k))
		if lower == "client_secret" || lower == "refresh_token" ||
			strings.HasSuffix(lower, "_client_secret") || strings.HasSuffix(lower, "_refresh_token") {
			continue
		}
		out[k] = v
	}
	return out
}

// IsUnauthorizedError reports whether a plugin invocation error indicates an expired OAuth2 token (HTTP 401).
func IsUnauthorizedError(err error) bool {
	if err == nil {
		return false
	}
	var ep runner.ErrorPayload
	if errors.As(err, &ep) {
		et := strings.ToLower(ep.ErrorType)
		if strings.Contains(et, "unauthorized") || strings.Contains(et, "token_expired") || strings.Contains(et, "401") {
			return true
		}
		if code, ok := ep.Args["status_code"]; ok {
			if fmt.Sprint(code) == "401" {
				return true
			}
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "401") || strings.Contains(msg, "unauthorized") || strings.Contains(msg, "token_expired")
}

func decodeRawMap(raw map[string]json.RawMessage, dst any) error {
	b, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}

func buildKVScopeKey(pluginID, spaceID string) string {
	clean := func(s string) string {
		s = strings.TrimSpace(s)
		s = strings.ReplaceAll(s, "..", "_")
		s = strings.ReplaceAll(s, "\x00", "")
		return s
	}
	raw := fmt.Sprintf("dify:%s:%s", clean(pluginID), clean(spaceID))
	if len(raw) <= MaxKVScopeKeyLen {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	return "dify:sha256:" + hex.EncodeToString(sum[:16])
}

func sanitizeWireFilename(raw string) string {
	name := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	name = path.Base(name)
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x20 || c == 0x7f || c == '/' || c == '\\' {
			continue
		}
		b.WriteByte(c)
	}
	clean := strings.ReplaceAll(strings.TrimSpace(b.String()), "..", "_")
	if clean == "" || clean == "." || clean == ".." {
		return "upload.bin"
	}
	if len(clean) > 255 {
		clean = clean[:255]
	}
	return clean
}

func normalizeWireMimeType(primary, secondary string) string {
	mt := strings.TrimSpace(primary)
	if mt == "" {
		mt = strings.TrimSpace(secondary)
	}
	if semi := strings.IndexByte(mt, ';'); semi >= 0 {
		mt = strings.TrimSpace(mt[:semi])
	}
	mt = strings.ToLower(mt)
	if mt == "" || len(mt) > 128 {
		return "application/octet-stream"
	}
	slash := strings.IndexByte(mt, '/')
	if slash <= 0 || slash >= len(mt)-1 || strings.IndexByte(mt[slash+1:], '/') >= 0 {
		return "application/octet-stream"
	}
	isLowerAlnum := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
	}
	isToken := func(s string) bool {
		if len(s) == 0 || !isLowerAlnum(s[0]) {
			return false
		}
		for i := 1; i < len(s); i++ {
			c := s[i]
			if !isLowerAlnum(c) && c != '.' && c != '-' && c != '+' && c != '_' {
				return false
			}
		}
		return true
	}
	if !isToken(mt[:slash]) || !isToken(mt[slash+1:]) {
		return "application/octet-stream"
	}
	return mt
}

func normalizeLLMMessages(rawMsgs []map[string]any) []HostLLMMessage {
	out := make([]HostLLMMessage, 0, len(rawMsgs))
	for _, m := range rawMsgs {
		if m == nil {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(fmt.Sprint(m["role"])))
		switch role {
		case "system", "user", "assistant", "tool":
		default:
			role = "user"
		}
		var content string
		switch v := m["content"].(type) {
		case nil:
			content = ""
		case string:
			content = v
		default:
			if b, err := json.Marshal(v); err == nil {
				content = string(b)
			}
		}
		name := ""
		if n, ok := m["name"].(string); ok {
			name = strings.TrimSpace(n)
		}
		out = append(out, HostLLMMessage{
			Role:    role,
			Content: content,
			Name:    name,
		})
	}
	return out
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case json.Number:
		n, err := x.Int64()
		return int(n), err == nil
	default:
		return 0, false
	}
}

func asFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}
