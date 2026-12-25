package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

// ExternalMigrationItem describes one projected external issue to migrate into app_pm (Mode 4).
type ExternalMigrationItem struct {
	SourcePK          string         `json:"source_pk"`
	ExternalKey       string         `json:"external_key"`
	ExternalURL       string         `json:"external_url,omitempty"`
	ParentExternalKey string         `json:"parent_external_key,omitempty"`
	Title             string         `json:"title"`
	DescriptionMD     string         `json:"description_md,omitempty"`
	Kind              string         `json:"kind,omitempty"`
	StatusRaw         string         `json:"status_raw,omitempty"`
	StatusCategory    string         `json:"status_category,omitempty"`
	Priority          string         `json:"priority,omitempty"`
	AssigneeID        string         `json:"assignee_id,omitempty"`
	StartDate         string         `json:"start_date,omitempty"`
	DueDate           string         `json:"due_date,omitempty"`
	Labels            []string       `json:"labels,omitempty"`
	LinkedURIs        []string       `json:"linked_uris,omitempty"`
	SourceETag        string         `json:"source_etag,omitempty"`
	CustomFields      map[string]any `json:"custom_fields,omitempty"`
}

// ExternalMigrationDependency describes a blocking edge between external keys during Mode 4 migration.
type ExternalMigrationDependency struct {
	FromExternalKey string `json:"from_external_key"`
	ToExternalKey   string `json:"to_external_key"`
	Relation        string `json:"relation,omitempty"`
	LagDays         int    `json:"lag_days,omitempty"`
}

// ExternalMigrationRequest is the payload for `/migrate/dry-run` and `/migrate/commit`.
type ExternalMigrationRequest struct {
	BoardID      string                        `json:"board_id"`
	SourceSystem string                        `json:"source_system"` // e.g. "jira", "linear", "github", "feishu_project"
	Items        []ExternalMigrationItem       `json:"items"`
	Dependencies []ExternalMigrationDependency `json:"dependencies,omitempty"`
}

// ExternalMigrationIssue records a validation error or warning during Dry-Run.
type ExternalMigrationIssue struct {
	ExternalKey string `json:"external_key"`
	Severity    string `json:"severity"` // "error" | "warning"
	Code        string `json:"code"`
	Message     string `json:"message"`
}

// ExternalMigrationResult is returned by Dry-Run and Commit endpoints.
type ExternalMigrationResult struct {
	DryRun             bool                     `json:"dry_run"`
	BoardID            string                   `json:"board_id"`
	SourceSystem       string                   `json:"source_system"`
	MigratedSourceTag  string                   `json:"migrated_source_tag"`
	ReadyToCommit      bool                     `json:"ready_to_commit"`
	TotalItems         int                      `json:"total_items"`
	ToCreateCount      int                      `json:"to_create_count"`
	SkippedExisting    int                      `json:"skipped_existing"`
	CreatedItemIDs     []string                 `json:"created_item_ids,omitempty"`
	RedirectKeyMap     map[string]string        `json:"redirect_key_map,omitempty"` // old ExternalKey -> new ItemKey
	DependenciesLinked int                      `json:"dependencies_linked,omitempty"`
	Issues             []ExternalMigrationIssue `json:"issues"`
}

func normalizeExternalSourceSystem(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "migrated:")
	return s
}

func mapExternalStatusCategory(rawCat, rawStatus string) string {
	c := strings.ToLower(strings.TrimSpace(rawCat))
	if IsValidStatusCategory(c) {
		return c
	}
	s := strings.ToLower(strings.TrimSpace(rawStatus))
	switch {
	case strings.Contains(s, "block"), strings.Contains(s, "hold"), strings.Contains(s, "阻塞"):
		return StatusBlocked
	case strings.Contains(s, "review"), strings.Contains(s, "qa"), strings.Contains(s, "验收"), strings.Contains(s, "评审"):
		return StatusInReview
	case strings.Contains(s, "progress"), strings.Contains(s, "doing"), strings.Contains(s, "dev"), strings.Contains(s, "进行"):
		return StatusInProgress
	case strings.Contains(s, "done"), strings.Contains(s, "closed"), strings.Contains(s, "resolved"), strings.Contains(s, "完成"):
		return StatusDone
	case strings.Contains(s, "cancel"), strings.Contains(s, "wont"), strings.Contains(s, "取消"):
		return StatusCancelled
	case strings.Contains(s, "backlog"), strings.Contains(s, "triage"), strings.Contains(s, "待排"):
		return StatusBacklog
	default:
		return StatusTodo
	}
}

func mapExternalPriority(raw string) string {
	p := strings.ToUpper(strings.TrimSpace(raw))
	if IsValidPriority(p) {
		return p
	}
	switch strings.ToLower(p) {
	case "urgent", "highest", "critical", "blocker", "0":
		return PriorityP0
	case "high", "1":
		return PriorityP1
	case "medium", "normal", "2", "":
		return PriorityP2
	default:
		return PriorityP3
	}
}

func mapExternalKind(raw string) string {
	k := strings.ToLower(strings.TrimSpace(raw))
	if IsValidKind(k) {
		return k
	}
	switch k {
	case "issue", "feature":
		return KindStory
	case "defect", "incident":
		return KindBug
	case "sub-task", "sub_task":
		return KindSubtask
	default:
		return KindTask
	}
}

// DryRunExternalMigration validates Mode 4 migration items without mutating app_pm.
func (s *Service) DryRunExternalMigration(ctx context.Context, p extsdk.Principal, req ExternalMigrationRequest) (*ExternalMigrationResult, error) {
	board, err := s.requireBoardWrite(ctx, p, req.BoardID)
	if err != nil {
		return nil, err
	}
	src := normalizeExternalSourceSystem(req.SourceSystem)
	if src == "" {
		return nil, newAPIError(http.StatusBadRequest, "PM_INVALID_INPUT", "必须指定来源系统 source_system（如 jira/linear/github/feishu_project）")
	}
	res := &ExternalMigrationResult{
		DryRun:            true,
		BoardID:           board.ID,
		SourceSystem:      src,
		MigratedSourceTag: "migrated:" + src,
		TotalItems:        len(req.Items),
		Issues:            make([]ExternalMigrationIssue, 0),
	}

	seenKeys := make(map[string]bool, len(req.Items))
	errorCount := 0
	for _, it := range req.Items {
		extKey := strings.TrimSpace(it.ExternalKey)
		if extKey == "" {
			errorCount++
			res.Issues = append(res.Issues, ExternalMigrationIssue{
				ExternalKey: it.SourcePK,
				Severity:    "error",
				Code:        "MISSING_EXTERNAL_KEY",
				Message:     "缺少外部工单编号 external_key",
			})
			continue
		}
		if seenKeys[strings.ToUpper(extKey)] {
			errorCount++
			res.Issues = append(res.Issues, ExternalMigrationIssue{
				ExternalKey: extKey,
				Severity:    "error",
				Code:        "DUPLICATE_EXTERNAL_KEY",
				Message:     "迁移批次内存在重复的 external_key",
			})
			continue
		}
		seenKeys[strings.ToUpper(extKey)] = true

		if strings.TrimSpace(it.SourcePK) == "" {
			errorCount++
			res.Issues = append(res.Issues, ExternalMigrationIssue{
				ExternalKey: extKey,
				Severity:    "error",
				Code:        "MISSING_SOURCE_PK",
				Message:     "缺少不可变外部主键 source_pk",
			})
			continue
		}
		if strings.TrimSpace(it.Title) == "" {
			errorCount++
			res.Issues = append(res.Issues, ExternalMigrationIssue{
				ExternalKey: extKey,
				Severity:    "error",
				Code:        "MISSING_TITLE",
				Message:     "工作项标题不能为空",
			})
			continue
		}
		if err := validateFDBURIs(it.LinkedURIs); err != nil {
			errorCount++
			res.Issues = append(res.Issues, ExternalMigrationIssue{
				ExternalKey: extKey,
				Severity:    "error",
				Code:        "INVALID_LINKED_URI",
				Message:     err.Error(),
			})
			continue
		}
		if existing, err := s.store.ResolveExternalLink(ctx, board.OrgID, board.SpaceID, src, extKey); err == nil && existing != nil {
			res.SkippedExisting++
			res.Issues = append(res.Issues, ExternalMigrationIssue{
				ExternalKey: extKey,
				Severity:    "warning",
				Code:        "ALREADY_MIGRATED",
				Message:     fmt.Sprintf("已存在重定向映射，将跳过重复导入（target=%s）", existing.ItemID),
			})
			continue
		}
		res.ToCreateCount++
	}

	// Validate dependency graph for cycles before committing.
	simDeps := make([]Dependency, 0, len(req.Dependencies))
	for _, dep := range req.Dependencies {
		fromK := strings.ToUpper(strings.TrimSpace(dep.FromExternalKey))
		toK := strings.ToUpper(strings.TrimSpace(dep.ToExternalKey))
		rel := strings.TrimSpace(dep.Relation)
		if rel == "" {
			rel = RelationBlocks
		}
		if !seenKeys[fromK] || !seenKeys[toK] {
			res.Issues = append(res.Issues, ExternalMigrationIssue{
				ExternalKey: dep.FromExternalKey,
				Severity:    "warning",
				Code:        "UNRESOLVED_DEPENDENCY_ENDPOINT",
				Message:     fmt.Sprintf("依赖边 %s -> %s 端点未在本次导入集中，提交时将忽略", dep.FromExternalKey, dep.ToExternalKey),
			})
			continue
		}
		if rel == RelationBlocks && WouldCreateDependencyCycle(simDeps, fromK, toK) {
			errorCount++
			res.Issues = append(res.Issues, ExternalMigrationIssue{
				ExternalKey: dep.FromExternalKey,
				Severity:    "error",
				Code:        "DEPENDENCY_CYCLE_DETECTED",
				Message:     fmt.Sprintf("迁移依赖 %s -> %s 会形成闭环", dep.FromExternalKey, dep.ToExternalKey),
			})
			continue
		}
		simDeps = append(simDeps, Dependency{FromItemID: fromK, ToItemID: toK, Relation: rel})
	}

	res.ReadyToCommit = errorCount == 0
	return res, nil
}

// CommitExternalMigration atomically elevates external tracker records into native app_pm work items,
// preserving `migrated:<source_system>` lineage and creating old-key redirect indexes in pm_external_links.
func (s *Service) CommitExternalMigration(ctx context.Context, p extsdk.Principal, req ExternalMigrationRequest) (*ExternalMigrationResult, error) {
	dry, err := s.DryRunExternalMigration(ctx, p, req)
	if err != nil {
		return nil, err
	}
	if !dry.ReadyToCommit {
		return dry, newAPIError(http.StatusUnprocessableEntity, "PM_MIGRATION_VALIDATION_FAILED", "迁移预检存在错误，请先修正后再提交导入")
	}

	board, err := s.requireBoardWrite(ctx, p, req.BoardID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	src := dry.SourceSystem
	migratedTag := dry.MigratedSourceTag

	res := &ExternalMigrationResult{
		DryRun:            false,
		BoardID:           board.ID,
		SourceSystem:      src,
		MigratedSourceTag: migratedTag,
		ReadyToCommit:     true,
		TotalItems:        len(req.Items),
		SkippedExisting:   dry.SkippedExisting,
		CreatedItemIDs:    make([]string, 0, dry.ToCreateCount),
		RedirectKeyMap:    make(map[string]string, dry.ToCreateCount),
		Issues:            dry.Issues,
	}

	extKeyToItemID := make(map[string]string, len(req.Items))
	pendingParents := make(map[string]string)

	for i, raw := range req.Items {
		extKey := strings.TrimSpace(raw.ExternalKey)
		upperKey := strings.ToUpper(extKey)
		if existing, lErr := s.store.ResolveExternalLink(ctx, board.OrgID, board.SpaceID, src, extKey); lErr == nil && existing != nil {
			extKeyToItemID[upperKey] = existing.ItemID
			continue
		}
		num, itemKey, nErr := s.store.NextItemNumber(ctx, board.ID)
		if nErr != nil {
			return nil, nErr
		}
		statusCat := mapExternalStatusCategory(raw.StatusCategory, raw.StatusRaw)
		statusRaw := strings.TrimSpace(raw.StatusRaw)
		if statusRaw == "" {
			statusRaw = statusCat
		}
		syncedAt := now
		it := &WorkItem{
			ID:                newID("itm"),
			OrgID:             board.OrgID,
			SpaceID:           board.SpaceID,
			BoardID:           board.ID,
			ItemNumber:        num,
			ItemKey:           itemKey,
			Kind:              mapExternalKind(raw.Kind),
			Title:             strings.TrimSpace(raw.Title),
			DescriptionMD:     raw.DescriptionMD,
			StatusRaw:         statusRaw,
			StatusCategory:    statusCat,
			Priority:          mapExternalPriority(raw.Priority),
			AssigneeID:        strings.TrimSpace(raw.AssigneeID),
			ReporterID:        p.UserID,
			StartDate:         strings.TrimSpace(raw.StartDate),
			DueDate:           strings.TrimSpace(raw.DueDate),
			RankLex:           fmt.Sprintf("m%06d", i+1),
			Labels:            append([]string(nil), raw.Labels...),
			LinkedURIs:        append([]string(nil), raw.LinkedURIs...),
			CustomFields:      cloneAnyMap(raw.CustomFields),
			Visibility:        "internal",
			SourceSystem:      migratedTag,
			SourcePK:          strings.TrimSpace(raw.SourcePK),
			SourceETag:        strings.TrimSpace(raw.SourceETag),
			SyncMode:          "native",
			SyncedAt:          &syncedAt,
			ContextProjectURI: board.ContextProjectURI,
			Version:           1,
			CreatedBy:         p.UserID,
			UpdatedBy:         p.UserID,
			UpdatedByType:     "migration",
			CreatedAt:         now,
			UpdatedAt:         now,
		}
		if statusCat == StatusDone {
			t := now
			it.CompletedAt = &t
		}
		if err := s.store.CreateWorkItem(ctx, it); err != nil {
			return nil, err
		}
		extKeyToItemID[upperKey] = it.ID
		res.CreatedItemIDs = append(res.CreatedItemIDs, it.ID)
		res.RedirectKeyMap[extKey] = it.ItemKey
		res.ToCreateCount++
		if pk := strings.TrimSpace(raw.ParentExternalKey); pk != "" {
			pendingParents[it.ID] = strings.ToUpper(pk)
		}

		// Persist old-key redirect index in pm_external_links.
		link := &ExternalLink{
			ID:           newID("extl"),
			OrgID:        board.OrgID,
			SpaceID:      board.SpaceID,
			BoardID:      board.ID,
			ItemID:       it.ID,
			SourceSystem: src,
			SourcePK:     it.SourcePK,
			ExternalKey:  extKey,
			ExternalURL:  strings.TrimSpace(raw.ExternalURL),
			LinkKind:     "migrated_redirect",
			SourceETag:   it.SourceETag,
			Metadata: map[string]any{
				"migrated_source": migratedTag,
				"new_item_key":    it.ItemKey,
			},
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := s.store.UpsertExternalLink(ctx, link); err != nil {
			return nil, err
		}
	}

	// Second pass: bind migrated parent relationships.
	for childID, parentExtKey := range pendingParents {
		parentID, ok := extKeyToItemID[parentExtKey]
		if !ok || parentID == "" || parentID == childID {
			continue
		}
		child, gErr := s.store.GetWorkItem(ctx, childID)
		if gErr != nil {
			continue
		}
		child.ParentID = parentID
		child.UpdatedAt = now
		_ = s.store.UpdateWorkItem(ctx, child, child.Version)
	}

	// Third pass: materialize blocking/related dependencies.
	existingDeps, _ := s.store.ListDependencies(ctx, board.ID)
	for _, dep := range req.Dependencies {
		fromID := extKeyToItemID[strings.ToUpper(strings.TrimSpace(dep.FromExternalKey))]
		toID := extKeyToItemID[strings.ToUpper(strings.TrimSpace(dep.ToExternalKey))]
		if fromID == "" || toID == "" || fromID == toID {
			continue
		}
		rel := strings.TrimSpace(dep.Relation)
		if rel == "" {
			rel = RelationBlocks
		}
		if !IsValidRelation(rel) {
			continue
		}
		if rel == RelationBlocks && WouldCreateDependencyCycle(existingDeps, fromID, toID) {
			continue
		}
		d := &Dependency{
			ID:         newID("dep"),
			OrgID:      board.OrgID,
			SpaceID:    board.SpaceID,
			BoardID:    board.ID,
			FromItemID: fromID,
			ToItemID:   toID,
			Relation:   rel,
			LagDays:    dep.LagDays,
			CreatedBy:  p.UserID,
			CreatedAt:  now,
		}
		if err := s.store.CreateDependency(ctx, d); err == nil {
			existingDeps = append(existingDeps, *d)
			res.DependenciesLinked++
		}
	}

	_ = s.store.AppendActivity(ctx, &ActivityLog{
		OrgID:     board.OrgID,
		SpaceID:   board.SpaceID,
		BoardID:   board.ID,
		Action:    "migration.committed",
		ActorType: "user",
		ActorID:   p.UserID,
		AfterDiff: map[string]any{
			"source_system":       src,
			"migrated_source_tag": migratedTag,
			"created_count":       res.ToCreateCount,
			"redirect_key_map":    res.RedirectKeyMap,
		},
		CreatedAt: now,
	})
	_ = s.recomputeBoardProgress(ctx, board.ID)
	return res, nil
}
