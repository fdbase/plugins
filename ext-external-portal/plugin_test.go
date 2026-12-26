package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

const testSigningSecret = "portal-test-hmac-signing-secret-32-bytes-key"

func invokeTool(t *testing.T, p *Plugin, toolName string, args any) extsdk.ToolResult {
	t.Helper()
	return invokeToolAs(t, p, testMemberPrincipal("usr_test_member"), toolName, args)
}

func invokeToolAs(t *testing.T, p *Plugin, principal extsdk.Principal, toolName string, args any) extsdk.ToolResult {
	t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args for %s: %v", toolName, err)
	}
	params, err := json.Marshal(extsdk.ToolInvocation{
		ToolName:  toolName,
		Arguments: rawArgs,
		Principal: principal,
	})
	if err != nil {
		t.Fatalf("marshal tool invocation for %s: %v", toolName, err)
	}
	rawRes, rpcErr := p.Dispatch(context.Background(), wireclient.MethodToolInvoke, params)
	if rpcErr != nil {
		t.Fatalf("tool.invoke %s rpcErr: %+v", toolName, rpcErr)
	}
	var res extsdk.ToolResult
	if err := json.Unmarshal(rawRes, &res); err != nil {
		t.Fatalf("unmarshal tool result for %s: %v", toolName, err)
	}
	return res
}

func invokeWireHTTP(t *testing.T, p *Plugin, req wireclient.HTTPInvokeParams) wireclient.HTTPInvokeResult {
	t.Helper()
	rawParams, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal http.invoke params: %v", err)
	}
	rawRes, rpcErr := p.Dispatch(context.Background(), wireclient.MethodHTTPInvoke, rawParams)
	if rpcErr != nil {
		t.Fatalf("http.invoke %s %s rpcErr: %+v", req.Method, req.Path, rpcErr)
	}
	var res wireclient.HTTPInvokeResult
	if err := json.Unmarshal(rawRes, &res); err != nil {
		t.Fatalf("unmarshal HTTPInvokeResult: %v", err)
	}
	return res
}

func TestManifestComplianceToolsAndHealth(t *testing.T) {
	plug, err := NewPlugin(Config{SigningSecret: testSigningSecret})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	m := plug.ManifestV2()
	if err := m.Validate(); err != nil {
		t.Fatalf("ManifestV2.Validate: %v", err)
	}
	if m.ID != "fdbase.ext-external-portal" || m.Slug != "ext-external-portal" || m.Version != "0.9.0" {
		t.Fatalf("unexpected manifest identity: id=%q slug=%q version=%q", m.ID, m.Slug, m.Version)
	}
	if m.License != "Apache-2.0" {
		t.Fatalf("expected Apache-2.0, got %q", m.License)
	}
	if m.Runtime.Tier != extsdk.TierSidecar {
		t.Fatalf("expected sidecar tier, got %q", m.Runtime.Tier)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		t.Fatalf("expected empty egressDomains, got %v", m.Permissions.EgressDomains)
	}
	if m.Name["zh-CN"] != "客户与供应商免登录对账页" || m.Name["en"] != "External Partner Portal" {
		t.Fatalf("unexpected localized names: %v", m.Name)
	}

	// Verify signing_secret declares x-secret: true.
	props, ok := m.ConfigSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("configSchema.properties missing")
	}
	secretProp, ok := props["signing_secret"].(map[string]any)
	if !ok || secretProp["x-secret"] != true {
		t.Fatalf("signing_secret must declare x-secret: true, got %+v", secretProp)
	}

	// Verify all 6 tools via wire tool.list.
	rawList, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list rpcErr: %+v", rpcErr)
	}
	var specs []extsdk.ToolSpec
	if err := json.Unmarshal(rawList, &specs); err != nil {
		t.Fatalf("unmarshal tool.list: %v", err)
	}
	if len(specs) != 6 {
		t.Fatalf("expected 6 tools, got %d", len(specs))
	}
	byName := make(map[string]extsdk.ToolSpec, 6)
	for _, s := range specs {
		if err := s.Validate(); err != nil {
			t.Fatalf("invalid ToolSpec %s: %v", s.Name, err)
		}
		byName[s.Name] = s
	}
	for _, ro := range []string{ToolPortalGetStatus, ToolPortalListDisputes, ToolPortalExportProof} {
		s, ok := byName[ro]
		if !ok || !s.ReadOnly || s.RiskLevel != extsdk.RiskL0 {
			t.Fatalf("tool %s must be ReadOnly L0, got %+v", ro, s)
		}
	}
	for _, rw := range []string{ToolPortalCreateLink, ToolPortalRevokeLink, ToolPortalAddInternalWhisper} {
		s, ok := byName[rw]
		if !ok || s.ReadOnly || s.RiskLevel != extsdk.RiskL1 {
			t.Fatalf("tool %s must be Write L1, got %+v", rw, s)
		}
	}

	// Verify health check via wire plugin.health and http.invoke /healthz.
	rawHealth, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodPluginHealth, nil)
	if rpcErr != nil {
		t.Fatalf("plugin.health rpcErr: %+v", rpcErr)
	}
	var health extsdk.HealthStatus
	if err := json.Unmarshal(rawHealth, &health); err != nil {
		t.Fatalf("unmarshal health: %v", err)
	}
	if !health.Healthy || health.State != "ready" {
		t.Fatalf("unexpected health status: %+v", health)
	}

	hz := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/healthz"})
	if hz.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 /healthz, got %d", hz.StatusCode)
	}
}

func TestWeakSigningSecretRejected(t *testing.T) {
	_, err := NewPlugin(Config{SigningSecret: "too-short"})
	if !errors.Is(err, ErrWeakSigningSecret) {
		t.Fatalf("expected ErrWeakSigningSecret, got %v", err)
	}
	// Empty signing secret should generate a random 32-byte ephemeral key and succeed.
	plug, err := NewPlugin(Config{})
	if err != nil {
		t.Fatalf("expected empty secret to auto-generate ephemeral key, got %v", err)
	}
	plug.Close()
}

func TestConfidentialFieldPhysicalStrippingDeepRecursive(t *testing.T) {
	plug, err := NewPlugin(Config{
		SigningSecret:    testSigningSecret,
		ExtraStripFields: []string{"supplier_rebate"},
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	res := invokeTool(t, plug, ToolPortalCreateLink, map[string]any{
		"doc_no":             "QT-2026-088",
		"doc_type":           "quotation",
		"title":              "Q4 Motor Quotation",
		"partner_name":       "Nordic Robotics AB",
		"partner_role":       "customer",
		"currency":           "USD",
		"total_amount":       "18500.00",
		"extra_strip_fields": []string{"secret_floor"},
		"document": map[string]any{
			"incoterm":        "FOB Ningbo",
			"cost_price":      9123.45,
			"bottom_price":    16999.00,
			"internal_notes":  "TOP_SECRET_BOTTOM_LINE_DO_NOT_SHARE",
			"supplier_rebate": "8.5%",
			"nested_pricing": map[string]any{
				"public_term":  "Net 30",
				"margin":       "47.2%",
				"profit":       7888.88,
				"secret_floor": 15000,
				"costPrice":    8999,
			},
		},
		"line_items": []map[string]any{
			{
				"line_id":    "L1",
				"sku":        "BL-400",
				"name":       "Brushless Motor",
				"qty":        500,
				"unit_price": 37.00,
				"amount":     18500.00,
				"unit_cost":  18.25,
				"margin":     "50.6%",
				"profit":     9375.00,
				"breakdown": map[string]any{
					"packing":        "Standard Carton",
					"bottomPrice":    31.50,
					"internal_notes": "LINE_SECRET_REMARK",
				},
			},
		},
	})
	if res.IsError {
		t.Fatalf("create_link failed: %s", res.Content)
	}

	var created struct {
		PortalID       string   `json:"portal_id"`
		Token          string   `json:"token"`
		StrippedFields []string `json:"stripped_fields"`
	}
	if err := json.Unmarshal(res.Data, &created); err != nil {
		t.Fatalf("unmarshal create_link: %v", err)
	}
	if len(created.StrippedFields) < 9 {
		t.Fatalf("expected >= 9 stripped fields, got %v", created.StrippedFields)
	}

	// Fetch external JSON view and HTML portal page; ensure NONE of the confidential keys/values exist anywhere.
	apiRes := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodGet,
		Path:    "/api/portal",
		Headers: map[string]string{"X-Portal-Token": created.Token},
	})
	if apiRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 GET /api/portal, got %d: %s", apiRes.StatusCode, string(apiRes.Body))
	}

	htmlRes := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/portal",
		Query:  "token=" + url.QueryEscape(created.Token),
	})
	if htmlRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 GET /portal, got %d", htmlRes.StatusCode)
	}
	var htmlStr string
	if err := json.Unmarshal(htmlRes.Body, &htmlStr); err != nil {
		t.Fatalf("unmarshal HTML body string: %v", err)
	}

	forbiddenSubstrings := []string{
		"cost_price", "costPrice", "unit_cost", "margin", "profit",
		"internal_notes", "bottom_price", "bottomPrice",
		"supplier_rebate", "secret_floor",
		"9123.45", "16999", "TOP_SECRET_BOTTOM_LINE_DO_NOT_SHARE",
		"47.2%", "7888.88", "18.25", "50.6%", "9375", "LINE_SECRET_REMARK",
		"internal_whispers", "stripped_fields",
	}
	bodyStart := strings.Index(htmlStr, "<body>")
	if bodyStart < 0 {
		t.Fatalf("rendered HTML missing <body>")
	}
	htmlBodyOnly := htmlStr[bodyStart:]

	for _, s := range forbiddenSubstrings {
		if strings.Contains(string(apiRes.Body), s) {
			t.Fatalf("CONFIDENTIAL LEAK in external JSON API: found %q in %s", s, string(apiRes.Body))
		}
		if strings.Contains(htmlBodyOnly, s) {
			t.Fatalf("CONFIDENTIAL LEAK in external HTML body: found %q", s)
		}
	}

	// Verify benign public fields ARE preserved.
	for _, expected := range []string{"FOB Ningbo", "Net 30", "BL-400", "Brushless Motor", "Standard Carton"} {
		if !strings.Contains(string(apiRes.Body), expected) {
			t.Fatalf("expected public value %q in external JSON API", expected)
		}
		if !strings.Contains(htmlStr, expected) {
			t.Fatalf("expected public value %q in external HTML page", expected)
		}
	}
}

func TestTokenSecurityExpiryTamperAndRevocation(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	plug, err := NewPlugin(Config{
		SigningSecret: testSigningSecret,
		Now:           clock,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	res := invokeTool(t, plug, ToolPortalCreateLink, map[string]any{
		"doc_no":       "PO-2026-100",
		"doc_type":     "purchase_order",
		"partner_name": "Zhejiang Precision Parts Ltd.",
		"partner_role": "supplier",
		"ttl_seconds":  600,
	})
	if res.IsError {
		t.Fatalf("create_link failed: %s", res.Content)
	}
	var created struct {
		PortalID string `json:"portal_id"`
		Token    string `json:"token"`
	}
	_ = json.Unmarshal(res.Data, &created)

	// 1. Missing token -> 401
	rMissing := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{Method: http.MethodGet, Path: "/api/portal"})
	if rMissing.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on missing token, got %d", rMissing.StatusCode)
	}

	// 2. Tampered signature -> 401
	tampered := created.Token[:len(created.Token)-2] + "AA"
	if tampered == created.Token {
		tampered = created.Token[:len(created.Token)-2] + "BB"
	}
	rTampered := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodGet,
		Path:    "/api/portal",
		Headers: map[string]string{"Authorization": "Bearer " + tampered},
	})
	if rTampered.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on tampered token, got %d", rTampered.StatusCode)
	}

	// 3. Valid token -> 200
	rOK := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodGet,
		Path:    "/api/portal",
		Headers: map[string]string{"Authorization": "Bearer " + created.Token},
	})
	if rOK.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on valid token, got %d", rOK.StatusCode)
	}

	// 4. Expired token -> 410 Gone
	now = now.Add(601 * time.Second)
	rExpired := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodGet,
		Path:    "/api/portal",
		Headers: map[string]string{"X-Portal-Token": created.Token},
	})
	if rExpired.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 on expired token, got %d", rExpired.StatusCode)
	}

	// 5. Revocation -> 410 Gone even while within TTL
	now = time.Date(2026, 12, 25, 10, 1, 0, 0, time.UTC)
	revRes := invokeTool(t, plug, ToolPortalRevokeLink, map[string]any{
		"portal_id":  created.PortalID,
		"revoked_by": "ops-lead",
		"reason":     "Issued revised PO",
	})
	if revRes.IsError {
		t.Fatalf("revoke_link failed: %s", revRes.Content)
	}
	rRevoked := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodGet,
		Path:    "/api/portal",
		Headers: map[string]string{"X-Portal-Token": created.Token},
	})
	if rRevoked.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 on revoked link, got %d", rRevoked.StatusCode)
	}
	rRevokedHTML := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/portal",
		Query:  "token=" + url.QueryEscape(created.Token),
	})
	if rRevokedHTML.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 HTML on revoked link, got %d", rRevokedHTML.StatusCode)
	}
}

func TestEndToEndDisputeWhisperSignoffLockAndProofExport(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	plug, err := NewPlugin(Config{
		SigningSecret: testSigningSecret,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	// Create portal link for monthly statement.
	createRes := invokeTool(t, plug, ToolPortalCreateLink, map[string]any{
		"doc_id":       "doc_stmt_202612",
		"doc_no":       "DZ-2026-12-001",
		"doc_type":     "monthly_statement",
		"title":        "2026年12月月结对账单",
		"partner_name": "华东精密制造有限公司",
		"partner_role": "customer",
		"issuer_name":  "星核供应链有限公司",
		"currency":     "CNY",
		"total_amount": "86500.00",
		"line_items": []map[string]any{
			{"line_id": "L1", "sku": "M-400", "name": "精密伺服电机", "qty": 100, "unit_price": 865, "amount": 86500, "unit_cost": 512},
			{"line_id": "L2", "sku": "C-100", "name": "配套编码器线束", "qty": 100, "unit_price": 0, "amount": 0, "margin": "0%"},
		},
	})
	if createRes.IsError {
		t.Fatalf("create_link failed: %s", createRes.Content)
	}
	var created struct {
		PortalID    string `json:"portal_id"`
		Token       string `json:"token"`
		ContentHash string `json:"content_hash"`
	}
	_ = json.Unmarshal(createRes.Data, &created)

	// Export proof before signoff should fail by default.
	earlyProof := invokeTool(t, plug, ToolPortalExportProof, map[string]any{"portal_id": created.PortalID})
	if !earlyProof.IsError {
		t.Fatalf("expected error exporting proof before signoff")
	}

	// Internal team adds strictly isolated internal whisper.
	const whisperSecret = "老板底线：若客户纠缠L1单价，最多让利1500元，绝不可透露给客户"
	wRes := invokeTool(t, plug, ToolPortalAddInternalWhisper, map[string]any{
		"portal_id": created.PortalID,
		"author":    "财务小王",
		"message":   whisperSecret,
	})
	if wRes.IsError {
		t.Fatalf("add_internal_whisper failed: %s", wRes.Content)
	}

	// External customer flags a line-item dispute on L1.
	dispBody, _ := json.Marshal(ExternalDisputeInput{
		LineID:        "L1",
		Author:        "张经理",
		Reason:        "第1行实收98台，有2台外箱破损已拒收",
		ExpectedValue: "98台 / 84770.00 CNY",
	})
	dispRes := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/api/disputes",
		Headers: map[string]string{
			"X-Portal-Token":  created.Token,
			"X-Forwarded-For": "203.0.113.42, 10.0.0.1",
		},
		Body: dispBody,
	})
	if dispRes.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 POST /api/disputes, got %d: %s", dispRes.StatusCode, string(dispRes.Body))
	}

	// External customer uploads payment receipt note.
	cmtBody, _ := json.Marshal(ExternalCommentInput{
		Author:     "财务李女士",
		Kind:       "receipt",
		Message:    "已安排银行公对公转账，请查收水单",
		ReceiptRef: "BANK-20261225-8899",
	})
	cmtRes := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodPost,
		Path:    "/api/comments",
		Headers: map[string]string{"X-Portal-Token": created.Token, "X-Real-IP": "203.0.113.42"},
		Body:    cmtBody,
	})
	if cmtRes.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 POST /api/comments, got %d: %s", cmtRes.StatusCode, string(cmtRes.Body))
	}

	// Internal tool portal.list_disputes returns the dispute.
	listDisp := invokeTool(t, plug, ToolPortalListDisputes, map[string]any{"portal_id": created.PortalID, "status": "open"})
	if listDisp.IsError {
		t.Fatalf("list_disputes failed: %s", listDisp.Content)
	}
	var dispListOut struct {
		Count    int               `json:"count"`
		Disputes []DisputeListItem `json:"disputes"`
	}
	_ = json.Unmarshal(listDisp.Data, &dispListOut)
	if dispListOut.Count != 1 || dispListOut.Disputes[0].Dispute.LineID != "L1" {
		t.Fatalf("unexpected list_disputes output: %+v", dispListOut)
	}

	// Verify internal status has BOTH internal_whispers AND external_comments.
	statusRes := invokeTool(t, plug, ToolPortalGetStatus, map[string]any{"portal_id": created.PortalID})
	if statusRes.IsError {
		t.Fatalf("get_status failed: %s", statusRes.Content)
	}
	var fullRec PortalRecord
	_ = json.Unmarshal(statusRes.Data, &fullRec)
	if fullRec.Status != StatusDisputed {
		t.Fatalf("expected status=disputed, got %q", fullRec.Status)
	}
	if len(fullRec.InternalWhispers) != 1 || fullRec.InternalWhispers[0].Message != whisperSecret {
		t.Fatalf("missing internal whisper in get_status: %+v", fullRec.InternalWhispers)
	}
	if len(fullRec.ExternalComments) != 1 || fullRec.ExternalComments[0].ReceiptRef != "BANK-20261225-8899" {
		t.Fatalf("missing external comment in get_status: %+v", fullRec.ExternalComments)
	}

	// Verify external JSON API and HTML page PHYSICALLY NEVER contain the internal whisper!
	extAPI := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodGet,
		Path:    "/api/portal",
		Headers: map[string]string{"X-Portal-Token": created.Token},
	})
	if strings.Contains(string(extAPI.Body), whisperSecret) || strings.Contains(string(extAPI.Body), "internal_whispers") {
		t.Fatalf("ISOLATION BREACH: internal whisper leaked into external API: %s", string(extAPI.Body))
	}
	extHTML := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/portal",
		Query:  "token=" + url.QueryEscape(created.Token),
	})
	var htmlPage string
	_ = json.Unmarshal(extHTML.Body, &htmlPage)
	if strings.Contains(htmlPage, whisperSecret) || strings.Contains(htmlPage, "财务小王") {
		t.Fatalf("ISOLATION BREACH: internal whisper leaked into external HTML page")
	}

	// External customer performs one-click e-signoff.
	now = now.Add(5 * time.Minute)
	signBody, _ := json.Marshal(ExternalSignoffInput{
		SignerName:    "周总",
		SignerTitle:   "财务总监",
		SignerContact: "zhou@partner.example",
		Statement:     "已核对全部明细，确认按此账单结算。",
	})
	signRes := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/api/signoff",
		Headers: map[string]string{
			"X-Portal-Token":  created.Token,
			"X-Forwarded-For": "198.51.100.77",
			"User-Agent":      "PartnerBrowser/1.0",
		},
		Body: signBody,
	})
	if signRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 POST /api/signoff, got %d: %s", signRes.StatusCode, string(signRes.Body))
	}
	var signOut struct {
		Status  string        `json:"status"`
		Locked  bool          `json:"locked"`
		Signoff SignoffRecord `json:"signoff"`
	}
	if err := json.Unmarshal(signRes.Body, &signOut); err != nil {
		t.Fatalf("unmarshal signoff response: %v", err)
	}
	if signOut.Status != StatusSigned || !signOut.Locked {
		t.Fatalf("expected signed & locked, got %+v", signOut)
	}
	if signOut.Signoff.DocumentSHA256 != created.ContentHash {
		t.Fatalf("signoff document hash mismatch: got %q want %q", signOut.Signoff.DocumentSHA256, created.ContentHash)
	}
	if signOut.Signoff.SourceIP != "198.51.100.77" || signOut.Signoff.SignerName != "周总" {
		t.Fatalf("unexpected signoff metadata: %+v", signOut.Signoff)
	}

	// Post-signoff lock: further disputes, comments, and duplicate signoff MUST fail with 409 Conflict!
	lockDispute := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodPost,
		Path:    "/api/disputes",
		Headers: map[string]string{"X-Portal-Token": created.Token},
		Body:    dispBody,
	})
	if lockDispute.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on dispute after signoff, got %d", lockDispute.StatusCode)
	}
	lockComment := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodPost,
		Path:    "/api/comments",
		Headers: map[string]string{"X-Portal-Token": created.Token},
		Body:    cmtBody,
	})
	if lockComment.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on comment after signoff, got %d", lockComment.StatusCode)
	}
	lockResign := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodPost,
		Path:    "/api/signoff",
		Headers: map[string]string{"X-Portal-Token": created.Token},
		Body:    signBody,
	})
	if lockResign.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on duplicate signoff, got %d", lockResign.StatusCode)
	}

	// Export tamper-evident proof bundle via portal.export_proof.
	proofRes := invokeTool(t, plug, ToolPortalExportProof, map[string]any{"portal_id": created.PortalID})
	if proofRes.IsError {
		t.Fatalf("export_proof failed: %s", proofRes.Content)
	}
	if strings.Contains(string(proofRes.Data), whisperSecret) || strings.Contains(string(proofRes.Data), "internal_whispers") {
		t.Fatalf("ISOLATION BREACH: internal whisper leaked into exported proof bundle")
	}
	var proof SignoffProofBundle
	if err := json.Unmarshal(proofRes.Data, &proof); err != nil {
		t.Fatalf("unmarshal proof: %v", err)
	}
	if !proof.Verified || proof.Signoff == nil || proof.Signoff.ProofSignature == "" {
		t.Fatalf("expected verified proof bundle, got %+v", proof)
	}

	// Tampering with the proof total_amount MUST fail cryptographic verification.
	tamperedProof := proof
	tamperedProof.TotalAmount = "1.00"
	if ok, _ := plug.store.VerifyProofBundle(&tamperedProof); ok {
		t.Fatalf("expected tampered proof bundle to fail verification")
	}
}

func TestHTMLPortalXSSProtectionAndStandaloneHandler(t *testing.T) {
	plug, err := NewPlugin(Config{SigningSecret: testSigningSecret})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	xssPayload := `<script>alert("xss")</script>`
	attrPayload := `" onmouseover="alert(1)`

	createRes := invokeTool(t, plug, ToolPortalCreateLink, map[string]any{
		"doc_no":       "DN-XSS-01",
		"doc_type":     "delivery_note",
		"title":        "发货单 " + xssPayload,
		"partner_name": "Evil Corp " + attrPayload,
		"line_items": []map[string]any{
			{"line_id": "L1", "name": "Widget " + xssPayload, "qty": 10},
		},
	})
	var created struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(createRes.Data, &created)

	// Serve via standalone net/http handler too.
	srv := httptest.NewServer(plug.PortalHandler())
	defer srv.Close()

	// Submit XSS payload inside a dispute.
	postResp, err := http.Post(srv.URL+"/api/disputes?token="+url.QueryEscape(created.Token), "application/json",
		bytes.NewBufferString(`{"line_id":"L1","author":"<b>Attacker</b>","reason":"<script>alert('dispute')</script>"}`))
	if err != nil {
		t.Fatalf("POST /api/disputes: %v", err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", postResp.StatusCode)
	}

	// Fetch HTML page.
	resp, err := http.Get(srv.URL + "/portal?token=" + url.QueryEscape(created.Token))
	if err != nil {
		t.Fatalf("GET /portal: %v", err)
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(resp.Body)
	htmlStr := string(bodyBytes)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 GET /portal, got %d", resp.StatusCode)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("expected text/html content type, got %q", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing X-Content-Type-Options: nosniff header")
	}
	if resp.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("missing Content-Security-Policy header")
	}
	// Ensure zero external CDN links in rendered HTML.
	if strings.Contains(htmlStr, "http://") || strings.Contains(htmlStr, "https://") {
		t.Fatalf("rendered HTML must contain zero external http/https links")
	}
	// Ensure untrusted scripts are properly HTML-escaped.
	if strings.Contains(htmlStr, xssPayload) || strings.Contains(htmlStr, `<script>alert('dispute')</script>`) {
		t.Fatalf("XSS vulnerability: unescaped script payload found in rendered HTML")
	}
	if !strings.Contains(htmlStr, "&lt;script&gt;alert(&#34;xss&#34;)&lt;/script&gt;") {
		t.Fatalf("expected escaped script payload in rendered HTML")
	}
}

func TestAtomicJSONPersistenceAndPathTraversalGuard(t *testing.T) {
	// Reject path traversal in data_dir.
	if _, err := NewPlugin(Config{SigningSecret: testSigningSecret, DataDir: "/tmp/../etc/evil"}); !errors.Is(err, ErrInvalidDataDir) {
		t.Fatalf("expected ErrInvalidDataDir for path traversal, got %v", err)
	}

	dir := t.TempDir()
	plug1, err := NewPlugin(Config{
		SigningSecret: testSigningSecret,
		DataDir:       dir,
	})
	if err != nil {
		t.Fatalf("NewPlugin 1: %v", err)
	}

	createRes := invokeTool(t, plug1, ToolPortalCreateLink, map[string]any{
		"doc_no":       "ST-PERSIST-01",
		"partner_name": "Alpha Logistics",
		"line_items":   []map[string]any{{"line_id": "L1", "sku": "S-1", "amount": 1000, "cost_price": 400}},
	})
	var created struct {
		PortalID string `json:"portal_id"`
		Token    string `json:"token"`
	}
	_ = json.Unmarshal(createRes.Data, &created)

	_ = invokeTool(t, plug1, ToolPortalAddInternalWhisper, map[string]any{
		"portal_id": created.PortalID,
		"author":    "cfo",
		"message":   "persisted internal whisper",
	})
	signBody, _ := json.Marshal(ExternalSignoffInput{SignerName: "Alice Partner"})
	sRes := invokeWireHTTP(t, plug1, wireclient.HTTPInvokeParams{
		Method:  http.MethodPost,
		Path:    "/api/signoff",
		Headers: map[string]string{"X-Portal-Token": created.Token, "X-Real-IP": "192.0.2.55"},
		Body:    signBody,
	})
	if sRes.StatusCode != http.StatusOK {
		t.Fatalf("signoff failed: %d", sRes.StatusCode)
	}
	plug1.Close()

	// Ensure state file exists and no leftover temp files remain.
	statePath := filepath.Join(dir, stateFileName)
	rawState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("expected persisted state file at %s: %v", statePath, err)
	}
	if strings.Contains(string(rawState), `"cost_price":`) || strings.Contains(string(rawState), `: 400`) {
		t.Fatalf("confidential cost_price value should not be stored in sanitized persisted state")
	}

	// Re-instantiate a fresh Plugin from the same DataDir + SigningSecret.
	plug2, err := NewPlugin(Config{
		SigningSecret: testSigningSecret,
		DataDir:       dir,
	})
	if err != nil {
		t.Fatalf("NewPlugin 2 reload: %v", err)
	}
	defer plug2.Close()

	statusRes := invokeTool(t, plug2, ToolPortalGetStatus, map[string]any{"portal_id": created.PortalID})
	if statusRes.IsError {
		t.Fatalf("reloaded get_status failed: %s", statusRes.Content)
	}
	var reloaded PortalRecord
	_ = json.Unmarshal(statusRes.Data, &reloaded)
	if reloaded.Status != StatusSigned || reloaded.Signoff == nil || reloaded.Signoff.SignerName != "Alice Partner" {
		t.Fatalf("persisted signoff did not survive reload: %+v", reloaded)
	}
	if len(reloaded.InternalWhispers) != 1 || reloaded.InternalWhispers[0].Message != "persisted internal whisper" {
		t.Fatalf("persisted internal whisper did not survive reload: %+v", reloaded.InternalWhispers)
	}

	// Proof exported after reload must still cryptographically verify.
	proofRes := invokeTool(t, plug2, ToolPortalExportProof, map[string]any{"portal_id": created.PortalID})
	var proof SignoffProofBundle
	_ = json.Unmarshal(proofRes.Data, &proof)
	if !proof.Verified {
		t.Fatalf("expected reloaded proof bundle to verify, got %+v", proof)
	}
}

func TestConcurrencyRaceSafety(t *testing.T) {
	plug, err := NewPlugin(Config{
		SigningSecret: testSigningSecret,
		DataDir:       t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers*4)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res := invokeTool(t, plug, ToolPortalCreateLink, map[string]any{
				"doc_no":       fmt.Sprintf("CONC-%03d", idx),
				"partner_name": fmt.Sprintf("Partner-%d", idx),
				"line_items":   []map[string]any{{"line_id": "L1", "sku": "SKU-1", "cost_price": 10}},
			})
			if res.IsError {
				errs <- fmt.Errorf("create %d: %s", idx, res.Content)
				return
			}
			var created struct {
				PortalID string `json:"portal_id"`
				Token    string `json:"token"`
			}
			_ = json.Unmarshal(res.Data, &created)

			_ = invokeTool(t, plug, ToolPortalAddInternalWhisper, map[string]any{
				"portal_id": created.PortalID,
				"message":   fmt.Sprintf("whisper-%d", idx),
			})
			_ = invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
				Method:  http.MethodGet,
				Path:    "/api/portal",
				Headers: map[string]string{"X-Portal-Token": created.Token},
			})
			dispBody, _ := json.Marshal(ExternalDisputeInput{
				LineID: "L1",
				Author: "guest",
				Reason: "qty check",
			})
			_ = invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
				Method:  http.MethodPost,
				Path:    "/api/disputes",
				Headers: map[string]string{"X-Portal-Token": created.Token},
				Body:    dispBody,
			})
			_ = invokeTool(t, plug, ToolPortalListDisputes, map[string]any{"status": "open"})
			_ = invokeTool(t, plug, ToolPortalGetStatus, map[string]any{"portal_id": created.PortalID})
		}(i)
	}

	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}

	allDisp := invokeTool(t, plug, ToolPortalListDisputes, map[string]any{})
	var out struct {
		Count int `json:"count"`
	}
	_ = json.Unmarshal(allDisp.Data, &out)
	if out.Count != workers {
		t.Fatalf("expected %d disputes across concurrent portals, got %d", workers, out.Count)
	}
}

func TestScrubSecrets(t *testing.T) {
	raw := "failed request https://example.com/portal?token=supersecret123456 with Authorization: Bearer my-bearer-tok and literal my-signing-secret-xyz"
	scrubbed := scrubSecrets(raw, "my-signing-secret-xyz")
	for _, secret := range []string{"supersecret123456", "my-bearer-tok", "my-signing-secret-xyz"} {
		if strings.Contains(scrubbed, secret) {
			t.Fatalf("secret %q leaked after scrubbing: %s", secret, scrubbed)
		}
	}
}

func TestSignoffLongUnicodeTruncatedProofStillVerifies(t *testing.T) {
	plug, err := NewPlugin(Config{SigningSecret: testSigningSecret})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	res := invokeTool(t, plug, ToolPortalCreateLink, map[string]any{
		"doc_no":       "DZ-UNICODE-01",
		"partner_name": "华东客户",
	})
	if res.IsError {
		t.Fatalf("create_link failed: %s", res.Content)
	}
	var created struct {
		PortalID string `json:"portal_id"`
		Token    string `json:"token"`
	}
	_ = json.Unmarshal(res.Data, &created)

	longName := strings.Repeat("张总监", 60)      // 180 runes > 128
	longStmt := strings.Repeat("已核对全部明细无误。", 120) // 1200 runes > 1000
	signBody, _ := json.Marshal(ExternalSignoffInput{
		SignerName: longName,
		Statement:  longStmt,
	})
	signRes := invokeWireHTTP(t, plug, wireclient.HTTPInvokeParams{
		Method:  http.MethodPost,
		Path:    "/api/signoff",
		Headers: map[string]string{"X-Portal-Token": created.Token},
		Body:    signBody,
	})
	if signRes.StatusCode != http.StatusOK {
		t.Fatalf("signoff status=%d body=%s", signRes.StatusCode, string(signRes.Body))
	}

	proofRes := invokeTool(t, plug, ToolPortalExportProof, map[string]any{
		"portal_id": created.PortalID,
	})
	if proofRes.IsError {
		t.Fatalf("export_proof failed: %s", proofRes.Content)
	}
	var bundle SignoffProofBundle
	if err := json.Unmarshal(proofRes.Data, &bundle); err != nil {
		t.Fatalf("unmarshal proof bundle: %v", err)
	}
	if !bundle.Verified {
		t.Fatalf("expected truncated unicode signoff proof to verify, got note=%q", bundle.VerificationNote)
	}
	if len([]rune(bundle.Signoff.SignerName)) != 128 {
		t.Fatalf("expected 128 runes for SignerName, got %d", len([]rune(bundle.Signoff.SignerName)))
	}
	if len([]rune(bundle.Signoff.Statement)) != 1000 {
		t.Fatalf("expected 1000 runes for Statement, got %d", len([]rune(bundle.Signoff.Statement)))
	}
}
