package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

// EngineConfig controls risk thresholds and guardrails in HandoverEngine.
type EngineConfig struct {
	HighValueThresholdCents int64
	MaxAssetsPerPlan        int
	MaxPlaybookTodos        int
	Now                     func() time.Time
}

func (c EngineConfig) normalized() EngineConfig {
	if c.HighValueThresholdCents <= 0 {
		c.HighValueThresholdCents = defaultHighValueThresholdCents
	}
	if c.MaxAssetsPerPlan <= 0 {
		c.MaxAssetsPerPlan = defaultMaxAssetsPerPlan
	}
	if c.MaxPlaybookTodos <= 0 {
		c.MaxPlaybookTodos = defaultMaxPlaybookTodos
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// HandoverConfigPatch allows admin runtime updates to engine guardrails via POST /config.
type HandoverConfigPatch struct {
	HighValueThresholdCents *int64 `json:"high_value_threshold_cents,omitempty"`
	MaxAssetsPerPlan        *int   `json:"max_assets_per_plan,omitempty"`
	MaxPlaybookTodos        *int   `json:"max_playbook_todos,omitempty"`
}

// HandoverEngine implements dry-run planning, atomic execution, one-click rollback,
// hash-chained audit reporting, and customer handover playbook compilation.
type HandoverEngine struct {
	store HandoverStorage
	mu    sync.RWMutex
	cfg   EngineConfig
	wire  *wireclient.Client
}

// SetWireClient attaches a live Wire v2 host client for bidirectional `host.ontology.{query,mutate}` calls.
func (e *HandoverEngine) SetWireClient(c *wireclient.Client) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.wire = c
}

func (e *HandoverEngine) wireClient() *wireclient.Client {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.wire
}

// NewHandoverEngine constructs a HandoverEngine over store with normalized guardrails.
func NewHandoverEngine(store HandoverStorage, cfg EngineConfig) *HandoverEngine {
	return &HandoverEngine{
		store: store,
		cfg:   cfg.normalized(),
	}
}

func (e *HandoverEngine) snapshotConfig() EngineConfig {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.cfg
}

// UpdateConfig validates and atomically updates runtime guardrails.
func (e *HandoverEngine) UpdateConfig(patch HandoverConfigPatch) (EngineConfig, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	next := e.cfg
	if patch.HighValueThresholdCents != nil {
		if *patch.HighValueThresholdCents < 100 || *patch.HighValueThresholdCents > 100_000_000_000 {
			return EngineConfig{}, fmt.Errorf("%w: high_value_threshold_cents must be between 100 and 100000000000", ErrInvalidInput)
		}
		next.HighValueThresholdCents = *patch.HighValueThresholdCents
	}
	if patch.MaxAssetsPerPlan != nil {
		if *patch.MaxAssetsPerPlan < 10 || *patch.MaxAssetsPerPlan > 50000 {
			return EngineConfig{}, fmt.Errorf("%w: max_assets_per_plan must be between 10 and 50000", ErrInvalidInput)
		}
		next.MaxAssetsPerPlan = *patch.MaxAssetsPerPlan
	}
	if patch.MaxPlaybookTodos != nil {
		if *patch.MaxPlaybookTodos < 1 || *patch.MaxPlaybookTodos > 50 {
			return EngineConfig{}, fmt.Errorf("%w: max_playbook_todos must be between 1 and 50", ErrInvalidInput)
		}
		next.MaxPlaybookTodos = *patch.MaxPlaybookTodos
	}
	e.cfg = next
	return next, nil
}

// CreatePlan inventories all assets for a departing/transferring employee, runs
// comprehensive risk detection, and persists a dry-run handover plan without
// mutating live asset ownership.
func (e *HandoverEngine) CreatePlan(ctx context.Context, req CreatePlanRequest) (*HandoverPlan, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	cfg := e.snapshotConfig()
	fromEmp := normalizeEmployee(req.FromEmployee)
	toEmp := normalizeEmployee(req.ToEmployee)

	if fromEmp.ID == "" {
		return nil, fmt.Errorf("%w: from_employee.id is required", ErrInvalidInput)
	}
	createdBy := strings.TrimSpace(req.CreatedBy)
	if createdBy == "" {
		createdBy = "system"
	}

	assetsInput := req.Assets
	ontologyDiscovered := 0
	if len(assetsInput) == 0 || req.DiscoverFromOntology {
		discovered, connected, _ := e.discoverOntologyAssets(ctx, scope, fromEmp.ID, createdBy)
		if connected && len(discovered) > 0 {
			seen := make(map[string]struct{}, len(assetsInput))
			for _, a := range assetsInput {
				seen[strings.TrimSpace(a.ID)] = struct{}{}
			}
			for _, d := range discovered {
				if _, dup := seen[d.ID]; !dup {
					assetsInput = append(assetsInput, d)
					seen[d.ID] = struct{}{}
					ontologyDiscovered++
				}
			}
		}
	}
	if len(assetsInput) == 0 {
		return nil, fmt.Errorf("%w: assets list must not be empty", ErrInvalidInput)
	}
	if len(assetsInput) > cfg.MaxAssetsPerPlan {
		return nil, fmt.Errorf("%w: assets count %d exceeds max_assets_per_plan (%d)", ErrInvalidInput, len(assetsInput), cfg.MaxAssetsPerPlan)
	}

	ht := req.HandoverType
	if ht == "" {
		ht = HandoverTypeOffboarding
	}
	if ht != HandoverTypeOffboarding && ht != HandoverTypeTransfer {
		return nil, fmt.Errorf("%w: unsupported handover_type %q (expected offboarding or transfer)", ErrInvalidInput, ht)
	}

	now := cfg.Now().UTC()

	planID := strings.TrimSpace(req.PlanID)
	if planID == "" {
		planID = newPrefixedID("hdp")
	}

	risks := make([]RiskFinding, 0)
	if toEmp.ID != "" && strings.EqualFold(fromEmp.ID, toEmp.ID) {
		risks = append(risks, RiskFinding{
			Code:       "SAME_EMPLOYEE",
			Severity:   SeverityBlocker,
			Message:    fmt.Sprintf("离职/转岗人（%s）与接任人（%s）为同一人，无法执行交接。", fromEmp.displayName(), toEmp.displayName()),
			Suggestion: "请重新选择其他同事作为接任人后再生成预演计划。",
		})
	}
	if fromEmp.Department != "" && toEmp.Department != "" && !strings.EqualFold(fromEmp.Department, toEmp.Department) {
		risks = append(risks, RiskFinding{
			Code:       "CROSS_DEPARTMENT_TRANSFER",
			Severity:   SeverityInfo,
			Message:    fmt.Sprintf("本次交接涉及跨部门移交：%s → %s。", fromEmp.Department, toEmp.Department),
			Suggestion: "请确认接收部门主管已同步知悉客户与审批权限变化。",
		})
	}

	normalizedAssets := make([]AssetItem, 0, len(assetsInput))
	actions := make([]HandoverAction, 0, len(assetsInput))
	countsByType := make(map[string]int)
	amountByCurrency := make(map[string]int64)
	seenAssetIDs := make(map[string]int, len(assetsInput))
	overdueCount := 0
	highValueCount := 0

	for i, raw := range assetsInput {
		item := normalizeAssetItem(raw, fromEmp.ID)
		if item.ID == "" {
			return nil, fmt.Errorf("%w: assets[%d].id is required", ErrInvalidInput, i)
		}
		if _, ok := validAssetTypes[item.Type]; !ok {
			return nil, fmt.Errorf("%w: assets[%d].type %q is not supported", ErrInvalidInput, i, item.Type)
		}
		if item.Title == "" {
			item.Title = fmt.Sprintf("%s-%s", validAssetTypes[item.Type], item.ID)
		}

		normalizedAssets = append(normalizedAssets, item)
		countsByType[string(item.Type)]++
		if item.AmountCents > 0 {
			amountByCurrency[item.Currency] += item.AmountCents
		}

		// Detect duplicate asset ownership in the same plan.
		seenAssetIDs[item.ID]++
		if seenAssetIDs[item.ID] == 2 {
			risks = append(risks, RiskFinding{
				Code:       "DUPLICATE_ASSET_ID",
				Severity:   SeverityBlocker,
				AssetID:    item.ID,
				AssetType:  item.Type,
				Message:    fmt.Sprintf("资产「%s」(%s) 在交接清单中重复出现，存在重复归属风险。", item.Title, item.ID),
				Suggestion: "请合并或删除重复条目，确保每条业务资产只归属一个明确接任人。",
			})
		}

		// Resolve effective recipient: item.AssigneeID > fallback_assignees[type] > toEmp.ID.
		recipient := strings.TrimSpace(item.AssigneeID)
		if recipient == "" && len(req.FallbackAssignees) > 0 {
			recipient = strings.TrimSpace(req.FallbackAssignees[item.Type])
		}
		if recipient == "" {
			recipient = toEmp.ID
		}

		isOverdue := item.OverdueDays > 0 || strings.EqualFold(item.Status, "overdue")
		if isOverdue {
			overdueCount++
		}
		isHighValue := item.AmountCents >= cfg.HighValueThresholdCents
		if isHighValue {
			highValueCount++
		}

		unassigned := recipient == ""
		sameAsDeparting := !unassigned && strings.EqualFold(recipient, fromEmp.ID)

		if unassigned {
			risks = append(risks, RiskFinding{
				Code:       "UNASSIGNED_ASSET",
				Severity:   SeverityBlocker,
				AssetID:    item.ID,
				AssetType:  item.Type,
				Message:    fmt.Sprintf("%s「%s」(%s) 尚未指定接任人，无人承接。", validAssetTypes[item.Type], item.Title, item.ID),
				Suggestion: "请为该资产指定具体接任人，或配置整体默认接任人/按类型兜底接任人。",
			})
		} else if sameAsDeparting && !(toEmp.ID != "" && strings.EqualFold(fromEmp.ID, toEmp.ID)) {
			risks = append(risks, RiskFinding{
				Code:       "SAME_EMPLOYEE",
				Severity:   SeverityBlocker,
				AssetID:    item.ID,
				AssetType:  item.Type,
				Message:    fmt.Sprintf("%s「%s」(%s) 指定的接任人与离职/转岗人相同（%s）。", validAssetTypes[item.Type], item.Title, item.ID, fromEmp.ID),
				Suggestion: "请为该资产更换其他接任人。",
			})
		}

		// High-value overdue order or receivable risk check.
		if (item.Type == AssetOrder || item.Type == AssetReceivable) && isOverdue && isHighValue {
			sev := SeverityWarning
			msg := fmt.Sprintf("高价值逾期%s「%s」金额 %s、已逾期 %d 天，交接后需第一时间优先跟进。",
				validAssetTypes[item.Type], item.Title, formatMoneyCents(item.AmountCents, item.Currency), item.OverdueDays)
			sugg := "建议在交接完成 24 小时内由主管与接任人联合联系客户确认回款或交付节点。"
			if unassigned || sameAsDeparting {
				sev = SeverityBlocker
				msg = fmt.Sprintf("高价值逾期%s「%s」（金额 %s，逾期 %d 天）当前无人承接，存在重大损失风险！",
					validAssetTypes[item.Type], item.Title, formatMoneyCents(item.AmountCents, item.Currency), item.OverdueDays)
				sugg = "必须立即指派资深骨干或主管承接该高危逾期资产后才能执行交接。"
			}
			risks = append(risks, RiskFinding{
				Code:       "HIGH_VALUE_OVERDUE_AT_RISK",
				Severity:   sev,
				AssetID:    item.ID,
				AssetType:  item.Type,
				Message:    msg,
				Suggestion: sugg,
			})
		} else if (item.Type == AssetOrder || item.Type == AssetReceivable) && isOverdue {
			risks = append(risks, RiskFinding{
				Code:       "OVERDUE_ASSET_ATTENTION",
				Severity:   SeverityWarning,
				AssetID:    item.ID,
				AssetType:  item.Type,
				Message:    fmt.Sprintf("逾期%s「%s」已逾期 %d 天（金额 %s），请纳入接任人首周重点待办。", validAssetTypes[item.Type], item.Title, item.OverdueDays, formatMoneyCents(item.AmountCents, item.Currency)),
				Suggestion: "生成《客户交接手册》时将自动置顶该逾期事项。",
			})
		}

		// Ownership mismatch warning: asset owner is not the departing employee.
		if !strings.EqualFold(item.OwnerID, fromEmp.ID) {
			risks = append(risks, RiskFinding{
				Code:       "OWNER_MISMATCH",
				Severity:   SeverityWarning,
				AssetID:    item.ID,
				AssetType:  item.Type,
				Message:    fmt.Sprintf("%s「%s」(%s) 当前归属人为 %s，与离职/转岗人 %s 不一致。", validAssetTypes[item.Type], item.Title, item.ID, item.OwnerID, fromEmp.ID),
				Suggestion: "请核实是否属于团队共管资产或误勾选了他人名下资产。",
			})
		}

		// Asset-type-specific operational reminders.
		switch item.Type {
		case AssetReconciliationPage:
			risks = append(risks, RiskFinding{
				Code:       "EXTERNAL_PAGE_EXPOSURE",
				Severity:   SeverityWarning,
				AssetID:    item.ID,
				AssetType:  item.Type,
				Message:    fmt.Sprintf("外部对账页「%s」将在交接时切换管理员，建议同步核查外部访问链接有效期。", item.Title),
				Suggestion: "交接完成后通知接任人复核外部对账页访问密码或到期时间，并通知客户新对接人。",
			})
		case AssetApproval:
			if strings.EqualFold(item.Status, "pending") || item.Status == "" {
				risks = append(risks, RiskFinding{
					Code:       "PENDING_APPROVAL_URGENT",
					Severity:   SeverityWarning,
					AssetID:    item.ID,
					AssetType:  item.Type,
					Message:    fmt.Sprintf("待办审批「%s」仍处于待处理状态，转交后需及时审批避免业务卡单。", item.Title),
					Suggestion: "交接后立即提醒接任人处理该待办审批。",
				})
			}
		case AssetAIAssistant:
			risks = append(risks, RiskFinding{
				Code:       "AI_ASSISTANT_PERMISSION_REVIEW",
				Severity:   SeverityInfo,
				AssetID:    item.ID,
				AssetType:  item.Type,
				Message:    fmt.Sprintf("名下 AI 助手「%s」将连同所属配置一并转交，建议复核其绑定的知识库与定时任务权限。", item.Title),
				Suggestion: "交接完成后由接任人确认 AI 助手的通知接收人与数据访问范围。",
			})
		}

		actions = append(actions, HandoverAction{
			AssetID:      item.ID,
			AssetType:    item.Type,
			Title:        item.Title,
			ActionKind:   actionKindForAsset(item.Type),
			FromOwnerID:  item.OwnerID,
			ToOwnerID:    recipient,
			CustomerID:   item.CustomerID,
			CustomerName: item.CustomerName,
			AmountCents:  item.AmountCents,
			Currency:     item.Currency,
			OverdueDays:  item.OverdueDays,
			DueDate:      item.DueDate,
			StatusBefore: item.Status,
			StatusAfter:  statusAfterHandover(item.Type, item.Status),
			Metadata:     cloneAnyMap(item.Metadata),
		})
	}

	// Deterministic risk sorting: blocker > warning > info, then asset_id, then code.
	sortRisks(risks)

	summary := PlanSummary{
		TotalAssets:           len(normalizedAssets),
		CountsByType:          countsByType,
		AmountCentsByCurrency: amountByCurrency,
		OverdueCount:          overdueCount,
		HighValueCount:        highValueCount,
	}
	for _, r := range risks {
		switch r.Severity {
		case SeverityBlocker:
			summary.BlockerCount++
		case SeverityWarning:
			summary.WarningCount++
		default:
			summary.InfoCount++
		}
	}
	summary.CanExecute = summary.BlockerCount == 0

	status := PlanStatusDraft
	if !summary.CanExecute {
		status = PlanStatusBlocked
	}

	planHash := canonicalSHA256(map[string]any{
		"handover_type": ht,
		"from_employee": fromEmp.ID,
		"to_employee":   toEmp.ID,
		"actions":       actions,
	})

	plan := &HandoverPlan{
		PlanID:        planID,
		HandoverType:  ht,
		Reason:        strings.TrimSpace(req.Reason),
		EffectiveDate: strings.TrimSpace(req.EffectiveDate),
		FromEmployee:  fromEmp,
		ToEmployee:    toEmp,
		CreatedBy:     createdBy,
		CreatedAt:     now,
		UpdatedAt:     now,
		Status:        status,
		PlanHash:      planHash,
		Summary:       summary,
		Assets:        normalizedAssets,
		Actions:       actions,
		Risks:         risks,
	}

	appendAuditEvent(plan, "plan.created", createdBy, now,
		fmt.Sprintf("创建交接预演计划：共盘点 %d 项资产（阻断项 %d，提醒项 %d）", summary.TotalAssets, summary.BlockerCount, summary.WarningCount),
		map[string]any{
			"plan_id":             plan.PlanID,
			"handover_type":       plan.HandoverType,
			"from_employee":       fromEmp.ID,
			"to_employee":         toEmp.ID,
			"total_assets":        summary.TotalAssets,
			"blocker_count":       summary.BlockerCount,
			"warning_count":       summary.WarningCount,
			"plan_hash":           planHash,
			"ontology_discovered": ontologyDiscovered,
		},
	)

	err = e.store.Mutate(ctx, scope, func(plans map[string]*HandoverPlan, assets map[string]*LiveAssetState) error {
		if _, exists := plans[plan.PlanID]; exists {
			return fmt.Errorf("%w: plan_id %q already exists", ErrInvalidInput, plan.PlanID)
		}
		plans[plan.PlanID] = deepClonePlan(plan)
		// Seed live asset state only if not already tracked (dry-run never mutates existing live ownership).
		for _, item := range normalizedAssets {
			if _, exists := assets[item.ID]; !exists {
				assets[item.ID] = &LiveAssetState{
					AssetID:        item.ID,
					AssetType:      item.Type,
					Title:          item.Title,
					CurrentOwnerID: item.OwnerID,
					Status:         item.Status,
					CustomerID:     item.CustomerID,
					CustomerName:   item.CustomerName,
					AmountCents:    item.AmountCents,
					Currency:       item.Currency,
					UpdatedAt:      now,
					Metadata:       cloneAnyMap(item.Metadata),
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return deepClonePlan(plan), nil
}

// ExecutePlan atomically executes a dry-run handover plan with idempotency,
// immutable pre-handover snapshots, live ownership updates, SHA-256 receipt, and audit chaining.
func (e *HandoverEngine) ExecutePlan(ctx context.Context, req ExecutePlanRequest) (*ExecutePlanResult, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	cfg := e.snapshotConfig()
	planID := strings.TrimSpace(req.PlanID)
	if planID == "" {
		return nil, fmt.Errorf("%w: plan_id is required", ErrInvalidInput)
	}
	executor := strings.TrimSpace(req.Executor)
	if executor == "" {
		executor = "system"
	}
	idemKey := strings.TrimSpace(req.IdempotencyKey)
	now := cfg.Now().UTC()

	var result *ExecutePlanResult
	err = e.store.Mutate(ctx, scope, func(plans map[string]*HandoverPlan, assets map[string]*LiveAssetState) error {
		plan, ok := plans[planID]
		if !ok {
			return fmt.Errorf("%w: %s", ErrPlanNotFound, planID)
		}

		// Idempotent replay handling when already executed.
		if plan.Status == PlanStatusExecuted && plan.Execution != nil {
			if idemKey != "" && plan.Execution.IdempotencyKey == idemKey {
				copied := deepClonePlan(plan)
				result = &ExecutePlanResult{
					PlanID:           copied.PlanID,
					Status:           copied.Status,
					IdempotentReplay: true,
					WarningCount:     copied.Summary.WarningCount,
					Execution:        copied.Execution,
				}
				return nil
			}
			return fmt.Errorf("%w (execution_id=%s, receipt=%s)", ErrPlanAlreadyExecuted, plan.Execution.ExecutionID, plan.Execution.ReceiptSHA256)
		}

		if plan.Status == PlanStatusRolledBack {
			return fmt.Errorf("%w: 请重新生成新的交接预演计划后再执行", ErrPlanAlreadyRolledBack)
		}
		if plan.Status == PlanStatusBlocked || !plan.Summary.CanExecute {
			return fmt.Errorf("%w: 存在 %d 个阻断风险项，请先修复后再执行", ErrPlanBlocked, plan.Summary.BlockerCount)
		}
		if exp := strings.TrimSpace(req.ExpectedPlanHash); exp != "" && exp != plan.PlanHash {
			return fmt.Errorf("%w: expected_plan_hash mismatch (got %s, plan has %s)", ErrInvalidInput, exp, plan.PlanHash)
		}
		if req.RequireWarningAck && plan.Summary.WarningCount > 0 && !req.AckWarnings {
			return fmt.Errorf("%w: 计划包含 %d 条提醒事项，请设置 acknowledge_warnings=true 确认后再执行", ErrInvalidInput, plan.Summary.WarningCount)
		}

		execID := newPrefixedID("hex")
		snapshots := make([]AssetSnapshot, 0, len(plan.Actions))
		changes := make([]AssetChangeRecord, 0, len(plan.Actions))

		// Phase 1: Capture immutable pre-handover snapshots before mutating anything.
		for _, act := range plan.Actions {
			curOwner := act.FromOwnerID
			curStatus := act.StatusBefore
			curMeta := cloneAnyMap(act.Metadata)
			if live, exists := assets[act.AssetID]; exists {
				curOwner = live.CurrentOwnerID
				curStatus = live.Status
				curMeta = cloneAnyMap(live.Metadata)
			}
			snapshots = append(snapshots, AssetSnapshot{
				AssetID:      act.AssetID,
				AssetType:    act.AssetType,
				Title:        act.Title,
				OwnerID:      curOwner,
				Status:       curStatus,
				CustomerID:   act.CustomerID,
				CustomerName: act.CustomerName,
				AmountCents:  act.AmountCents,
				Currency:     act.Currency,
				Metadata:     curMeta,
			})
		}

		// Phase 2: Apply ownership changes atomically across all assets.
		for i, act := range plan.Actions {
			snap := snapshots[i]
			newMeta := cloneAnyMap(snap.Metadata)
			if newMeta == nil {
				newMeta = make(map[string]any)
			}
			newMeta["last_handover_plan_id"] = plan.PlanID
			newMeta["last_handover_execution_id"] = execID
			newMeta["previous_owner_id"] = snap.OwnerID
			newMeta["handed_over_at"] = now.Format(time.RFC3339)

			assets[act.AssetID] = &LiveAssetState{
				AssetID:        act.AssetID,
				AssetType:      act.AssetType,
				Title:          act.Title,
				CurrentOwnerID: act.ToOwnerID,
				Status:         act.StatusAfter,
				CustomerID:     act.CustomerID,
				CustomerName:   act.CustomerName,
				AmountCents:    act.AmountCents,
				Currency:       act.Currency,
				LastPlanID:     plan.PlanID,
				UpdatedAt:      now,
				Metadata:       newMeta,
			}

			changes = append(changes, AssetChangeRecord{
				AssetID:      act.AssetID,
				AssetType:    act.AssetType,
				Title:        act.Title,
				ActionKind:   act.ActionKind,
				FromOwnerID:  snap.OwnerID,
				ToOwnerID:    act.ToOwnerID,
				BeforeStatus: snap.Status,
				AfterStatus:  act.StatusAfter,
				AppliedAt:    now,
			})
		}

		receipt := canonicalSHA256(map[string]any{
			"kind":            "handover.execute",
			"plan_id":         plan.PlanID,
			"execution_id":    execID,
			"from_employee":   plan.FromEmployee.ID,
			"to_employee":     plan.ToEmployee.ID,
			"executor":        executor,
			"executed_at":     now.Format(time.RFC3339Nano),
			"before_snapshot": snapshots,
			"changes":         changes,
		})

		execRec := &ExecutionRecord{
			ExecutionID:      execID,
			PlanID:           plan.PlanID,
			IdempotencyKey:   idemKey,
			Executor:         executor,
			Note:             strings.TrimSpace(req.Note),
			ExecutedAt:       now,
			TransferredCount: len(changes),
			BeforeSnapshots:  snapshots,
			Changes:          changes,
			ReceiptSHA256:    receipt,
		}

		plan.Status = PlanStatusExecuted
		plan.Execution = execRec
		plan.UpdatedAt = now

		appendAuditEvent(plan, "handover.executed", executor, now,
			fmt.Sprintf("原子交接执行成功：共移交 %d 项资产（交接凭证 %s）", len(changes), receipt[:16]),
			map[string]any{
				"execution_id":      execID,
				"transferred_count": len(changes),
				"receipt_sha256":    receipt,
				"idempotency_key":   idemKey,
				"note":              strings.TrimSpace(req.Note),
			},
		)

		copied := deepClonePlan(plan)
		result = &ExecutePlanResult{
			PlanID:           copied.PlanID,
			Status:           copied.Status,
			IdempotentReplay: false,
			WarningCount:     copied.Summary.WarningCount,
			Execution:        copied.Execution,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Propagate cross-plugin ownership mutations over Wire v2 `host.ontology.mutate` when a live host is attached.
	if result != nil && !result.IdempotentReplay && result.Execution != nil && len(result.Execution.Changes) > 0 {
		snapMeta := make(map[string]map[string]any, len(result.Execution.BeforeSnapshots))
		for _, s := range result.Execution.BeforeSnapshots {
			snapMeta[s.AssetID] = s.Metadata
		}
		targets := make([]ontologyMutationTarget, 0, len(result.Execution.Changes))
		for _, ch := range result.Execution.Changes {
			targets = append(targets, ontologyMutationTarget{
				AssetID:     ch.AssetID,
				AssetType:   ch.AssetType,
				FromOwnerID: ch.FromOwnerID,
				ToOwnerID:   ch.ToOwnerID,
				AfterStatus: ch.AfterStatus,
				Metadata:    snapMeta[ch.AssetID],
			})
		}
		if audits, connected := e.mutateOntologyOwnership(ctx, scope, result.Execution.ExecutionID, idemKey, executor, targets); connected && len(audits) > 0 {
			appliedCount := 0
			for _, a := range audits {
				if a.Applied {
					appliedCount++
				}
			}
			_ = e.store.Mutate(ctx, scope, func(plans map[string]*HandoverPlan, _ map[string]*LiveAssetState) error {
				pl, ok := plans[planID]
				if !ok || pl.Execution == nil {
					return nil
				}
				pl.Execution.OntologyMutations = audits
				appendAuditEvent(pl, "handover.ontology_mutated", executor, cfg.Now().UTC(),
					fmt.Sprintf("已同步跨插件 Ontology 归属变更：%d/%d 项成功", appliedCount, len(audits)),
					map[string]any{
						"execution_id":  pl.Execution.ExecutionID,
						"applied_count": appliedCount,
						"total_count":   len(audits),
					},
				)
				result.Execution = deepClonePlan(pl).Execution
				return nil
			})
		}
	}
	return result, nil
}

// RollbackPlan atomically restores every asset in an executed handover plan back
// to its exact immutable pre-handover snapshot while preserving full audit history.
func (e *HandoverEngine) RollbackPlan(ctx context.Context, req RollbackPlanRequest) (*RollbackPlanResult, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	cfg := e.snapshotConfig()
	planID := strings.TrimSpace(req.PlanID)
	if planID == "" {
		return nil, fmt.Errorf("%w: plan_id is required", ErrInvalidInput)
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		return nil, fmt.Errorf("%w: reason is required for rollback auditability", ErrInvalidInput)
	}
	operator := strings.TrimSpace(req.Operator)
	if operator == "" {
		operator = "system"
	}
	idemKey := strings.TrimSpace(req.IdempotencyKey)
	now := cfg.Now().UTC()

	var result *RollbackPlanResult
	err = e.store.Mutate(ctx, scope, func(plans map[string]*HandoverPlan, assets map[string]*LiveAssetState) error {
		plan, ok := plans[planID]
		if !ok {
			return fmt.Errorf("%w: %s", ErrPlanNotFound, planID)
		}

		if plan.Status == PlanStatusRolledBack && plan.Rollback != nil {
			if idemKey != "" && plan.Rollback.IdempotencyKey == idemKey {
				copied := deepClonePlan(plan)
				result = &RollbackPlanResult{
					PlanID:           copied.PlanID,
					Status:           copied.Status,
					IdempotentReplay: true,
					Rollback:         copied.Rollback,
				}
				return nil
			}
			return fmt.Errorf("%w (rollback_id=%s, receipt=%s)", ErrPlanAlreadyRolledBack, plan.Rollback.RollbackID, plan.Rollback.ReceiptSHA256)
		}

		if plan.Status != PlanStatusExecuted || plan.Execution == nil {
			return fmt.Errorf("%w: current status is %q", ErrPlanNotExecuted, plan.Status)
		}

		rbID := newPrefixedID("hrb")
		restoredChanges := make([]AssetChangeRecord, 0, len(plan.Execution.BeforeSnapshots))

		for _, snap := range plan.Execution.BeforeSnapshots {
			prevOwner := ""
			prevStatus := ""
			if live, exists := assets[snap.AssetID]; exists {
				prevOwner = live.CurrentOwnerID
				prevStatus = live.Status
			}
			assets[snap.AssetID] = &LiveAssetState{
				AssetID:        snap.AssetID,
				AssetType:      snap.AssetType,
				Title:          snap.Title,
				CurrentOwnerID: snap.OwnerID,
				Status:         snap.Status,
				CustomerID:     snap.CustomerID,
				CustomerName:   snap.CustomerName,
				AmountCents:    snap.AmountCents,
				Currency:       snap.Currency,
				LastPlanID:     plan.PlanID,
				UpdatedAt:      now,
				Metadata:       cloneAnyMap(snap.Metadata),
			}
			restoredChanges = append(restoredChanges, AssetChangeRecord{
				AssetID:      snap.AssetID,
				AssetType:    snap.AssetType,
				Title:        snap.Title,
				ActionKind:   "rollback_restore",
				FromOwnerID:  prevOwner,
				ToOwnerID:    snap.OwnerID,
				BeforeStatus: prevStatus,
				AfterStatus:  snap.Status,
				AppliedAt:    now,
			})
		}

		receipt := canonicalSHA256(map[string]any{
			"kind":             "handover.rollback",
			"plan_id":          plan.PlanID,
			"execution_id":     plan.Execution.ExecutionID,
			"rollback_id":      rbID,
			"operator":         operator,
			"reason":           reason,
			"rolled_back_at":   now.Format(time.RFC3339Nano),
			"restored_changes": restoredChanges,
		})

		rbRec := &RollbackRecord{
			RollbackID:      rbID,
			PlanID:          plan.PlanID,
			ExecutionID:     plan.Execution.ExecutionID,
			IdempotencyKey:  idemKey,
			Operator:        operator,
			Reason:          reason,
			RolledBackAt:    now,
			RestoredCount:   len(restoredChanges),
			RestoredChanges: restoredChanges,
			ReceiptSHA256:   receipt,
		}

		plan.Status = PlanStatusRolledBack
		plan.Rollback = rbRec
		plan.UpdatedAt = now

		appendAuditEvent(plan, "handover.rolled_back", operator, now,
			fmt.Sprintf("已一键原子回滚 %d 项资产至交接前状态（原因：%s，回滚凭证 %s）", len(restoredChanges), reason, receipt[:16]),
			map[string]any{
				"rollback_id":    rbID,
				"execution_id":   plan.Execution.ExecutionID,
				"restored_count": len(restoredChanges),
				"reason":         reason,
				"receipt_sha256": receipt,
			},
		)

		copied := deepClonePlan(plan)
		result = &RollbackPlanResult{
			PlanID:           copied.PlanID,
			Status:           copied.Status,
			IdempotentReplay: false,
			Rollback:         copied.Rollback,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Propagate cross-plugin ownership restoration over Wire v2 `host.ontology.mutate` when a live host is attached.
	if result != nil && !result.IdempotentReplay && result.Rollback != nil && len(result.Rollback.RestoredChanges) > 0 {
		var snapMeta map[string]map[string]any
		if pl, ok := e.store.GetPlan(ctx, scope, planID); ok && pl.Execution != nil {
			snapMeta = make(map[string]map[string]any, len(pl.Execution.BeforeSnapshots))
			for _, s := range pl.Execution.BeforeSnapshots {
				snapMeta[s.AssetID] = s.Metadata
			}
		}
		targets := make([]ontologyMutationTarget, 0, len(result.Rollback.RestoredChanges))
		for _, ch := range result.Rollback.RestoredChanges {
			targets = append(targets, ontologyMutationTarget{
				AssetID:     ch.AssetID,
				AssetType:   ch.AssetType,
				FromOwnerID: ch.FromOwnerID,
				ToOwnerID:   ch.ToOwnerID,
				AfterStatus: ch.AfterStatus,
				Metadata:    snapMeta[ch.AssetID],
			})
		}
		if audits, connected := e.mutateOntologyOwnership(ctx, scope, result.Rollback.RollbackID, idemKey, operator, targets); connected && len(audits) > 0 {
			appliedCount := 0
			for _, a := range audits {
				if a.Applied {
					appliedCount++
				}
			}
			_ = e.store.Mutate(ctx, scope, func(plans map[string]*HandoverPlan, _ map[string]*LiveAssetState) error {
				pl, ok := plans[planID]
				if !ok || pl.Rollback == nil {
					return nil
				}
				pl.Rollback.OntologyMutations = audits
				appendAuditEvent(pl, "handover.ontology_rolled_back", operator, cfg.Now().UTC(),
					fmt.Sprintf("已同步跨插件 Ontology 归属回滚：%d/%d 项成功", appliedCount, len(audits)),
					map[string]any{
						"rollback_id":   pl.Rollback.RollbackID,
						"applied_count": appliedCount,
						"total_count":   len(audits),
					},
				)
				result.Rollback = deepClonePlan(pl).Rollback
				return nil
			})
		}
	}
	return result, nil
}

// GetAuditReport retrieves a complete audit report (with hash-chain verification)
// for a single plan, or returns a summary list of all plans when plan_id is omitted.
func (e *HandoverEngine) GetAuditReport(ctx context.Context, req AuditReportRequest) (*AuditReportResult, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	planID := strings.TrimSpace(req.PlanID)
	if planID == "" {
		plans := e.store.ListPlans(ctx, scope)
		return &AuditReportResult{
			ChainValid:        true,
			ChainCheckMessage: fmt.Sprintf("共检索到 %d 份交接计划记录。", len(plans)),
			Plans:             plans,
		}, nil
	}

	plan, ok := e.store.GetPlan(ctx, scope, planID)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrPlanNotFound, planID)
	}

	verify := true
	if req.VerifyChain != nil {
		verify = *req.VerifyChain
	}

	chainValid := true
	chainMsg := "审计链未启用校验"
	if verify {
		chainValid, chainMsg = VerifyAuditChain(plan.AuditTrail)
	}

	liveStates := make([]LiveAssetState, 0, len(plan.Assets))
	seen := make(map[string]struct{}, len(plan.Assets))
	for _, a := range plan.Assets {
		if _, dup := seen[a.ID]; dup {
			continue
		}
		seen[a.ID] = struct{}{}
		if live, exists := e.store.GetAsset(ctx, scope, a.ID); exists {
			liveStates = append(liveStates, *live)
		}
	}

	hasPlaybook := plan.Playbook != nil
	playbookSHA := ""
	if hasPlaybook {
		playbookSHA = plan.Playbook.ContentSHA256
	}

	fromEmp := plan.FromEmployee
	toEmp := plan.ToEmployee
	summary := plan.Summary
	createdAt := plan.CreatedAt
	updatedAt := plan.UpdatedAt

	return &AuditReportResult{
		PlanID:            plan.PlanID,
		Status:            plan.Status,
		HandoverType:      plan.HandoverType,
		Reason:            plan.Reason,
		EffectiveDate:     plan.EffectiveDate,
		PlanHash:          plan.PlanHash,
		CreatedBy:         plan.CreatedBy,
		CreatedAt:         &createdAt,
		UpdatedAt:         &updatedAt,
		FromEmployee:      &fromEmp,
		ToEmployee:        &toEmp,
		Summary:           &summary,
		Assets:            plan.Assets,
		Actions:           plan.Actions,
		Risks:             plan.Risks,
		Execution:         plan.Execution,
		Rollback:          plan.Rollback,
		LiveAssetStates:   liveStates,
		AuditTrail:        plan.AuditTrail,
		ChainValid:        chainValid,
		ChainCheckMessage: chainMsg,
		HasPlaybook:       hasPlaybook,
		PlaybookSHA256:    playbookSHA,
		ReportMarkdown:    renderAuditReportMarkdown(plan, chainValid, chainMsg),
	}, nil
}

// VerifyAuditChain verifies the SHA-256 hash chain across all audit events in a plan.
func VerifyAuditChain(trail []AuditEvent) (bool, string) {
	if len(trail) == 0 {
		return false, "审计链为空"
	}
	prev := "genesis"
	for i, evt := range trail {
		if evt.Seq != i+1 {
			return false, fmt.Sprintf("第 %d 条审计记录序号异常（期望 %d，实际 %d）", i+1, i+1, evt.Seq)
		}
		if evt.PrevHash != prev {
			return false, fmt.Sprintf("第 %d 条审计记录前序哈希不匹配", evt.Seq)
		}
		expected := computeAuditEventHash(evt)
		if evt.EventHash != expected {
			return false, fmt.Sprintf("第 %d 条审计记录内容哈希校验失败（疑似被篡改）", evt.Seq)
		}
		prev = evt.EventHash
	}
	return true, fmt.Sprintf("审计链完整可信，共校验 %d 条不可变记录，全部通过 SHA-256 校验。", len(trail))
}

func appendAuditEvent(plan *HandoverPlan, eventType, actor string, ts time.Time, summary string, details map[string]any) {
	prevHash := "genesis"
	if n := len(plan.AuditTrail); n > 0 {
		prevHash = plan.AuditTrail[n-1].EventHash
	}
	evt := AuditEvent{
		Seq:       len(plan.AuditTrail) + 1,
		EventID:   newPrefixedID("evt"),
		EventType: eventType,
		Actor:     actor,
		Timestamp: ts.UTC(),
		Summary:   summary,
		Details:   cloneAnyMap(details),
		PrevHash:  prevHash,
	}
	evt.EventHash = computeAuditEventHash(evt)
	plan.AuditTrail = append(plan.AuditTrail, evt)
}

func computeAuditEventHash(evt AuditEvent) string {
	return canonicalSHA256(map[string]any{
		"seq":        evt.Seq,
		"event_id":   evt.EventID,
		"event_type": evt.EventType,
		"actor":      evt.Actor,
		"timestamp":  evt.Timestamp.UTC().Format(time.RFC3339Nano),
		"summary":    evt.Summary,
		"details":    evt.Details,
		"prev_hash":  evt.PrevHash,
	})
}

func renderAuditReportMarkdown(plan *HandoverPlan, chainValid bool, chainMsg string) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("# 员工交接审计报告（%s）\n\n", plan.PlanID))
	b.WriteString(fmt.Sprintf("- **交接类型**：%s\n", handoverTypeLabel(plan.HandoverType)))
	b.WriteString(fmt.Sprintf("- **当前状态**：%s\n", planStatusLabel(plan.Status)))
	b.WriteString(fmt.Sprintf("- **离职/转岗人**：%s\n", plan.FromEmployee.displayName()))
	b.WriteString(fmt.Sprintf("- **默认接任人**：%s\n", plan.ToEmployee.displayName()))
	b.WriteString(fmt.Sprintf("- **盘点资产总数**：%d 项（阻断 %d / 提醒 %d）\n", plan.Summary.TotalAssets, plan.Summary.BlockerCount, plan.Summary.WarningCount))
	if chainValid {
		b.WriteString(fmt.Sprintf("- **审计链完整性**：通过（%s）\n", chainMsg))
	} else {
		b.WriteString(fmt.Sprintf("- **审计链完整性**：异常（%s）\n", chainMsg))
	}

	if plan.Execution != nil {
		b.WriteString("\n## 执行记录\n\n")
		b.WriteString(fmt.Sprintf("- 执行编号：`%s`\n", plan.Execution.ExecutionID))
		b.WriteString(fmt.Sprintf("- 执行人：%s\n", plan.Execution.Executor))
		b.WriteString(fmt.Sprintf("- 执行时间：%s\n", plan.Execution.ExecutedAt.Format(time.RFC3339)))
		b.WriteString(fmt.Sprintf("- 移交资产数：%d 项\n", plan.Execution.TransferredCount))
		b.WriteString(fmt.Sprintf("- SHA-256 交接凭证：`%s`\n", plan.Execution.ReceiptSHA256))
	}

	if plan.Rollback != nil {
		b.WriteString("\n## 回滚记录\n\n")
		b.WriteString(fmt.Sprintf("- 回滚编号：`%s`\n", plan.Rollback.RollbackID))
		b.WriteString(fmt.Sprintf("- 操作人：%s\n", plan.Rollback.Operator))
		b.WriteString(fmt.Sprintf("- 回滚时间：%s\n", plan.Rollback.RolledBackAt.Format(time.RFC3339)))
		b.WriteString(fmt.Sprintf("- 回滚原因：%s\n", plan.Rollback.Reason))
		b.WriteString(fmt.Sprintf("- 恢复资产数：%d 项\n", plan.Rollback.RestoredCount))
		b.WriteString(fmt.Sprintf("- SHA-256 回滚凭证：`%s`\n", plan.Rollback.ReceiptSHA256))
	}

	b.WriteString("\n## 不可变审计时间线\n\n")
	for _, evt := range plan.AuditTrail {
		b.WriteString(fmt.Sprintf("%d. `[%s]` **%s**（操作人：%s）— %s\n",
			evt.Seq, evt.Timestamp.Format(time.RFC3339), evt.EventType, evt.Actor, evt.Summary))
	}
	return b.String()
}

func normalizeEmployee(e EmployeeInfo) EmployeeInfo {
	return EmployeeInfo{
		ID:         strings.TrimSpace(e.ID),
		Name:       strings.TrimSpace(e.Name),
		Email:      strings.TrimSpace(e.Email),
		Department: strings.TrimSpace(e.Department),
		Title:      strings.TrimSpace(e.Title),
		Status:     strings.TrimSpace(e.Status),
	}
}

func normalizeAssetItem(a AssetItem, defaultOwner string) AssetItem {
	out := AssetItem{
		ID:                   strings.TrimSpace(a.ID),
		Type:                 AssetType(strings.ToLower(strings.TrimSpace(string(a.Type)))),
		Title:                strings.TrimSpace(a.Title),
		OwnerID:              strings.TrimSpace(a.OwnerID),
		AssigneeID:           strings.TrimSpace(a.AssigneeID),
		CustomerID:           strings.TrimSpace(a.CustomerID),
		CustomerName:         strings.TrimSpace(a.CustomerName),
		Status:               strings.ToLower(strings.TrimSpace(a.Status)),
		AmountCents:          a.AmountCents,
		Currency:             normalizeCurrency(a.Currency),
		OverdueDays:          a.OverdueDays,
		DueDate:              strings.TrimSpace(a.DueDate),
		Priority:             strings.ToLower(strings.TrimSpace(a.Priority)),
		ExternalURL:          strings.TrimSpace(a.ExternalURL),
		ExternalAccessPolicy: strings.TrimSpace(a.ExternalAccessPolicy),
		Metadata:             cloneAnyMap(a.Metadata),
	}
	if out.OwnerID == "" {
		out.OwnerID = defaultOwner
	}
	if out.Status == "" {
		if out.Type == AssetApproval {
			out.Status = "pending"
		} else {
			out.Status = "active"
		}
	}
	if out.OverdueDays < 0 {
		out.OverdueDays = 0
	}
	return out
}

func actionKindForAsset(t AssetType) string {
	switch t {
	case AssetApproval:
		return "reassign_approver"
	case AssetReconciliationPage:
		return "transfer_portal_admin"
	case AssetAIAssistant:
		return "transfer_assistant_owner"
	default:
		return "transfer_owner"
	}
}

func statusAfterHandover(t AssetType, cur string) string {
	if cur == "" {
		if t == AssetApproval {
			return "pending"
		}
		return "active"
	}
	return cur
}

func sortRisks(risks []RiskFinding) {
	sevRank := func(s RiskSeverity) int {
		switch s {
		case SeverityBlocker:
			return 0
		case SeverityWarning:
			return 1
		default:
			return 2
		}
	}
	sort.SliceStable(risks, func(i, j int) bool {
		ri, rj := sevRank(risks[i].Severity), sevRank(risks[j].Severity)
		if ri != rj {
			return ri < rj
		}
		if risks[i].AssetID != risks[j].AssetID {
			return risks[i].AssetID < risks[j].AssetID
		}
		return risks[i].Code < risks[j].Code
	})
}

func handoverTypeLabel(t HandoverType) string {
	if t == HandoverTypeTransfer {
		return "内部转岗交接"
	}
	return "员工离职交接"
}

func planStatusLabel(s PlanStatus) string {
	switch s {
	case PlanStatusDraft:
		return "预演就绪（可执行）"
	case PlanStatusBlocked:
		return "存在阻断风险（待修复）"
	case PlanStatusExecuted:
		return "已完成原子交接"
	case PlanStatusRolledBack:
		return "已一键回滚至交接前状态"
	default:
		return string(s)
	}
}

func newPrefixedID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(b[:]))
}
