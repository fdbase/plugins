package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func TestExtPMManifestMobileContracts(t *testing.T) {
	p, err := NewPlugin(PluginConfig{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = p.Close() }()

	propsByID := make(map[string]map[string]any, len(p.manifest.UISlots))
	for _, s := range p.manifest.UISlots {
		propsByID[s.ID] = s.Props
	}

	ws, ok := propsByID["pm-workspace"]
	if !ok {
		t.Fatal("missing pm-workspace slot")
	}
	if ws["render_tier"] != "l2_iframe" || ws["mobile_fallback"] != "summary_card" ||
		ws["tone_ir_endpoint"] != "/api/v1/ext/routes/ext-pm/mobile/summary" {
		t.Fatalf("pm-workspace mobile contract mismatch: %#v", ws)
	}

	ms, ok := propsByID["pm.milestones.timeline"]
	if !ok {
		t.Fatal("missing pm.milestones.timeline slot")
	}
	if ms["render_tier"] != "l1_block" ||
		ms["tone_ir_endpoint"] != "/api/v1/ext/routes/ext-pm/mobile/milestones" {
		t.Fatalf("pm.milestones.timeline mobile contract mismatch: %#v", ms)
	}

	dr, ok := propsByID["pm-resource-drawer"]
	if !ok {
		t.Fatal("missing pm-resource-drawer slot")
	}
	if dr["render_tier"] != "l2_iframe" || dr["render_mode"] != "iframe" ||
		dr["mobile_fallback"] != "summary_card" ||
		dr["tone_ir_endpoint"] != "/api/v1/ext/routes/ext-pm/mobile/summary" {
		t.Fatalf("pm-resource-drawer mobile contract mismatch: %#v", dr)
	}
}

func TestExtPMMobileSummaryAndMilestonesRBAC(t *testing.T) {
	ctx := context.Background()
	p, err := NewPlugin(PluginConfig{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = p.Close() }()

	// 1. Unauthenticated callers must be denied on both mobile endpoints.
	for _, path := range []string{"/mobile/summary", "/mobile/milestones"} {
		res, err := p.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
			Method: http.MethodGet,
			Path:   path,
		})
		if err != nil {
			t.Fatalf("handleWireHTTP unauth %s: %v", path, err)
		}
		if res.StatusCode != http.StatusForbidden && res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401/403 for unauth %s, got %d", path, res.StatusCode)
		}
	}

	alice := extsdk.Principal{
		UserID:     "user-alice",
		OrgID:      "org-1",
		Role:       extsdk.RoleMember,
		SpaceSlug:  "space-eng",
		SpaceRoles: map[string]string{"space-eng": "write"},
		Scopes:     []string{"space:read", "space:write"},
	}
	bobFinance := extsdk.Principal{
		UserID:     "user-bob",
		OrgID:      "org-1",
		Role:       extsdk.RoleMember,
		SpaceSlug:  "space-finance",
		SpaceRoles: map[string]string{"space-finance": "write"},
		Scopes:     []string{"space:read", "space:write"},
	}
	bobEng := extsdk.Principal{
		UserID:     "user-bob",
		OrgID:      "org-1",
		Role:       extsdk.RoleMember,
		SpaceSlug:  "space-eng",
		SpaceRoles: map[string]string{"space-eng": "write"},
		Scopes:     []string{"space:read", "space:write"},
	}
	eveOtherOrg := extsdk.Principal{
		UserID:     "user-eve",
		OrgID:      "org-2",
		Role:       extsdk.RoleAdmin,
		SpaceSlug:  "space-eng",
		SpaceRoles: map[string]string{"space-eng": "admin"},
		Scopes:     []string{"space:read", "space:write"},
	}

	// 2. Non-GET must return 405.
	for _, path := range []string{"/mobile/summary", "/mobile/milestones"} {
		res, err := p.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
			Method:    http.MethodPost,
			Path:      path,
			Principal: alice,
		})
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("expected 405 for POST %s, got %d", path, res.StatusCode)
		}
	}

	// 3. Empty states for both endpoints return valid tone.blocks/v1.
	for _, tc := range []struct {
		path      string
		emptyID   string
	}{
		{"/mobile/summary", "pm_empty_state"},
		{"/mobile/milestones", "pm_milestones_empty_state"},
	} {
		res, err := p.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
			Method:    http.MethodGet,
			Path:      tc.path,
			Principal: alice,
		})
		if err != nil {
			t.Fatalf("GET empty %s: %v", tc.path, err)
		}
		if res.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 empty %s, got %d (%s)", tc.path, res.StatusCode, string(res.Body))
		}
		if _, err := extsdk.ValidateToneIRDocument(res.Body); err != nil {
			t.Fatalf("empty Tone IR invalid for %s: %v\nbody=%s", tc.path, err, string(res.Body))
		}
		if !strings.Contains(string(res.Body), tc.emptyID) {
			t.Fatalf("expected %s in empty %s response, got %s", tc.emptyID, tc.path, string(res.Body))
		}
	}

	// 4. Seed boards, items, and milestones across eng, private eng, finance, and org-2.
	engBoard, err := p.service.CreateBoard(ctx, alice, CreateBoardInput{
		SpaceID:   "space-eng",
		KeyPrefix: "MOB",
		Name:      "Mobile Launch <script>alert(1)</script>",
	})
	if err != nil {
		t.Fatalf("create eng board: %v", err)
	}
	msAtRisk, err := p.service.CreateMilestone(ctx, alice, engBoard.ID, CreateMilestoneInput{
		Title:      "Beta Freeze onclick=evil()",
		TargetDate: "2026-12-30",
	})
	if err != nil {
		t.Fatalf("create eng milestone: %v", err)
	}
	atRiskStatus := "at_risk"
	_, err = p.service.UpdateMilestone(ctx, alice, msAtRisk.ID, UpdateMilestoneInput{
		ExpectedVersion: msAtRisk.Version,
		Status:          &atRiskStatus,
	})
	if err != nil {
		t.Fatalf("mark milestone at_risk: %v", err)
	}
	_, err = p.service.CreateWorkItem(ctx, alice, CreateWorkItemInput{
		BoardID:        engBoard.ID,
		MilestoneID:    msAtRisk.ID,
		Title:          "Ship Tone IR dynamic loader",
		Priority:       PriorityP0,
		StatusCategory: StatusBlocked,
		DueDate:        "2026-12-28",
	})
	if err != nil {
		t.Fatalf("create eng work item: %v", err)
	}
	_, err = p.service.CreateWorkItem(ctx, alice, CreateWorkItemInput{
		BoardID:        engBoard.ID,
		MilestoneID:    msAtRisk.ID,
		Title:          "Complete contract tests",
		Priority:       PriorityP1,
		StatusCategory: StatusDone,
	})
	if err != nil {
		t.Fatalf("create done work item: %v", err)
	}

	// Bob's private board in space-eng (Alice is NOT a member).
	privBoard, err := p.service.CreateBoard(ctx, bobEng, CreateBoardInput{
		SpaceID:    "space-eng",
		KeyPrefix:  "PRIV",
		Name:       "BOB_PRIVATE_BOARD",
		Visibility: "private",
	})
	if err != nil {
		t.Fatalf("create private board: %v", err)
	}
	_, _ = p.service.CreateMilestone(ctx, bobEng, privBoard.ID, CreateMilestoneInput{
		Title:      "BOB_PRIVATE_MILESTONE",
		TargetDate: "2026-12-29",
	})
	_, _ = p.service.CreateWorkItem(ctx, bobEng, CreateWorkItemInput{
		BoardID: privBoard.ID,
		Title:   "BOB_PRIVATE_TASK",
	})

	// Finance space board (Alice has no access to space-finance).
	finBoard, err := p.service.CreateBoard(ctx, bobFinance, CreateBoardInput{
		SpaceID:   "space-finance",
		KeyPrefix: "FIN",
		Name:      "FINANCE_SECRET_BOARD",
	})
	if err != nil {
		t.Fatalf("create finance board: %v", err)
	}
	_, _ = p.service.CreateMilestone(ctx, bobFinance, finBoard.ID, CreateMilestoneInput{
		Title:      "FINANCE_IPO_MILESTONE",
		TargetDate: "2026-12-31",
	})
	_, _ = p.service.CreateWorkItem(ctx, bobFinance, CreateWorkItemInput{
		BoardID: finBoard.ID,
		Title:   "FINANCE_SECRET_TASK",
	})

	// Other org board (org-2).
	otherOrgBoard, err := p.service.CreateBoard(ctx, eveOtherOrg, CreateBoardInput{
		SpaceID:   "space-eng",
		KeyPrefix: "EVE",
		Name:      "OTHER_ORG_BOARD",
	})
	if err != nil {
		t.Fatalf("create other org board: %v", err)
	}
	_, _ = p.service.CreateMilestone(ctx, eveOtherOrg, otherOrgBoard.ID, CreateMilestoneInput{
		Title:      "OTHER_ORG_MILESTONE",
		TargetDate: "2026-12-27",
	})
	_, _ = p.service.CreateWorkItem(ctx, eveOtherOrg, CreateWorkItemInput{
		BoardID: otherOrgBoard.ID,
		Title:   "OTHER_ORG_TASK",
	})

	// 5. Alice calls GET /api/v1/ext/routes/ext-pm/mobile/summary.
	sumRes, err := p.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/api/v1/ext/routes/ext-pm/mobile/summary",
		Principal: alice,
	})
	if err != nil {
		t.Fatalf("GET mobile summary: %v", err)
	}
	if sumRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 mobile summary, got %d (%s)", sumRes.StatusCode, string(sumRes.Body))
	}
	if _, err := extsdk.ValidateToneIRDocument(sumRes.Body); err != nil {
		t.Fatalf("summary Tone IR invalid: %v\nbody=%s", err, string(sumRes.Body))
	}
	sumBody := string(sumRes.Body)
	if !strings.Contains(sumBody, "Ship Tone IR dynamic loader") {
		t.Fatalf("expected authorized work item in summary, got %s", sumBody)
	}
	for _, leak := range []string{"BOB_PRIVATE_BOARD", "BOB_PRIVATE_TASK", "FINANCE_SECRET_BOARD", "FINANCE_SECRET_TASK", "OTHER_ORG_BOARD", "OTHER_ORG_TASK", "<script>"} {
		if strings.Contains(sumBody, leak) {
			t.Fatalf("RBAC/XSS leak %q in ext-pm mobile summary: %s", leak, sumBody)
		}
	}

	// 6. Alice calls GET /api/v1/ext/routes/ext-pm/mobile/milestones.
	msRes, err := p.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/api/v1/ext/routes/ext-pm/mobile/milestones",
		Principal: alice,
	})
	if err != nil {
		t.Fatalf("GET mobile milestones: %v", err)
	}
	if msRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 mobile milestones, got %d (%s)", msRes.StatusCode, string(msRes.Body))
	}
	if _, err := extsdk.ValidateToneIRDocument(msRes.Body); err != nil {
		t.Fatalf("milestones Tone IR invalid: %v\nbody=%s", err, string(msRes.Body))
	}
	msBody := string(msRes.Body)
	if !strings.Contains(msBody, "Beta Freeze") || !strings.Contains(msBody, "50%") || !strings.Contains(msBody, "action://pm/reschedule_milestone") {
		t.Fatalf("expected authorized milestone, 50%% progress, and reschedule action in milestones timeline, got %s", msBody)
	}
	for _, leak := range []string{"BOB_PRIVATE_MILESTONE", "FINANCE_IPO_MILESTONE", "OTHER_ORG_MILESTONE", "onclick="} {
		if strings.Contains(msBody, leak) {
			t.Fatalf("RBAC/XSS leak %q in ext-pm mobile milestones: %s", leak, msBody)
		}
	}

	// 7. Unauthorized explicit space_id or private board_id must return 403.
	for _, tc := range []struct {
		path  string
		query string
	}{
		{"/mobile/summary", "space_id=space-finance"},
		{"/mobile/milestones", "space_id=space-finance"},
		{"/mobile/summary", "board_id=" + privBoard.ID},
		{"/mobile/milestones", "board_id=" + privBoard.ID},
	} {
		forbRes, err := p.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
			Method:    http.MethodGet,
			Path:      tc.path,
			Query:     tc.query,
			Principal: alice,
		})
		if err != nil {
			t.Fatalf("GET %s?%s: %v", tc.path, tc.query, err)
		}
		if forbRes.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for %s?%s, got %d (%s)", tc.path, tc.query, forbRes.StatusCode, string(forbRes.Body))
		}
	}

	// 8. Verify JSON schema_version explicitly.
	var parsed map[string]any
	if err := json.Unmarshal(msRes.Body, &parsed); err != nil {
		t.Fatalf("unmarshal milestones response: %v", err)
	}
	if parsed["schema_version"] != extsdk.ToneBlocksSchemaVersionV1 {
		t.Fatalf("expected schema_version=%s, got %v", extsdk.ToneBlocksSchemaVersionV1, parsed["schema_version"])
	}
}
