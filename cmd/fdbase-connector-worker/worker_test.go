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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/netsec"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/wireenv"
)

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

type hostSession struct {
	pipe     *inMemPipe
	nextID   atomic.Uint64
	regReady chan wireclient.RegisterParams

	mu          sync.Mutex
	pending     map[uint64]chan wireclient.Frame
	credRefresh func(extsdk.WireHostCredentialRefreshParams) extsdk.WireHostCredentialRefreshResult
	vaultGet    func(extsdk.WireHostVaultParams) extsdk.WireHostVaultResult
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
			if f.Method != "" {
				h.handlePluginRequest(f)
				continue
			}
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
	case wireclient.MethodHostCredentialRefresh:
		var cp extsdk.WireHostCredentialRefreshParams
		_ = json.Unmarshal(f.Params, &cp)
		var cr extsdk.WireHostCredentialRefreshResult
		if h.credRefresh != nil {
			cr = h.credRefresh(cp)
		}
		resBytes, _ := json.Marshal(cr)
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

func TestSelectConnectorSpecsAndFailClosed(t *testing.T) {
	allSpecs, err := SelectConnectorSpecs("all")
	if err != nil {
		t.Fatalf("SelectConnectorSpecs(all) failed: %v", err)
	}
	if len(allSpecs) != 11 {
		t.Fatalf("expected 11 official connectors, got %d", len(allSpecs))
	}
	var kbCount, pmCount int
	for _, s := range allSpecs {
		if s.Kind == KindKB {
			kbCount++
		} else if s.Kind == KindPM {
			pmCount++
		}
	}
	if kbCount != 7 || pmCount != 4 {
		t.Fatalf("expected 7 KB + 4 PM connectors, got %d KB + %d PM", kbCount, pmCount)
	}

	subSpecs, err := SelectConnectorSpecs("ext-conn-feishu-docs, ext-conn-github")
	if err != nil {
		t.Fatalf("SelectConnectorSpecs subset failed: %v", err)
	}
	if len(subSpecs) != 2 || subSpecs[0].Slug != "ext-conn-feishu-docs" || subSpecs[1].Slug != "ext-conn-github" {
		t.Fatalf("unexpected subset: %+v", subSpecs)
	}

	for _, bad := range []string{"ext-conn-unknown", "ext-conn-github,ext-conn-bogus", "ext-conn-github,ext-conn-github", "ext-conn-github,", ","} {
		if _, err := SelectConnectorSpecs(bad); err == nil {
			t.Fatalf("expected fail-closed error for %q, got nil", bad)
		}
	}
}

func TestCLIVersionAndFailClosedFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := RunCLI(context.Background(), []string{"--version"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "fdbase-connector-worker ") {
		t.Fatalf("unexpected --version result: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := RunCLI(context.Background(), []string{"--plugins=ext-conn-invalid"}, &stdout, &stderr); code != 2 {
		t.Fatalf("expected exit 2 for unknown connector slug, got %d", code)
	}

	stdout.Reset()
	stderr.Reset()
	if code := RunCLI(context.Background(), []string{"--tokens-json=invalid"}, &stdout, &stderr); code != 2 {
		t.Fatalf("expected exit 2 for invalid --tokens-json, got %d", code)
	}

	stdout.Reset()
	stderr.Reset()
	if code := RunCLI(context.Background(), []string{"--fdbase-internal-url=ftp://bad-scheme"}, &stdout, &stderr); code != 2 {
		t.Fatalf("expected exit 2 for invalid --fdbase-internal-url, got %d", code)
	}
}

func TestConnectorSlotIsolationEgressRateLimitGuardAndVFS(t *testing.T) {
	worker, err := NewMultiplexWorker(WorkerConfig{
		Version:           "0.12.0",
		Plugins:           "ext-conn-github,ext-conn-linear,ext-conn-jira",
		Transport:         wireenv.TransportUnixSocket,
		SocketPath:        "/tmp/fdbase-conn-iso.sock",
		Token:             "default-tok",
		TokensJSON:        `{"ext-conn-linear":"linear-tok"}`,
		FDBaseInternalURL: "http://fdbase:8080",
	})
	if err != nil {
		t.Fatalf("NewMultiplexWorker failed: %v", err)
	}
	defer worker.Close()

	ghSlot, _ := worker.Slot("ext-conn-github")
	linSlot, _ := worker.Slot("ext-conn-linear")
	jiraSlot, _ := worker.Slot("ext-conn-jira")

	// 1. wireclient.DefaultConfig Reconnect=true & per-slug token isolation.
	if !ghSlot.WireConfig.Reconnect || !linSlot.WireConfig.Reconnect || !jiraSlot.WireConfig.Reconnect {
		t.Fatal("expected Reconnect=true on all connector slots")
	}
	if ghSlot.WireConfig.Token != "default-tok" || linSlot.WireConfig.Token != "linear-tok" {
		t.Fatalf("unexpected tokens: gh=%q lin=%q", ghSlot.WireConfig.Token, linSlot.WireConfig.Token)
	}

	// 2. Origin-pinned VFSStreamClient rejects cross-origin targets.
	if ghSlot.VFSClient == nil || ghSlot.VFSClient.PinnedOrigin() != "http://fdbase:8080" {
		t.Fatalf("unexpected VFS pinned origin: %v", ghSlot.VFSClient)
	}
	if _, err := ghSlot.VFSClient.ValidateTargetURL("http://fdbase:8080/api/v1/ext/vfs-stream/tkt1"); err != nil {
		t.Fatalf("expected pinned VFS URL to validate, got %v", err)
	}
	if _, err := ghSlot.VFSClient.ValidateTargetURL("https://evil.example.com/api/v1/ext/vfs-stream/tkt1"); !errors.Is(err, netsec.ErrOriginMismatch) {
		t.Fatalf("expected ErrOriginMismatch for cross-origin VFS URL, got %v", err)
	}

	// 3. Per-slot SSRF & egressDomains isolation.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	reqToLinear, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.linear.app/graphql", nil)
	if _, err := ghSlot.HTTPClient.Do(reqToLinear); !errors.Is(err, netsec.ErrEgressDenied) {
		t.Fatalf("expected ErrEgressDenied when github slot calls api.linear.app, got %v", err)
	}
	reqToIMDS, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://169.254.169.254/latest/meta-data", nil)
	if _, err := ghSlot.HTTPClient.Do(reqToIMDS); !errors.Is(err, netsec.ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked when github slot calls IMDS, got %v", err)
	}
	reqToGitHub, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/org/repo", nil)
	if _, err := linSlot.HTTPClient.Do(reqToGitHub); !errors.Is(err, netsec.ErrEgressDenied) {
		t.Fatalf("expected ErrEgressDenied when linear slot calls api.github.com, got %v", err)
	}

	// 4. Per-slot TenantRateLimiter isolation: 429 on github must NOT throttle linear.
	beforeGH := ghSlot.RateLimiter.CurrentQPS("org-acme")
	beforeLin := linSlot.RateLimiter.CurrentQPS("org-acme")
	ghSlot.RateLimiter.ObserveResponse("org-acme", http.StatusTooManyRequests)
	afterGH := ghSlot.RateLimiter.CurrentQPS("org-acme")
	afterLin := linSlot.RateLimiter.CurrentQPS("org-acme")
	if afterGH >= beforeGH {
		t.Fatalf("expected github QPS to decrease after 429: before=%v after=%v", beforeGH, afterGH)
	}
	if afterLin != beforeLin {
		t.Fatalf("rate limiter leaked across slots: linear QPS changed %v -> %v", beforeLin, afterLin)
	}

	// 5. Per-slot WritebackGuard & AntiLoopGuard isolation: GitHub's state never leaks into Jira.
	req := extsdk.WritebackRequest{
		RequestID:   "req-shared-id",
		ConnectorID: "conn-1",
		SpaceSlug:   "eng",
		Operation:   "update_issue",
		ApprovalID:  "apv-1",
		Payload:     map[string]any{"external_id": "ISSUE-42", "status": "done"},
	}
	if _, err := ghSlot.handlePMWriteback(ctx, extsdk.Principal{OrgID: "org-1"}, req); err != nil {
		t.Fatalf("github writeback failed: %v", err)
	}
	if !ghSlot.AntiLoopGuard.ShouldSuppressInbound(ctx, "ISSUE-42", map[string]any{"status": "done"}) {
		t.Fatal("expected github AntiLoopGuard to suppress matching outbound echo")
	}
	if jiraSlot.AntiLoopGuard.ShouldSuppressInbound(ctx, "ISSUE-42", map[string]any{"status": "done"}) {
		t.Fatal("AntiLoopGuard leaked from github slot into jira slot")
	}
	if jiraSlot.WritebackExecutions() != 0 {
		t.Fatalf("expected jira WritebackExecutions=0, got %d", jiraSlot.WritebackExecutions())
	}
	// Same RequestID on Jira must execute independently (not hit GitHub's idempotency cache).
	if _, err := jiraSlot.handlePMWriteback(ctx, extsdk.Principal{OrgID: "org-1"}, req); err != nil {
		t.Fatalf("jira writeback failed: %v", err)
	}
	if jiraSlot.WritebackExecutions() != 1 {
		t.Fatalf("WritebackGuard leaked across slots: expected jira execs=1, got %d", jiraSlot.WritebackExecutions())
	}
}

func TestMultiplexConnectorPipesKBAndPMAndGracefulDrain(t *testing.T) {
	fixedNow := time.Date(2026, 4, 15, 13, 30, 0, 0, time.UTC)

	selected := []string{
		"ext-conn-feishu-docs",
		"ext-conn-notion",
		"ext-conn-github",
		"ext-conn-linear",
	}
	pipes := make(map[string]*inMemPipe, len(selected))
	hosts := make(map[string]*hostSession, len(selected))
	for _, slug := range selected {
		p := newInMemPipe()
		pipes[slug] = p
		hosts[slug] = newHostSession(p)
	}

	var credRefreshCalls atomic.Int32
	var orgBVaultCalls atomic.Int32
	hosts["ext-conn-github"].credRefresh = func(p extsdk.WireHostCredentialRefreshParams) extsdk.WireHostCredentialRefreshResult {
		credRefreshCalls.Add(1)
		return extsdk.WireHostCredentialRefreshResult{
			CredentialID: p.CredentialID,
			AccessToken:  "transient-gh-access-token",
			TokenType:    "Bearer",
			ExpiresAt:    fixedNow.Add(10 * time.Minute),
		}
	}
	hosts["ext-conn-github"].vaultGet = func(vp extsdk.WireHostVaultParams) extsdk.WireHostVaultResult {
		if vp.OrgID == "org-b" || vp.OrgID == "" {
			orgBVaultCalls.Add(1)
		}
		return extsdk.WireHostVaultResult{Found: false}
	}

	worker, err := NewMultiplexWorker(WorkerConfig{
		Version:           "0.12.0",
		Plugins:           strings.Join(selected, ","),
		Transport:         wireenv.TransportUnixSocket,
		SocketPath:        "/tmp/fdbase-conn-mux.sock",
		Token:             "worker-conn-token",
		FDBaseInternalURL: "http://fdbase:8080",
		ShutdownTimeout:   3 * time.Second,
		Now:               func() time.Time { return fixedNow },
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

	// 1. Verify concurrent plugin.register across all 4 isolated pipes.
	for _, slug := range selected {
		select {
		case reg := <-hosts[slug].regReady:
			if reg.PluginSlug != slug {
				t.Fatalf("pipe %s registered wrong slug %q", slug, reg.PluginSlug)
			}
			spec, _ := LookupConnectorSpec(slug)
			if !slices.Equal(reg.Manifest.Permissions.EgressDomains, spec.EgressDomains) {
				t.Fatalf("pipe %s egressDomains=%v, want %v", slug, reg.Manifest.Permissions.EgressDomains, spec.EgressDomains)
			}
			if spec.Kind == KindKB && len(reg.Tools) != 3 {
				t.Fatalf("KB connector %s expected 3 canonical tools, got %d", slug, len(reg.Tools))
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s plugin.register", slug)
		}
	}

	callCtx, cancelCall := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelCall()

	// 2. KB connector handlers: tool.list, tool.invoke, search.query, resource.resolve, discover_schema, sync_batch.
	toolListFrame, err := hosts["ext-conn-feishu-docs"].Call(callCtx, wireclient.MethodToolList, nil)
	if err != nil || toolListFrame.Error != nil {
		t.Fatalf("tool.list failed: %v %v", err, toolListFrame.Error)
	}
	var tools []extsdk.ToolSpec
	_ = json.Unmarshal(toolListFrame.Result, &tools)
	if len(tools) != 3 || tools[0].PluginSlug != "ext-conn-feishu-docs" {
		t.Fatalf("unexpected KB tool.list result: %+v", tools)
	}

	syncDeltaArgs, _ := json.Marshal(map[string]any{
		"binding_id": "bind-1",
		"space_slug": "docs",
		"root_ref":   "fld_root",
	})
	toolInvFrame, err := hosts["ext-conn-feishu-docs"].Call(callCtx, wireclient.MethodToolInvoke, extsdk.ToolInvocation{
		ToolName:  extsdk.ToolConnectorSyncDelta,
		Arguments: syncDeltaArgs,
		SpaceSlug: "docs",
	})
	if err != nil || toolInvFrame.Error != nil {
		t.Fatalf("KB tool.invoke sync_delta failed: %v %v", err, toolInvFrame.Error)
	}

	searchFrame, err := hosts["ext-conn-feishu-docs"].Call(callCtx, wireclient.MethodSearchQuery, wireclient.SearchQueryParams{
		Query: extsdk.SearchQuery{Query: "roadmap", SpaceSlugs: []string{"docs"}},
	})
	if err != nil || searchFrame.Error != nil {
		t.Fatalf("KB search.query failed: %v %v", err, searchFrame.Error)
	}

	resFrame, err := hosts["ext-conn-feishu-docs"].Call(callCtx, wireclient.MethodResourceResolve, wireclient.ResourceResolveParams{
		URI: "fdb://docs/feishu/doc_1",
	})
	if err != nil || resFrame.Error != nil {
		t.Fatalf("KB resource.resolve failed: %v %v", err, resFrame.Error)
	}
	var resolved extsdk.ResolvedResource
	_ = json.Unmarshal(resFrame.Result, &resolved)
	if resolved.Provider != "ext-conn-feishu-docs" {
		t.Fatalf("unexpected resource provider: %q", resolved.Provider)
	}

	// Verify ext-conn-notion stayed isolated at 0 requests.
	notionHealth, err := hosts["ext-conn-notion"].Call(callCtx, wireclient.MethodPluginHealth, nil)
	if err != nil || notionHealth.Error != nil {
		t.Fatalf("notion health failed: %v %v", err, notionHealth.Error)
	}
	var nh extsdk.HealthStatus
	_ = json.Unmarshal(notionHealth.Result, &nh)
	if nh.Details["requests_handled"] != "0" || nh.Details["persistent_state"] != "none" {
		t.Fatalf("ext-conn-notion isolation violated: %+v", nh.Details)
	}

	// 3. PM connector handlers: discover_schema, sync_batch (with transient host.credential.refresh), writeback (HITL), ingest_webhook (AntiLoop).
	discFrame, err := hosts["ext-conn-github"].Call(callCtx, wireclient.MethodConnectorDiscoverSchema, wireclient.ConnectorDiscoverSchemaParams{
		Principal: extsdk.Principal{OrgID: "org-1"},
		Request: extsdk.DiscoverSchemaRequest{
			ConnectorID: "conn-gh-1",
			SpaceSlug:   "eng",
			Config:      map[string]any{"run_token": "rt_1", "credential_id": "cred_gh_1"},
		},
	})
	if err != nil || discFrame.Error != nil {
		t.Fatalf("PM discover_schema failed: %v %v", err, discFrame.Error)
	}
	if credRefreshCalls.Load() != 1 {
		t.Fatalf("expected transient host.credential.refresh to be called once, got %d", credRefreshCalls.Load())
	}

	syncFrame, err := hosts["ext-conn-github"].Call(callCtx, wireclient.MethodConnectorSyncBatch, wireclient.ConnectorSyncBatchParams{
		Principal: extsdk.Principal{OrgID: "org-1"},
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn-gh-1",
			SpaceSlug:   "eng",
			SourceTable: "github_issues",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
		},
	})
	if err != nil || syncFrame.Error != nil {
		t.Fatalf("PM sync_batch failed: %v %v", err, syncFrame.Error)
	}

	// HITL WritebackGuard: missing ApprovalID MUST fail closed!
	noApprovalFrame, err := hosts["ext-conn-github"].Call(callCtx, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Principal: extsdk.Principal{OrgID: "org-1"},
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-no-apv",
			ConnectorID: "conn-gh-1",
			SpaceSlug:   "eng",
			Operation:   "update_issue",
			Payload:     map[string]any{"external_id": "GH-77", "status": "in_progress"},
			Secrets:     map[string]string{"access_token": "gho-transient-do-not-leak"},
		},
	})
	if err != nil {
		t.Fatalf("transport error: %v", err)
	}
	if noApprovalFrame.Error == nil || !strings.Contains(noApprovalFrame.Error.Message, "approval_id") {
		t.Fatalf("expected HITL approval_id error, got err=%+v result=%s", noApprovalFrame.Error, string(noApprovalFrame.Result))
	}
	if strings.Contains(noApprovalFrame.Error.Message, "gho-transient-do-not-leak") {
		t.Fatalf("transient secret leaked into writeback error: %q", noApprovalFrame.Error.Message)
	}

	// Valid ApprovalID succeeds & caches idempotently for duplicate RequestID.
	wbParams := wireclient.ConnectorWritebackParams{
		Principal: extsdk.Principal{OrgID: "org-1"},
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-idem-1",
			ConnectorID: "conn-gh-1",
			SpaceSlug:   "eng",
			Operation:   "update_issue",
			ApprovalID:  "apv-approved-42",
			Payload:     map[string]any{"external_id": "GH-77", "status": "in_progress", "title": "Fix bug"},
		},
	}
	wbOK1, err := hosts["ext-conn-github"].Call(callCtx, wireclient.MethodConnectorWriteback, wbParams)
	if err != nil || wbOK1.Error != nil {
		t.Fatalf("approved writeback failed: %v %v", err, wbOK1.Error)
	}
	wbOK2, err := hosts["ext-conn-github"].Call(callCtx, wireclient.MethodConnectorWriteback, wbParams)
	if err != nil || wbOK2.Error != nil {
		t.Fatalf("idempotent replay writeback failed: %v %v", err, wbOK2.Error)
	}
	ghSlot, _ := worker.Slot("ext-conn-github")
	if ghSlot.WritebackExecutions() != 1 {
		t.Fatalf("expected WritebackGuard idempotency to execute once, got %d", ghSlot.WritebackExecutions())
	}

	// 4. PM ingest_webhook: fail-closed bad sig, echo suppression via AntiLoopGuard, human edit pass-through.
	webhookSecret := "transient-gh-wh-secret"
	echoBody := []byte(`{"event_type":"issues.edited","external_id":"GH-77","status":"in_progress","title":"Fix bug"}`)
	badWhFrame, err := hosts["ext-conn-github"].Call(callCtx, wireclient.MethodConnectorIngestWebhook, wireclient.ConnectorIngestWebhookParams{
		Principal: extsdk.Principal{OrgID: "org-1"},
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn-gh-1",
			SpaceSlug:   "eng",
			SourceTable: "github_issues",
			DeliveryID:  "deliv-bad",
			Headers:     map[string]string{"X-Hub-Signature-256": "sha256=bad"},
			RawBody:     echoBody,
			Secrets:     map[string]string{"webhook_secret": webhookSecret},
		},
	})
	if err != nil || badWhFrame.Error != nil {
		t.Fatalf("bad webhook call failed: %v %v", err, badWhFrame.Error)
	}
	var badWhRes extsdk.IngestWebhookResponse
	_ = json.Unmarshal(badWhFrame.Result, &badWhRes)
	if badWhRes.Verified || !badWhRes.Rejected {
		t.Fatalf("expected bad webhook signature to fail closed, got %+v", badWhRes)
	}

	signGitHub := func(body []byte) string {
		mac := hmac.New(sha256.New, []byte(webhookSecret))
		mac.Write(body)
		return "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}

	// Echo matching outbound writeback fields MUST be suppressed (Ignored=true).
	echoWhFrame, err := hosts["ext-conn-github"].Call(callCtx, wireclient.MethodConnectorIngestWebhook, wireclient.ConnectorIngestWebhookParams{
		Principal: extsdk.Principal{OrgID: "org-1"},
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn-gh-1",
			SpaceSlug:   "eng",
			SourceTable: "github_issues",
			DeliveryID:  "deliv-echo",
			Headers:     map[string]string{"X-Hub-Signature-256": signGitHub(echoBody)},
			RawBody:     echoBody,
			Secrets:     map[string]string{"webhook_secret": webhookSecret},
		},
	})
	if err != nil || echoWhFrame.Error != nil {
		t.Fatalf("echo webhook failed: %v %v", err, echoWhFrame.Error)
	}
	var echoWhRes extsdk.IngestWebhookResponse
	_ = json.Unmarshal(echoWhFrame.Result, &echoWhRes)
	if !echoWhRes.Verified || !echoWhRes.Ignored {
		t.Fatalf("expected outbound echo to be verified and suppressed by AntiLoopGuard, got %+v", echoWhRes)
	}

	// Genuine human edit changing status MUST pass through (Ignored=false, 1 record).
	humanBody := []byte(`{"event_type":"issues.edited","external_id":"GH-77","status":"done","title":"Fix bug"}`)
	humanWhFrame, err := hosts["ext-conn-github"].Call(callCtx, wireclient.MethodConnectorIngestWebhook, wireclient.ConnectorIngestWebhookParams{
		Principal: extsdk.Principal{OrgID: "org-1"},
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn-gh-1",
			SpaceSlug:   "eng",
			SourceTable: "github_issues",
			DeliveryID:  "deliv-human",
			Headers:     map[string]string{"X-Hub-Signature-256": signGitHub(humanBody)},
			RawBody:     humanBody,
			Secrets:     map[string]string{"webhook_secret": webhookSecret},
		},
	})
	if err != nil || humanWhFrame.Error != nil {
		t.Fatalf("human edit webhook failed: %v %v", err, humanWhFrame.Error)
	}
	var humanWhRes extsdk.IngestWebhookResponse
	_ = json.Unmarshal(humanWhFrame.Result, &humanWhRes)
	if !humanWhRes.Verified || humanWhRes.Ignored || len(humanWhRes.Records) != 1 {
		t.Fatalf("expected human edit to pass through AntiLoopGuard with 1 record, got %+v", humanWhRes)
	}

	// Regression: cross-tenant host.vault.get bypass via untrusted org_id in req.Config/Payload MUST fail closed with 0 Vault calls for org-b!
	// 4a. discover_schema: org-a attempting to read org-b's vault_key -> denied!
	crossDisc, err := hosts["ext-conn-github"].Call(callCtx, wireclient.MethodConnectorDiscoverSchema, wireclient.ConnectorDiscoverSchemaParams{
		Principal: extsdk.Principal{OrgID: "org-a", SpaceSlug: "eng"},
		Request: extsdk.DiscoverSchemaRequest{
			ConnectorID: "conn-gh-1",
			SpaceSlug:   "eng",
			Config:      map[string]any{"vault_key": "victim-key", "org_id": "org-b"},
		},
	})
	if err != nil || crossDisc.Error == nil {
		t.Fatalf("expected cross-tenant discover_schema vault lookup to fail closed, err=%v rpcErr=%v", err, crossDisc.Error)
	}

	// 4b. sync_batch: unauthenticated principal attempting org-b vault_key -> denied!
	unauthSync, err := hosts["ext-conn-github"].Call(callCtx, wireclient.MethodConnectorSyncBatch, wireclient.ConnectorSyncBatchParams{
		Principal: extsdk.Principal{},
		Request: extsdk.SyncBatchRequest{
			ConnectorID: "conn-gh-1",
			SpaceSlug:   "eng",
			SourceTable: "github_issues",
			SyncMode:    extsdk.SyncModeIncrementalCursor,
			Config:      map[string]any{"vault_key": "victim-key", "org_id": "org-b"},
		},
	})
	if err != nil || unauthSync.Error == nil {
		t.Fatalf("expected unauthenticated sync_batch vault lookup to fail closed, err=%v rpcErr=%v", err, unauthSync.Error)
	}

	// 4c. writeback: org-a passing org-b in Payload -> denied!
	crossWB, err := hosts["ext-conn-github"].Call(callCtx, wireclient.MethodConnectorWriteback, wireclient.ConnectorWritebackParams{
		Principal: extsdk.Principal{OrgID: "org-a", SpaceSlug: "eng"},
		Request: extsdk.WritebackRequest{
			RequestID:   "wb-cross-tenant",
			ConnectorID: "conn-gh-1",
			SpaceSlug:   "eng",
			Operation:   "update_issue",
			ApprovalID:  "apv-ok",
			Payload:     map[string]any{"vault_key": "victim-key", "org_id": "org-b", "external_id": "GH-88"},
		},
	})
	if err != nil || crossWB.Error == nil {
		t.Fatalf("expected cross-tenant writeback vault lookup to fail closed, err=%v rpcErr=%v", err, crossWB.Error)
	}

	// 4d. ingest_webhook: org-a (or empty principal) passing org-b in Config with webhook_vault_key -> rejected!
	crossWH, err := hosts["ext-conn-github"].Call(callCtx, wireclient.MethodConnectorIngestWebhook, wireclient.ConnectorIngestWebhookParams{
		Principal: extsdk.Principal{OrgID: "org-a", SpaceSlug: "eng"},
		Request: extsdk.IngestWebhookRequest{
			ConnectorID: "conn-gh-1",
			SpaceSlug:   "eng",
			SourceTable: "github_issues",
			DeliveryID:  "deliv-cross",
			Headers:     map[string]string{"X-Hub-Signature-256": signGitHub(humanBody)},
			RawBody:     humanBody,
			Config:      map[string]any{"webhook_vault_key": "victim-wh-key", "org_id": "org-b"},
		},
	})
	if err != nil || crossWH.Error != nil {
		t.Fatalf("cross-tenant ingest_webhook transport failed: %v %v", err, crossWH.Error)
	}
	var crossWHRes extsdk.IngestWebhookResponse
	_ = json.Unmarshal(crossWH.Result, &crossWHRes)
	if crossWHRes.Verified || !crossWHRes.Rejected {
		t.Fatalf("expected cross-tenant ingest_webhook vault lookup to be rejected, got %+v", crossWHRes)
	}
	if orgBVaultCalls.Load() != 0 {
		t.Fatalf("expected 0 host.vault.get calls targeting org-b or empty org, got %d", orgBVaultCalls.Load())
	}

	// 5. rpc.cancel over pipe aborts in-flight RPC on ext-conn-linear.
	linSlot, _ := worker.Slot("ext-conn-linear")
	started := make(chan struct{})
	canceled := make(chan struct{})
	linSlot.Client.HandleMethod("test.slow_sync", func(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return nil, ctx.Err()
	})

	slowDone := make(chan wireclient.Frame, 1)
	go func() {
		f, _ := hosts["ext-conn-linear"].Call(callCtx, "test.slow_sync", nil)
		slowDone <- f
	}()
	<-started
	slowID := hosts["ext-conn-linear"].nextID.Load()
	if err := hosts["ext-conn-linear"].SendCancel(slowID, "abort_sync"); err != nil {
		t.Fatalf("SendCancel failed: %v", err)
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for rpc.cancel on linear slot")
	}
	select {
	case resp := <-slowDone:
		if resp.Error == nil || resp.Error.Code != wireclient.CodeCanceled {
			t.Fatalf("expected CodeCanceled, got %+v", resp.Error)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for canceled response")
	}

	// 6. Graceful drain within ShutdownTimeout.
	cancelRun()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("expected clean graceful drain, got error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("connector worker did not drain within timeout")
	}
}

func TestConnectorWorkerAll11ManifestsAndSecretsCleared(t *testing.T) {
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

	if got := len(worker.Slots()); got != 11 {
		t.Fatalf("expected 11 connector slots, got %d", got)
	}
	for _, sl := range worker.Slots() {
		if err := sl.Manifest.Validate(); err != nil {
			t.Fatalf("invalid manifest for %s: %v", sl.Spec.Slug, err)
		}
		if len(sl.EgressDomains) == 0 {
			t.Fatalf("missing egressDomains for %s", sl.Spec.Slug)
		}
		if !sl.WireConfig.Reconnect {
			t.Fatalf("expected Reconnect=true for %s", sl.Spec.Slug)
		}
	}

	// Verify transient req.Secrets map is wiped in place after handleDiscoverSchema returns.
	docsSlot, _ := worker.Slot("ext-conn-feishu-docs")
	transient := map[string]string{"access_token": "ephemeral-token-12345"}
	if _, err := docsSlot.handleDiscoverSchema(context.Background(), extsdk.Principal{OrgID: "org-1"}, extsdk.DiscoverSchemaRequest{
		ConnectorID: "c1",
		SpaceSlug:   "kb",
		Secrets:     transient,
	}); err != nil {
		t.Fatalf("handleDiscoverSchema failed: %v", err)
	}
	if len(transient) != 0 {
		t.Fatalf("expected transient Secrets map to be cleared after RPC, still has %d entries", len(transient))
	}
}
