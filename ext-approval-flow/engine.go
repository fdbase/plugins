package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

func int64Ptr(v int64) *int64 { return &v }

// BuiltinTemplates returns the 4 ready-to-use default Chinese company approval templates
// so a fresh workspace is productive within 10 seconds.
func BuiltinTemplates(now time.Time) []Template {
	ts := now.UTC()
	return []Template{
		{
			TemplateID:       "tpl_low_margin",
			Code:             "low_margin_discount",
			Name:             "超低毛利特批",
			Category:         "discount",
			Description:      "用于销售报价折扣或毛利率低于公司红线时的分级特批，自动按毛利率与合同金额逐级加签。",
			AllowSelfApprove: false,
			DefaultCurrency:  DefaultCurrency,
			IsBuiltin:        true,
			Active:           true,
			Version:          1,
			CreatedBy:        "system",
			CreatedAt:        ts,
			UpdatedAt:        ts,
			Fields: []FieldDef{
				{Key: "customer_name", Label: "客户名称", Type: "text", Required: false},
				{Key: "quote_no", Label: "报价单号", Type: "text", Required: false},
				{Key: "competitor_note", Label: "竞品说明", Type: "text", Required: false},
			},
			Stages: []StageDef{
				{
					StageID:   "st_sales_mgr",
					Name:      "销售主管审批",
					Mode:      ModeSerial,
					Approvers: []string{"sales_mgr"},
					SLAHours:  12,
				},
				{
					StageID:   "st_finance_margin",
					Name:      "财务毛利核算（毛利率低于 15%）",
					Mode:      ModeSerial,
					Approvers: []string{"finance_mgr"},
					CC:        []string{"sales_ops"},
					SLAHours:  24,
					Conditions: []ConditionRule{
						{Field: "margin_bps", Op: "<", ValueInt: int64Ptr(1500)},
					},
				},
				{
					StageID:   "st_gm_low_margin",
					Name:      "总经理特批（毛利率低于 10%）",
					Mode:      ModeSerial,
					Approvers: []string{"ceo"},
					SLAHours:  24,
					Conditions: []ConditionRule{
						{Field: "margin_bps", Op: "<", ValueInt: int64Ptr(1000)},
					},
				},
				{
					StageID:   "st_big_deal_joint",
					Name:      "大额报价会签（满 20 万元）",
					Mode:      ModeAll,
					Approvers: []string{"finance_mgr", "ceo"},
					SLAHours:  48,
					Conditions: []ConditionRule{
						{Field: "amount_cents", Op: ">=", ValueInt: int64Ptr(20000000)},
					},
				},
			},
		},
		{
			TemplateID:       "tpl_procurement_pay",
			Code:             "procurement_payment",
			Name:             "采购付款审批",
			Category:         "procurement",
			Description:      "用于供应商采购下单及对公付款审批，满 1 万元自动触发财务+法务会签，满 10 万元追加总经理终批。",
			AllowSelfApprove: false,
			DefaultCurrency:  DefaultCurrency,
			IsBuiltin:        true,
			Active:           true,
			Version:          1,
			CreatedBy:        "system",
			CreatedAt:        ts,
			UpdatedAt:        ts,
			Fields: []FieldDef{
				{Key: "supplier_name", Label: "供应商名称", Type: "text", Required: false},
				{Key: "po_no", Label: "采购单号", Type: "text", Required: false},
				{Key: "payment_term", Label: "付款条件", Type: "text", Required: false},
			},
			Stages: []StageDef{
				{
					StageID:   "st_dept_any",
					Name:      "部门负责人审批",
					Mode:      ModeAny,
					Approvers: []string{"dept_lead", "ops_mgr"},
					SLAHours:  24,
				},
				{
					StageID:   "st_fin_legal_all",
					Name:      "财务与法务会签（满 1 万元）",
					Mode:      ModeAll,
					Approvers: []string{"finance_mgr", "legal_mgr"},
					CC:        []string{"cashier"},
					SLAHours:  24,
					Conditions: []ConditionRule{
						{Field: "amount_cents", Op: ">=", ValueInt: int64Ptr(1000000)},
					},
				},
				{
					StageID:   "st_ceo_final",
					Name:      "总经理终批（满 10 万元）",
					Mode:      ModeSerial,
					Approvers: []string{"ceo"},
					SLAHours:  48,
					Conditions: []ConditionRule{
						{Field: "amount_cents", Op: ">=", ValueInt: int64Ptr(10000000)},
					},
				},
			},
		},
		{
			TemplateID:       "tpl_contract_seal",
			Code:             "contract_seal",
			Name:             "合同用印审批",
			Category:         "contract",
			Description:      "用于客户销售合同、供应商框架协议及保密协议盖章前审核，默认法务初审 + 业务财务会签。",
			AllowSelfApprove: false,
			DefaultCurrency:  DefaultCurrency,
			IsBuiltin:        true,
			Active:           true,
			Version:          1,
			CreatedBy:        "system",
			CreatedAt:        ts,
			UpdatedAt:        ts,
			Fields: []FieldDef{
				{Key: "counterparty", Label: "签约对方", Type: "text", Required: false},
				{Key: "seal_type", Label: "印章类型", Type: "select", Options: []string{"公章", "合同专用章", "法人章"}},
			},
			Stages: []StageDef{
				{
					StageID:   "st_legal_review",
					Name:      "法务条款审阅",
					Mode:      ModeSerial,
					Approvers: []string{"legal_mgr"},
					SLAHours:  24,
				},
				{
					StageID:   "st_biz_fin_all",
					Name:      "业务与财务会签",
					Mode:      ModeAll,
					Approvers: []string{"dept_lead", "finance_mgr"},
					CC:        []string{"admin_seal"},
					SLAHours:  24,
				},
				{
					StageID:   "st_ceo_contract",
					Name:      "重大合同总裁审批（满 50 万元）",
					Mode:      ModeSerial,
					Approvers: []string{"ceo"},
					SLAHours:  48,
					Conditions: []ConditionRule{
						{Field: "amount_cents", Op: ">=", ValueInt: int64Ptr(50000000)},
					},
				},
			},
		},
		{
			TemplateID:       "tpl_general_expense",
			Code:             "general_expense",
			Name:             "通用费用报销",
			Category:         "expense",
			Description:      "用于差旅、招待、办公采购等日常费用报销，直属主管审核后进入财务或签，满 5000 元追加总经理审批。",
			AllowSelfApprove: false,
			DefaultCurrency:  DefaultCurrency,
			IsBuiltin:        true,
			Active:           true,
			Version:          1,
			CreatedBy:        "system",
			CreatedAt:        ts,
			UpdatedAt:        ts,
			Fields: []FieldDef{
				{Key: "expense_type", Label: "费用类型", Type: "select", Options: []string{"差旅费", "业务招待", "办公采购", "市场推广", "其他"}},
				{Key: "invoice_count", Label: "发票张数", Type: "number", Required: false},
			},
			Stages: []StageDef{
				{
					StageID:   "st_direct_mgr",
					Name:      "直属主管审批",
					Mode:      ModeSerial,
					Approvers: []string{"dept_lead"},
					SLAHours:  24,
				},
				{
					StageID:   "st_finance_any",
					Name:      "财务复核（任一通过）",
					Mode:      ModeAny,
					Approvers: []string{"finance_mgr", "finance_auditor"},
					CC:        []string{"cashier"},
					SLAHours:  24,
				},
				{
					StageID:   "st_ceo_expense",
					Name:      "大额费用总经理审批（满 5000 元）",
					Mode:      ModeSerial,
					Approvers: []string{"ceo"},
					SLAHours:  48,
					Conditions: []ConditionRule{
						{Field: "amount_cents", Op: ">=", ValueInt: int64Ptr(500000)},
					},
				},
			},
		},
	}
}

// ValidateAndNormalizeTemplate validates an UpsertTemplateInput and produces a clean Template definition.
func ValidateAndNormalizeTemplate(in UpsertTemplateInput, actor string, now time.Time, existing *Template) (*Template, error) {
	code := strings.TrimSpace(in.Code)
	name := strings.TrimSpace(in.Name)
	category := strings.ToLower(strings.TrimSpace(in.Category))
	if code == "" {
		return nil, fmt.Errorf("%w: template code is required", ErrInvalidInput)
	}
	if name == "" {
		return nil, fmt.Errorf("%w: template name is required", ErrInvalidInput)
	}
	if category == "" {
		category = "general"
	}
	if len(in.Stages) == 0 {
		return nil, fmt.Errorf("%w: template must define at least one approval stage", ErrInvalidInput)
	}

	stages := make([]StageDef, 0, len(in.Stages))
	seenStageIDs := make(map[string]bool, len(in.Stages))
	for i, st := range in.Stages {
		stID := strings.TrimSpace(st.StageID)
		if stID == "" {
			stID = fmt.Sprintf("stage_%d", i+1)
		}
		if seenStageIDs[stID] {
			return nil, fmt.Errorf("%w: duplicate stage_id %q", ErrInvalidInput, stID)
		}
		seenStageIDs[stID] = true

		stName := strings.TrimSpace(st.Name)
		if stName == "" {
			stName = fmt.Sprintf("第 %d 级审批", i+1)
		}
		mode := strings.ToLower(strings.TrimSpace(st.Mode))
		if mode == "" {
			mode = ModeSerial
		}
		if mode != ModeSerial && mode != ModeAll && mode != ModeAny {
			return nil, fmt.Errorf("%w: stage %q has invalid mode %q (expected serial|all|any)", ErrInvalidInput, stID, mode)
		}

		approvers := dedupNonEmpty(st.Approvers)
		if len(approvers) == 0 {
			return nil, fmt.Errorf("%w: stage %q must specify at least one approver", ErrInvalidInput, stID)
		}
		cc := dedupNonEmpty(st.CC)
		sla := st.SLAHours
		if sla <= 0 {
			sla = DefaultSLAHours
		}
		if sla > MaxSLAHours {
			sla = MaxSLAHours
		}

		conds := make([]ConditionRule, 0, len(st.Conditions))
		for _, c := range st.Conditions {
			nc, err := validateConditionRule(c)
			if err != nil {
				return nil, fmt.Errorf("%w: stage %q condition: %v", ErrInvalidInput, stID, err)
			}
			conds = append(conds, nc)
		}

		stages = append(stages, StageDef{
			StageID:    stID,
			Name:       stName,
			Mode:       mode,
			Approvers:  approvers,
			CC:         cc,
			SLAHours:   sla,
			Conditions: conds,
		})
	}

	fields := make([]FieldDef, 0, len(in.Fields))
	for _, f := range in.Fields {
		k := strings.TrimSpace(f.Key)
		if k == "" {
			continue
		}
		lbl := strings.TrimSpace(f.Label)
		if lbl == "" {
			lbl = k
		}
		ft := strings.TrimSpace(f.Type)
		if ft == "" {
			ft = "text"
		}
		fields = append(fields, FieldDef{
			Key:      k,
			Label:    lbl,
			Type:     ft,
			Required: f.Required,
			Options:  dedupNonEmpty(f.Options),
		})
	}

	curr := strings.ToUpper(strings.TrimSpace(in.DefaultCurrency))
	if curr == "" {
		curr = DefaultCurrency
	}
	active := true
	if in.Active != nil {
		active = *in.Active
	}

	tplID := strings.TrimSpace(in.TemplateID)
	version := 1
	createdAt := now.UTC()
	createdBy := strings.TrimSpace(actor)
	if createdBy == "" {
		createdBy = "system"
	}
	isBuiltin := false
	if existing != nil {
		tplID = existing.TemplateID
		version = existing.Version + 1
		createdAt = existing.CreatedAt
		createdBy = existing.CreatedBy
		isBuiltin = existing.IsBuiltin
	}
	if tplID == "" {
		tplID = "tpl_" + sanitizeSlugID(code)
	}

	return &Template{
		TemplateID:       tplID,
		Code:             code,
		Name:             name,
		Category:         category,
		Description:      strings.TrimSpace(in.Description),
		Fields:           fields,
		Stages:           stages,
		AllowSelfApprove: in.AllowSelfApprove,
		DefaultCurrency:  curr,
		IsBuiltin:        isBuiltin,
		Active:           active,
		Version:          version,
		CreatedBy:        createdBy,
		CreatedAt:        createdAt,
		UpdatedAt:        now.UTC(),
	}, nil
}

func validateConditionRule(c ConditionRule) (ConditionRule, error) {
	field := strings.ToLower(strings.TrimSpace(c.Field))
	op := strings.ToLower(strings.TrimSpace(c.Op))
	switch field {
	case "amount_cents", "margin_bps":
		switch op {
		case ">=", ">", "<=", "<", "==", "!=":
		default:
			return ConditionRule{}, fmt.Errorf("numeric field %q requires op >=, >, <=, <, ==, or != (got %q)", field, op)
		}
		if c.ValueInt == nil {
			return ConditionRule{}, fmt.Errorf("numeric field %q requires integer value_int", field)
		}
		v := *c.ValueInt
		return ConditionRule{Field: field, Op: op, ValueInt: &v}, nil
	case "category", "department", "urgency":
		switch op {
		case "==", "!=":
			if strings.TrimSpace(c.ValueStr) == "" {
				return ConditionRule{}, fmt.Errorf("string field %q requires value_str", field)
			}
			return ConditionRule{Field: field, Op: op, ValueStr: strings.TrimSpace(c.ValueStr)}, nil
		case "in":
			vals := dedupNonEmpty(c.ValueList)
			if len(vals) == 0 {
				return ConditionRule{}, fmt.Errorf("field %q with op 'in' requires non-empty value_list", field)
			}
			return ConditionRule{Field: field, Op: op, ValueList: vals}, nil
		default:
			return ConditionRule{}, fmt.Errorf("string field %q requires op ==, !=, or in (got %q)", field, op)
		}
	default:
		return ConditionRule{}, fmt.Errorf("unsupported condition field %q", field)
	}
}

// EvalContext holds pure integer & string attributes evaluated by conditional routing rules.
type EvalContext struct {
	AmountCents int64
	MarginBps   *int64
	Category    string
	Department  string
	Urgency     string
}

// EvaluateStageConditions returns true iff all ConditionRules on the stage are satisfied.
// Uses pure int64 integer comparisons for amount_cents and margin_bps (zero floating point).
func EvaluateStageConditions(conds []ConditionRule, ctx EvalContext) bool {
	for _, c := range conds {
		if !evaluateOneCondition(c, ctx) {
			return false
		}
	}
	return true
}

func evaluateOneCondition(c ConditionRule, ctx EvalContext) bool {
	switch c.Field {
	case "amount_cents":
		if c.ValueInt == nil {
			return false
		}
		return compareInt64(ctx.AmountCents, c.Op, *c.ValueInt)
	case "margin_bps":
		if c.ValueInt == nil || ctx.MarginBps == nil {
			return false
		}
		return compareInt64(*ctx.MarginBps, c.Op, *c.ValueInt)
	case "category":
		return compareString(ctx.Category, c.Op, c.ValueStr, c.ValueList)
	case "department":
		return compareString(ctx.Department, c.Op, c.ValueStr, c.ValueList)
	case "urgency":
		return compareString(ctx.Urgency, c.Op, c.ValueStr, c.ValueList)
	default:
		return false
	}
}

func compareInt64(lhs int64, op string, rhs int64) bool {
	switch op {
	case ">=":
		return lhs >= rhs
	case ">":
		return lhs > rhs
	case "<=":
		return lhs <= rhs
	case "<":
		return lhs < rhs
	case "==":
		return lhs == rhs
	case "!=":
		return lhs != rhs
	default:
		return false
	}
}

func compareString(lhs, op, rhs string, list []string) bool {
	left := strings.ToLower(strings.TrimSpace(lhs))
	right := strings.ToLower(strings.TrimSpace(rhs))
	switch op {
	case "==":
		return left == right
	case "!=":
		return left != right
	case "in":
		for _, item := range list {
			if left == strings.ToLower(strings.TrimSpace(item)) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// BuildStageInstances evaluates template conditional routing and creates runtime StageInstances.
func BuildStageInstances(tpl Template, ctx EvalContext, startedAt time.Time) ([]StageInstance, []string, error) {
	ts := startedAt.UTC()
	stages := make([]StageInstance, 0, len(tpl.Stages))
	ccSet := make(map[string]bool)
	var ccList []string

	for _, st := range tpl.Stages {
		if !EvaluateStageConditions(st.Conditions, ctx) {
			continue
		}
		sla := st.SLAHours
		if sla <= 0 {
			sla = DefaultSLAHours
		}
		idx := len(stages)
		inst := StageInstance{
			StageIndex: idx,
			StageID:    st.StageID,
			Name:       st.Name,
			Mode:       st.Mode,
			Approvers:  append([]string(nil), st.Approvers...),
			CC:         append([]string(nil), st.CC...),
			SLAHours:   sla,
			Status:     StageWaiting,
			Votes:      []StageVote{},
		}
		if idx == 0 {
			startCopy := ts
			due := ts.Add(time.Duration(sla) * time.Hour)
			inst.Status = StageActive
			inst.StartedAt = &startCopy
			inst.DueAt = &due
		}
		for _, u := range st.CC {
			if !ccSet[u] {
				ccSet[u] = true
				ccList = append(ccList, u)
			}
		}
		stages = append(stages, inst)
	}
	if len(stages) == 0 {
		return nil, nil, ErrNoMatchingStage
	}
	return stages, ccList, nil
}

// ActivePendingApprovers returns the users currently authorized to act on the active stage of req.
// For `serial`, only the single next unvoted approver in sequence is active.
// For `all` and `any`, all approvers in the stage who have not yet voted are active.
func ActivePendingApprovers(req *ApprovalRequest) []string {
	if req == nil || req.Status != StatusPending {
		return []string{}
	}
	if req.CurrentStageIndex < 0 || req.CurrentStageIndex >= len(req.Stages) {
		return []string{}
	}
	st := req.Stages[req.CurrentStageIndex]
	if st.Status != StageActive {
		return []string{}
	}
	voted := make(map[string]bool, len(st.Votes))
	for _, v := range st.Votes {
		voted[strings.ToLower(strings.TrimSpace(v.Approver))] = true
	}
	if st.Mode == ModeSerial {
		for _, u := range st.Approvers {
			if !voted[strings.ToLower(strings.TrimSpace(u))] {
				return []string{u}
			}
		}
		return []string{}
	}
	out := make([]string, 0, len(st.Approvers))
	for _, u := range st.Approvers {
		if !voted[strings.ToLower(strings.TrimSpace(u))] {
			out = append(out, u)
		}
	}
	return out
}

// EnrichRequestComputedFields refreshes `PendingApprovers`, `CurrentDueAt`, and `SLAOverdue`.
func EnrichRequestComputedFields(req *ApprovalRequest, now time.Time) {
	if req == nil {
		return
	}
	req.PendingApprovers = ActivePendingApprovers(req)
	req.CurrentDueAt = nil
	req.SLAOverdue = false
	if req.Status == StatusPending && req.CurrentStageIndex >= 0 && req.CurrentStageIndex < len(req.Stages) {
		due := req.Stages[req.CurrentStageIndex].DueAt
		if due != nil {
			d := due.UTC()
			req.CurrentDueAt = &d
			if now.UTC().After(d) {
				req.SLAOverdue = true
			}
		}
	}
}

// ApplyDecision validates governance redlines and advances the ApprovalRequest state machine.
// Returns (fromStatus, stageIndex, targetUser, details, error).
func ApplyDecision(req *ApprovalRequest, tpl *Template, in DecideApprovalInput, actor string, now time.Time) (string, int, string, map[string]any, error) {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return "", 0, "", nil, fmt.Errorf("%w: actor is required", ErrInvalidInput)
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	ts := now.UTC()
	fromStatus := req.Status
	stageIdx := req.CurrentStageIndex

	switch action {
	case ActionApprove, ActionReject, ActionReturn, ActionDelegate:
		if req.Status != StatusPending {
			return "", stageIdx, "", nil, fmt.Errorf("%w: request is %s, cannot %s", ErrInvalidTransition, req.Status, action)
		}
		if req.CurrentStageIndex < 0 || req.CurrentStageIndex >= len(req.Stages) {
			return "", stageIdx, "", nil, fmt.Errorf("%w: invalid current stage index", ErrInvalidTransition)
		}
		st := &req.Stages[req.CurrentStageIndex]

		// Strict Anti-Self-Approval Guard: block applicant acting on their own approval unless explicitly allowed.
		if !req.AllowSelfApprove && strings.EqualFold(actor, req.Applicant) {
			return "", stageIdx, "", nil, ErrSelfApprovalForbidden
		}

		// Duplicate vote guard (checked before active-approver check so a double-voter gets ErrDuplicateVote).
		if action != ActionDelegate {
			for _, v := range st.Votes {
				if strings.EqualFold(v.Approver, actor) {
					return "", stageIdx, "", nil, ErrDuplicateVote
				}
			}
		}

		// Assigned-approver authorization check (enforces exact serial order for serial mode).
		activeApprovers := ActivePendingApprovers(req)
		if !containsFold(activeApprovers, actor) {
			return "", stageIdx, "", nil, ErrNotAssignedApprover
		}

		if action == ActionDelegate {
			target := strings.TrimSpace(in.DelegateTo)
			if target == "" {
				return "", stageIdx, "", nil, fmt.Errorf("%w: delegate_to is required", ErrInvalidInput)
			}
			if strings.EqualFold(target, actor) {
				return "", stageIdx, "", nil, fmt.Errorf("%w: cannot delegate approval to yourself", ErrInvalidInput)
			}
			if !req.AllowSelfApprove && strings.EqualFold(target, req.Applicant) {
				return "", stageIdx, "", nil, fmt.Errorf("%w: cannot delegate to applicant when self-approval is disabled", ErrSelfApprovalForbidden)
			}
			if containsFold(st.Approvers, target) {
				return "", stageIdx, "", nil, fmt.Errorf("%w: target user %q is already assigned on this stage", ErrInvalidInput, target)
			}
			replaced := false
			for i, u := range st.Approvers {
				if strings.EqualFold(u, actor) {
					st.Approvers[i] = target
					replaced = true
					break
				}
			}
			if !replaced {
				return "", stageIdx, "", nil, ErrNotAssignedApprover
			}
			st.Delegations = append(st.Delegations, DelegationRecord{
				FromUser:    actor,
				ToUser:      target,
				Comment:     strings.TrimSpace(in.Comment),
				DelegatedAt: ts,
			})
			req.UpdatedAt = ts
			EnrichRequestComputedFields(req, ts)
			return fromStatus, stageIdx, target, map[string]any{
				"stage_id":   st.StageID,
				"stage_name": st.Name,
				"from_user":  actor,
				"to_user":    target,
			}, nil
		}

		// Record vote (approve | reject | return).
		st.Votes = append(st.Votes, StageVote{
			Approver: actor,
			Decision: action,
			Comment:  strings.TrimSpace(in.Comment),
			ActedAt:  ts,
		})

		switch action {
		case ActionReject:
			doneAt := ts
			st.Status = StageRejected
			st.CompletedAt = &doneAt
			for i := req.CurrentStageIndex + 1; i < len(req.Stages); i++ {
				req.Stages[i].Status = StageCancelled
			}
			req.Status = StatusRejected
			req.CompletedAt = &doneAt
			req.UpdatedAt = ts
			EnrichRequestComputedFields(req, ts)
			return fromStatus, stageIdx, "", map[string]any{
				"stage_id":   st.StageID,
				"stage_name": st.Name,
			}, nil

		case ActionReturn:
			doneAt := ts
			st.Status = StageReturned
			st.CompletedAt = &doneAt
			req.Status = StatusReturned
			req.UpdatedAt = ts
			EnrichRequestComputedFields(req, ts)
			return fromStatus, stageIdx, req.Applicant, map[string]any{
				"stage_id":   st.StageID,
				"stage_name": st.Name,
			}, nil

		case ActionApprove:
			stageCompleted := false
			switch st.Mode {
			case ModeAny:
				stageCompleted = true
			case ModeSerial, ModeAll:
				approvedCount := 0
				for _, v := range st.Votes {
					if v.Decision == ActionApprove {
						approvedCount++
					}
				}
				stageCompleted = approvedCount >= len(st.Approvers)
			}

			details := map[string]any{
				"stage_id":        st.StageID,
				"stage_name":      st.Name,
				"stage_mode":      st.Mode,
				"stage_completed": stageCompleted,
			}
			if stageCompleted {
				doneAt := ts
				st.Status = StageApproved
				st.CompletedAt = &doneAt
				if req.CurrentStageIndex+1 < len(req.Stages) {
					req.CurrentStageIndex++
					next := &req.Stages[req.CurrentStageIndex]
					startCopy := ts
					due := ts.Add(time.Duration(next.SLAHours) * time.Hour)
					next.Status = StageActive
					next.StartedAt = &startCopy
					next.DueAt = &due
					details["next_stage_id"] = next.StageID
					details["next_stage_name"] = next.Name
				} else {
					req.Status = StatusApproved
					req.CompletedAt = &doneAt
				}
			}
			req.UpdatedAt = ts
			EnrichRequestComputedFields(req, ts)
			return fromStatus, stageIdx, "", details, nil
		}

	case ActionCancel:
		if req.Status != StatusPending && req.Status != StatusReturned {
			return "", stageIdx, "", nil, fmt.Errorf("%w: only pending or returned requests can be cancelled", ErrInvalidTransition)
		}
		if !strings.EqualFold(actor, req.Applicant) {
			return "", stageIdx, "", nil, fmt.Errorf("%w: only the applicant can withdraw a request", ErrForbidden)
		}
		doneAt := ts
		for i := range req.Stages {
			if req.Stages[i].Status == StageActive || req.Stages[i].Status == StageWaiting {
				req.Stages[i].Status = StageCancelled
				if req.Stages[i].CompletedAt == nil {
					req.Stages[i].CompletedAt = &doneAt
				}
			}
		}
		req.Status = StatusCancelled
		req.CompletedAt = &doneAt
		req.UpdatedAt = ts
		EnrichRequestComputedFields(req, ts)
		return fromStatus, stageIdx, "", map[string]any{"withdrawn_by": actor}, nil

	case ActionRemind:
		if req.Status != StatusPending {
			return "", stageIdx, "", nil, fmt.Errorf("%w: only pending requests can be reminded", ErrInvalidTransition)
		}
		if req.CurrentStageIndex < 0 || req.CurrentStageIndex >= len(req.Stages) {
			return "", stageIdx, "", nil, fmt.Errorf("%w: invalid current stage index", ErrInvalidTransition)
		}
		st := &req.Stages[req.CurrentStageIndex]
		remAt := ts
		st.ReminderCount++
		st.LastRemindedAt = &remAt
		req.UpdatedAt = ts
		EnrichRequestComputedFields(req, ts)
		return fromStatus, stageIdx, strings.Join(req.PendingApprovers, ","), map[string]any{
			"stage_id":       st.StageID,
			"stage_name":     st.Name,
			"reminder_count": st.ReminderCount,
			"sla_overdue":    req.SLAOverdue,
		}, nil

	case ActionResubmit:
		if req.Status != StatusReturned {
			return "", stageIdx, "", nil, fmt.Errorf("%w: only returned requests can be resubmitted", ErrInvalidTransition)
		}
		if !strings.EqualFold(actor, req.Applicant) {
			return "", stageIdx, "", nil, fmt.Errorf("%w: only the applicant can resubmit a returned request", ErrForbidden)
		}
		if tpl == nil {
			return "", stageIdx, "", nil, ErrTemplateNotFound
		}
		if t := strings.TrimSpace(in.Title); t != "" {
			req.Title = t
		}
		if d := strings.TrimSpace(in.Department); d != "" {
			req.Department = d
		}
		if in.AmountCents != nil {
			if *in.AmountCents < 0 {
				return "", stageIdx, "", nil, fmt.Errorf("%w: amount_cents cannot be negative", ErrInvalidInput)
			}
			req.AmountCents = *in.AmountCents
		}
		if in.MarginBps != nil {
			v := *in.MarginBps
			req.MarginBps = &v
		}
		if u := strings.ToLower(strings.TrimSpace(in.Urgency)); u != "" {
			req.Urgency = normalizeUrgency(u)
		}
		if s := strings.TrimSpace(in.Summary); s != "" {
			req.Summary = s
		}
		if in.FormData != nil {
			req.FormData = cloneMap(in.FormData)
		}
		if in.Attachments != nil {
			req.Attachments = dedupNonEmpty(in.Attachments)
		}

		stages, ccUsers, err := BuildStageInstances(*tpl, EvalContext{
			AmountCents: req.AmountCents,
			MarginBps:   req.MarginBps,
			Category:    req.Category,
			Department:  req.Department,
			Urgency:     req.Urgency,
		}, ts)
		if err != nil {
			return "", stageIdx, "", nil, err
		}
		req.Stages = stages
		req.CCUsers = ccUsers
		req.CurrentStageIndex = 0
		req.Status = StatusPending
		req.CompletedAt = nil
		req.Revision++
		req.UpdatedAt = ts
		EnrichRequestComputedFields(req, ts)
		return fromStatus, 0, "", map[string]any{
			"revision":     req.Revision,
			"stage_count":  len(stages),
			"amount_cents": req.AmountCents,
		}, nil

	default:
		return "", stageIdx, "", nil, fmt.Errorf("%w: unsupported action %q", ErrInvalidInput, in.Action)
	}
	return "", stageIdx, "", nil, fmt.Errorf("%w: unhandled action %q", ErrInvalidInput, in.Action)
}

// ComputeAuditEntryHash computes the deterministic SHA-256 hex digest for an audit entry.
func ComputeAuditEntryHash(e AuditEntry) string {
	type canonicalAuditPayload struct {
		Seq        int64  `json:"seq"`
		EntryID    string `json:"entry_id"`
		RequestID  string `json:"request_id"`
		RequestNo  string `json:"request_no"`
		Actor      string `json:"actor"`
		Action     string `json:"action"`
		StageIndex int    `json:"stage_index"`
		FromStatus string `json:"from_status"`
		ToStatus   string `json:"to_status"`
		TargetUser string `json:"target_user"`
		Comment    string `json:"comment"`
		Details    string `json:"details"`
		CreatedAt  string `json:"created_at"`
		PrevHash   string `json:"prev_hash"`
	}
	detBytes, _ := json.Marshal(canonicalizeJSONMap(e.Details))
	payload := canonicalAuditPayload{
		Seq:        e.Seq,
		EntryID:    e.EntryID,
		RequestID:  e.RequestID,
		RequestNo:  e.RequestNo,
		Actor:      e.Actor,
		Action:     e.Action,
		StageIndex: e.StageIndex,
		FromStatus: e.FromStatus,
		ToStatus:   e.ToStatus,
		TargetUser: e.TargetUser,
		Comment:    e.Comment,
		Details:    string(detBytes),
		CreatedAt:  e.CreatedAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano),
		PrevHash:   e.PrevHash,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// VerifyAuditChain cryptographically validates an ordered sequence of AuditEntry records
// starting from AuditGenesisPrevHash. Any mutation, deletion, insertion, or reorder is detected.
func VerifyAuditChain(entries []AuditEntry) AuditVerification {
	if len(entries) == 0 {
		return AuditVerification{
			Verified:       true,
			TotalEntries:   0,
			CheckedEntries: 0,
			HeadHash:       AuditGenesisPrevHash,
			Message:        "审计链为空，状态正常",
		}
	}
	expectedPrev := AuditGenesisPrevHash
	for i, e := range entries {
		if e.PrevHash != expectedPrev {
			return AuditVerification{
				Verified:       false,
				TotalEntries:   len(entries),
				CheckedEntries: i,
				BrokenAtSeq:    e.Seq,
				ExpectedHash:   expectedPrev,
				ActualHash:     e.PrevHash,
				HeadHash:       entries[len(entries)-1].EntryHash,
				Message:        fmt.Sprintf("审计链在第 %d 条记录发生前序哈希断裂", e.Seq),
			}
		}
		recomputed := ComputeAuditEntryHash(e)
		if recomputed != e.EntryHash {
			return AuditVerification{
				Verified:       false,
				TotalEntries:   len(entries),
				CheckedEntries: i,
				BrokenAtSeq:    e.Seq,
				ExpectedHash:   recomputed,
				ActualHash:     e.EntryHash,
				HeadHash:       entries[len(entries)-1].EntryHash,
				Message:        fmt.Sprintf("审计链在第 %d 条记录检测到内容篡改", e.Seq),
			}
		}
		expectedPrev = e.EntryHash
	}
	return AuditVerification{
		Verified:       true,
		TotalEntries:   len(entries),
		CheckedEntries: len(entries),
		HeadHash:       entries[len(entries)-1].EntryHash,
		Message:        fmt.Sprintf("共校验 %d 条审计记录，SHA-256 哈希链完整无篡改", len(entries)),
	}
}

func canonicalizeJSONMap(m map[string]any) map[string]any {
	if len(m) == 0 {
		return map[string]any{}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]any, len(m))
	for _, k := range keys {
		out[k] = normalizeJSONValue(m[k])
	}
	return out
}

func normalizeJSONValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return canonicalizeJSONMap(x)
	case []any:
		cp := make([]any, len(x))
		for i := range x {
			cp[i] = normalizeJSONValue(x[i])
		}
		return cp
	case json.Number:
		if iv, err := x.Int64(); err == nil {
			return iv
		}
		if fv, err := x.Float64(); err == nil {
			return fv
		}
		return x.String()
	case float64:
		// Normalize integral float64 (e.g. from JSONB roundtrip) to int64 so PG/mem hashes match identically.
		if x == float64(int64(x)) {
			return int64(x)
		}
		return x
	default:
		return v
	}
}

func dedupNonEmpty(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		v := strings.TrimSpace(raw)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func containsFold(list []string, target string) bool {
	return slices.ContainsFunc(list, func(s string) bool {
		return strings.EqualFold(strings.TrimSpace(s), strings.TrimSpace(target))
	})
}

func normalizeUrgency(u string) string {
	switch strings.ToLower(strings.TrimSpace(u)) {
	case UrgencyHigh:
		return UrgencyHigh
	case UrgencyUrgent:
		return UrgencyUrgent
	default:
		return UrgencyNormal
	}
}

func sanitizeSlugID(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := strings.Trim(b.String(), "_-")
	if s == "" {
		return "custom"
	}
	return s
}

func cloneMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return map[string]any{}
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}
