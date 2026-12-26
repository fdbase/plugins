package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

type spyApprovalClient struct {
	mu       sync.Mutex
	requests []extsdk.ApprovalCreateRequest
	seq      int
}

func (s *spyApprovalClient) CreateApproval(_ context.Context, req extsdk.ApprovalCreateRequest) (*extsdk.ApprovalCreateResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	s.requests = append(s.requests, req)
	return &extsdk.ApprovalCreateResponse{
		ApprovalID: fmt.Sprintf("l1_appr_%03d", s.seq),
		Status:     "pending",
	}, nil
}

func (s *spyApprovalClient) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func TestP05_CFOApproverImpersonationAndRBACGuards(t *testing.T) {
	p := newTestPlugin(t, newFakeClock(time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)))
	ctx := context.Background()

	invokeTool := func(principal extsdk.Principal, name string, args map[string]any) extsdk.ToolResult {
		t.Helper()
		argBytes, _ := json.Marshal(args)
		paramsBytes, _ := json.Marshal(extsdk.ToolInvocation{
			ToolName:  name,
			Arguments: argBytes,
			Principal: principal,
		})
		raw, rpcErr := p.Dispatch(ctx, wireclient.MethodToolInvoke, paramsBytes)
		if rpcErr != nil {
			t.Fatalf("tool.invoke %s rpcErr: %+v", name, rpcErr)
		}
		var out extsdk.ToolResult
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal ToolResult: %v", err)
		}
		return out
	}

	attacker := testMemberPrincipal("junior_rep")
	viewer := testViewerPrincipal("usr_viewer")
	pub := extsdk.DerivePublicChannelPrincipal(attacker, "ops", nil)

	// 1. Submit via tool attempting to spoof applicant="cfo" -> MUST bind applicant="junior_rep"
	subOut := invokeTool(attacker, ToolSubmit, map[string]any{
		"template_code": "low_margin_discount",
		"title":         "冒充测试申请",
		"applicant":     "cfo",
		"amount_cents":  5000000,
		"margin_bps":    1600,
	})
	if subOut.IsError {
		t.Fatalf("submit failed: %s", subOut.Content)
	}
	var subPayload struct {
		Request ApprovalRequest `json:"request"`
	}
	_ = json.Unmarshal(subOut.Data, &subPayload)
	if subPayload.Request.Applicant != "junior_rep" {
		t.Fatalf("applicant spoofing succeeded! got %q, want junior_rep", subPayload.Request.Applicant)
	}

	// 2. Decide via tool attempting to impersonate assigned approver ("sales_mgr" / "cfo") -> MUST fail!
	impTool := invokeTool(attacker, ToolDecide, map[string]any{
		"request_id": subPayload.Request.RequestID,
		"action":     "approve",
		"actor":      "sales_mgr",
		"comment":    "fake CFO approval",
	})
	if !impTool.IsError {
		t.Fatalf("CFO approver impersonation via tool.invoke unexpectedly succeeded! data=%s", string(impTool.Data))
	}

	// 3. Decide via HTTP attempting to spoof actor="sales_mgr" -> MUST return 403!
	impHTTP := invokeInternalHTTP(t, p, attacker, http.MethodPost, "/requests/"+subPayload.Request.RequestID+"/decide", "", map[string]any{
		"action": "approve",
		"actor":  "sales_mgr",
	})
	if impHTTP.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on HTTP approver impersonation, got %d: %s", impHTTP.StatusCode, string(impHTTP.Body))
	}

	// 4. Empty UserID, viewer, and public channel principals MUST be rejected on mutating tools
	for _, bad := range []struct {
		name string
		p    extsdk.Principal
	}{
		{"empty_user", extsdk.Principal{OrgID: "org_demo", SpaceSlug: "ops", Role: extsdk.RoleMember}},
		{"viewer", viewer},
		{"public_channel", pub},
	} {
		out := invokeTool(bad.p, ToolSubmit, map[string]any{
			"template_code": "general_expense",
			"title":         "blocked write",
			"amount_cents":  1000,
		})
		if !out.IsError {
			t.Fatalf("%s unexpectedly allowed to call ToolSubmit", bad.name)
		}
		outDecide := invokeTool(bad.p, ToolDecide, map[string]any{
			"request_id": subPayload.Request.RequestID,
			"action":     "approve",
			"actor":      "sales_mgr",
		})
		if !outDecide.IsError {
			t.Fatalf("%s unexpectedly allowed to call ToolDecide", bad.name)
		}
	}
}

func TestP05_L1HITLBridge_CreateAndDecidedCallback(t *testing.T) {
	spy := &spyApprovalClient{}
	clock := newFakeClock(time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC))
	p, err := NewPlugin(Config{
		Now:          clock.Now,
		DevEphemeral: true,
		Approvals:    spy,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Submit a 2-stage low-margin approval via HTTP -> triggers L1 approval.create for stage 0 (sales_mgr)
	applicant := testMemberPrincipal("sales_rep")
	subRes := invokeInternalHTTP(t, p, applicant, http.MethodPost, "/requests", "", map[string]any{
		"template_code": "low_margin_discount",
		"title":         "L1 HITL 联动特批",
		"amount_cents":  6000000,
		"margin_bps":    1200, // Stage 0: sales_mgr, Stage 1: finance_mgr
	})
	if subRes.StatusCode != http.StatusCreated {
		t.Fatalf("POST /requests failed: %d %s", subRes.StatusCode, string(subRes.Body))
	}
	var subOut struct {
		Request ApprovalRequest `json:"request"`
	}
	_ = json.Unmarshal(subRes.Body, &subOut)
	if subOut.Request.L1ApprovalID != "l1_appr_001" || spy.count() != 1 {
		t.Fatalf("expected l1_appr_001 created on submit, got id=%q count=%d", subOut.Request.L1ApprovalID, spy.count())
	}

	// Simulate host pushing `approval.decided` for stage 0 approved by sales_mgr
	note1Bytes, _ := json.Marshal(wireclient.ApprovalDecidedParams{
		Notification: extsdk.ApprovalDecidedNotification{
			ApprovalID: "l1_appr_001",
			Kind:       "ext.approval_flow.stage",
			OrgID:      "org_demo",
			SpaceID:    "ops",
			SubjectURI: "fdb://ops/ext:ext-approval-flow/request/" + subOut.Request.RequestID,
			Status:     "approved",
			DecidedBy:  "sales_mgr",
			DecidedAt:  clock.Now(),
		},
	})
	if _, rpcErr := p.Dispatch(context.Background(), wireclient.MethodApprovalDecided, note1Bytes); rpcErr != nil {
		t.Fatalf("approval.decided stage 0 rpcErr: %+v", rpcErr)
	}

	// Stage 0 approved -> advanced to stage 1 (finance_mgr) and created l1_appr_002!
	tenantCtx := testTenantCtx()
	det, err := p.Store().GetDetail(tenantCtx, subOut.Request.RequestID)
	if err != nil {
		t.Fatalf("GetDetail: %v", err)
	}
	if det.Request.CurrentStageIndex != 1 || det.Request.L1ApprovalID != "l1_appr_002" || spy.count() != 2 {
		t.Fatalf("expected stage 1 + l1_appr_002, got stage=%d l1=%q count=%d", det.Request.CurrentStageIndex, det.Request.L1ApprovalID, spy.count())
	}

	// Replay of stale l1_appr_001 MUST be an idempotent no-op
	if _, rpcErr := p.Dispatch(context.Background(), wireclient.MethodApprovalDecided, note1Bytes); rpcErr != nil {
		t.Fatalf("replay approval.decided should be idempotent no-op, got %+v", rpcErr)
	}

	// Stage 1 approved by finance_mgr -> completes request and preserves valid SHA-256 audit chain!
	note2Bytes, _ := json.Marshal(wireclient.ApprovalDecidedParams{
		Notification: extsdk.ApprovalDecidedNotification{
			ApprovalID: "l1_appr_002",
			Kind:       "ext.approval_flow.stage",
			OrgID:      "org_demo",
			SpaceID:    "ops",
			Status:     "approved",
			DecidedBy:  "finance_mgr",
			DecidedAt:  clock.Now(),
		},
	})
	if _, rpcErr := p.Dispatch(context.Background(), wireclient.MethodApprovalDecided, note2Bytes); rpcErr != nil {
		t.Fatalf("approval.decided stage 1 rpcErr: %+v", rpcErr)
	}
	detFinal, err := p.Store().GetDetail(tenantCtx, subOut.Request.RequestID)
	if err != nil {
		t.Fatalf("GetDetail final: %v", err)
	}
	if detFinal.Request.Status != StatusApproved || !detFinal.AuditVerification.Verified || len(detFinal.AuditTrail) != 3 {
		t.Fatalf("expected approved with 3 verified audit entries, got status=%s verified=%v len=%d",
			detFinal.Request.Status, detFinal.AuditVerification.Verified, len(detFinal.AuditTrail))
	}
	fullVer, err := p.Store().VerifyAuditChain(tenantCtx)
	if err != nil || !fullVer.Verified {
		t.Fatalf("full VerifyAuditChain failed: %+v err=%v", fullVer, err)
	}
}

func TestFailClosedBoot_CrossTenantIsolation_MobileToneIR_AndOntology(t *testing.T) {
	// 1. Fail-closed DB boot: NewPlugin without DatabaseURL and without DevEphemeral MUST fail!
	if _, err := NewPlugin(Config{}); !errors.Is(err, appstorekit.ErrDatabaseURLRequired) {
		t.Fatalf("expected ErrDatabaseURLRequired on fail-closed boot, got %v", err)
	}

	// 2. Cross-tenant isolation across two distinct orgs/spaces
	p := newTestPlugin(t, newFakeClock(time.Date(2026, 12, 26, 11, 0, 0, 0, time.UTC)))
	tenantA := extsdk.Principal{UserID: "alice", OrgID: "org_a", SpaceSlug: "space_a", Role: extsdk.RoleMember}
	tenantB := extsdk.Principal{UserID: "bob", OrgID: "org_b", SpaceSlug: "space_b", Role: extsdk.RoleMember}

	subA := invokeInternalHTTP(t, p, tenantA, http.MethodPost, "/requests", "", map[string]any{
		"template_code": "general_expense",
		"title":         "Tenant A <script>alert(1)</script> javascript:evil() 秘密报价",
		"amount_cents":  123450,
	})
	if subA.StatusCode != http.StatusCreated {
		t.Fatalf("tenantA submit failed: %d", subA.StatusCode)
	}
	var outA struct {
		Request ApprovalRequest `json:"request"`
	}
	_ = json.Unmarshal(subA.Body, &outA)

	// Tenant B cannot see Tenant A's request in list or detail!
	listB := invokeInternalHTTP(t, p, tenantB, http.MethodGet, "/requests", "scope=all", nil)
	if listB.StatusCode != http.StatusOK {
		t.Fatalf("tenantB list failed: %d", listB.StatusCode)
	}
	var inboxB InboxResult
	_ = json.Unmarshal(listB.Body, &inboxB)
	if len(inboxB.Requests) != 0 {
		t.Fatalf("cross-tenant leak! tenantB saw %d requests", len(inboxB.Requests))
	}
	detB := invokeInternalHTTP(t, p, tenantB, http.MethodGet, "/requests/"+outA.Request.RequestID, "", nil)
	if detB.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-tenant leak! tenantB GET detail returned %d", detB.StatusCode)
	}

	// 3. Mobile Tone IR (`GET /mobile/summary`) + XSS sanitization
	mobRes := invokeInternalHTTP(t, p, tenantA, http.MethodGet, "/api/v1/ext/routes/ext-approval-flow/mobile/summary", "", nil)
	if mobRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary expected 200, got %d: %s", mobRes.StatusCode, string(mobRes.Body))
	}
	if strings.Contains(string(mobRes.Body), "<script>") || strings.Contains(string(mobRes.Body), "javascript:") {
		t.Fatalf("XSS payload leaked into Tone IR mobile summary: %s", string(mobRes.Body))
	}
	var doc appstorekit.ToneIRDocument
	if err := json.Unmarshal(mobRes.Body, &doc); err != nil {
		t.Fatalf("unmarshal ToneIRDocument: %v", err)
	}
	if doc.SchemaVersion != extsdk.ToneBlocksSchemaVersionV1 || doc.Root == nil || len(doc.Root.Children) < 2 {
		t.Fatalf("unexpected ToneIRDocument: %+v", doc)
	}

	// 4. Declarative ontology.yaml + wire ontology.query / ontology.get
	rawOnt, err := os.ReadFile("ontology.yaml")
	if err != nil {
		t.Fatalf("read ontology.yaml: %v", err)
	}
	ont, err := extsdk.ParseOntologyYAML(rawOnt)
	if err != nil {
		t.Fatalf("ParseOntologyYAML failed: %v", err)
	}
	if ont.Namespace != "approval_flow" || len(ont.ObjectTypes) != 3 {
		t.Fatalf("unexpected ontology schema: ns=%s objs=%d", ont.Namespace, len(ont.ObjectTypes))
	}

	qParams, _ := json.Marshal(wireclient.OntologyQueryParams{
		Request: extsdk.OntologyQueryRequest{
			SpaceID:      "space_a",
			SpaceSlug:    "space_a",
			Namespace:    "approval_flow",
			ObjectType:   "approval_request",
			ResourceType: "request",
			Principal:    tenantA,
		},
	})
	qRaw, rpcErr := p.Dispatch(context.Background(), wireclient.MethodOntologyQuery, qParams)
	if rpcErr != nil {
		t.Fatalf("ontology.query rpcErr: %+v", rpcErr)
	}
	var qRes extsdk.OntologyQueryResponse
	_ = json.Unmarshal(qRaw, &qRes)
	if qRes.Total != 1 || len(qRes.Records) != 1 || qRes.Records[0].ID != outA.Request.RequestID {
		t.Fatalf("unexpected ontology.query response: %+v", qRes)
	}

	gParams, _ := json.Marshal(wireclient.OntologyGetParams{
		Request: extsdk.OntologyGetRequest{
			SpaceID:      "space_a",
			SpaceSlug:    "space_a",
			Namespace:    "approval_flow",
			ObjectType:   "approval_request",
			ResourceType: "request",
			ObjectID:     outA.Request.RequestID,
			Principal:    tenantA,
		},
	})
	gRaw, rpcErr := p.Dispatch(context.Background(), wireclient.MethodOntologyGet, gParams)
	if rpcErr != nil {
		t.Fatalf("ontology.get rpcErr: %+v", rpcErr)
	}
	var gRes extsdk.OntologyGetResponse
	_ = json.Unmarshal(gRaw, &gRes)
	if !gRes.Found || gRes.Record == nil || gRes.Record.ID != outA.Request.RequestID {
		t.Fatalf("unexpected ontology.get response: %+v", gRes)
	}
}

func TestMobileSummaryToneIRV2(t *testing.T) {
	p := newTestPlugin(t, newFakeClock(time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)))
	tenantA := extsdk.Principal{
		UserID:    "usr_v2",
		OrgID:     "org_v2",
		SpaceSlug: "space_a",
		Role:      extsdk.RoleViewer,
	}

	for _, query := range []string{"", "schema=v1"} {
		res := invokeInternalHTTP(t, p, tenantA, http.MethodGet, "/mobile/summary", query, nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET /mobile/summary?%s expected 200, got %d: %s", query, res.StatusCode, string(res.Body))
		}
		if _, err := extsdk.ValidateToneIRDocument(res.Body); err != nil {
			t.Fatalf("GET /mobile/summary?%s failed ValidateToneIRDocument: %v", query, err)
		}
		var doc appstorekit.ToneIRDocument
		if err := json.Unmarshal(res.Body, &doc); err != nil {
			t.Fatalf("unmarshal v1 doc: %v", err)
		}
		if doc.SchemaVersion != extsdk.ToneBlocksSchemaVersionV1 {
			t.Fatalf("query=%q schema_version=%q, want %q", query, doc.SchemaVersion, extsdk.ToneBlocksSchemaVersionV1)
		}
	}

	v2Res := invokeInternalHTTP(t, p, tenantA, http.MethodGet, "/mobile/summary", "schema=v2", nil)
	if v2Res.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary?schema=v2 expected 200, got %d: %s", v2Res.StatusCode, string(v2Res.Body))
	}
	if _, err := extsdk.ValidateToneIRDocument(v2Res.Body); err != nil {
		t.Fatalf("GET /mobile/summary?schema=v2 failed ValidateToneIRDocument: %v\nbody=%s", err, string(v2Res.Body))
	}
	var v2Doc appstorekit.ToneIRDocument
	if err := json.Unmarshal(v2Res.Body, &v2Doc); err != nil {
		t.Fatalf("unmarshal v2 doc: %v", err)
	}
	if v2Doc.SchemaVersion != extsdk.ToneBlocksSchemaVersionV2 || v2Doc.Root == nil {
		t.Fatalf("expected tone.blocks/v2 doc, got %+v", v2Doc)
	}
	var hasDQ, hasAS bool
	var walk func(b *appstorekit.ToneIRBlock)
	walk = func(b *appstorekit.ToneIRBlock) {
		if b == nil {
			return
		}
		if b.DataQuery != nil {
			hasDQ = true
		}
		if b.ActionSubmit != nil {
			hasAS = true
		}
		for _, ch := range b.Children {
			walk(ch)
		}
	}
	walk(v2Doc.Root)
	if !hasDQ || !hasAS {
		t.Fatalf("v2 doc missing declarative bindings: hasDQ=%v hasAS=%v body=%s", hasDQ, hasAS, string(v2Res.Body))
	}
}
