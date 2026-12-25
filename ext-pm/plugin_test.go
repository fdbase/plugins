package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

// --- Test Doubles for Outbound Wire Callbacks ---

type spyHostBridge struct {
	mu        sync.Mutex
	events    []extsdk.EventPublishRequest
	approvals []extsdk.ApprovalCreateRequest
}

func (s *spyHostBridge) PublishEvent(_ context.Context, req extsdk.EventPublishRequest) (*extsdk.EventPublishResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, req)
	return &extsdk.EventPublishResponse{Accepted: true, EventID: req.ID}, nil
}

func (s *spyHostBridge) CreateApproval(_ context.Context, req extsdk.ApprovalCreateRequest) (*extsdk.ApprovalCreateResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.approvals = append(s.approvals, req)
	return &extsdk.ApprovalCreateResponse{
		ApprovalID: "appr_host_" + newID("x"),
		Status:     "pending",
	}, nil
}

func (s *spyHostBridge) hasEvent(eventType string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.events {
		if e.Type == eventType {
			return true
		}
	}
	return false
}

func newTestPlugin(t *testing.T) (*Plugin, *spyHostBridge) {
	t.Helper()
	spy := &spyHostBridge{}
	p, err := NewPlugin(PluginConfig{
		Store:     NewMemStore(),
		Events:    spy,
		Approvals: spy,
	})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}
	p.service.nowFn = func() time.Time {
		return time.Date(2026, 5, 10, 9, 0, 0, 0, time.UTC)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p, spy
}

func adminPrincipal() extsdk.Principal {
	return extsdk.Principal{
		UserID:     "usr_admin",
		OrgID:      "org_alpha",
		Role:       extsdk.RoleAdmin,
		SpaceSlug:  "eng",
		SpaceRoles: map[string]string{"eng": "admin"},
		Attrs:      map[string]any{"department": "pmo", "clearance": "pmo"},
	}
}

func memberPrincipal(userID string) extsdk.Principal {
	return extsdk.Principal{
		UserID:     userID,
		OrgID:      "org_alpha",
		Role:       extsdk.RoleMember,
		SpaceSlug:  "eng",
		SpaceRoles: map[string]string{"eng": "write"},
		Attrs:      map[string]any{"department": "engineering"},
	}
}

func invokeHTTP(t *testing.T, p *Plugin, principal extsdk.Principal, method, path, query string, body any) wireclient.HTTPInvokeResult {
	t.Helper()
	var rawBody json.RawMessage
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rawBody = b
	}
	params, err := json.Marshal(wireclient.HTTPInvokeParams{
		Principal: principal,
		Method:    method,
		Path:      path,
		Query:     query,
		Body:      rawBody,
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	resRaw, rpcErr := p.Client().Dispatch(context.Background(), wireclient.MethodHTTPInvoke, params)
	if rpcErr != nil {
		t.Fatalf("http.invoke %s %s failed: %v", method, path, rpcErr)
	}
	var out wireclient.HTTPInvokeResult
	if err := json.Unmarshal(resRaw, &out); err != nil {
		t.Fatalf("unmarshal HTTPInvokeResult: %v", err)
	}
	return out
}

func TestMigrationsAndOntologyContracts(t *testing.T) {
	migs, err := LoadMigrations()
	if err != nil || len(migs) == 0 {
		t.Fatalf("LoadMigrations failed: err=%v count=%d", err, len(migs))
	}
	sqlText := migs[0].SQL
	for _, tbl := range AppPMTableNames {
		if !strings.Contains(sqlText, "CREATE TABLE IF NOT EXISTS "+tbl) {
			t.Fatalf("migration missing required table %s", tbl)
		}
	}
	if strings.Contains(strings.ToLower(sqlText), "public.") {
		t.Fatalf("migration must never reference public schema")
	}

	rawOnt, err := os.ReadFile("ontology.yaml")
	if err != nil {
		t.Fatalf("read ontology.yaml: %v", err)
	}
	ont, err := extsdk.ParseOntologyYAML(rawOnt)
	if err != nil {
		t.Fatalf("ontology.yaml validation failed: %v", err)
	}
	if ont.Namespace != "pm" || len(ont.Interfaces) != 4 || len(ont.ObjectTypes) != 6 {
		t.Fatalf("unexpected ontology counts: ns=%s ifaces=%d objs=%d", ont.Namespace, len(ont.Interfaces), len(ont.ObjectTypes))
	}
}

func TestBoardCycleMilestoneWorkItemCRUD_StateMachine_OptimisticLock(t *testing.T) {
	p, spy := newTestPlugin(t)
	ctx := context.Background()
	admin := adminPrincipal()
	budget := int64(5000000)

	// 1. Create board
	board, err := p.service.CreateBoard(ctx, admin, CreateBoardInput{
		SpaceID:           "eng",
		KeyPrefix:         "FDB",
		Name:              "FDBase Core Delivery",
		Visibility:        "space",
		ContextProjectURI: "fdb://eng/ext:projects/project/proj_1",
		BudgetCents:       &budget,
	})
	if err != nil {
		t.Fatalf("CreateBoard: %v", err)
	}
	if !spy.hasEvent("ext.pm.board.created") {
		t.Fatalf("expected ext.pm.board.created event")
	}

	// Duplicate key prefix rejected
	if _, err := p.service.CreateBoard(ctx, admin, CreateBoardInput{SpaceID: "eng", KeyPrefix: "FDB", Name: "Dup"}); err != ErrDuplicateKey {
		t.Fatalf("expected ErrDuplicateKey, got %v", err)
	}

	// 2. Create Cycle + Milestone
	cyc1, err := p.service.CreateCycle(ctx, admin, board.ID, CreateCycleInput{
		Name: "Sprint 1", StartDate: "2026-05-01", EndDate: "2026-05-14", CapacityPoints: 30,
	})
	if err != nil {
		t.Fatalf("CreateCycle: %v", err)
	}
	cyc2, err := p.service.CreateCycle(ctx, admin, board.ID, CreateCycleInput{
		Name: "Sprint 2", StartDate: "2026-05-15", EndDate: "2026-05-28",
	})
	if err != nil {
		t.Fatalf("CreateCycle 2: %v", err)
	}
	if _, err := p.service.StartCycle(ctx, admin, cyc1.ID); err != nil {
		t.Fatalf("StartCycle: %v", err)
	}

	ms, err := p.service.CreateMilestone(ctx, admin, board.ID, CreateMilestoneInput{
		Title: "GA Launch", TargetDate: "2026-05-12", LinkedURIs: []string{"fdb://eng/vfs/file/spec.md"},
	})
	if err != nil {
		t.Fatalf("CreateMilestone: %v", err)
	}

	// 3. Create Parent Epic + 2 Subtasks (verify WBS rollup & idempotency)
	parent, err := p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{
		BoardID:        board.ID,
		CycleID:        cyc1.ID,
		MilestoneID:    ms.ID,
		Kind:           KindEpic,
		Title:          "Release Platform",
		Priority:       PriorityP1,
		AssigneeID:     "usr_alice",
		StartDate:      "2026-05-01",
		DueDate:        "2026-05-08",
		IdempotencyKey: "idem-epic-1",
		LinkedURIs:     []string{"fdb://eng/meetings/meeting/m1#t=12000"},
	})
	if err != nil {
		t.Fatalf("CreateWorkItem parent: %v", err)
	}
	if parent.ItemKey != "FDB-1" {
		t.Fatalf("expected FDB-1, got %s", parent.ItemKey)
	}
	// Idempotent replay returns same item
	parentReplay, err := p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{
		BoardID: board.ID, Title: "Release Platform", IdempotencyKey: "idem-epic-1",
	})
	if err != nil || parentReplay.ID != parent.ID {
		t.Fatalf("idempotency failed: got %+v err=%v", parentReplay, err)
	}

	sub1, err := p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{
		BoardID: board.ID, ParentID: parent.ID, CycleID: cyc1.ID, MilestoneID: ms.ID,
		Title: "Build API", StatusCategory: StatusDone, DueDate: "2026-05-05",
	})
	if err != nil {
		t.Fatalf("CreateWorkItem sub1: %v", err)
	}
	sub2, err := p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{
		BoardID: board.ID, ParentID: parent.ID, CycleID: cyc1.ID, MilestoneID: ms.ID,
		Title: "Write Docs", StatusCategory: StatusTodo, DueDate: "2026-05-11",
	})
	if err != nil {
		t.Fatalf("CreateWorkItem sub2: %v", err)
	}
	_ = sub1

	// Verify WBS parent progress rollup = 1/2 (50%)
	gotParent, err := p.service.GetWorkItem(ctx, admin, parent.ID)
	if err != nil {
		t.Fatalf("GetWorkItem: %v", err)
	}
	if gotParent.SubtaskTotal != 2 || gotParent.SubtaskDone != 1 || gotParent.ProgressPct != 50 {
		t.Fatalf("expected WBS 1/2 (50%%), got %d/%d (%.1f%%)", gotParent.SubtaskDone, gotParent.SubtaskTotal, gotParent.ProgressPct)
	}

	// 4. State machine guard: backlog -> in_review is forbidden (400 PM_INVALID_TRANSITION)
	backItem, _ := p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{
		BoardID: board.ID, Title: "Backlog Item", StatusCategory: StatusBacklog,
	})
	resBadTrans := invokeHTTP(t, p, admin, http.MethodPost, "/items/"+backItem.ID+"/transition", "", map[string]any{
		"status_category":  StatusInReview,
		"expected_version": backItem.Version,
	})
	if resBadTrans.StatusCode != http.StatusBadRequest || !strings.Contains(string(resBadTrans.Body), "PM_INVALID_TRANSITION") {
		t.Fatalf("expected 400 PM_INVALID_TRANSITION, got %d %s", resBadTrans.StatusCode, string(resBadTrans.Body))
	}

	// 5. Optimistic lock 409 PM_CONFLICT_VERSION
	resConflict := invokeHTTP(t, p, admin, http.MethodPatch, "/items/"+sub2.ID, "", map[string]any{
		"title":            "Stale Update",
		"expected_version": 999,
	})
	if resConflict.StatusCode != http.StatusConflict || !strings.Contains(string(resConflict.Body), "PM_CONFLICT_VERSION") {
		t.Fatalf("expected 409 PM_CONFLICT_VERSION, got %d %s", resConflict.StatusCode, string(resConflict.Body))
	}

	// 6. Comment CRUD & Cycle complete with rollover
	cmt, err := p.service.CreateComment(ctx, admin, sub2.ID, "Ready for review")
	if err != nil || cmt.BodyMD != "Ready for review" {
		t.Fatalf("CreateComment failed: %v", err)
	}
	completedCyc, rolled, err := p.service.CompleteCycle(ctx, admin, cyc1.ID, cyc2.ID)
	if err != nil || completedCyc.Status != "completed" || rolled < 1 {
		t.Fatalf("CompleteCycle failed: status=%v rolled=%d err=%v", completedCyc, rolled, err)
	}
	rolledItem, _ := p.service.GetWorkItem(ctx, admin, sub2.ID)
	if rolledItem.CycleID != cyc2.ID {
		t.Fatalf("expected sub2 rolled over to %s, got %s", cyc2.ID, rolledItem.CycleID)
	}
}

func TestDAGCycleDetection_CriticalPath_RiskScan(t *testing.T) {
	p, spy := newTestPlugin(t)
	ctx := context.Background()
	admin := adminPrincipal()

	b, _ := p.service.CreateBoard(ctx, admin, CreateBoardInput{SpaceID: "eng", KeyPrefix: "DAG", Name: "DAG Board"})
	ms, _ := p.service.CreateMilestone(ctx, admin, b.ID, CreateMilestoneInput{Title: "M1", TargetDate: "2026-05-11"})
	a, _ := p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{BoardID: b.ID, MilestoneID: ms.ID, Title: "Task A", StartDate: "2026-05-01", DueDate: "2026-05-04"})
	x, _ := p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{BoardID: b.ID, MilestoneID: ms.ID, Title: "Task B", StartDate: "2026-05-05", DueDate: "2026-05-08"})
	c, _ := p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{BoardID: b.ID, MilestoneID: ms.ID, Title: "Task C", StartDate: "2026-05-09", DueDate: "2026-05-12"})

	// Self-loop must return 422 DEPENDENCY_CYCLE_DETECTED
	resSelf := invokeHTTP(t, p, admin, http.MethodPost, "/items/"+a.ID+"/dependencies", "", map[string]any{
		"from_item_id": a.ID, "to_item_id": a.ID, "relation": RelationBlocks,
	})
	if resSelf.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(resSelf.Body), "DEPENDENCY_CYCLE_DETECTED") {
		t.Fatalf("expected 422 DEPENDENCY_CYCLE_DETECTED on self-loop, got %d %s", resSelf.StatusCode, string(resSelf.Body))
	}

	// Valid chain A -> B -> C
	if _, err := p.service.CreateDependency(ctx, admin, CreateDependencyInput{FromItemID: a.ID, ToItemID: x.ID, Relation: RelationBlocks}); err != nil {
		t.Fatalf("A->B failed: %v", err)
	}
	if _, err := p.service.CreateDependency(ctx, admin, CreateDependencyInput{FromItemID: x.ID, ToItemID: c.ID, Relation: RelationBlocks}); err != nil {
		t.Fatalf("B->C failed: %v", err)
	}

	// Transitive cycle C -> A MUST return 422 DEPENDENCY_CYCLE_DETECTED
	resCycle := invokeHTTP(t, p, admin, http.MethodPost, "/items/"+c.ID+"/dependencies", "", map[string]any{
		"from_item_id": c.ID, "to_item_id": a.ID, "relation": RelationBlocks,
	})
	if resCycle.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(resCycle.Body), "DEPENDENCY_CYCLE_DETECTED") {
		t.Fatalf("expected 422 DEPENDENCY_CYCLE_DETECTED on transitive cycle, got %d %s", resCycle.StatusCode, string(resCycle.Body))
	}

	// Risk scan computes critical path [A, B, C], overdue items, at-risk milestone, and reschedule proposals
	snap, err := p.service.ScanBoardRisks(ctx, admin, b.ID, 3)
	if err != nil {
		t.Fatalf("ScanBoardRisks: %v", err)
	}
	if len(snap.CriticalPathIDs) != 3 || snap.CriticalPathIDs[0] != a.ID || snap.CriticalPathIDs[2] != c.ID {
		t.Fatalf("expected critical path [A B C], got %v", snap.CriticalPathIDs)
	}
	if len(snap.OverdueItems) < 2 || len(snap.AtRiskMilestones) != 1 || len(snap.ProposedReschedules) == 0 {
		t.Fatalf("unexpected risk scan output: %+v", snap)
	}
	if !spy.hasEvent("ext.pm.milestone.at_risk") {
		t.Fatalf("expected ext.pm.milestone.at_risk event")
	}
}

func TestIntakeTriage_MeetingEvent_Similarity_AcceptAndMerge(t *testing.T) {
	p, spy := newTestPlugin(t)
	ctx := context.Background()
	admin := adminPrincipal()

	b, _ := p.service.CreateBoard(ctx, admin, CreateBoardInput{SpaceID: "eng", KeyPrefix: "MTG", Name: "Meeting Sync Board"})
	existing, _ := p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{
		BoardID: b.ID, Title: "完成支付网关接口联调测试",
	})

	// Deliver ext.meetings.enhanced CloudEvent via wireclient Dispatch
	evtData, _ := json.Marshal(map[string]any{
		"board_id":    b.ID,
		"space_id":    "eng",
		"meeting_uri": "fdb://eng/meetings/meeting/mtg_99#t=42000",
		"action_items": []map[string]any{
			{"title": "完成支付网关接口联调", "priority": "P1", "assignee_id": "usr_bob"},
			{"title": "整理客户验收报告", "priority": "P2", "due_date": "2026-05-18"},
		},
	})
	edParams, _ := json.Marshal(wireclient.EventDeliverParams{
		Event: &extsdk.DomainEvent{
			ID: "evt_m1", Type: "ext.meetings.enhanced", SpaceID: "eng", Data: evtData,
		},
	})
	if _, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodEventDeliver, edParams); rpcErr != nil {
		t.Fatalf("event.deliver failed: %v", rpcErr)
	}

	intakes, err := p.service.ListIntakeItems(ctx, admin, b.ID, "pending")
	if err != nil || len(intakes) != 2 {
		t.Fatalf("expected 2 pending intake items, got %d err=%v", len(intakes), err)
	}
	if !spy.hasEvent("ext.pm.intake.created") {
		t.Fatalf("expected ext.pm.intake.created event")
	}

	var similarIntake, freshIntake IntakeItem
	for _, in := range intakes {
		if strings.Contains(in.ProposedTitle, "支付网关") {
			similarIntake = in
		} else {
			freshIntake = in
		}
	}
	if len(similarIntake.DuplicateCandidates) == 0 || similarIntake.DuplicateCandidates[0].ItemID != existing.ID {
		t.Fatalf("expected duplicate candidate %s for similar intake, got %+v", existing.ID, similarIntake.DuplicateCandidates)
	}

	// Merge similar intake into existing task
	merged, mergedIntake, err := p.service.MergeIntakeItem(ctx, admin, similarIntake.ID, existing.ID)
	if err != nil || mergedIntake.Status != "merged" || len(merged.LinkedURIs) == 0 {
		t.Fatalf("MergeIntakeItem failed: item=%+v intake=%+v err=%v", merged, mergedIntake, err)
	}

	// Accept fresh intake into formal work item
	promoted, acceptedIntake, err := p.service.AcceptIntakeItem(ctx, admin, freshIntake.ID, CreateWorkItemInput{})
	if err != nil || acceptedIntake.Status != "accepted" || promoted.ItemKey != "MTG-2" {
		t.Fatalf("AcceptIntakeItem failed: item=%+v intake=%+v err=%v", promoted, acceptedIntake, err)
	}
}

func TestHITLRescheduleProposalAndApprovalDecidedCallback(t *testing.T) {
	p, spy := newTestPlugin(t)
	ctx := context.Background()
	admin := adminPrincipal()

	b, _ := p.service.CreateBoard(ctx, admin, CreateBoardInput{SpaceID: "eng", KeyPrefix: "HIT", Name: "HITL Board"})
	item, _ := p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{
		BoardID: b.ID, Title: "Core API Freeze", Priority: PriorityP0, DueDate: "2026-05-08",
	})

	// Propose reschedule -> calls host approval.create
	prop, err := p.service.ProposeReschedule(ctx, admin, ProposeRescheduleInput{
		TargetType: "work_item",
		TargetID:   item.ID,
		NewDueDate: "2026-05-15",
		Reason:     "Upstream dependency shifted",
	})
	if err != nil || prop.ApprovalID == "" {
		t.Fatalf("ProposeReschedule failed: %+v err=%v", prop, err)
	}
	if len(spy.approvals) != 1 || spy.approvals[0].Kind != ApprovalKindWorkItemReschedule {
		t.Fatalf("expected 1 approval.create call, got %+v", spy.approvals)
	}
	if !spy.hasEvent("ext.pm.reschedule.proposed") {
		t.Fatalf("expected ext.pm.reschedule.proposed event")
	}

	// MyWork reflects pending approval before decision
	mw, _ := p.service.GetMyWork(ctx, admin)
	if len(mw.PendingApprovals) != 1 {
		t.Fatalf("expected 1 pending approval in MyWork, got %d", len(mw.PendingApprovals))
	}

	// Host pushes approval.decided (approved) via wireclient Dispatch
	decParams, _ := json.Marshal(wireclient.ApprovalDecidedParams{
		Notification: extsdk.ApprovalDecidedNotification{
			ApprovalID: prop.ApprovalID,
			Kind:       ApprovalKindWorkItemReschedule,
			Status:     "approved",
			DecidedBy:  "usr_pmo_lead",
			DecidedAt:  time.Now().UTC(),
		},
	})
	if _, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodApprovalDecided, decParams); rpcErr != nil {
		t.Fatalf("approval.decided failed: %v", rpcErr)
	}

	updated, _ := p.service.GetWorkItem(ctx, admin, item.ID)
	if updated.DueDate != "2026-05-15" || updated.Version != 2 {
		t.Fatalf("expected updated due_date 2026-05-15 v2, got %s v%d", updated.DueDate, updated.Version)
	}

	// Replaying the same approval.decided must be a safe no-op (single-use replay protection)
	if _, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodApprovalDecided, decParams); rpcErr != nil {
		t.Fatalf("replayed approval.decided should be idempotent: %v", rpcErr)
	}
	afterReplay, _ := p.service.GetWorkItem(ctx, admin, item.ID)
	if afterReplay.Version != 2 {
		t.Fatalf("expected version still 2 after replay, got %d", afterReplay.Version)
	}

	// Deleting a P0 work item returns 202 Accepted + pending_approval
	delRes := invokeHTTP(t, p, admin, http.MethodDelete, "/items/"+item.ID, "expected_version=2", nil)
	if delRes.StatusCode != http.StatusAccepted || !strings.Contains(string(delRes.Body), "pending_approval") {
		t.Fatalf("expected 202 pending_approval for P0 delete, got %d %s", delRes.StatusCode, string(delRes.Body))
	}
}

func TestICSExport_AndTransparentWireFrameRewrite(t *testing.T) {
	p, _ := newTestPlugin(t)
	ctx := context.Background()
	admin := adminPrincipal()

	b, _ := p.service.CreateBoard(ctx, admin, CreateBoardInput{SpaceID: "eng", KeyPrefix: "CAL", Name: "Calendar Board"})
	_, _ = p.service.CreateMilestone(ctx, admin, b.ID, CreateMilestoneInput{Title: "Beta Freeze", TargetDate: "2026-05-20"})
	_, _ = p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{BoardID: b.ID, Title: "Ship SDK, v1", StartDate: "2026-05-12", DueDate: "2026-05-18", Priority: PriorityP1})

	res := invokeHTTP(t, p, admin, http.MethodGet, "/boards/"+b.ID+"/calendar.ics", "", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for calendar.ics, got %d", res.StatusCode)
	}
	if !strings.HasPrefix(res.Headers["Content-Type"], "text/calendar") {
		t.Fatalf("expected text/calendar content-type, got %q", res.Headers["Content-Type"])
	}

	// Simulate wire frame rewriting (transparentHTTPTransport)
	frameBytes, _ := json.Marshal(wireclient.Frame{JSONRPC: "2.0", ID: 7, Result: mustMarshal(t, res)})
	rewritten := rewriteTransparentHTTPFrame(frameBytes)
	var decoded struct {
		Result struct {
			StatusCode int               `json:"status_code"`
			Headers    map[string]string `json:"headers"`
			BodyText   string            `json:"body_text"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rewritten, &decoded); err != nil {
		t.Fatalf("unmarshal rewritten frame: %v", err)
	}
	ics := decoded.Result.BodyText
	if !strings.Contains(ics, "BEGIN:VCALENDAR\r\n") || !strings.Contains(ics, "END:VCALENDAR\r\n") ||
		!strings.Contains(ics, "[Milestone] Beta Freeze") || !strings.Contains(ics, `Ship SDK\, v1`) {
		t.Fatalf("invalid RFC 5545 ICS output:\n%s", ics)
	}
	if _, leaked := decoded.Result.Headers[internalTransparentHeader]; leaked {
		t.Fatalf("internal transparent header must be stripped on the wire")
	}
}

func TestMode4ExternalMigration_DryRun_Commit_AndRedirectResolve(t *testing.T) {
	p, _ := newTestPlugin(t)
	ctx := context.Background()
	admin := adminPrincipal()

	b, _ := p.service.CreateBoard(ctx, admin, CreateBoardInput{SpaceID: "eng", KeyPrefix: "MIG", Name: "Migrated Board"})

	// 1. Dry-run catches cycle
	badReq := ExternalMigrationRequest{
		BoardID:      b.ID,
		SourceSystem: "jira",
		Items: []ExternalMigrationItem{
			{SourcePK: "1001", ExternalKey: "ENG-1", Title: "Issue 1"},
			{SourcePK: "1002", ExternalKey: "ENG-2", Title: "Issue 2"},
		},
		Dependencies: []ExternalMigrationDependency{
			{FromExternalKey: "ENG-1", ToExternalKey: "ENG-2", Relation: RelationBlocks},
			{FromExternalKey: "ENG-2", ToExternalKey: "ENG-1", Relation: RelationBlocks},
		},
	}
	dryBad, err := p.service.DryRunExternalMigration(ctx, admin, badReq)
	if err != nil || dryBad.ReadyToCommit {
		t.Fatalf("expected dry-run ready=false on cycle, got %+v err=%v", dryBad, err)
	}

	// 2. Valid dry-run + commit
	goodReq := ExternalMigrationRequest{
		BoardID:      b.ID,
		SourceSystem: "jira",
		Items: []ExternalMigrationItem{
			{SourcePK: "1001", ExternalKey: "ENG-101", Title: "Core Auth", StatusRaw: "In Progress", Priority: "Highest", SourceETag: "etag-1"},
			{SourcePK: "1002", ExternalKey: "ENG-102", ParentExternalKey: "ENG-101", Title: "OAuth Callback", StatusRaw: "To Do", Priority: "High", SourceETag: "etag-2"},
		},
		Dependencies: []ExternalMigrationDependency{
			{FromExternalKey: "ENG-101", ToExternalKey: "ENG-102", Relation: RelationBlocks},
		},
	}
	commitRes, err := p.service.CommitExternalMigration(ctx, admin, goodReq)
	if err != nil || commitRes.ToCreateCount != 2 || commitRes.MigratedSourceTag != "migrated:jira" || commitRes.DependenciesLinked != 1 {
		t.Fatalf("CommitExternalMigration failed: %+v err=%v", commitRes, err)
	}
	if commitRes.RedirectKeyMap["ENG-101"] != "MIG-1" || commitRes.RedirectKeyMap["ENG-102"] != "MIG-2" {
		t.Fatalf("unexpected redirect key map: %+v", commitRes.RedirectKeyMap)
	}

	// Verify migrated lineage + redirect lookup
	link, err := p.service.ResolveExternalLink(ctx, admin, "jira", "ENG-101")
	if err != nil || link.LinkKind != "migrated_redirect" || link.ItemID == "" {
		t.Fatalf("ResolveExternalLink failed: %+v err=%v", link, err)
	}
	migratedItem, _ := p.service.GetWorkItem(ctx, admin, link.ItemID)
	if migratedItem.SourceSystem != "migrated:jira" || migratedItem.Priority != PriorityP0 {
		t.Fatalf("expected source_system=migrated:jira & P0, got %s %s", migratedItem.SourceSystem, migratedItem.Priority)
	}
}

func TestWireProviderOntologyRPC_AndPublicChannelPrivateBoardSecurity(t *testing.T) {
	p, _ := newTestPlugin(t)
	ctx := context.Background()
	admin := adminPrincipal()
	alice := memberPrincipal("usr_alice")
	bob := memberPrincipal("usr_bob")

	budget := int64(9900000)
	cost := int64(120000)

	// Create 1 public space board & 1 private board (only admin + alice, NOT bob)
	pubBoard, _ := p.service.CreateBoard(ctx, admin, CreateBoardInput{
		SpaceID: "eng", KeyPrefix: "PUB", Name: "Public Roadmap", Visibility: "space", BudgetCents: &budget,
	})
	privBoard, _ := p.service.CreateBoard(ctx, admin, CreateBoardInput{
		SpaceID: "eng", KeyPrefix: "SEC", Name: "Secret M&A", Visibility: "private", BudgetCents: &budget,
		MemberRoles: map[string]string{"usr_alice": "contributor"},
	})

	_, _ = p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{
		BoardID: pubBoard.ID, Title: "Public Feature", Priority: PriorityP1, CostCents: &cost, InternalRiskNote: "confidential margin",
	})
	_, _ = p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{
		BoardID: privBoard.ID, Title: "Private Acquisition Task", Priority: PriorityP0, CostCents: &cost, InternalRiskNote: "top secret",
	})

	// 1. Bob cannot see private board or private items; public items mask CostCents & InternalRiskNote
	bobBoards, _ := p.service.ListBoards(ctx, bob, "eng")
	if len(bobBoards) != 1 || bobBoards[0].ID != pubBoard.ID || bobBoards[0].BudgetCents != nil {
		t.Fatalf("bob board isolation/masking failed: %+v", bobBoards)
	}
	// Alice CAN see private board, but still cannot see budget/cost (department=engineering != finance/pmo)
	aliceBoards, _ := p.service.ListBoards(ctx, alice, "eng")
	if len(aliceBoards) != 2 {
		t.Fatalf("expected alice to see 2 boards, got %d", len(aliceBoards))
	}

	// 2. DECISIONS #20 / L2-06: Admin downgraded inside public #channel -> 0 private items & 100% masked costs
	chanPub := extsdk.DerivePublicChannelPrincipal(admin, "eng", nil)
	qParams, _ := json.Marshal(wireclient.OntologyQueryParams{
		Request: extsdk.OntologyQueryRequest{
			SpaceSlug:    "eng",
			Namespace:    "pm",
			ObjectType:   "pm_work_item",
			ResourceType: "work_item",
			Principal:    chanPub,
		},
	})
	qRaw, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodOntologyQuery, qParams)
	if rpcErr != nil {
		t.Fatalf("ontology.query failed: %v", rpcErr)
	}
	var qResp extsdk.OntologyQueryResponse
	_ = json.Unmarshal(qRaw, &qResp)
	if len(qResp.Records) != 1 {
		t.Fatalf("public #channel must return ONLY 1 public work_item (0 private), got %d", len(qResp.Records))
	}
	if qResp.Records[0].Properties["cost_cents"] != nil || qResp.Records[0].Properties["internal_risk_note"] != "" {
		t.Fatalf("public #channel leaked sensitive PSP properties: %+v", qResp.Records[0].Properties)
	}

	// 3. ontology.mutate create -> ontology.get -> ontology.mutate update -> delete
	mutCreateParams, _ := json.Marshal(wireclient.OntologyMutateParams{
		Request: extsdk.OntologyMutateRequest{
			SpaceSlug:    "eng",
			Namespace:    "pm",
			ObjectType:   "pm_work_item",
			ResourceType: "work_item",
			Operation:    extsdk.OntologyMutateCreate,
			Principal:    admin,
			Patch: map[string]any{
				"board_id": pubBoard.ID,
				"title":    "Created Via Ontology",
				"priority": PriorityP2,
			},
		},
	})
	mcRaw, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodOntologyMutate, mutCreateParams)
	if rpcErr != nil {
		t.Fatalf("ontology.mutate create failed: %v", rpcErr)
	}
	var mcResp extsdk.OntologyMutateResponse
	_ = json.Unmarshal(mcRaw, &mcResp)
	if mcResp.ObjectID == "" {
		t.Fatalf("expected created object_id")
	}

	getParams, _ := json.Marshal(wireclient.OntologyGetParams{
		Request: extsdk.OntologyGetRequest{
			SpaceSlug: "eng", Namespace: "pm", ObjectType: "pm_work_item", ResourceType: "work_item",
			ObjectID: mcResp.ObjectID, Principal: admin,
		},
	})
	getRaw, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodOntologyGet, getParams)
	if rpcErr != nil {
		t.Fatalf("ontology.get failed: %v", rpcErr)
	}
	var getResp extsdk.OntologyGetResponse
	_ = json.Unmarshal(getRaw, &getResp)
	if !getResp.Found || getResp.Record.Properties["title"] != "Created Via Ontology" {
		t.Fatalf("unexpected ontology.get response: %+v", getResp)
	}

	// 4. space.lifecycle cleanup removes space boards
	slParams, _ := json.Marshal(wireclient.SpaceLifecycleParams{
		Event: extsdk.SpaceLifecycleEvent{
			Action: extsdk.SpaceLifecycleDeleted, OrgID: "org_alpha", SpaceID: "eng",
		},
	})
	if _, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodSpaceLifecycle, slParams); rpcErr != nil {
		t.Fatalf("space.lifecycle failed: %v", rpcErr)
	}
	afterCleanup, _ := p.service.ListBoards(ctx, admin, "eng")
	if len(afterCleanup) != 0 {
		t.Fatalf("expected 0 boards after space.deleted cleanup, got %d", len(afterCleanup))
	}
}

func TestToolsSearchResourceResolve_AndVFSFileDeletedEvent(t *testing.T) {
	p, _ := newTestPlugin(t)
	ctx := context.Background()
	admin := adminPrincipal()

	b, _ := p.service.CreateBoard(ctx, admin, CreateBoardInput{SpaceID: "eng", KeyPrefix: "TLS", Name: "Tools Board"})
	item, _ := p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{
		BoardID:    b.ID,
		Title:      "Audit Gateway Spec",
		Priority:   PriorityP1,
		LinkedURIs: []string{"fdb://eng/vfs/file/spec-v1.md"},
	})

	// 1. tool.list returns all MCP tools
	tlRaw, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list failed: %v", rpcErr)
	}
	var specs []extsdk.ToolSpec
	if err := json.Unmarshal(tlRaw, &specs); err != nil || len(specs) < 6 {
		t.Fatalf("expected >= 6 MCP tools, got %d err=%v", len(specs), err)
	}

	// 2. tool.invoke pm_list_work_items + pm_propose_reschedule
	invParams, _ := json.Marshal(extsdk.ToolInvocation{
		ToolName:               "pm_list_work_items",
		Principal:              admin,
		SpaceSlug:              "eng",
		ConversationVisibility: "space",
		Arguments:              json.RawMessage(`{"query":"Gateway"}`),
	})
	invRaw, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodToolInvoke, invParams)
	if rpcErr != nil {
		t.Fatalf("tool.invoke failed: %v", rpcErr)
	}
	var tr extsdk.ToolResult
	_ = json.Unmarshal(invRaw, &tr)
	if tr.IsError || !strings.Contains(tr.Content, "1") {
		t.Fatalf("unexpected tool result: %+v", tr)
	}

	// 3. search.query & resource.resolve
	sqParams, _ := json.Marshal(wireclient.SearchQueryParams{
		Principal: admin,
		Query:     extsdk.SearchQuery{Query: "Gateway", Limit: 10},
	})
	sqRaw, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodSearchQuery, sqParams)
	if rpcErr != nil {
		t.Fatalf("search.query failed: %v", rpcErr)
	}
	var sqResp extsdk.SearchResponse
	_ = json.Unmarshal(sqRaw, &sqResp)
	if len(sqResp.Hits) != 1 {
		t.Fatalf("expected 1 search hit, got %d", len(sqResp.Hits))
	}

	rrParams, _ := json.Marshal(wireclient.ResourceResolveParams{
		Principal: admin,
		URI:       "fdb://eng/ext:ext-pm/item/" + item.ID,
	})
	rrRaw, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodResourceResolve, rrParams)
	if rpcErr != nil {
		t.Fatalf("resource.resolve failed: %v", rpcErr)
	}
	var rrResp extsdk.ResolvedResource
	_ = json.Unmarshal(rrRaw, &rrResp)
	if !strings.Contains(rrResp.Title, "TLS-1") {
		t.Fatalf("unexpected resolved resource: %+v", rrResp)
	}

	// 4. vfs.file.deleted removes stale evidence link and logs activity
	delEvt, _ := json.Marshal(wireclient.EventDeliverParams{
		Event: &extsdk.DomainEvent{
			ID: "evt_vfs_1", Type: "vfs.file.deleted", SpaceID: "eng", SubjectURI: "fdb://eng/vfs/file/spec-v1.md",
		},
	})
	if _, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodEventDeliver, delEvt); rpcErr != nil {
		t.Fatalf("vfs.file.deleted deliver failed: %v", rpcErr)
	}
	afterItem, _ := p.service.GetWorkItem(ctx, admin, item.ID)
	if len(afterItem.LinkedURIs) != 0 {
		t.Fatalf("expected stale VFS URI unlinked, got %v", afterItem.LinkedURIs)
	}

	// 5. Portfolio & Timeline & OpenAPI HTTP routes
	for _, ep := range []string{"/healthz", "/openapi.json", "/portfolio", "/my-work", "/boards/" + b.ID + "/timeline"} {
		res := invokeHTTP(t, p, admin, http.MethodGet, ep, "", nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d %s", ep, res.StatusCode, string(res.Body))
		}
	}
}

func TestSecurityRegressions_OntologyDeleteAuthHITL_AndCrossBoardDependencyIDOR(t *testing.T) {
	p, _ := newTestPlugin(t)
	ctx := context.Background()
	admin := adminPrincipal()
	bob := memberPrincipal("usr_bob")
	viewer := extsdk.Principal{
		UserID:     "usr_viewer",
		OrgID:      "org_alpha",
		Role:       extsdk.RoleViewer,
		SpaceSlug:  "eng",
		SpaceRoles: map[string]string{"eng": "viewer"},
	}

	boardA, err := p.service.CreateBoard(ctx, bob, CreateBoardInput{
		SpaceID: "eng", KeyPrefix: "BOA", Name: "Bob Board A", Visibility: "space",
	})
	if err != nil {
		t.Fatalf("CreateBoard A: %v", err)
	}
	boardB, err := p.service.CreateBoard(ctx, admin, CreateBoardInput{
		SpaceID: "eng", KeyPrefix: "PRV", Name: "Private Board B", Visibility: "private",
	})
	if err != nil {
		t.Fatalf("CreateBoard B: %v", err)
	}

	privItem1, _ := p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{
		BoardID: boardB.ID, Title: "Private P0 Item", Priority: PriorityP0,
	})
	privItem2, _ := p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{
		BoardID: boardB.ID, Title: "Private P2 Item", Priority: PriorityP2,
	})
	privDep, err := p.service.CreateDependency(ctx, admin, CreateDependencyInput{
		FromItemID: privItem1.ID, ToItemID: privItem2.ID, Relation: RelationBlocks,
	})
	if err != nil {
		t.Fatalf("CreateDependency on B: %v", err)
	}

	// 1. Blocker 1 regression: unauthorized principals (bob, viewer, public #channel) cannot delete via ontology.mutate
	chanPub := extsdk.DerivePublicChannelPrincipal(admin, "eng", nil)
	for _, tc := range []struct {
		name      string
		principal extsdk.Principal
	}{
		{"non_member_bob", bob},
		{"viewer", viewer},
		{"public_channel_downgraded", chanPub},
	} {
		delParams, _ := json.Marshal(wireclient.OntologyMutateParams{
			Request: extsdk.OntologyMutateRequest{
				SpaceSlug:    "eng",
				Namespace:    "pm",
				ObjectType:   "pm_work_item",
				ResourceType: "work_item",
				Operation:    extsdk.OntologyMutateDelete,
				ObjectID:     privItem2.ID,
				Principal:    tc.principal,
			},
		})
		if _, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodOntologyMutate, delParams); rpcErr == nil || !strings.Contains(rpcErr.Message, "PM_FORBIDDEN") {
			t.Fatalf("%s: expected PM_FORBIDDEN on ontology.mutate delete, got %v", tc.name, rpcErr)
		}
		if _, gErr := p.service.GetWorkItem(ctx, admin, privItem2.ID); gErr != nil {
			t.Fatalf("%s: item should still exist after rejected delete: %v", tc.name, gErr)
		}
	}

	// 2. Blocker 1 regression: P0 item deleted via ontology.mutate by admin MUST route to HITL (Deleted=false)
	p0DelParams, _ := json.Marshal(wireclient.OntologyMutateParams{
		Request: extsdk.OntologyMutateRequest{
			SpaceSlug:    "eng",
			Namespace:    "pm",
			ObjectType:   "pm_work_item",
			ResourceType: "work_item",
			Operation:    extsdk.OntologyMutateDelete,
			ObjectID:     privItem1.ID,
			Principal:    admin,
		},
	})
	p0Raw, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodOntologyMutate, p0DelParams)
	if rpcErr != nil {
		t.Fatalf("ontology.mutate delete P0 returned rpc error: %v", rpcErr)
	}
	var p0Resp extsdk.OntologyMutateResponse
	_ = json.Unmarshal(p0Raw, &p0Resp)
	if p0Resp.Deleted {
		t.Fatalf("P0 delete via ontology.mutate must not immediately delete (must require HITL)")
	}
	if pending, _ := p0Resp.Output["pending_approval"].(bool); !pending || p0Resp.Output["approval_id"] == "" {
		t.Fatalf("expected pending_approval + approval_id in ontology.mutate Output, got %+v", p0Resp.Output)
	}
	if _, gErr := p.service.GetWorkItem(ctx, admin, privItem1.ID); gErr != nil {
		t.Fatalf("P0 item must still exist while awaiting HITL approval: %v", gErr)
	}

	// 3. Blocker 2 regression: Cross-board IDOR DELETE /boards/<boardA>/dependencies/<privDep> MUST fail with 404
	idorRes := invokeHTTP(t, p, bob, http.MethodDelete, "/boards/"+boardA.ID+"/dependencies/"+privDep.ID, "", nil)
	if idorRes.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-board dependency delete expected 404, got %d %s", idorRes.StatusCode, string(idorRes.Body))
	}
	depsOnB, _ := p.service.ListDependencies(ctx, admin, boardB.ID)
	if len(depsOnB) != 1 || depsOnB[0].ID != privDep.ID {
		t.Fatalf("private board dependency was deleted via cross-board IDOR!")
	}

	// Legitimate delete on Board B by admin succeeds
	okRes := invokeHTTP(t, p, admin, http.MethodDelete, "/boards/"+boardB.ID+"/dependencies/"+privDep.ID, "", nil)
	if okRes.StatusCode != http.StatusOK {
		t.Fatalf("legitimate dependency delete expected 200, got %d %s", okRes.StatusCode, string(okRes.Body))
	}

	// Normal P2 item delete via ontology.mutate by authorized admin succeeds
	p2DelParams, _ := json.Marshal(wireclient.OntologyMutateParams{
		Request: extsdk.OntologyMutateRequest{
			SpaceSlug:    "eng",
			Namespace:    "pm",
			ObjectType:   "pm_work_item",
			ResourceType: "work_item",
			Operation:    extsdk.OntologyMutateDelete,
			ObjectID:     privItem2.ID,
			Principal:    admin,
		},
	})
	p2Raw, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodOntologyMutate, p2DelParams)
	if rpcErr != nil {
		t.Fatalf("authorized P2 ontology.mutate delete failed: %v", rpcErr)
	}
	var p2Resp extsdk.OntologyMutateResponse
	_ = json.Unmarshal(p2Raw, &p2Resp)
	if !p2Resp.Deleted {
		t.Fatalf("expected Deleted=true for authorized P2 delete, got %+v", p2Resp)
	}
}

func TestPG17IntegrationIfConfigured(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("FDBASE_TEST_PG_URL"))
	if dsn == "" {
		t.Skip("FDBASE_TEST_PG_URL not set; skipping live PG17 integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pgStore, err := NewPGStore(ctx, dsn)
	if err != nil {
		t.Fatalf("NewPGStore: %v", err)
	}
	defer pgStore.Close()
	svc := NewService(pgStore, nil, nil)
	b, err := svc.CreateBoard(ctx, adminPrincipal(), CreateBoardInput{
		SpaceID: "pgtest", KeyPrefix: "PG" + newID("t")[2:6], Name: "PG17 Integration Board",
	})
	if err != nil {
		t.Fatalf("PG17 CreateBoard: %v", err)
	}
	if _, err := svc.GetBoard(ctx, adminPrincipal(), b.ID); err != nil {
		t.Fatalf("PG17 GetBoard: %v", err)
	}
}

func mustMarshal(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}
