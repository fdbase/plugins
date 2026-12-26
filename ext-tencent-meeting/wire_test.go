package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/ext-tencent-meeting/adapters"
	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
)

func TestManifestV2ValidAndMigrationsLoaded(t *testing.T) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		t.Fatalf("ParseManifestV2 failed: %v", err)
	}
	if err := extsdk.ValidateConnectorManifest(m); err != nil {
		t.Fatalf("ValidateConnectorManifest failed: %v", err)
	}
	if m.Slug != defaultPluginSlug {
		t.Fatalf("expected slug %q, got %q", defaultPluginSlug, m.Slug)
	}
	if m.Version != "0.2.0" || Version != "0.2.0" {
		t.Fatalf("expected version 0.2.0, got manifest=%q main=%q", m.Version, Version)
	}
	migs, err := LoadMigrations()
	if err != nil || len(migs) == 0 {
		t.Fatalf("expected embedded migrations, got len=%d err=%v", len(migs), err)
	}
	for _, tbl := range []string{"sync_bindings", "meeting_imports", "webhook_events", "ingest_jobs"} {
		if !strings.Contains(migs[0], tbl) {
			t.Fatalf("migration 0001_init.sql missing table %q", tbl)
		}
	}
}

// TestToolListNoConnectorCollision enforces Pitfall #5:
// tool.list MUST expose ONLY wemeet.* tools (ZERO connector.* tools to avoid hub.go collision),
// while tool.invoke MUST still handle connector.health_probe / connector.sync_delta / connector.resolve_acl point-to-point.
func TestToolListNoConnectorCollision(t *testing.T) {
	ctx := context.Background()
	plug, err := NewPlugin(PluginConfig{})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}
	defer plug.Close()

	// Seed one meeting so connector.sync_delta and wemeet.list_meetings have real data.
	_, err = plug.store.UpsertMeetingImport(ctx, "eng", normalizer.CanonicalMeetingPayload{
		SourceChannel: normalizer.ChannelEnterpriseAPI,
		QualityRank:   normalizer.QualityOfficialAPI,
		ExternalIDs:   normalizer.ExternalIDSet{RecordFileID: "rec_col_1"},
		Title:         "架构评审会",
		StartedAt:     time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC),
		Segments:      []normalizer.TranscriptSeg{{SpeakerName: "张三", StartMS: 1000, EndMS: 3000, Text: "确认双落点方案"}},
	}, false)
	if err != nil {
		t.Fatalf("seed meeting failed: %v", err)
	}

	// 1. Inspect tool.list over Wire v2 Dispatch (returns JSON array of ToolSpec)
	rawList, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list failed: %+v", rpcErr)
	}
	var tools []extsdk.ToolSpec
	if err := json.Unmarshal(rawList, &tools); err != nil {
		t.Fatalf("unmarshal tool.list failed: %v (raw=%s)", err, string(rawList))
	}
	if len(tools) == 0 {
		t.Fatalf("expected non-empty wemeet.* tools in tool.list")
	}
	for _, spec := range tools {
		if strings.HasPrefix(spec.Name, "connector.") {
			t.Fatalf("tool.list MUST NOT expose %q (causes hub.go cross-connector collision)", spec.Name)
		}
		if !strings.HasPrefix(spec.Name, "wemeet.") {
			t.Fatalf("unexpected non-wemeet tool %q in tool.list", spec.Name)
		}
	}
	for _, spec := range plug.client.Tools() {
		if strings.HasPrefix(spec.Name, "connector.") {
			t.Fatalf("client.Tools() MUST NOT expose %q", spec.Name)
		}
	}

	// 2. Point-to-point connector.health_probe via tool.invoke MUST succeed
	probeParams, _ := json.Marshal(extsdk.ToolInvocation{
		ToolName:  extsdk.ToolConnectorHealthProbe,
		Arguments: json.RawMessage(`{}`),
	})
	rawProbe, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolInvoke, probeParams)
	if rpcErr != nil {
		t.Fatalf("connector.health_probe invoke failed: %+v", rpcErr)
	}
	var probeRes extsdk.ToolResult
	if err := json.Unmarshal(rawProbe, &probeRes); err != nil || probeRes.IsError {
		t.Fatalf("unexpected health_probe result: %+v err=%v", probeRes, err)
	}

	// 3. Point-to-point connector.sync_delta via tool.invoke MUST return seeded meeting
	syncArgs, _ := json.Marshal(extsdk.ConnectorSyncDeltaInput{
		BindingID: "bnd_1",
		SpaceSlug: "eng",
		RootRef:   "all",
		Limit:     20,
	})
	syncParams, _ := json.Marshal(extsdk.ToolInvocation{
		ToolName:  extsdk.ToolConnectorSyncDelta,
		Arguments: syncArgs,
	})
	rawSync, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolInvoke, syncParams)
	if rpcErr != nil {
		t.Fatalf("connector.sync_delta invoke failed: %+v", rpcErr)
	}
	var syncRes extsdk.ToolResult
	if err := json.Unmarshal(rawSync, &syncRes); err != nil || syncRes.IsError {
		t.Fatalf("unexpected sync_delta result: %+v err=%v", syncRes, err)
	}
	var syncOut extsdk.ConnectorSyncDeltaOutput
	if err := json.Unmarshal(syncRes.Data, &syncOut); err != nil || len(syncOut.Items) != 1 {
		t.Fatalf("expected 1 synced item, got %+v err=%v", syncOut, err)
	}

	// 4. Point-to-point connector.resolve_acl via tool.invoke MUST succeed (fail-closed intersection)
	aclArgs, _ := json.Marshal(extsdk.ConnectorResolveACLInput{
		BindingID: "bnd_1",
		SpaceSlug: "eng",
	})
	aclParams, _ := json.Marshal(extsdk.ToolInvocation{
		ToolName:  extsdk.ToolConnectorResolveACL,
		Arguments: aclArgs,
	})
	rawACL, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolInvoke, aclParams)
	if rpcErr != nil {
		t.Fatalf("connector.resolve_acl invoke failed: %+v", rpcErr)
	}
	var aclRes extsdk.ToolResult
	if err := json.Unmarshal(rawACL, &aclRes); err != nil || aclRes.IsError {
		t.Fatalf("unexpected resolve_acl result: %+v err=%v", aclRes, err)
	}

	// 5. wemeet.list_meetings via tool.invoke MUST also succeed
	listCall, _ := json.Marshal(extsdk.ToolInvocation{
		ToolName:  ToolWemeetListMeetings,
		Arguments: json.RawMessage(`{"space_slug":"eng"}`),
	})
	rawWemeet, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolInvoke, listCall)
	if rpcErr != nil {
		t.Fatalf("wemeet.list_meetings invoke failed: %+v", rpcErr)
	}
	var wmRes extsdk.ToolResult
	if err := json.Unmarshal(rawWemeet, &wmRes); err != nil || wmRes.IsError || !strings.Contains(string(wmRes.Data), "rec_col_1") {
		t.Fatalf("unexpected wemeet.list_meetings result: %+v err=%v", wmRes, err)
	}

	// 6. Verify live Wire v2 frame rewriting routes incoming connector.sync_delta tool.invoke frames
	liveFrame := []byte(`{"jsonrpc":"2.0","id":7,"method":"tool.invoke","params":{"tool_name":"connector.sync_delta","arguments":{"binding_id":"bnd_1","space_slug":"eng","root_ref":"all"}}}`)
	rewritten := rewriteIncomingConnectorToolFrame(liveFrame)
	if !strings.Contains(string(rewritten), internalMethodConnectorInvoke) {
		t.Fatalf("expected live frame rewritten to %q, got %s", internalMethodConnectorInvoke, string(rewritten))
	}
}

func TestWireHTTPRoutesAndDualSinkFlow(t *testing.T) {
	ctx := context.Background()

	// Mock FDBase control plane for VFS Mirror (PUT /api/v1/spaces/{slug}/file) and Meetings Center (POST /api/v1/spaces/{slug}/meetings).
	var gotVFS, gotMeetings bool
	mockFDBase := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/spaces/eng/file":
			gotVFS = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"path":"meetings/tencent/2026-04/test.md","sha256":"abc123"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/spaces/eng/meetings":
			gotMeetings = true
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["enable_cross_meeting_voiceprint"] != false {
				t.Errorf("expected enable_cross_meeting_voiceprint=false, got %v", body["enable_cross_meeting_voiceprint"])
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"fdb_mtg_42","title":"周例会","source":"upload"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockFDBase.Close()

	plug, err := NewPlugin(PluginConfig{
		APIBaseURL: mockFDBase.URL,
	})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}
	defer plug.Close()

	invokeHTTP := func(method, p string, body any) wireclient.HTTPInvokeResult {
		var rawBody json.RawMessage
		if body != nil {
			b, _ := json.Marshal(body)
			rawBody = b
		}
		res, err := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
			Method: method,
			Path:   p,
			Body:   rawBody,
			Principal: extsdk.Principal{
				UserID:    "u_admin",
				OrgID:     "org_wemeet_test",
				SpaceSlug: "eng",
				Role:      extsdk.RoleAdmin,
			},
		})
		if err != nil {
			t.Fatalf("handleWireHTTP(%s %s) error: %v", method, p, err)
		}
		return res
	}

	// 1. GET /healthz
	h := invokeHTTP("GET", "/healthz", nil)
	if h.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz expected 200, got %d", h.StatusCode)
	}

	// 2. PUT /config with secrets -> GET /config MUST NOT echo secrets!
	putCfg := invokeHTTP("PUT", "/config", map[string]any{
		"auth_mode":                         "manual_only",
		"target_space_slug":                 "eng",
		"enable_vfs_markdown_mirror":        true,
		"enable_meetings_center_sink":       true,
		"allow_download_disabled_companion": false,
		"fdbase_pat":                        "SUPER_SECRET_PAT_VALUE",
		"secret_key":                        "SUPER_SECRET_KEY_VALUE",
	})
	if putCfg.StatusCode != http.StatusOK {
		t.Fatalf("PUT /config failed: %d %s", putCfg.StatusCode, string(putCfg.Body))
	}
	if strings.Contains(string(putCfg.Body), "SUPER_SECRET_PAT_VALUE") || strings.Contains(string(putCfg.Body), "SUPER_SECRET_KEY_VALUE") {
		t.Fatalf("PUT /config leaked secret in response: %s", string(putCfg.Body))
	}
	getCfg := invokeHTTP("GET", "/config", nil)
	if !strings.Contains(string(getCfg.Body), `"fdbase_pat":true`) || strings.Contains(string(getCfg.Body), "SUPER_SECRET") {
		t.Fatalf("GET /config unexpected body: %s", string(getCfg.Body))
	}

	// 3. POST /ingest/file -> triggers both VFS mirror and Meetings Center sink
	txt := "[00:00:05] 张三：大家好，今天评审 Q2 目标。\n[00:00:15] 李四：同意。"
	fRes := invokeHTTP("POST", "/ingest/file", map[string]any{
		"filename":         "q2-review.txt",
		"content_base64":   base64.StdEncoding.EncodeToString([]byte(txt)),
		"space_slug":       "eng",
		"title":            "Q2 目标评审",
		"consent_ack":      true,
		"consent_mode":     "explicit_banner",
		"retention_policy": "keep",
	})
	if fRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /ingest/file failed: %d %s", fRes.StatusCode, string(fRes.Body))
	}
	if !gotVFS || !gotMeetings {
		t.Fatalf("expected both sinks called (vfs=%v meetings=%v)", gotVFS, gotMeetings)
	}

	// 4. Chunked upload flow: /ingest/upload/init -> chunk -> complete
	initRes := invokeHTTP("POST", "/ingest/upload/init", map[string]any{
		"filename":         "chunked.txt",
		"total_size":       len(txt),
		"total_chunks":     2,
		"space_slug":       "eng",
		"consent_ack":      true,
		"consent_mode":     "explicit_banner",
		"retention_policy": "keep",
	})
	if initRes.StatusCode != http.StatusCreated {
		t.Fatalf("upload init failed: %d %s", initRes.StatusCode, string(initRes.Body))
	}
	var initOut struct {
		UploadID string `json:"upload_id"`
	}
	_ = json.Unmarshal(initRes.Body, &initOut)
	half := len(txt) / 2
	if c0 := invokeHTTP("POST", "/ingest/upload/chunk", map[string]any{
		"upload_id":   initOut.UploadID,
		"chunk_index": 0,
		"data_base64": base64.StdEncoding.EncodeToString([]byte(txt[:half])),
	}); c0.StatusCode != http.StatusOK {
		t.Fatalf("chunk 0 failed: %d %s", c0.StatusCode, string(c0.Body))
	}
	if c1 := invokeHTTP("POST", "/ingest/upload/chunk", map[string]any{
		"upload_id":   initOut.UploadID,
		"chunk_index": 1,
		"data_base64": base64.StdEncoding.EncodeToString([]byte(txt[half:])),
	}); c1.StatusCode != http.StatusOK {
		t.Fatalf("chunk 1 failed: %d %s", c1.StatusCode, string(c1.Body))
	}
	if comp := invokeHTTP("POST", "/ingest/upload/complete", map[string]any{"upload_id": initOut.UploadID}); comp.StatusCode != http.StatusOK {
		t.Fatalf("upload complete failed: %d %s", comp.StatusCode, string(comp.Body))
	}

	// 5. POST /ingest/browser rejects download_allowed=false with 403 when tenant toggle is false
	bReject := invokeHTTP("POST", "/ingest/browser", map[string]any{
		"title": "受限会议",
		"external_ids": map[string]any{
			"sharing_id": "cw_restricted_1",
		},
		"consent_meta": map[string]any{
			"consent_ack":      true,
			"consent_mode":     "announced_notice",
			"retention_policy": "keep",
		},
		"source_permissions": map[string]any{
			"download_allowed": false,
		},
		"segments": []map[string]any{{"speaker_name": "A", "start_ms": 0, "end_ms": 1000, "text": "hello"}},
	})
	if bReject.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for download_allowed=false, got %d %s", bReject.StatusCode, string(bReject.Body))
	}

	// 5b. POST /ingest/browser with explicit space_slug="custom-space" and download_allowed=true
	// MUST store the meeting in "custom-space" rather than overwriting with defaultSpace ("eng") or "default".
	bCustom := invokeHTTP("POST", "/ingest/browser", map[string]any{
		"space_slug": "custom-space",
		"title":      "伴侣跨空间导入测试",
		"external_ids": map[string]any{
			"sharing_id": "cw_custom_space_1",
		},
		"consent_meta": map[string]any{
			"consent_ack":      true,
			"consent_mode":     "announced_notice",
			"retention_policy": "keep",
		},
		"source_permissions": map[string]any{
			"download_allowed": true,
		},
		"segments": []map[string]any{{"speaker_name": "王五", "start_ms": 0, "end_ms": 2000, "text": "归档到 custom-space"}},
	})
	if bCustom.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for valid browser ingest, got %d %s", bCustom.StatusCode, string(bCustom.Body))
	}
	var bCustomOut struct {
		Meeting struct {
			ID        string `json:"id"`
			SpaceSlug string `json:"space_slug"`
		} `json:"meeting"`
	}
	if err := json.Unmarshal(bCustom.Body, &bCustomOut); err != nil {
		t.Fatalf("unmarshal browser ingest response failed: %v", err)
	}
	if bCustomOut.Meeting.SpaceSlug != "custom-space" {
		t.Fatalf("expected stored meeting space_slug %q, got %q", "custom-space", bCustomOut.Meeting.SpaceSlug)
	}
	storedCustom, err := plug.store.FindMeetingByAlias(ctx, "custom-space", "", "", "cw_custom_space_1")
	if err != nil || storedCustom.SpaceSlug != "custom-space" {
		t.Fatalf("expected meeting persisted in custom-space, got rec=%+v err=%v", storedCustom, err)
	}
	if _, err := plug.store.FindMeetingByAlias(ctx, "eng", "", "", "cw_custom_space_1"); err == nil {
		t.Fatalf("custom-space browser meeting must not leak into default space eng")
	}

	// 6. GET /meetings & GET /sync/status & GET /companion/userscript.js & GET /apps/ext-tencent-meeting/index.html
	mList := invokeHTTP("GET", "/meetings", nil)
	if mList.StatusCode != http.StatusOK || !strings.Contains(string(mList.Body), "Q2 目标评审") {
		t.Fatalf("GET /meetings unexpected: %d %s", mList.StatusCode, string(mList.Body))
	}
	sStatus := invokeHTTP("GET", "/sync/status", nil)
	if sStatus.StatusCode != http.StatusOK {
		t.Fatalf("GET /sync/status failed: %d", sStatus.StatusCode)
	}
	us := invokeHTTP("GET", "/companion/userscript.js", nil)
	if us.StatusCode != http.StatusOK || !strings.Contains(string(us.Body), "==UserScript==") {
		t.Fatalf("GET /companion/userscript.js failed: %d", us.StatusCode)
	}
	idx := invokeHTTP("GET", "/apps/ext-tencent-meeting/index.html", nil)
	if idx.StatusCode != http.StatusOK || idx.Headers[internalTransparentHdr] != "text" {
		t.Fatalf("GET /apps/ext-tencent-meeting/index.html failed: %d %+v", idx.StatusCode, idx.Headers)
	}
}

func TestStandaloneWebhookMux(t *testing.T) {
	token := "wh_test_token_123"
	aesKey := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG" // 43 chars
	plug, err := NewPlugin(PluginConfig{
		InitialSecrets: &RuntimeSecrets{
			WebhookToken:   token,
			EncodingAESKey: aesKey,
		},
	})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}
	defer plug.Close()

	srv := httptest.NewServer(plug.WebhookMux())
	defer srv.Close()

	// 1. GET /healthz
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz failed: err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	// 2. GET /webhook/wemeet challenge
	ts := "1713160000"
	nonce := "987654"
	checkPlain := "challenge-ok-plain"
	checkB64 := base64.StdEncoding.EncodeToString([]byte(checkPlain))
	sig := adapters.ComputeWebhookSignature(token, ts, nonce, checkB64)

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/webhook/wemeet?check_str="+checkB64, nil)
	req.Header.Set("timestamp", ts)
	req.Header.Set("nonce", nonce)
	req.Header.Set("signature", sig)
	cResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET challenge failed: %v", err)
	}
	cBody, _ := io.ReadAll(cResp.Body)
	_ = cResp.Body.Close()
	if cResp.StatusCode != http.StatusOK || string(cBody) != checkPlain {
		t.Fatalf("expected raw plaintext %q, got status=%d body=%q", checkPlain, cResp.StatusCode, string(cBody))
	}

	// 3. POST /webhook/wemeet AES-256-CBC event -> exact "successfully received callback"
	eventJSON := `{"event":"meeting.end","trace_id":"tr_mux_001","payload":[{"operate_time":1713160100}]}`
	encData, err := adapters.EncryptWebhookPayload(aesKey, []byte(eventJSON), "")
	if err != nil {
		t.Fatalf("EncryptWebhookPayload failed: %v", err)
	}
	postSig := adapters.ComputeWebhookSignature(token, ts, nonce, encData)
	postBody, _ := json.Marshal(map[string]string{"data": encData})
	pReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/webhook/wemeet", bytes.NewReader(postBody))
	pReq.Header.Set("Content-Type", "application/json")
	pReq.Header.Set("timestamp", ts)
	pReq.Header.Set("nonce", nonce)
	pReq.Header.Set("signature", postSig)
	pResp, err := http.DefaultClient.Do(pReq)
	if err != nil {
		t.Fatalf("POST webhook failed: %v", err)
	}
	pBody, _ := io.ReadAll(pResp.Body)
	_ = pResp.Body.Close()
	if pResp.StatusCode != http.StatusOK || string(pBody) != adapters.WebhookAckBody {
		t.Fatalf("expected exact ack %q, got status=%d body=%q", adapters.WebhookAckBody, pResp.StatusCode, string(pBody))
	}
}

func TestConnectorIngestWebhookUnifiedGateway(t *testing.T) {
	ctx := context.Background()
	token := "wh_gateway_secret_tok_987"
	aesKey := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG" // 43 chars

	plug, err := NewPlugin(PluginConfig{})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}
	defer plug.Close()

	// 1. tool.list MUST STILL expose ZERO connector.* tools (zero collision with other connectors).
	rawList, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list failed: %+v", rpcErr)
	}
	var tools []extsdk.ToolSpec
	if err := json.Unmarshal(rawList, &tools); err != nil {
		t.Fatalf("unmarshal tool.list failed: %v", err)
	}
	for _, spec := range tools {
		if strings.HasPrefix(spec.Name, "connector.") {
			t.Fatalf("tool.list MUST NOT expose %q", spec.Name)
		}
	}

	// 2. Verify live Wire v2 frame rewriting routes incoming connector.ingest_webhook tool.invoke frames.
	liveWHFrame := []byte(`{"jsonrpc":"2.0","id":9,"method":"tool.invoke","params":{"tool_name":"connector.ingest_webhook","arguments":{"method":"GET"}}}`)
	rewritten := rewriteIncomingConnectorToolFrame(liveWHFrame)
	if !strings.Contains(string(rewritten), internalMethodConnectorInvoke) {
		t.Fatalf("expected connector.ingest_webhook tool.invoke frame rewritten to %q, got %s", internalMethodConnectorInvoke, string(rewritten))
	}

	ts := "1713160200"
	nonce := "654321"
	checkPlain := "fdbase-unified-gateway-challenge-ok"
	checkB64 := base64.StdEncoding.EncodeToString([]byte(checkPlain))
	getSig := adapters.ComputeWebhookSignature(token, ts, nonce, checkB64)

	// 3a. GET challenge via direct Wire v2 RPC method `connector.ingest_webhook` (fdbase PR #238 Hub.IngestConnectorWebhook).
	rpcGetParams, _ := json.Marshal(map[string]any{
		"principal": map[string]any{"org_id": "org_1"},
		"request": map[string]any{
			"connector_id": "conn_wemeet_1",
			"space_slug":   "eng",
			"source_table": "meetings",
			"method":       "GET",
			"query":        map[string]string{"check_str": checkB64},
			"headers": map[string]string{
				"Timestamp": ts,
				"Nonce":     nonce,
				"Signature": getSig,
			},
			"secrets": map[string]string{
				"webhook_token":    token,
				"encoding_aes_key": aesKey,
			},
		},
	})
	rawRPCGet, rpcErr := plug.Dispatch(ctx, ToolConnectorIngestWebhook, rpcGetParams)
	if rpcErr != nil {
		t.Fatalf("direct RPC connector.ingest_webhook GET failed: %+v", rpcErr)
	}
	var rpcGetResp ingestWebhookResponse
	if err := json.Unmarshal(rawRPCGet, &rpcGetResp); err != nil {
		t.Fatalf("unmarshal GET response failed: %v", err)
	}
	if !rpcGetResp.Verified || rpcGetResp.Rejected ||
		rpcGetResp.ChallengePlaintext != checkPlain ||
		rpcGetResp.ResponseContentType != "text/plain" ||
		rpcGetResp.ResponseBody != checkPlain {
		t.Fatalf("unexpected direct RPC GET challenge response: %+v", rpcGetResp)
	}

	// 3b. GET challenge via point-to-point `tool.invoke` (`connector.ingest_webhook`) using plugin-configured secrets.
	plugWithSecrets, err := NewPlugin(PluginConfig{
		InitialSecrets: &RuntimeSecrets{
			WebhookToken:   token,
			EncodingAESKey: aesKey,
		},
	})
	if err != nil {
		t.Fatalf("NewPlugin with secrets failed: %v", err)
	}
	defer plugWithSecrets.Close()

	toolGetArgs, _ := json.Marshal(map[string]any{
		"method": "GET",
		"query":  map[string]string{"check_str": checkB64},
		"headers": map[string]string{
			"timestamp": ts,
			"nonce":     nonce,
			"signature": getSig,
		},
	})
	toolGetParams, _ := json.Marshal(extsdk.ToolInvocation{
		ToolName:  ToolConnectorIngestWebhook,
		Arguments: toolGetArgs,
	})
	rawToolGet, rpcErr := plugWithSecrets.Dispatch(ctx, wireclient.MethodToolInvoke, toolGetParams)
	if rpcErr != nil {
		t.Fatalf("tool.invoke connector.ingest_webhook GET failed: %+v", rpcErr)
	}
	var toolGetRes extsdk.ToolResult
	if err := json.Unmarshal(rawToolGet, &toolGetRes); err != nil || toolGetRes.IsError {
		t.Fatalf("unexpected tool.invoke GET result: %+v err=%v", toolGetRes, err)
	}
	var toolGetResp ingestWebhookResponse
	if err := json.Unmarshal(toolGetRes.Data, &toolGetResp); err != nil {
		t.Fatalf("unmarshal tool.invoke GET data failed: %v", err)
	}
	if !toolGetResp.Verified || toolGetResp.ChallengePlaintext != checkPlain || toolGetResp.ResponseBody != checkPlain || toolGetResp.ResponseContentType != "text/plain" {
		t.Fatalf("unexpected tool.invoke GET challenge data: %+v", toolGetResp)
	}

	// 3c. GET challenge with invalid signature MUST fail-closed and never leak secret token.
	badGetParams, _ := json.Marshal(map[string]any{
		"request": map[string]any{
			"method": "GET",
			"query":  map[string]string{"check_str": checkB64},
			"headers": map[string]string{
				"timestamp": ts,
				"nonce":     nonce,
				"signature": "0000000000000000000000000000000000000000",
			},
			"secrets": map[string]string{"webhook_token": token},
		},
	})
	rawBadGet, rpcErr := plug.Dispatch(ctx, ToolConnectorIngestWebhook, badGetParams)
	if rpcErr != nil {
		t.Fatalf("bad sig GET returned RPC error instead of fail-closed response: %+v", rpcErr)
	}
	var badGetResp ingestWebhookResponse
	_ = json.Unmarshal(rawBadGet, &badGetResp)
	if badGetResp.Verified || !badGetResp.Rejected || badGetResp.ChallengePlaintext != "" {
		t.Fatalf("expected fail-closed rejection on bad GET signature, got %+v", badGetResp)
	}
	if strings.Contains(badGetResp.Reason, token) {
		t.Fatalf("fail-closed reason leaked webhook token: %q", badGetResp.Reason)
	}

	// 4a. POST encrypted AES-256-CBC event via direct Wire v2 RPC (`raw_body` base64 bytes, matching fdbase PR #238).
	eventJSON := `{"event":"meeting.end","trace_id":"tr_gw_rpc_001","payload":[{"operate_time":1713160300}]}`
	encData, err := adapters.EncryptWebhookPayload(aesKey, []byte(eventJSON), "")
	if err != nil {
		t.Fatalf("EncryptWebhookPayload failed: %v", err)
	}
	postSig := adapters.ComputeWebhookSignature(token, ts, nonce, encData)
	postBody, _ := json.Marshal(map[string]string{"data": encData})

	rpcPostParams, _ := json.Marshal(map[string]any{
		"principal": map[string]any{"org_id": "org_1"},
		"request": map[string]any{
			"connector_id": "conn_wemeet_1",
			"space_slug":   "eng",
			"source_table": "meetings",
			"method":       "POST",
			"headers": map[string]string{
				"Timestamp": ts,
				"Nonce":     nonce,
				"Signature": postSig,
			},
			"raw_body": postBody,
			"secrets": map[string]string{
				"webhook_token":    token,
				"encoding_aes_key": aesKey,
			},
		},
	})
	rawRPCPost, rpcErr := plug.Dispatch(ctx, ToolConnectorIngestWebhook, rpcPostParams)
	if rpcErr != nil {
		t.Fatalf("direct RPC connector.ingest_webhook POST failed: %+v", rpcErr)
	}
	var rpcPostResp ingestWebhookResponse
	if err := json.Unmarshal(rawRPCPost, &rpcPostResp); err != nil {
		t.Fatalf("unmarshal POST response failed: %v", err)
	}
	if !rpcPostResp.Verified || rpcPostResp.Rejected ||
		rpcPostResp.DeliveryID != "tr_gw_rpc_001" ||
		rpcPostResp.EventType != adapters.EventMeetingEnd ||
		rpcPostResp.ResponseContentType != "text/plain" ||
		rpcPostResp.ResponseBody != adapters.WebhookAckBody {
		t.Fatalf("unexpected direct RPC POST response: %+v", rpcPostResp)
	}

	// Verify trace_id was recorded in store (dedupe ledger).
	insertedAgain, err := plug.store.RecordWebhookEvent(ctx, "tr_gw_rpc_001", adapters.EventMeetingEnd)
	if err != nil || insertedAgain {
		t.Fatalf("expected tr_gw_rpc_001 to already be recorded in store, got inserted=%v err=%v", insertedAgain, err)
	}

	// 4b. POST encrypted event via point-to-point `tool.invoke` (`body` JSON object) + invalid sig fail-closed check.
	event2JSON := `{"event":"recording.completed","trace_id":"tr_gw_tool_002","payload":[{"operate_time":1713160400}]}`
	encData2, err := adapters.EncryptWebhookPayload(aesKey, []byte(event2JSON), "")
	if err != nil {
		t.Fatalf("EncryptWebhookPayload 2 failed: %v", err)
	}
	postSig2 := adapters.ComputeWebhookSignature(token, ts, nonce, encData2)
	toolPostArgs, _ := json.Marshal(map[string]any{
		"method": "POST",
		"headers": map[string]string{
			"timestamp": ts,
			"nonce":     nonce,
			"signature": postSig2,
		},
		"body": map[string]string{"data": encData2},
	})
	toolPostParams, _ := json.Marshal(extsdk.ToolInvocation{
		ToolName:  ToolConnectorIngestWebhook,
		Arguments: toolPostArgs,
	})
	rawToolPost, rpcErr := plugWithSecrets.Dispatch(ctx, wireclient.MethodToolInvoke, toolPostParams)
	if rpcErr != nil {
		t.Fatalf("tool.invoke connector.ingest_webhook POST failed: %+v", rpcErr)
	}
	var toolPostRes extsdk.ToolResult
	if err := json.Unmarshal(rawToolPost, &toolPostRes); err != nil || toolPostRes.IsError {
		t.Fatalf("unexpected tool.invoke POST result: %+v err=%v", toolPostRes, err)
	}
	var toolPostResp ingestWebhookResponse
	if err := json.Unmarshal(toolPostRes.Data, &toolPostResp); err != nil {
		t.Fatalf("unmarshal tool.invoke POST data failed: %v", err)
	}
	if !toolPostResp.Verified || toolPostResp.DeliveryID != "tr_gw_tool_002" ||
		toolPostResp.ResponseContentType != "text/plain" ||
		toolPostResp.ResponseBody != adapters.WebhookAckBody {
		t.Fatalf("unexpected tool.invoke POST data: %+v", toolPostResp)
	}

	// 4c. POST with invalid signature via tool.invoke -> IsError=true + verified=false/rejected=true.
	badToolPostArgs, _ := json.Marshal(map[string]any{
		"method": "POST",
		"headers": map[string]string{
			"timestamp": ts,
			"nonce":     nonce,
			"signature": "bad-sig",
		},
		"body": map[string]string{"data": encData2},
	})
	badToolPostParams, _ := json.Marshal(extsdk.ToolInvocation{
		ToolName:  ToolConnectorIngestWebhook,
		Arguments: badToolPostArgs,
	})
	rawBadToolPost, rpcErr := plugWithSecrets.Dispatch(ctx, wireclient.MethodToolInvoke, badToolPostParams)
	if rpcErr != nil {
		t.Fatalf("tool.invoke bad POST returned unexpected RPC error: %+v", rpcErr)
	}
	var badToolPostRes extsdk.ToolResult
	_ = json.Unmarshal(rawBadToolPost, &badToolPostRes)
	if !badToolPostRes.IsError {
		t.Fatalf("expected IsError=true for invalid POST signature via tool.invoke, got %+v", badToolPostRes)
	}
	var badToolPostResp ingestWebhookResponse
	_ = json.Unmarshal(badToolPostRes.Data, &badToolPostResp)
	if badToolPostResp.Verified || !badToolPostResp.Rejected {
		t.Fatalf("expected verified=false rejected=true, got %+v", badToolPostResp)
	}
}
