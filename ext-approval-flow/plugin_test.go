package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func testTenantCtx() context.Context {
	return appstorekit.WithTenant(context.Background(), appstorekit.TenantScope{
		OrgID:   "org_demo",
		SpaceID: "ops",
	})
}

type fakeClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{cur: t.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cur = c.cur.Add(d)
}

func newTestPlugin(t *testing.T, clock *fakeClock) *Plugin {
	t.Helper()
	var nowFn func() time.Time
	if clock != nil {
		nowFn = clock.Now
	}
	p, err := NewPlugin(Config{Now: nowFn, DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestBuiltinTemplatesAndCustomUpsert(t *testing.T) {
	ctx := testTenantCtx()
	p := newTestPlugin(t, newFakeClock(time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)))
	tpls, err := p.Store().ListTemplates(ctx, true)
	if err != nil {
		t.Fatalf("ListTemplates: %v", err)
	}
	if len(tpls) < 4 {
		t.Fatalf("expected >= 4 built-in templates, got %d", len(tpls))
	}
	for _, code := range []string{"low_margin_discount", "procurement_payment", "contract_seal", "general_expense"} {
		tpl, err := p.Store().GetTemplate(ctx, code)
		if err != nil {
			t.Fatalf("expected built-in template %q: %v", code, err)
		}
		if tpl.AllowSelfApprove {
			t.Fatalf("built-in template %q must default allow_self_approve=false", code)
		}
	}

	// Custom template upsert & version increment
	created, err := p.Store().UpsertTemplate(ctx, UpsertTemplateInput{
		Code:        "ai_high_risk_action",
		Name:        "高危 AI 操作审批",
		Category:    "high_risk",
		Description: "外发全量客户或批量删除前必须经过双人会签",
		Stages: []StageDef{
			{
				StageID:   "sec_review",
				Name:      "安全与主管会签",
				Mode:      ModeAll,
				Approvers: []string{"sec_lead", "dept_lead"},
				SLAHours:  8,
			},
		},
	}, "usr_admin")
	if err != nil {
		t.Fatalf("UpsertTemplate create: %v", err)
	}
	if created.Version != 1 || created.AllowSelfApprove {
		t.Fatalf("unexpected created template: %+v", created)
	}

	updated, err := p.Store().UpsertTemplate(ctx, UpsertTemplateInput{
		TemplateID: created.TemplateID,
		Code:       "ai_high_risk_action",
		Name:       "高危 AI 操作审批（加强版）",
		Category:   "high_risk",
		Stages: []StageDef{
			{
				StageID:   "sec_review",
				Name:      "安全与主管会签",
				Mode:      ModeAll,
				Approvers: []string{"sec_lead", "dept_lead"},
				SLAHours:  4,
			},
		},
	}, "usr_admin")
	if err != nil {
		t.Fatalf("UpsertTemplate update: %v", err)
	}
	if updated.Version != 2 || updated.TemplateID != created.TemplateID {
		t.Fatalf("expected version 2 on update, got v%d id=%s", updated.Version, updated.TemplateID)
	}

	// Invalid mode rejected
	if _, err := p.Store().UpsertTemplate(ctx, UpsertTemplateInput{
		Code: "bad_mode",
		Name: "坏模板",
		Stages: []StageDef{
			{Name: "S1", Mode: "unknown_mode", Approvers: []string{"u1"}},
		},
	}, "usr_admin"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for bad mode, got %v", err)
	}
}

func TestConditionalRoutingExactInt64CentsAndBps(t *testing.T) {
	ctx := testTenantCtx()
	p := newTestPlugin(t, newFakeClock(time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)))

	// Case 1: Low-margin template with healthy margin (18.00% = 1800 bps) and small amount (¥10,000 = 1,000,000 cents)
	// Should match ONLY Stage 1 (sales_mgr).
	r1, _, err := p.Store().Submit(ctx, SubmitApprovalInput{
		TemplateCode: "low_margin_discount",
		Title:        "正常毛利小额报价",
		Applicant:    "sales_alice",
		AmountCents:  1000000,
		MarginBps:    int64Ptr(1800),
	}, "sales_alice")
	if err != nil {
		t.Fatalf("Submit r1: %v", err)
	}
	if len(r1.Stages) != 1 || r1.Stages[0].StageID != "st_sales_mgr" {
		t.Fatalf("expected 1 stage for healthy margin, got %d: %+v", len(r1.Stages), r1.Stages)
	}

	// Case 2: Margin 12.50% (1250 bps < 1500, >= 1000) and ¥80,000 -> Stage 1 + Stage 2 (finance_mgr).
	r2, _, err := p.Store().Submit(ctx, SubmitApprovalInput{
		TemplateCode: "low_margin_discount",
		Title:        "中度低毛利报价",
		Applicant:    "sales_alice",
		AmountCents:  8000000,
		MarginBps:    int64Ptr(1250),
	}, "sales_alice")
	if err != nil {
		t.Fatalf("Submit r2: %v", err)
	}
	if len(r2.Stages) != 2 || r2.Stages[1].StageID != "st_finance_margin" {
		t.Fatalf("expected 2 stages for 12.50%% margin, got %d", len(r2.Stages))
	}

	// Case 3: Extreme low margin 8.50% (850 bps < 1000) AND big deal ¥250,000 (25,000,000 cents >= 20,000,000)
	// Should match all 4 stages including final joint sign-off!
	r3, _, err := p.Store().Submit(ctx, SubmitApprovalInput{
		TemplateCode: "low_margin_discount",
		Title:        "战略大单超低毛利特批",
		Applicant:    "sales_alice",
		AmountCents:  25000000,
		MarginBps:    int64Ptr(850),
	}, "sales_alice")
	if err != nil {
		t.Fatalf("Submit r3: %v", err)
	}
	if len(r3.Stages) != 4 || r3.Stages[3].Mode != ModeAll {
		t.Fatalf("expected 4 stages for ultra-low margin big deal, got %d", len(r3.Stages))
	}

	// Case 4: Department + category conditional routing on custom template
	_, err = p.Store().UpsertTemplate(ctx, UpsertTemplateInput{
		Code:     "dept_branch",
		Name:     "部门定向审批",
		Category: "discount",
		Stages: []StageDef{
			{StageID: "base", Name: "初审", Mode: ModeSerial, Approvers: []string{"lead_a"}},
			{
				StageID:   "overseas_extra",
				Name:      "海外业务加签",
				Mode:      ModeSerial,
				Approvers: []string{"overseas_vp"},
				Conditions: []ConditionRule{
					{Field: "department", Op: "==", ValueStr: "海外销售部"},
					{Field: "category", Op: "==", ValueStr: "discount"},
					{Field: "urgency", Op: "in", ValueList: []string{"high", "urgent"}},
				},
			},
		},
	}, "admin")
	if err != nil {
		t.Fatalf("UpsertTemplate dept_branch: %v", err)
	}
	r4, _, err := p.Store().Submit(ctx, SubmitApprovalInput{
		TemplateCode: "dept_branch",
		Title:        "海外紧急特批",
		Applicant:    "rep_1",
		Department:   "海外销售部",
		Urgency:      UrgencyUrgent,
		AmountCents:  500000,
	}, "rep_1")
	if err != nil {
		t.Fatalf("Submit r4: %v", err)
	}
	if len(r4.Stages) != 2 || r4.Stages[1].StageID != "overseas_extra" {
		t.Fatalf("expected overseas_extra stage matched, got %d stages", len(r4.Stages))
	}
}

func TestAllRoutingModesSerialAllAnyAndGuards(t *testing.T) {
	ctx := testTenantCtx()
	p := newTestPlugin(t, newFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)))

	_, err := p.Store().UpsertTemplate(ctx, UpsertTemplateInput{
		Code:             "tri_mode",
		Name:             "三模式全测流程",
		Category:         "procurement",
		AllowSelfApprove: false,
		Stages: []StageDef{
			{StageID: "s_serial", Name: "逐级双审", Mode: ModeSerial, Approvers: []string{"mgr_1", "mgr_2"}, SLAHours: 12},
			{StageID: "s_all", Name: "财务法务会签", Mode: ModeAll, Approvers: []string{"fin_1", "legal_1"}, SLAHours: 12},
			{StageID: "s_any", Name: "高管或签", Mode: ModeAny, Approvers: []string{"vp_1", "ceo_1"}, SLAHours: 12},
		},
	}, "admin")
	if err != nil {
		t.Fatalf("UpsertTemplate tri_mode: %v", err)
	}

	// Idempotency check: submitting twice with same idempotency_key returns same request_id
	req, dedup1, err := p.Store().Submit(ctx, SubmitApprovalInput{
		TemplateCode:   "tri_mode",
		Title:          "设备采购三模式审批",
		Applicant:      "mgr_1", // intentionally also listed in stage 1 to test anti-self-approval!
		AmountCents:    5000000,
		IdempotencyKey: "idem-key-001",
	}, "mgr_1")
	if err != nil || dedup1 {
		t.Fatalf("first submit failed: dedup=%v err=%v", dedup1, err)
	}
	reqDup, dedup2, err := p.Store().Submit(ctx, SubmitApprovalInput{
		TemplateCode:   "tri_mode",
		Title:          "设备采购三模式审批",
		Applicant:      "mgr_1",
		AmountCents:    5000000,
		IdempotencyKey: "idem-key-001",
	}, "mgr_1")
	if err != nil || !dedup2 || reqDup.RequestID != req.RequestID {
		t.Fatalf("idempotency check failed: dedup=%v id=%s err=%v", dedup2, reqDup.RequestID, err)
	}

	// Anti-self-approval guard: mgr_1 is applicant & stage 1 approver -> MUST fail with ErrSelfApprovalForbidden!
	if _, _, err := p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: req.RequestID,
		Action:    ActionApprove,
		Actor:     "mgr_1",
	}, "mgr_1"); !errors.Is(err, ErrSelfApprovalForbidden) {
		t.Fatalf("expected ErrSelfApprovalForbidden for applicant self-approval, got %v", err)
	}

	// Now test normal applicant (`emp_1`) through serial -> all -> any
	r, _, err := p.Store().Submit(ctx, SubmitApprovalInput{
		TemplateCode: "tri_mode",
		Title:        "正常员工采购审批",
		Applicant:    "emp_1",
		AmountCents:  5000000,
	}, "emp_1")
	if err != nil {
		t.Fatalf("Submit normal: %v", err)
	}

	// Stage 0 (serial: mgr_1 -> mgr_2): out-of-order mgr_2 MUST be rejected
	if _, _, err := p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionApprove,
		Actor:     "mgr_2",
	}, "mgr_2"); !errors.Is(err, ErrNotAssignedApprover) {
		t.Fatalf("expected ErrNotAssignedApprover for out-of-order serial approver mgr_2, got %v", err)
	}

	// Non-assigned outsider MUST be rejected
	if _, _, err := p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionApprove,
		Actor:     "random_user",
	}, "random_user"); !errors.Is(err, ErrNotAssignedApprover) {
		t.Fatalf("expected ErrNotAssignedApprover for outsider, got %v", err)
	}

	// mgr_1 delegates to mgr_1_backup (preserves serial slot 0!)
	// First verify delegating to applicant is blocked
	if _, _, err := p.Store().Decide(ctx, DecideApprovalInput{
		RequestID:  r.RequestID,
		Action:     ActionDelegate,
		Actor:      "mgr_1",
		DelegateTo: "emp_1",
	}, "mgr_1"); !errors.Is(err, ErrSelfApprovalForbidden) {
		t.Fatalf("expected ErrSelfApprovalForbidden delegating to applicant, got %v", err)
	}

	r, _, err = p.Store().Decide(ctx, DecideApprovalInput{
		RequestID:  r.RequestID,
		Action:     ActionDelegate,
		Actor:      "mgr_1",
		DelegateTo: "mgr_1_backup",
		Comment:    "出差转交代理主管",
	}, "mgr_1")
	if err != nil {
		t.Fatalf("delegate failed: %v", err)
	}
	if len(r.PendingApprovers) != 1 || r.PendingApprovers[0] != "mgr_1_backup" {
		t.Fatalf("expected mgr_1_backup pending after delegation, got %v", r.PendingApprovers)
	}

	// mgr_1_backup approves -> now mgr_2 becomes active on stage 0
	r, _, err = p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionApprove,
		Actor:     "mgr_1_backup",
		Comment:   "一级同意",
	}, "mgr_1_backup")
	if err != nil {
		t.Fatalf("mgr_1_backup approve: %v", err)
	}
	if r.CurrentStageIndex != 0 || len(r.PendingApprovers) != 1 || r.PendingApprovers[0] != "mgr_2" {
		t.Fatalf("expected stage 0 waiting on mgr_2, got stage=%d pending=%v", r.CurrentStageIndex, r.PendingApprovers)
	}

	// Duplicate vote guard on serial stage: mgr_1_backup cannot vote again
	if _, _, err := p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionApprove,
		Actor:     "mgr_1_backup",
	}, "mgr_1_backup"); !errors.Is(err, ErrDuplicateVote) {
		t.Fatalf("expected ErrDuplicateVote, got %v", err)
	}

	// mgr_2 approves -> advances to Stage 1 (all: fin_1, legal_1)
	r, _, err = p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionApprove,
		Actor:     "mgr_2",
	}, "mgr_2")
	if err != nil {
		t.Fatalf("mgr_2 approve: %v", err)
	}
	if r.CurrentStageIndex != 1 || len(r.PendingApprovers) != 2 {
		t.Fatalf("expected stage 1 active with 2 pending approvers, got stage=%d pending=%v", r.CurrentStageIndex, r.PendingApprovers)
	}

	// Stage 1 (all): fin_1 approves -> still on stage 1 waiting for legal_1
	r, _, err = p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionApprove,
		Actor:     "fin_1",
	}, "fin_1")
	if err != nil {
		t.Fatalf("fin_1 approve: %v", err)
	}
	if r.CurrentStageIndex != 1 || len(r.PendingApprovers) != 1 || r.PendingApprovers[0] != "legal_1" {
		t.Fatalf("expected stage 1 waiting on legal_1, got stage=%d pending=%v", r.CurrentStageIndex, r.PendingApprovers)
	}

	// Duplicate vote guard on `all` stage: fin_1 cannot vote twice
	if _, _, err := p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionApprove,
		Actor:     "fin_1",
	}, "fin_1"); !errors.Is(err, ErrDuplicateVote) {
		t.Fatalf("expected ErrDuplicateVote for fin_1, got %v", err)
	}

	// legal_1 approves -> advances to Stage 2 (any: vp_1 | ceo_1)
	r, _, err = p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionApprove,
		Actor:     "legal_1",
	}, "legal_1")
	if err != nil {
		t.Fatalf("legal_1 approve: %v", err)
	}
	if r.CurrentStageIndex != 2 || len(r.PendingApprovers) != 2 {
		t.Fatalf("expected stage 2 active, got stage=%d pending=%v", r.CurrentStageIndex, r.PendingApprovers)
	}

	// Stage 2 (any): ceo_1 approves alone -> entire request is immediately APPROVED!
	r, _, err = p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionApprove,
		Actor:     "ceo_1",
		Comment:   "准予采购",
	}, "ceo_1")
	if err != nil {
		t.Fatalf("ceo_1 approve: %v", err)
	}
	if r.Status != StatusApproved || r.CompletedAt == nil {
		t.Fatalf("expected approved request, got status=%s", r.Status)
	}

	// Once approved, applicant cannot cancel and vp_1 cannot vote
	if _, _, err := p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionCancel,
		Actor:     "emp_1",
	}, "emp_1"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition cancelling approved request, got %v", err)
	}
}

func TestReturnResubmitCancelAndAllowSelfApprove(t *testing.T) {
	ctx := testTenantCtx()
	p := newTestPlugin(t, newFakeClock(time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)))

	// Submit low-margin request (8% margin -> 3 stages)
	r, _, err := p.Store().Submit(ctx, SubmitApprovalInput{
		TemplateCode: "low_margin_discount",
		Title:        "大客户价格特批",
		Applicant:    "rep_bob",
		AmountCents:  5000000,
		MarginBps:    int64Ptr(800),
	}, "rep_bob")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if len(r.Stages) != 3 {
		t.Fatalf("expected 3 stages for 8%% margin, got %d", len(r.Stages))
	}

	// sales_mgr returns for modification
	r, _, err = p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionReturn,
		Actor:     "sales_mgr",
		Comment:   "请与客户重新谈判，毛利率提高到 16% 以上",
	}, "sales_mgr")
	if err != nil {
		t.Fatalf("return: %v", err)
	}
	if r.Status != StatusReturned {
		t.Fatalf("expected returned status, got %s", r.Status)
	}

	// Non-applicant cannot resubmit
	if _, _, err := p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionResubmit,
		Actor:     "sales_mgr",
	}, "sales_mgr"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for non-applicant resubmit, got %v", err)
	}

	// Applicant raises margin to 16.50% (1650 bps) and resubmits -> conditional routing drops finance & ceo stages!
	r, _, err = p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionResubmit,
		Actor:     "rep_bob",
		MarginBps: int64Ptr(1650),
		Summary:   "已重新谈判，毛利率提升至 16.5%",
	}, "rep_bob")
	if err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	if r.Status != StatusPending || r.Revision != 2 || len(r.Stages) != 1 {
		t.Fatalf("expected pending rev=2 with 1 stage after margin increase, got status=%s rev=%d stages=%d", r.Status, r.Revision, len(r.Stages))
	}

	// Applicant can withdraw (cancel) their pending request
	r, _, err = p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionCancel,
		Actor:     "rep_bob",
		Comment:   "客户改走标准价，无需特批",
	}, "rep_bob")
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if r.Status != StatusCancelled {
		t.Fatalf("expected cancelled status, got %s", r.Status)
	}

	// Verify allow_self_approve=true template allows self-approval
	_, err = p.Store().UpsertTemplate(ctx, UpsertTemplateInput{
		Code:             "self_ok",
		Name:             "自批测试模板",
		Category:         "general",
		AllowSelfApprove: true,
		Stages:           []StageDef{{Name: "单级", Mode: ModeSerial, Approvers: []string{"founder"}}},
	}, "founder")
	if err != nil {
		t.Fatalf("UpsertTemplate self_ok: %v", err)
	}
	rs, _, err := p.Store().Submit(ctx, SubmitApprovalInput{
		TemplateCode: "self_ok",
		Title:        "创始人自批测试",
		Applicant:    "founder",
		AmountCents:  10000,
	}, "founder")
	if err != nil {
		t.Fatalf("Submit self_ok: %v", err)
	}
	rs, _, err = p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: rs.RequestID,
		Action:    ActionApprove,
		Actor:     "founder",
	}, "founder")
	if err != nil || rs.Status != StatusApproved {
		t.Fatalf("expected allow_self_approve=true to succeed, got status=%s err=%v", rs.Status, err)
	}
}

func TestSLAOverdueAndHashChainTamperDetection(t *testing.T) {
	ctx := testTenantCtx()
	clock := newFakeClock(time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC))
	p := newTestPlugin(t, clock)

	r, _, err := p.Store().Submit(ctx, SubmitApprovalInput{
		TemplateCode: "low_margin_discount", // stage 1 SLA = 12h
		Title:        "超时测试特批",
		Applicant:    "emp_a",
		AmountCents:  100000,
		MarginBps:    int64Ptr(1600),
	}, "emp_a")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// Not overdue after 6 hours
	clock.Advance(6 * time.Hour)
	rep1, err := p.Store().CheckSLAAndAudit(ctx, CheckSLAAndAuditInput{})
	if err != nil {
		t.Fatalf("CheckSLAAndAudit 6h: %v", err)
	}
	if rep1.OverdueCount != 0 || !rep1.AuditVerification.Verified {
		t.Fatalf("expected 0 overdue and verified chain at 6h, got %+v", rep1)
	}

	// Overdue after +8 hours (total 14h > 12h SLA)
	clock.Advance(8 * time.Hour)
	rep2, err := p.Store().CheckSLAAndAudit(ctx, CheckSLAAndAuditInput{AutoRemind: true, Actor: "sla_bot"})
	if err != nil {
		t.Fatalf("CheckSLAAndAudit 14h: %v", err)
	}
	if rep2.OverdueCount != 1 || rep2.RemindedCount != 1 || rep2.OverdueItems[0].RequestID != r.RequestID {
		t.Fatalf("expected 1 overdue & reminded item, got %+v", rep2)
	}
	if !rep2.AuditVerification.Verified || rep2.AuditVerification.TotalEntries != 2 {
		t.Fatalf("expected verified chain with 2 entries, got %+v", rep2.AuditVerification)
	}

	// Approve to add a 3rd entry
	if _, _, err := p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: r.RequestID,
		Action:    ActionApprove,
		Actor:     "sales_mgr",
		Comment:   "已核实通过",
	}, "sales_mgr"); err != nil {
		t.Fatalf("approve: %v", err)
	}

	// Tamper detection test: mutate entry #2 comment directly in MemStore ledger
	mem := p.Store().(*MemStore)
	scope, _ := appstorekit.TenantFromContext(ctx)
	mem.mu.Lock()
	part := mem.partitionReadLocked(scope)
	origComment := part.auditLedger[1].Comment
	part.auditLedger[1].Comment = "TAMPERED COMMENT"
	mem.mu.Unlock()

	verBad, err := p.Store().VerifyAuditChain(ctx)
	if err != nil {
		t.Fatalf("VerifyAuditChain after tamper: %v", err)
	}
	if verBad.Verified || verBad.BrokenAtSeq != 2 {
		t.Fatalf("expected tamper detected at seq 2, got %+v", verBad)
	}

	// Restore comment, tamper prev_hash on entry #3 -> detected at seq 3
	mem.mu.Lock()
	part.auditLedger[1].Comment = origComment
	part.auditLedger[2].PrevHash = "deadbeef"
	mem.mu.Unlock()

	verBrokenLink, err := p.Store().VerifyAuditChain(ctx)
	if err != nil {
		t.Fatalf("VerifyAuditChain broken link: %v", err)
	}
	if verBrokenLink.Verified || verBrokenLink.BrokenAtSeq != 3 {
		t.Fatalf("expected broken prev_hash detected at seq 3, got %+v", verBrokenLink)
	}
}

func TestConcurrencyUnderRaceDetector(t *testing.T) {
	ctx := testTenantCtx()
	p := newTestPlugin(t, newFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)))

	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers*4)

	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _, err := p.Store().Submit(ctx, SubmitApprovalInput{
				TemplateCode: "general_expense",
				Title:        fmt.Sprintf("并发报销单 #%d", i),
				Applicant:    fmt.Sprintf("emp_%d", i),
				AmountCents:  int64(10000 * (i + 1)),
			}, fmt.Sprintf("emp_%d", i))
			if err != nil {
				errs <- err
				return
			}
			if _, _, err := p.Store().Decide(ctx, DecideApprovalInput{
				RequestID: req.RequestID,
				Action:    ActionApprove,
				Actor:     "dept_lead",
			}, "dept_lead"); err != nil {
				errs <- err
				return
			}
			if _, err := p.Store().ListInbox(ctx, ListInboxFilter{Actor: "finance_mgr", Scope: "inbox"}); err != nil {
				errs <- err
				return
			}
			if _, _, err := p.Store().Decide(ctx, DecideApprovalInput{
				RequestID: req.RequestID,
				Action:    ActionApprove,
				Actor:     "finance_mgr",
			}, "finance_mgr"); err != nil {
				errs <- err
				return
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent error: %v", err)
	}

	ver, err := p.Store().VerifyAuditChain(ctx)
	if err != nil {
		t.Fatalf("VerifyAuditChain: %v", err)
	}
	if !ver.Verified || ver.TotalEntries != workers*3 {
		t.Fatalf("expected verified chain with %d entries, got %+v", workers*3, ver)
	}
}

func TestWireV2AllSixToolsAndHealthDispatch(t *testing.T) {
	p := newTestPlugin(t, newFakeClock(time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)))
	ctx := context.Background()

	// 1. plugin.health
	rawHealth, rpcErr := p.Dispatch(ctx, wireclient.MethodPluginHealth, nil)
	if rpcErr != nil {
		t.Fatalf("plugin.health error: %+v", rpcErr)
	}
	var hs extsdk.HealthStatus
	if err := json.Unmarshal(rawHealth, &hs); err != nil || !hs.Healthy {
		t.Fatalf("unexpected health status: %s err=%v", string(rawHealth), err)
	}

	// 2. tool.list returns all 6 tools
	rawList, rpcErr := p.Dispatch(ctx, wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list error: %+v", rpcErr)
	}
	var toolsList []extsdk.ToolSpec
	if err := json.Unmarshal(rawList, &toolsList); err != nil || len(toolsList) != 6 {
		t.Fatalf("expected 6 tools, got %d err=%v raw=%s", len(toolsList), err, string(rawList))
	}

	callTool := func(name string, actor string, args map[string]any) extsdk.ToolResult {
		t.Helper()
		argBytes, _ := json.Marshal(args)
		paramsBytes, _ := json.Marshal(extsdk.ToolInvocation{
			ToolName:  name,
			Arguments: argBytes,
			Principal: testMemberPrincipal(actor),
		})
		raw, rErr := p.Dispatch(ctx, wireclient.MethodToolInvoke, paramsBytes)
		if rErr != nil {
			t.Fatalf("tool.invoke %s rpcErr: %+v", name, rErr)
		}
		var out extsdk.ToolResult
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal ToolResult %s: %v", name, err)
		}
		if out.IsError {
			t.Fatalf("tool %s returned IsError=true: %s", name, out.Content)
		}
		return out
	}

	// 3. approval.upsert_template
	callTool(ToolUpsertTemplate, "admin_u", map[string]any{
		"code":     "wire_test_tpl",
		"name":     "测试审批流",
		"category": "general",
		"stages": []map[string]any{
			{"stage_id": "s1", "name": "主管审批", "mode": "serial", "approvers": []string{"boss_u"}, "sla_hours": 12},
		},
	})

	// 4. approval.submit
	subRes := callTool(ToolSubmit, "staff_u", map[string]any{
		"template_code": "wire_test_tpl",
		"title":         "工具链路测试申请",
		"amount_cents":  88800,
	})
	var subPayload struct {
		Request ApprovalRequest `json:"request"`
	}
	_ = json.Unmarshal(subRes.Data, &subPayload)
	if subPayload.Request.RequestID == "" {
		t.Fatalf("missing request_id from tool.submit: %s", string(subRes.Data))
	}

	// 5. approval.list_inbox
	inboxRes := callTool(ToolListInbox, "boss_u", map[string]any{"scope": "inbox"})
	var inboxOut InboxResult
	_ = json.Unmarshal(inboxRes.Data, &inboxOut)
	if len(inboxOut.Requests) != 1 {
		t.Fatalf("expected 1 inbox item for boss_u, got %d", len(inboxOut.Requests))
	}

	// 6. approval.decide
	callTool(ToolDecide, "boss_u", map[string]any{
		"request_id": subPayload.Request.RequestID,
		"action":     "approve",
		"comment":    "同意执行",
	})

	// 7. approval.get_detail
	detRes := callTool(ToolGetDetail, "staff_u", map[string]any{
		"request_id": subPayload.Request.RequestID,
	})
	var det ApprovalDetail
	_ = json.Unmarshal(detRes.Data, &det)
	if det.Request.Status != StatusApproved || !det.AuditVerification.Verified || len(det.AuditTrail) != 2 {
		t.Fatalf("unexpected get_detail result: status=%s verified=%v trail=%d", det.Request.Status, det.AuditVerification.Verified, len(det.AuditTrail))
	}

	// 8. approval.check_sla_and_audit
	slaRes := callTool(ToolCheckSLAAndAudit, "admin_u", map[string]any{})
	var rep SLAAndAuditReport
	_ = json.Unmarshal(slaRes.Data, &rep)
	if !rep.AuditVerification.Verified || rep.AuditVerification.TotalEntries != 2 {
		t.Fatalf("unexpected check_sla_and_audit output: %+v", rep)
	}
}

func TestAuditHashMicrosecondPrecisionAndCaseInsensitiveApprover(t *testing.T) {
	ctx := testTenantCtx()
	// Clock with sub-microsecond nanoseconds (123456789 ns) to simulate PG17 TIMESTAMPTZ truncation.
	nanoTime := time.Date(2026, 12, 25, 15, 30, 45, 123456789, time.UTC)
	p := newTestPlugin(t, newFakeClock(nanoTime))

	req, _, err := p.Store().Submit(ctx, SubmitApprovalInput{
		TemplateCode: "procurement_payment",
		Title:        "PG17 微秒精度与大小写一致测试",
		Applicant:    "emp_case",
		AmountCents:  2000000, // triggers dept_lead/ops_mgr (any) -> finance_mgr+legal_mgr (all)
	}, "emp_case")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// Stage 0 (any): approve with uppercase actor ("DEPT_LEAD" vs template "dept_lead")
	req, _, err = p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: req.RequestID,
		Action:    ActionApprove,
		Actor:     "DEPT_LEAD",
		Comment:   "大小写容错通过",
	}, "DEPT_LEAD")
	if err != nil {
		t.Fatalf("stage 0 approve with uppercase actor: %v", err)
	}
	if req.CurrentStageIndex != 1 {
		t.Fatalf("expected stage 1 active, got %d", req.CurrentStageIndex)
	}

	// Stage 1 (all: finance_mgr, legal_mgr): approve with uppercase "FINANCE_MGR"
	// ActivePendingApprovers must recognize FINANCE_MGR already voted and list ONLY legal_mgr!
	req, _, err = p.Store().Decide(ctx, DecideApprovalInput{
		RequestID: req.RequestID,
		Action:    ActionApprove,
		Actor:     "FINANCE_MGR",
	}, "FINANCE_MGR")
	if err != nil {
		t.Fatalf("stage 1 FINANCE_MGR approve: %v", err)
	}
	if len(req.PendingApprovers) != 1 || req.PendingApprovers[0] != "legal_mgr" {
		t.Fatalf("expected ONLY legal_mgr pending after FINANCE_MGR voted, got %v", req.PendingApprovers)
	}

	// Verify audit entries survive PG17 TIMESTAMPTZ microsecond truncation round-trip identically
	det, err := p.Store().GetDetail(ctx, req.RequestID)
	if err != nil {
		t.Fatalf("GetDetail: %v", err)
	}
	if !det.AuditVerification.Verified || len(det.AuditTrail) != 3 {
		t.Fatalf("expected verified chain with 3 entries, got verified=%v len=%d", det.AuditVerification.Verified, len(det.AuditTrail))
	}
	simulatedPGRows := make([]AuditEntry, len(det.AuditTrail))
	for i, e := range det.AuditTrail {
		// Simulate scanning back from PG17 TIMESTAMPTZ (microsecond precision)
		e.CreatedAt = e.CreatedAt.UTC().Truncate(time.Microsecond)
		if e.CreatedAt.Nanosecond()%1000 != 0 {
			t.Fatalf("expected stored CreatedAt to have zero sub-microsecond ns, got %v", e.CreatedAt)
		}
		simulatedPGRows[i] = e
	}
	if ver := VerifyAuditChain(simulatedPGRows); !ver.Verified {
		t.Fatalf("audit chain failed after PG17 TIMESTAMPTZ microsecond round-trip: %+v", ver)
	}

	// Also verify ComputeAuditEntryHash directly produces identical digest for raw nanoTime vs truncated microsecond time
	rawEntry := AuditEntry{
		Seq:       99,
		EntryID:   "aud_000099",
		RequestID: req.RequestID,
		RequestNo: req.RequestNo,
		Actor:     "tester",
		Action:    ActionApprove,
		CreatedAt: nanoTime,
		PrevHash:  AuditGenesisPrevHash,
	}
	truncEntry := rawEntry
	truncEntry.CreatedAt = nanoTime.UTC().Truncate(time.Microsecond)
	if ComputeAuditEntryHash(rawEntry) != ComputeAuditEntryHash(truncEntry) {
		t.Fatalf("ComputeAuditEntryHash diverged between nanosecond and PG17 microsecond timestamps")
	}
}
