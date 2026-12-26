package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func testHandoverScope() appstorekit.TenantScope {
	return appstorekit.TenantScope{OrgID: "org_acme", SpaceID: "sp_hr"}
}

func testHandoverPrincipal(userID, role string) extsdk.Principal {
	if userID == "" {
		userID = "hr_admin"
	}
	if role == "" {
		role = extsdk.RoleMember
	}
	return extsdk.Principal{
		UserID:    userID,
		OrgID:     "org_acme",
		SpaceSlug: "sp_hr",
		Role:      role,
		Scopes:    []string{"space:read", "space:write"},
	}
}

func fixedClock(start time.Time) func() time.Time {
	var mu sync.Mutex
	cur := start
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		t := cur
		cur = cur.Add(time.Second)
		return t
	}
}

func sampleSixTypeAssets() []AssetItem {
	return []AssetItem{
		{
			ID:          "cust_huasheng",
			Type:        AssetCustomer,
			Title:       "华晟精密贸易有限公司",
			AmountCents: 18_000_000,
			Currency:    "CNY",
			Metadata:    map[string]any{"region": "华东", "vip": true},
		},
		{
			ID:           "ord_2026_088",
			Type:         AssetOrder,
			Title:        "PO-2026-088 电机总成订单",
			CustomerID:   "cust_huasheng",
			CustomerName: "华晟精密贸易有限公司",
			Status:       "overdue",
			AmountCents:  6_800_000,
			Currency:     "CNY",
			OverdueDays:  12,
			DueDate:      "2026-12-13",
		},
		{
			ID:           "ar_2026_055",
			Type:         AssetReceivable,
			Title:        "INV-2026-055 尾款",
			CustomerID:   "cust_huasheng",
			CustomerName: "华晟精密贸易有限公司",
			Status:       "overdue",
			AmountCents:  5_200_000,
			Currency:     "CNY",
			OverdueDays:  15,
			DueDate:      "2026-12-10",
		},
		{
			ID:           "portal_huasheng",
			Type:         AssetReconciliationPage,
			Title:        "华晟月度外部对账页",
			CustomerID:   "cust_huasheng",
			CustomerName: "华晟精密贸易有限公司",
			ExternalURL:  "https://portal.example.com/recon/huasheng",
		},
		{
			ID:           "apr_901",
			Type:         AssetApproval,
			Title:        "华晟临时授信延期审批",
			CustomerID:   "cust_huasheng",
			CustomerName: "华晟精密贸易有限公司",
			Status:       "pending",
			DueDate:      "2026-12-27",
		},
		{
			ID:       "bot_eu_quote",
			Type:     AssetAIAssistant,
			Title:    "欧洲客户报价跟进助手",
			Metadata: map[string]any{"schedule": "0 9 * * 1-5"},
		},
	}
}

func invokeTool(t *testing.T, plug *Plugin, toolName string, payload any, principal extsdk.Principal) extsdk.ToolResult {
	t.Helper()
	var args json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		args = b
	}
	invBytes, err := json.Marshal(extsdk.ToolInvocation{
		ToolName:  toolName,
		Arguments: args,
		Principal: principal,
	})
	if err != nil {
		t.Fatalf("marshal invocation: %v", err)
	}
	raw, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodToolInvoke, invBytes)
	if rpcErr != nil {
		t.Fatalf("dispatch %s rpcErr: %+v", toolName, rpcErr)
	}
	var res extsdk.ToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("unmarshal tool result: %v", err)
	}
	return res
}

func invokeHTTP(t *testing.T, plug *Plugin, method, path string, body any, principal extsdk.Principal) wireclient.HTTPInvokeResult {
	t.Helper()
	var rawBody json.RawMessage
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal http body: %v", err)
		}
		rawBody = b
	}
	paramsBytes, err := json.Marshal(wireclient.HTTPInvokeParams{
		Principal: principal,
		Method:    method,
		Path:      path,
		Body:      rawBody,
	})
	if err != nil {
		t.Fatalf("marshal http params: %v", err)
	}
	raw, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodHTTPInvoke, paramsBytes)
	if rpcErr != nil {
		t.Fatalf("dispatch http.invoke %s %s rpcErr: %+v", method, path, rpcErr)
	}
	var out wireclient.HTTPInvokeResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal http result: %v", err)
	}
	return out
}

func TestManifestCompliance_ZeroJargon_AndToolSpecs(t *testing.T) {
	plug, err := NewPlugin(Config{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	m2Direct, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		t.Fatalf("extsdk.ParseManifestV2: %v", err)
	}
	if m2Direct.SchemaVersion != extsdk.SchemaVersionV2 {
		t.Fatalf("expected schemaVersion %q, got %q", extsdk.SchemaVersionV2, m2Direct.SchemaVersion)
	}

	m1 := plug.ManifestV1()
	if err := m1.Validate(); err != nil {
		t.Fatalf("ManifestV1.Validate: %v", err)
	}
	m2 := plug.ManifestV2()
	if err := m2.Validate(); err != nil {
		t.Fatalf("ManifestV2.Validate: %v", err)
	}
	if m2.ID != "fdbase.ext-atomic-handover" || m2.Slug != "ext-atomic-handover" || m2.Version != "0.9.0" {
		t.Fatalf("unexpected identity: id=%q slug=%q ver=%q", m2.ID, m2.Slug, m2.Version)
	}
	if m2.License != "Apache-2.0" {
		t.Fatalf("expected Apache-2.0, got %q", m2.License)
	}
	if m2.Name["zh-CN"] != "员工离职一键交接" || m2.Name["en"] != "One-Click Employee Handover" {
		t.Fatalf("unexpected localized name: %+v", m2.Name)
	}
	if len(m2.Permissions.EgressDomains) != 0 {
		t.Fatalf("expected empty egressDomains, got %v", m2.Permissions.EgressDomains)
	}

	// Verify zh-CN description is plain Chinese without banned jargon.
	descZH := strings.ToLower(m2.Description["zh-CN"])
	for _, banned := range []string{"ontology", "osp", "psp", "hitl", "kinetic", "sidecar"} {
		if strings.Contains(descZH, banned) {
			t.Fatalf("description.zh-CN must not contain jargon %q: %s", banned, m2.Description["zh-CN"])
		}
	}

	// Verify tool.list returns all 5 tools.
	rawList, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list rpcErr: %v", rpcErr)
	}
	var tools []extsdk.ToolSpec
	if err := json.Unmarshal(rawList, &tools); err != nil {
		t.Fatalf("unmarshal tool.list: %v", err)
	}
	if len(tools) != 5 {
		t.Fatalf("expected 5 tools, got %d", len(tools))
	}
	expectedTools := map[string]bool{
		ToolCreatePlan:       false,
		ToolExecute:          false,
		ToolRollback:         false,
		ToolGeneratePlaybook: false,
		ToolGetAuditReport:   false,
	}
	for _, spec := range tools {
		if err := spec.Validate(); err != nil {
			t.Fatalf("invalid tool spec %s: %v", spec.Name, err)
		}
		if _, ok := expectedTools[spec.Name]; !ok {
			t.Fatalf("unexpected tool %q", spec.Name)
		}
		expectedTools[spec.Name] = true
	}
	for name, seen := range expectedTools {
		if !seen {
			t.Fatalf("missing expected tool %q", name)
		}
	}

	// Verify plugin.health.
	rawHealth, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodPluginHealth, nil)
	if rpcErr != nil {
		t.Fatalf("plugin.health rpcErr: %v", rpcErr)
	}
	var health extsdk.HealthStatus
	if err := json.Unmarshal(rawHealth, &health); err != nil {
		t.Fatalf("unmarshal health: %v", err)
	}
	if !health.Healthy || health.State != "ready" {
		t.Fatalf("unexpected health: %+v", health)
	}
}

func TestDryRunPlan_RiskDetection_AndBlockingGuardrails(t *testing.T) {
	plug, err := NewPlugin(Config{
		HighValueThresholdCents: 5_000_000,
		Now:                     fixedClock(time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	// 1. Trigger multiple blockers: same employee, duplicate asset ID, unassigned high-value overdue order, owner mismatch.
	res := invokeTool(t, plug, ToolCreatePlan, CreatePlanRequest{
		HandoverType: HandoverTypeOffboarding,
		FromEmployee: EmployeeInfo{ID: "emp_lin", Name: "林敏", Department: "海外销售部"},
		ToEmployee:   EmployeeInfo{ID: "emp_lin", Name: "林敏", Department: "海外销售部"},
		Assets: []AssetItem{
			{ID: "ord_dup", Type: AssetOrder, Title: "超期大单 A", Status: "overdue", AmountCents: 9_000_000, OverdueDays: 20},
			{ID: "ord_dup", Type: AssetOrder, Title: "超期大单 A（重复录入）", Status: "overdue", AmountCents: 9_000_000, OverdueDays: 20},
			{ID: "cust_other", Type: AssetCustomer, Title: "他人名下客户", OwnerID: "emp_wang"},
		},
	}, testHandoverPrincipal("hr_01", extsdk.RoleMember))
	if res.IsError {
		t.Fatalf("create_plan unexpected error: %s", res.Content)
	}

	var blockedPlan HandoverPlan
	if err := json.Unmarshal(res.Data, &blockedPlan); err != nil {
		t.Fatalf("unmarshal blocked plan: %v", err)
	}
	if blockedPlan.Status != PlanStatusBlocked || blockedPlan.Summary.CanExecute {
		t.Fatalf("expected blocked plan, got status=%s can_execute=%v", blockedPlan.Status, blockedPlan.Summary.CanExecute)
	}
	foundCodes := make(map[string]RiskSeverity)
	for _, r := range blockedPlan.Risks {
		foundCodes[r.Code] = r.Severity
	}
	for _, want := range []string{"SAME_EMPLOYEE", "DUPLICATE_ASSET_ID", "HIGH_VALUE_OVERDUE_AT_RISK", "OWNER_MISMATCH"} {
		if _, ok := foundCodes[want]; !ok {
			t.Fatalf("expected risk code %q, got %+v", want, foundCodes)
		}
	}
	if foundCodes["HIGH_VALUE_OVERDUE_AT_RISK"] != SeverityBlocker {
		t.Fatalf("expected HIGH_VALUE_OVERDUE_AT_RISK to be blocker when recipient==from_employee, got %s", foundCodes["HIGH_VALUE_OVERDUE_AT_RISK"])
	}

	// Executing a blocked plan MUST fail atomically.
	execRes := invokeTool(t, plug, ToolExecute, ExecutePlanRequest{
		PlanID:   blockedPlan.PlanID,
		Executor: "hr_01",
	}, testHandoverPrincipal("hr_01", extsdk.RoleMember))
	if !execRes.IsError {
		t.Fatalf("expected error executing blocked plan, got success: %s", execRes.Content)
	}

	// 2. Unassigned high-value overdue order (no to_employee and no assignee_id).
	unassignedRes := invokeTool(t, plug, ToolCreatePlan, CreatePlanRequest{
		FromEmployee: EmployeeInfo{ID: "emp_lin", Name: "林敏"},
		Assets: []AssetItem{
			{ID: "ord_orphan", Type: AssetOrder, Title: "无人承接大单", Status: "overdue", AmountCents: 8_000_000, OverdueDays: 10},
		},
	}, testHandoverPrincipal("hr_01", extsdk.RoleMember))
	var unassignedPlan HandoverPlan
	_ = json.Unmarshal(unassignedRes.Data, &unassignedPlan)
	if unassignedPlan.Status != PlanStatusBlocked {
		t.Fatalf("expected blocked plan for unassigned order, got %s", unassignedPlan.Status)
	}
	hasUnassigned := false
	hasHighValueBlocker := false
	for _, r := range unassignedPlan.Risks {
		if r.Code == "UNASSIGNED_ASSET" && r.Severity == SeverityBlocker {
			hasUnassigned = true
		}
		if r.Code == "HIGH_VALUE_OVERDUE_AT_RISK" && r.Severity == SeverityBlocker {
			hasHighValueBlocker = true
		}
	}
	if !hasUnassigned || !hasHighValueBlocker {
		t.Fatalf("expected UNASSIGNED_ASSET + HIGH_VALUE_OVERDUE_AT_RISK blockers, got %+v", unassignedPlan.Risks)
	}
}

func TestExecute_Idempotency_AtomicRollback_AndAuditChain(t *testing.T) {
	plug, err := NewPlugin(Config{
		Now: fixedClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	// 1. Create clean plan across all 6 asset types with fallback assignee override for approvals.
	createRes := invokeTool(t, plug, ToolCreatePlan, CreatePlanRequest{
		HandoverType:  HandoverTypeTransfer,
		Reason:        "内部转岗至华南大区",
		EffectiveDate: "2026-12-31",
		FromEmployee:  EmployeeInfo{ID: "emp_lin", Name: "林敏", Department: "海外销售部"},
		ToEmployee:    EmployeeInfo{ID: "emp_chen", Name: "陈浩", Department: "华东销售部"},
		FallbackAssignees: map[AssetType]string{
			AssetApproval: "mgr_zhou",
		},
		Assets: sampleSixTypeAssets(),
	}, testHandoverPrincipal("hr_zhang", extsdk.RoleMember))
	if createRes.IsError {
		t.Fatalf("create_plan failed: %s", createRes.Content)
	}

	var plan HandoverPlan
	if err := json.Unmarshal(createRes.Data, &plan); err != nil {
		t.Fatalf("unmarshal plan: %v", err)
	}
	if plan.Status != PlanStatusDraft || !plan.Summary.CanExecute {
		t.Fatalf("expected executable draft plan, got status=%s blockers=%d", plan.Status, plan.Summary.BlockerCount)
	}
	if plan.Summary.TotalAssets != 6 || len(plan.Summary.CountsByType) != 6 {
		t.Fatalf("expected 6 asset types, got %+v", plan.Summary)
	}

	// Verify dry-run did NOT mutate live asset ownership.
	liveCust, ok := plug.store.GetAsset(context.Background(), testHandoverScope(), "cust_huasheng")
	if !ok || liveCust.CurrentOwnerID != "emp_lin" {
		t.Fatalf("dry-run should keep live owner as emp_lin, got %+v", liveCust)
	}

	// Verify require_warning_ack guard works when requested.
	ackFail := invokeTool(t, plug, ToolExecute, ExecutePlanRequest{
		PlanID:            plan.PlanID,
		RequireWarningAck: true,
		AckWarnings:       false,
	}, testHandoverPrincipal("hr_zhang", extsdk.RoleMember))
	if !ackFail.IsError {
		t.Fatalf("expected execute to fail when require_warning_ack=true without acknowledge_warnings")
	}

	// 2. Execute atomically with idempotency key and expected_plan_hash.
	execRes := invokeTool(t, plug, ToolExecute, ExecutePlanRequest{
		PlanID:           plan.PlanID,
		IdempotencyKey:   "idem-exec-001",
		ExpectedPlanHash: plan.PlanHash,
		Note:             "总监审批通过",
	}, testHandoverPrincipal("hr_zhang", extsdk.RoleMember))
	if execRes.IsError {
		t.Fatalf("execute failed: %s", execRes.Content)
	}
	var execOut ExecutePlanResult
	if err := json.Unmarshal(execRes.Data, &execOut); err != nil {
		t.Fatalf("unmarshal execOut: %v", err)
	}
	if execOut.Status != PlanStatusExecuted || execOut.IdempotentReplay {
		t.Fatalf("unexpected execOut: %+v", execOut)
	}
	if execOut.Execution.TransferredCount != 6 || len(execOut.Execution.ReceiptSHA256) != 64 {
		t.Fatalf("unexpected execution record: %+v", execOut.Execution)
	}

	// Verify live asset ownership actually moved (cust -> emp_chen, approval -> mgr_zhou).
	liveCust, _ = plug.store.GetAsset(context.Background(), testHandoverScope(), "cust_huasheng")
	liveApr, _ := plug.store.GetAsset(context.Background(), testHandoverScope(), "apr_901")
	if liveCust.CurrentOwnerID != "emp_chen" || liveApr.CurrentOwnerID != "mgr_zhou" {
		t.Fatalf("unexpected post-execute owners: cust=%q apr=%q", liveCust.CurrentOwnerID, liveApr.CurrentOwnerID)
	}

	// 3. Idempotent replay with identical key returns exact same receipt without mutating.
	replayRes := invokeTool(t, plug, ToolExecute, ExecutePlanRequest{
		PlanID:         plan.PlanID,
		IdempotencyKey: "idem-exec-001",
	}, testHandoverPrincipal("hr_zhang", extsdk.RoleMember))
	if replayRes.IsError {
		t.Fatalf("idempotent replay failed: %s", replayRes.Content)
	}
	var replayOut ExecutePlanResult
	_ = json.Unmarshal(replayRes.Data, &replayOut)
	if !replayOut.IdempotentReplay || replayOut.Execution.ReceiptSHA256 != execOut.Execution.ReceiptSHA256 {
		t.Fatalf("expected idempotent replay with identical receipt, got %+v", replayOut)
	}

	// Re-executing with a DIFFERENT idempotency key must fail with conflict.
	conflictRes := invokeTool(t, plug, ToolExecute, ExecutePlanRequest{
		PlanID:         plan.PlanID,
		IdempotencyKey: "idem-exec-other",
	}, testHandoverPrincipal("hr_zhang", extsdk.RoleMember))
	if !conflictRes.IsError {
		t.Fatalf("expected conflict error on different idempotency key")
	}

	// 4. One-click atomic rollback restores ALL 6 assets back to emp_lin + original metadata!
	rbRes := invokeTool(t, plug, ToolRollback, RollbackPlanRequest{
		PlanID:         plan.PlanID,
		Reason:         "接任人安排调整，暂缓转岗交接",
		IdempotencyKey: "idem-rb-001",
	}, testHandoverPrincipal("vp_sales", extsdk.RoleAdmin))
	if rbRes.IsError {
		t.Fatalf("rollback failed: %s", rbRes.Content)
	}
	var rbOut RollbackPlanResult
	_ = json.Unmarshal(rbRes.Data, &rbOut)
	if rbOut.Status != PlanStatusRolledBack || rbOut.Rollback.RestoredCount != 6 || len(rbOut.Rollback.ReceiptSHA256) != 64 {
		t.Fatalf("unexpected rollback output: %+v", rbOut)
	}

	// Verify live ownership & metadata restored completely.
	liveCust, _ = plug.store.GetAsset(context.Background(), testHandoverScope(), "cust_huasheng")
	liveApr, _ = plug.store.GetAsset(context.Background(), testHandoverScope(), "apr_901")
	if liveCust.CurrentOwnerID != "emp_lin" || liveApr.CurrentOwnerID != "emp_lin" {
		t.Fatalf("rollback failed to restore owners: cust=%q apr=%q", liveCust.CurrentOwnerID, liveApr.CurrentOwnerID)
	}
	if _, hasHandoverMeta := liveCust.Metadata["last_handover_execution_id"]; hasHandoverMeta {
		t.Fatalf("expected pre-handover metadata snapshot restored cleanly, got %+v", liveCust.Metadata)
	}
	if liveCust.Metadata["region"] != "华东" {
		t.Fatalf("expected original metadata preserved, got %+v", liveCust.Metadata)
	}

	// Rollback idempotent replay works.
	rbReplay := invokeTool(t, plug, ToolRollback, RollbackPlanRequest{
		PlanID:         plan.PlanID,
		Reason:         "重复点击回滚",
		IdempotencyKey: "idem-rb-001",
	}, testHandoverPrincipal("vp_sales", extsdk.RoleAdmin))
	if rbReplay.IsError {
		t.Fatalf("rollback replay failed: %s", rbReplay.Content)
	}
	var rbReplayOut RollbackPlanResult
	_ = json.Unmarshal(rbReplay.Data, &rbReplayOut)
	if !rbReplayOut.IdempotentReplay || rbReplayOut.Rollback.ReceiptSHA256 != rbOut.Rollback.ReceiptSHA256 {
		t.Fatalf("expected rollback idempotent replay, got %+v", rbReplayOut)
	}

	// 5. Audit report preserves both execution and rollback records and passes hash-chain verification.
	auditRes := invokeTool(t, plug, ToolGetAuditReport, AuditReportRequest{PlanID: plan.PlanID}, testHandoverPrincipal("auditor_1", extsdk.RoleViewer))
	if auditRes.IsError {
		t.Fatalf("get_audit_report failed: %s", auditRes.Content)
	}
	var audit AuditReportResult
	_ = json.Unmarshal(auditRes.Data, &audit)
	if !audit.ChainValid || len(audit.AuditTrail) != 3 {
		t.Fatalf("expected valid 3-event audit chain, got valid=%v len=%d msg=%s", audit.ChainValid, len(audit.AuditTrail), audit.ChainCheckMessage)
	}
	if audit.Execution == nil || audit.Rollback == nil {
		t.Fatalf("expected both execution and rollback retained in audit report")
	}
	if !strings.Contains(audit.ReportMarkdown, audit.Execution.ReceiptSHA256) || !strings.Contains(audit.ReportMarkdown, audit.Rollback.ReceiptSHA256) {
		t.Fatalf("audit markdown missing execution or rollback receipt")
	}

	// Verify tamper detection catches any altered audit event.
	tampered := append([]AuditEvent(nil), audit.AuditTrail...)
	tampered[1].Summary = "篡改后的摘要"
	if valid, _ := VerifyAuditChain(tampered); valid {
		t.Fatalf("expected VerifyAuditChain to detect tampered event")
	}
}

func TestPlaybookCompiler_Prioritization_Citations_AndNextWeekTodos(t *testing.T) {
	plug, err := NewPlugin(Config{
		Now: fixedClock(time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	// Create a handover plan first so playbook can auto-hydrate plan assets & bind to audit chain.
	createRes := invokeTool(t, plug, ToolCreatePlan, CreatePlanRequest{
		FromEmployee: EmployeeInfo{ID: "emp_lin", Name: "林敏", Department: "海外销售部"},
		ToEmployee:   EmployeeInfo{ID: "emp_chen", Name: "陈浩", Department: "海外销售部"},
		Assets:       sampleSixTypeAssets(),
	}, testHandoverPrincipal("hr_zhang", extsdk.RoleMember))
	var plan HandoverPlan
	_ = json.Unmarshal(createRes.Data, &plan)

	pbRes := invokeTool(t, plug, ToolGeneratePlaybook, PlaybookRequest{
		PlanID:        plan.PlanID,
		ReferenceDate: "2026-12-25",
		TopTodoLimit:  5,
		Customers: []CustomerProfile{
			{
				CustomerID:       "cust_huasheng",
				CustomerName:     "华晟精密贸易有限公司",
				Tier:             "S",
				AnnualValueCents: 18_000_000,
				Currency:         "CNY",
				ContactName:      "王总",
				ContactRole:      "采购总监",
				ContactPhone:     "138-0000-1111",
				HealthStatus:     "at_risk",
				Notes:            "对交期高度敏感，需每周三同步生产进度。",
			},
			{
				CustomerID:       "cust_qingfeng",
				CustomerName:     "清风包装有限公司",
				Tier:             "B",
				AnnualValueCents: 1_200_000,
				Currency:         "CNY",
				ContactName:      "刘经理",
				HealthStatus:     "healthy",
			},
		},
		Interactions: []InteractionRecord{
			{
				SourceID:     "EM-2026-102",
				SourceType:   "email",
				SourceTitle:  "关于 PO-2026-088 延期发货的催促函",
				SourceRef:    "邮件 #EM-2026-102 (2026-12-20)",
				CustomerID:   "cust_huasheng",
				CustomerName: "华晟精密贸易有限公司",
				OccurredAt:   "2026-12-20",
				Summary:      "客户要求最晚 12 月 29 日前发出首批 200 台电机，否则将扣减合同违约金。",
				KeyPoints:    []string{"首批 200 台需走加急物流", "同步提供质检报告"},
				Sentiment:    "negative",
			},
			{
				SourceID:     "MTG-2026-045",
				SourceType:   "meeting",
				SourceTitle:  "Q4 对账与回款电话会",
				SourceRef:    "会议纪要 #MTG-2026-045 (2026-12-22)",
				CustomerID:   "cust_huasheng",
				CustomerName: "华晟精密贸易有限公司",
				OccurredAt:   "2026-12-22",
				Summary:      "财务确认发票已入账，只要本周收到出货单即可安排 INV-2026-055 尾款支付。",
				Sentiment:    "neutral",
			},
			{
				SourceID:     "EM-2026-099",
				SourceType:   "email",
				SourceTitle:  "年度续约确认",
				SourceRef:    "邮件 #EM-2026-099 (2026-12-18)",
				CustomerID:   "cust_qingfeng",
				CustomerName: "清风包装有限公司",
				OccurredAt:   "2026-12-18",
				Summary:      "客户对本年供货满意，计划 1 月中旬续签年度框架协议。",
				Sentiment:    "positive",
			},
		},
		Promises: []OpenPromise{
			{
				PromiseID:    "PRM-01",
				CustomerID:   "cust_huasheng",
				CustomerName: "华晟精密贸易有限公司",
				Description:  "12 月 28 日前免费补发 10 套密封圈备件并附带质检报告",
				DueDate:      "2026-12-28",
				Severity:     "critical",
				Status:       "open",
				SourceRef:    "会议纪要 #MTG-2026-045",
			},
		},
	}, testHandoverPrincipal("emp_chen", extsdk.RoleMember))
	if pbRes.IsError {
		t.Fatalf("generate_playbook failed: %s", pbRes.Content)
	}

	var pb PlaybookResult
	if err := json.Unmarshal(pbRes.Data, &pb); err != nil {
		t.Fatalf("unmarshal playbook: %v", err)
	}
	if pb.CustomerCount != 2 {
		t.Fatalf("expected 2 customers, got %d", pb.CustomerCount)
	}
	// High-value at-risk overdue customer must rank #1 ahead of healthy B-tier customer.
	if pb.Customers[0].CustomerID != "cust_huasheng" || pb.Customers[0].RiskLevel != "高危" {
		t.Fatalf("expected cust_huasheng ranked #1 as 高危, got %+v", pb.Customers[0])
	}
	if pb.Customers[0].UrgencyScore <= pb.Customers[1].UrgencyScore {
		t.Fatalf("expected cust_huasheng urgency (%d) > cust_qingfeng (%d)", pb.Customers[0].UrgencyScore, pb.Customers[1].UrgencyScore)
	}
	if len(pb.TopNextWeekTodos) == 0 || len(pb.TopNextWeekTodos) > 5 {
		t.Fatalf("expected 1..5 top todos, got %d", len(pb.TopNextWeekTodos))
	}
	for _, td := range pb.TopNextWeekTodos {
		if len(td.SourceRefs) == 0 {
			t.Fatalf("every todo must carry source citations, missing on %+v", td)
		}
	}
	for _, mustContain := range []string{
		"# 《客户交接手册》",
		"## 一、接任人下周最紧迫 Top 待办清单",
		"华晟精密贸易有限公司",
		"[来源: 邮件 #EM-2026-102 (2026-12-20)]",
		"[来源: 会议纪要 #MTG-2026-045 (2026-12-22)]",
		"[来源: 会议纪要 #MTG-2026-045]",
		"12 月 28 日前免费补发 10 套密封圈备件",
	} {
		if !strings.Contains(pb.Markdown, mustContain) {
			t.Fatalf("playbook markdown missing %q\n---\n%s", mustContain, pb.Markdown)
		}
	}

	// Confirm playbook generation appended to plan's audit trail.
	auditRes := invokeTool(t, plug, ToolGetAuditReport, AuditReportRequest{PlanID: plan.PlanID}, testHandoverPrincipal("auditor_1", extsdk.RoleViewer))
	var audit AuditReportResult
	_ = json.Unmarshal(auditRes.Data, &audit)
	if !audit.ChainValid || !audit.HasPlaybook || audit.PlaybookSHA256 != pb.ContentSHA256 {
		t.Fatalf("expected valid audit chain with attached playbook, got %+v", audit)
	}
}

func TestLocalJSONAtomicPersistence_ReloadAcrossRestarts(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "nested", "handover-state.json")

	// Instance 1: Create plan and execute handover.
	plug1, err := NewPlugin(Config{StateFile: statePath})
	if err != nil {
		t.Fatalf("NewPlugin 1: %v", err)
	}
	createRes := invokeTool(t, plug1, ToolCreatePlan, CreatePlanRequest{
		PlanID:       "hdp_persist_01",
		FromEmployee: EmployeeInfo{ID: "emp_a", Name: "张三"},
		ToEmployee:   EmployeeInfo{ID: "emp_b", Name: "李四"},
		Assets:       sampleSixTypeAssets(),
	}, testHandoverPrincipal("hr_1", extsdk.RoleMember))
	if createRes.IsError {
		t.Fatalf("create failed: %s", createRes.Content)
	}
	execRes := invokeTool(t, plug1, ToolExecute, ExecutePlanRequest{
		PlanID:         "hdp_persist_01",
		IdempotencyKey: "k1",
	}, testHandoverPrincipal("hr_1", extsdk.RoleMember))
	if execRes.IsError {
		t.Fatalf("execute failed: %s", execRes.Content)
	}
	var execOut ExecutePlanResult
	_ = json.Unmarshal(execRes.Data, &execOut)
	plug1.Close()

	// Instance 2: Reload from disk, verify state & perform rollback.
	plug2, err := NewPlugin(Config{StateFile: statePath})
	if err != nil {
		t.Fatalf("NewPlugin 2: %v", err)
	}
	auditRes := invokeTool(t, plug2, ToolGetAuditReport, AuditReportRequest{PlanID: "hdp_persist_01"}, testHandoverPrincipal("hr_1", extsdk.RoleMember))
	if auditRes.IsError {
		t.Fatalf("reloaded audit failed: %s", auditRes.Content)
	}
	var audit AuditReportResult
	_ = json.Unmarshal(auditRes.Data, &audit)
	if audit.Status != PlanStatusExecuted || !audit.ChainValid || audit.Execution.ReceiptSHA256 != execOut.Execution.ReceiptSHA256 {
		t.Fatalf("reloaded state mismatch: %+v", audit)
	}
	liveAsset, ok := plug2.store.GetAsset(context.Background(), testHandoverScope(), "cust_huasheng")
	if !ok || liveAsset.CurrentOwnerID != "emp_b" {
		t.Fatalf("expected reloaded live owner emp_b, got %+v", liveAsset)
	}

	rbRes := invokeTool(t, plug2, ToolRollback, RollbackPlanRequest{
		PlanID: "hdp_persist_01",
		Reason: "重启后确认需回滚",
	}, testHandoverPrincipal("hr_1", extsdk.RoleMember))
	if rbRes.IsError {
		t.Fatalf("rollback after reload failed: %s", rbRes.Content)
	}
	plug2.Close()

	// Instance 3: Reload again and verify rolled-back state persisted cleanly.
	plug3, err := NewPlugin(Config{StateFile: statePath})
	if err != nil {
		t.Fatalf("NewPlugin 3: %v", err)
	}
	defer plug3.Close()
	liveAsset, ok = plug3.store.GetAsset(context.Background(), testHandoverScope(), "cust_huasheng")
	if !ok || liveAsset.CurrentOwnerID != "emp_a" {
		t.Fatalf("expected reloaded rolled-back owner emp_a, got %+v", liveAsset)
	}
	plan3, ok := plug3.store.GetPlan(context.Background(), testHandoverScope(), "hdp_persist_01")
	if !ok || plan3.Status != PlanStatusRolledBack {
		t.Fatalf("expected rolled_back status after 2nd reload, got %+v", plan3)
	}
}

func TestHTTPInvokeRoutes_AndConcurrentRaceSafety(t *testing.T) {
	plug, err := NewPlugin(Config{Token: "secret-token-xyz"})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	principal := testHandoverPrincipal("ops_admin", extsdk.RoleAdmin)

	// 1. GET /healthz
	hResp := invokeHTTP(t, plug, http.MethodGet, "/healthz", nil, principal)
	if hResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /healthz, got %d", hResp.StatusCode)
	}

	// 2. POST /plans
	cResp := invokeHTTP(t, plug, http.MethodPost, "/plans", CreatePlanRequest{
		PlanID:       "hdp_http_01",
		FromEmployee: EmployeeInfo{ID: "emp_old", Name: "老员工"},
		ToEmployee:   EmployeeInfo{ID: "emp_new", Name: "新同事"},
		Assets:       sampleSixTypeAssets(),
	}, principal)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 on POST /plans, got %d (%s)", cResp.StatusCode, string(cResp.Body))
	}

	// 3. GET /plans
	lResp := invokeHTTP(t, plug, http.MethodGet, "/plans", nil, principal)
	if lResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on GET /plans, got %d", lResp.StatusCode)
	}

	// 4. POST /plans/{id}/execute
	eResp := invokeHTTP(t, plug, http.MethodPost, "/plans/hdp_http_01/execute", map[string]any{
		"idempotency_key": "http-exec-1",
	}, principal)
	if eResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on execute, got %d (%s)", eResp.StatusCode, string(eResp.Body))
	}

	// 5. GET /assets/{id}
	aResp := invokeHTTP(t, plug, http.MethodGet, "/assets/cust_huasheng", nil, principal)
	if aResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on GET /assets/cust_huasheng, got %d", aResp.StatusCode)
	}
	var live LiveAssetState
	_ = json.Unmarshal(aResp.Body, &live)
	if live.CurrentOwnerID != "emp_new" {
		t.Fatalf("expected owner emp_new via HTTP, got %q", live.CurrentOwnerID)
	}

	// 6. POST /playbooks
	pResp := invokeHTTP(t, plug, http.MethodPost, "/playbooks", PlaybookRequest{
		PlanID: "hdp_http_01",
	}, principal)
	if pResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on POST /playbooks, got %d (%s)", pResp.StatusCode, string(pResp.Body))
	}

	// 7. POST /plans/{id}/rollback
	rResp := invokeHTTP(t, plug, http.MethodPost, "/plans/hdp_http_01/rollback", map[string]any{
		"reason": "HTTP 测试一键回滚",
	}, principal)
	if rResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on rollback, got %d (%s)", rResp.StatusCode, string(rResp.Body))
	}

	// 8. GET /plans/{id}
	gResp := invokeHTTP(t, plug, http.MethodGet, "/plans/hdp_http_01", nil, principal)
	if gResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on GET /plans/hdp_http_01, got %d", gResp.StatusCode)
	}

	// 9. Unknown route -> 404, missing plan -> 404
	nfResp := invokeHTTP(t, plug, http.MethodGet, "/plans/does_not_exist", nil, principal)
	if nfResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown plan, got %d", nfResp.StatusCode)
	}
	badRoute := invokeHTTP(t, plug, http.MethodGet, "/unknown", nil, principal)
	if badRoute.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown route, got %d", badRoute.StatusCode)
	}

	// 10. High-concurrency -race stress test across independent plans & parallel reads/writes.
	const workers = 12
	var wg sync.WaitGroup
	errCh := make(chan error, workers*4)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			pid := fmt.Sprintf("hdp_race_%02d", idx)
			assetID := fmt.Sprintf("cust_race_%02d", idx)

			c := invokeTool(t, plug, ToolCreatePlan, CreatePlanRequest{
				PlanID:       pid,
				FromEmployee: EmployeeInfo{ID: fmt.Sprintf("from_%02d", idx), Name: "交出人"},
				ToEmployee:   EmployeeInfo{ID: fmt.Sprintf("to_%02d", idx), Name: "接任人"},
				Assets: []AssetItem{
					{ID: assetID, Type: AssetCustomer, Title: "并发客户", AmountCents: 6_000_000},
				},
			}, principal)
			if c.IsError {
				errCh <- errors.New("create failed: " + c.Content)
				return
			}

			// Concurrent idempotent execute calls on the same plan.
			var subWG sync.WaitGroup
			for j := 0; j < 2; j++ {
				subWG.Add(1)
				go func() {
					defer subWG.Done()
					e := invokeTool(t, plug, ToolExecute, ExecutePlanRequest{
						PlanID:         pid,
						IdempotencyKey: "race-idem-" + pid,
					}, principal)
					if e.IsError {
						errCh <- errors.New("execute failed: " + e.Content)
					}
				}()
			}
			subWG.Wait()

			pb := invokeTool(t, plug, ToolGeneratePlaybook, PlaybookRequest{PlanID: pid}, principal)
			if pb.IsError {
				errCh <- errors.New("playbook failed: " + pb.Content)
				return
			}

			rb := invokeTool(t, plug, ToolRollback, RollbackPlanRequest{
				PlanID: pid,
				Reason: "并发回滚校验",
			}, principal)
			if rb.IsError {
				errCh <- errors.New("rollback failed: " + rb.Content)
				return
			}

			au := invokeTool(t, plug, ToolGetAuditReport, AuditReportRequest{PlanID: pid}, principal)
			if au.IsError {
				errCh <- errors.New("audit failed: " + au.Content)
				return
			}
			var report AuditReportResult
			if err := json.Unmarshal(au.Data, &report); err != nil || !report.ChainValid {
				errCh <- fmt.Errorf("invalid chain on %s: valid=%v err=%v", pid, report.ChainValid, err)
			}
		}(i)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent race worker error: %v", err)
	}
}

func TestStateFilePathTraversalRejected(t *testing.T) {
	badPaths := []string{
		"../escape.json",
		"subdir/../../escape.json",
		"bad\x00path.json",
		"bad\npath.json",
		".",
		"/",
	}
	for _, p := range badPaths {
		if _, err := NewHandoverStore(p); err == nil {
			t.Fatalf("expected NewHandoverStore(%q) to fail, got nil", p)
		}
	}
}
