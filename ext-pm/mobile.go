package main

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

const (
	pmMobileMaxItems      = 10
	pmMobileMaxMilestones = 15
)

type pmToneIRDocument struct {
	SchemaVersion string         `json:"schema_version"`
	Title         string         `json:"title,omitempty"`
	Description   string         `json:"description,omitempty"`
	Root          *pmToneIRBlock `json:"root,omitempty"`
}

type pmToneIRBlock struct {
	ID          string           `json:"id"`
	Type        string           `json:"type"`
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description,omitempty"`
	Binding     map[string]any   `json:"binding,omitempty"`
	Items       []map[string]any `json:"items,omitempty"`
	Columns     []pmToneIRColumn `json:"columns,omitempty"`
	Rows        [][]any          `json:"rows,omitempty"`
	Chart       *pmToneIRChart   `json:"chart,omitempty"`
	Action      map[string]any   `json:"action,omitempty"`
	Props       map[string]any   `json:"props,omitempty"`
	Children    []*pmToneIRBlock `json:"children,omitempty"`
}

type pmToneIRColumn struct {
	FieldKey string `json:"field_key"`
	Label    string `json:"label"`
}

type pmToneIRChart struct {
	ChartType string               `json:"chart_type"`
	Data      []pmToneIRChartPoint `json:"data"`
}

type pmToneIRChartPoint struct {
	Label string  `json:"label"`
	Value float64 `json:"value"`
}

var (
	rePMUnsafeScheme = regexp.MustCompile(`(?i)\b(javascript|vbscript)\s*:`)
	rePMUnsafeData   = regexp.MustCompile(`(?i)\bdata\s*:\s*(text/html|image/svg\+xml|application/xhtml\+xml)`)
	rePMUnsafeEvent  = regexp.MustCompile(`(?i)(^|[\s"'` + "`" + `</;])on([a-z]{2,24})\s*=`)
	rePMUnsafeAttr   = regexp.MustCompile(`(?i)\b(srcdoc\s*=|expression\s*\()`)
)

func sanitizePMToneIRText(raw string, maxRunes int) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' || r == ' ' {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		if unicode.IsControl(r) || r == '<' || r == '>' {
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	clean := strings.TrimSpace(b.String())
	clean = rePMUnsafeScheme.ReplaceAllString(clean, "[blocked]:")
	clean = rePMUnsafeData.ReplaceAllString(clean, "[blocked]")
	clean = rePMUnsafeEvent.ReplaceAllString(clean, "${1}on_${2}:")
	clean = rePMUnsafeAttr.ReplaceAllString(clean, "[blocked]")
	if extsdk.HasUnsafeToneIRPayload(clean) {
		clean = "[sanitized]"
	}
	if maxRunes > 0 {
		runes := []rune(clean)
		if len(runes) > maxRunes {
			if maxRunes <= 1 {
				return string(runes[:maxRunes])
			}
			return string(runes[:maxRunes-1]) + "…"
		}
	}
	return clean
}

func requirePMMobilePrincipal(p extsdk.Principal, requestedSpace string) error {
	if strings.TrimSpace(p.UserID) == "" && !p.IsPublicChannelPrincipal() {
		return ErrForbidden
	}
	if len(p.Scopes) > 0 && !p.HasScope("space:read") && !p.HasScope("pm:read") && !p.HasScope("read") && !p.HasScope("*") {
		return ErrForbidden
	}
	if strings.TrimSpace(requestedSpace) != "" && !hasSpaceAccess(p, requestedSpace) {
		return ErrForbidden
	}
	return nil
}

func requestedPMSpace(q url.Values) string {
	if s := strings.TrimSpace(q.Get("space_id")); s != "" {
		return s
	}
	return strings.TrimSpace(q.Get("space_slug"))
}

// handleMobileSummary serves GET /mobile/summary (host proxy: /api/v1/ext/routes/ext-pm/mobile/summary)
// returning a live RBAC-filtered L1 `tone.blocks/v1` summary card for mobile clients.
func (p *Plugin) handleMobileSummary(ctx context.Context, principal extsdk.Principal, q url.Values) wireclient.HTTPInvokeResult {
	spaceID := requestedPMSpace(q)
	boardID := strings.TrimSpace(q.Get("board_id"))
	if err := requirePMMobilePrincipal(principal, spaceID); err != nil {
		return errorJSONResponse(err)
	}

	var boards []Board
	if boardID != "" {
		b, err := p.service.GetBoard(ctx, principal, boardID)
		if err != nil {
			return errorJSONResponse(err)
		}
		if spaceID != "" && b.SpaceID != spaceID {
			return errorJSONResponse(ErrForbidden)
		}
		boards = []Board{*b}
	} else {
		var err error
		boards, err = p.service.ListBoards(ctx, principal, spaceID)
		if err != nil {
			return errorJSONResponse(err)
		}
	}

	items, err := p.service.ListWorkItems(ctx, principal, WorkItemFilter{
		SpaceID: spaceID,
		BoardID: boardID,
	})
	if err != nil {
		return errorJSONResponse(err)
	}

	boardNameByID := make(map[string]string, len(boards))
	activeBoards := 0
	for _, b := range boards {
		boardNameByID[b.ID] = sanitizePMToneIRText(b.Name, 48)
		if b.Status == "active" || b.Status == "planned" {
			activeBoards++
		}
	}

	inProgressCount := 0
	blockedCount := 0
	doneCount := 0
	todoCount := 0
	activeItems := make([]WorkItem, 0, len(items))
	for _, it := range items {
		switch it.StatusCategory {
		case StatusInProgress, StatusInReview:
			inProgressCount++
			activeItems = append(activeItems, it)
		case StatusBlocked:
			blockedCount++
			activeItems = append(activeItems, it)
		case StatusDone:
			doneCount++
		case StatusTodo, StatusBacklog:
			todoCount++
			activeItems = append(activeItems, it)
		}
	}
	completionPct := 0
	if len(items) > 0 {
		completionPct = int(math.Round(float64(doneCount) / float64(len(items)) * 100))
	}

	children := []*pmToneIRBlock{
		{
			ID:    "pm_summary_metrics",
			Type:  "MetricStrip",
			Title: "项目与任务概览",
			Binding: map[string]any{
				"ontology_uri": "ontology://pm/pm_work_item",
				"metrics": []map[string]any{
					{"field_key": "fld_board_count", "aggregate": "count", "label": "活跃项目板"},
					{"field_key": "fld_in_progress_count", "aggregate": "count", "label": "进行中任务"},
					{"field_key": "fld_blocked_count", "aggregate": "count", "label": "阻塞项"},
					{"field_key": "fld_completion_pct", "aggregate": "avg", "label": "整体完成率"},
				},
			},
			Items: []map[string]any{
				{"field_key": "fld_board_count", "label": "活跃项目板", "value": strconv.Itoa(activeBoards)},
				{"field_key": "fld_in_progress_count", "label": "进行中任务", "value": strconv.Itoa(inProgressCount)},
				{"field_key": "fld_blocked_count", "label": "阻塞项", "value": strconv.Itoa(blockedCount)},
				{"field_key": "fld_completion_pct", "label": "整体完成率", "value": fmt.Sprintf("%d%%", completionPct)},
			},
		},
	}

	if len(items) > 0 {
		children = append(children, &pmToneIRBlock{
			ID:    "pm_status_breakdown",
			Type:  "ChartBlock",
			Title: "任务状态分布",
			Chart: &pmToneIRChart{
				ChartType: "BreakdownBar",
				Data: []pmToneIRChartPoint{
					{Label: "已完成", Value: float64(doneCount)},
					{Label: "进行中", Value: float64(inProgressCount)},
					{Label: "阻塞", Value: float64(blockedCount)},
					{Label: "待开始", Value: float64(todoCount)},
				},
			},
			Binding: map[string]any{
				"x_field_key": "fld_status_category",
				"y_field_key": "fld_item_count",
			},
		})
	}

	if len(boards) == 0 && len(items) == 0 {
		children = append(children, &pmToneIRBlock{
			ID:    "pm_empty_state",
			Type:  "PropertyDrawer",
			Title: "暂无可见项目板或任务",
			Items: []map[string]any{
				{"field_key": "fld_empty_hint", "label": "当前状态", "value": "当前权限范围内还没有已创建的项目板或工作项"},
				{"field_key": "fld_desktop_tip", "label": "完整操作", "value": "可在 Web 端或桌面端创建项目板、迭代周期、甘特图与里程碑"},
			},
		})
	} else if len(activeItems) > 0 {
		sort.SliceStable(activeItems, func(i, j int) bool {
			bi := activeItems[i].StatusCategory == StatusBlocked
			bj := activeItems[j].StatusCategory == StatusBlocked
			if bi != bj {
				return bi
			}
			pi := priorityRank(activeItems[i].Priority)
			pj := priorityRank(activeItems[j].Priority)
			if pi != pj {
				return pi < pj
			}
			return activeItems[i].UpdatedAt.After(activeItems[j].UpdatedAt)
		})
		limit := len(activeItems)
		if limit > pmMobileMaxItems {
			limit = pmMobileMaxItems
		}
		rows := make([][]any, 0, limit)
		for _, it := range activeItems[:limit] {
			title := sanitizePMToneIRText(it.Title, 80)
			if it.ItemKey != "" {
				title = sanitizePMToneIRText(it.ItemKey+" "+it.Title, 80)
			}
			due := sanitizePMToneIRText(it.DueDate, 20)
			if due == "" {
				due = "未排期"
			}
			rows = append(rows, []any{
				title,
				translatePMStatus(it.StatusCategory),
				sanitizePMToneIRText(it.Priority, 8),
				due,
			})
		}
		children = append(children, &pmToneIRBlock{
			ID:    "pm_active_items_grid",
			Type:  "DataGridBlock",
			Title: "重点推进与阻塞任务",
			Binding: map[string]any{
				"ontology_uri": "ontology://pm/pm_work_item",
				"source":       "ontology://pm/pm_work_item",
				"field_keys":   []string{"fld_item_title", "fld_status_category", "fld_priority", "fld_due_date"},
			},
			Columns: []pmToneIRColumn{
				{FieldKey: "fld_item_title", Label: "工作项"},
				{FieldKey: "fld_status_category", Label: "状态"},
				{FieldKey: "fld_priority", Label: "优先级"},
				{FieldKey: "fld_due_date", Label: "截止日期"},
			},
			Rows: rows,
		})
	} else {
		rows := make([][]any, 0, len(boards))
		for _, b := range boards {
			if len(rows) >= pmMobileMaxItems {
				break
			}
			rows = append(rows, []any{
				sanitizePMToneIRText(b.Name, 80),
				sanitizePMToneIRText(b.KeyPrefix, 16),
				translatePMBoardStatus(b.Status),
				fmt.Sprintf("%.0f%%", b.ProgressPct),
			})
		}
		children = append(children, &pmToneIRBlock{
			ID:    "pm_boards_grid",
			Type:  "DataGridBlock",
			Title: "项目板概览",
			Binding: map[string]any{
				"ontology_uri": "ontology://pm/pm_board",
				"source":       "ontology://pm/pm_board",
				"field_keys":   []string{"fld_board_name", "fld_key_prefix", "fld_board_status", "fld_progress_pct"},
			},
			Columns: []pmToneIRColumn{
				{FieldKey: "fld_board_name", Label: "项目板"},
				{FieldKey: "fld_key_prefix", Label: "代号"},
				{FieldKey: "fld_board_status", Label: "状态"},
				{FieldKey: "fld_progress_pct", Label: "进度"},
			},
			Rows: rows,
		})
	}

	children = append(children, &pmToneIRBlock{
		ID:    "pm_open_milestones_action",
		Type:  "RunAgentButton",
		Title: "查看里程碑时间轴",
		Action: map[string]any{
			"target": fmt.Sprintf("/api/v1/ext/routes/%s/mobile/milestones", p.cfg.Slug),
			"params": map[string]any{
				"space_id": sanitizePMToneIRText(spaceID, 64),
				"board_id": sanitizePMToneIRText(boardID, 64),
			},
		},
	})

	desc := "展示当前权限范围内项目板健康度、进行中与阻塞任务摘要。"
	return wireclient.JSONResponse(http.StatusOK, pmToneIRDocument{
		SchemaVersion: extsdk.ToneBlocksSchemaVersionV1,
		Title:         "项目管理",
		Description:   desc,
		Root: &pmToneIRBlock{
			ID:          "ext_pm_mobile_summary",
			Type:        "AppPage",
			Title:       "项目管理概览",
			Description: desc,
			Children:    children,
		},
	})
}

// handleMobileMilestones serves GET /mobile/milestones (host proxy: /api/v1/ext/routes/ext-pm/mobile/milestones)
// returning a live RBAC-filtered `tone.blocks/v1` milestones timeline document for L1 mobile rendering.
func (p *Plugin) handleMobileMilestones(ctx context.Context, principal extsdk.Principal, q url.Values) wireclient.HTTPInvokeResult {
	spaceID := requestedPMSpace(q)
	boardID := strings.TrimSpace(q.Get("board_id"))
	if err := requirePMMobilePrincipal(principal, spaceID); err != nil {
		return errorJSONResponse(err)
	}

	var boards []Board
	if boardID != "" {
		b, err := p.service.GetBoard(ctx, principal, boardID)
		if err != nil {
			return errorJSONResponse(err)
		}
		if spaceID != "" && b.SpaceID != spaceID {
			return errorJSONResponse(ErrForbidden)
		}
		boards = []Board{*b}
	} else {
		var err error
		boards, err = p.service.ListBoards(ctx, principal, spaceID)
		if err != nil {
			return errorJSONResponse(err)
		}
	}

	type milestoneRow struct {
		Milestone
		BoardName string
	}
	var all []milestoneRow
	for _, b := range boards {
		msList, err := p.service.ListMilestones(ctx, principal, b.ID)
		if err != nil {
			continue
		}
		bName := sanitizePMToneIRText(b.Name, 48)
		for _, m := range msList {
			if m.DeletedAt != nil {
				continue
			}
			all = append(all, milestoneRow{Milestone: m, BoardName: bName})
		}
	}

	sort.SliceStable(all, func(i, j int) bool {
		di := strings.TrimSpace(all[i].TargetDate)
		dj := strings.TrimSpace(all[j].TargetDate)
		if di == "" && dj != "" {
			return false
		}
		if di != "" && dj == "" {
			return true
		}
		if di != dj {
			return di < dj
		}
		return all[i].Title < all[j].Title
	})

	onTrackCount := 0
	atRiskCount := 0
	achievedCount := 0
	var firstRiskMilestone *milestoneRow
	for i := range all {
		switch all[i].Status {
		case "on_track", "planned":
			onTrackCount++
		case "at_risk", "delayed":
			atRiskCount++
			if firstRiskMilestone == nil {
				firstRiskMilestone = &all[i]
			}
		case "achieved":
			achievedCount++
		}
	}

	children := []*pmToneIRBlock{
		{
			ID:    "pm_milestones_metrics",
			Type:  "MetricStrip",
			Title: "里程碑健康度",
			Binding: map[string]any{
				"ontology_uri": "ontology://pm/pm_milestone",
				"metrics": []map[string]any{
					{"field_key": "fld_milestone_total", "aggregate": "count", "label": "里程碑总数"},
					{"field_key": "fld_milestone_on_track", "aggregate": "count", "label": "按期推进"},
					{"field_key": "fld_milestone_at_risk", "aggregate": "count", "label": "风险 / 延期"},
					{"field_key": "fld_milestone_achieved", "aggregate": "count", "label": "已达成"},
				},
			},
			Items: []map[string]any{
				{"field_key": "fld_milestone_total", "label": "里程碑总数", "value": strconv.Itoa(len(all))},
				{"field_key": "fld_milestone_on_track", "label": "按期推进", "value": strconv.Itoa(onTrackCount)},
				{"field_key": "fld_milestone_at_risk", "label": "风险 / 延期", "value": strconv.Itoa(atRiskCount)},
				{"field_key": "fld_milestone_achieved", "label": "已达成", "value": strconv.Itoa(achievedCount)},
			},
		},
	}

	if len(all) == 0 {
		children = append(children, &pmToneIRBlock{
			ID:    "pm_milestones_empty_state",
			Type:  "PropertyDrawer",
			Title: "暂无里程碑节点",
			Items: []map[string]any{
				{"field_key": "fld_empty_hint", "label": "当前状态", "value": "当前可见项目板尚未设定里程碑节点"},
				{"field_key": "fld_desktop_tip", "label": "完整操作", "value": "可在项目管理工作台为关键交付节点创建里程碑并绑定任务"},
			},
		})
	} else {
		limit := len(all)
		if limit > pmMobileMaxMilestones {
			limit = pmMobileMaxMilestones
		}
		chartPoints := make([]pmToneIRChartPoint, 0, limit)
		rows := make([][]any, 0, limit)
		for _, mr := range all[:limit] {
			title := sanitizePMToneIRText(mr.Title, 80)
			if title == "" {
				title = "未命名里程碑"
			}
			targetDate := sanitizePMToneIRText(mr.TargetDate, 20)
			if targetDate == "" {
				targetDate = "待定"
			}
			pct := math.Round(mr.ProgressPct)
			rows = append(rows, []any{
				title,
				mr.BoardName,
				targetDate,
				translatePMMilestoneStatus(mr.Status),
				fmt.Sprintf("%.0f%%", pct),
			})
			if len(chartPoints) < 8 {
				chartPoints = append(chartPoints, pmToneIRChartPoint{
					Label: sanitizePMToneIRText(mr.Title, 24),
					Value: pct,
				})
			}
		}

		children = append(children,
			&pmToneIRBlock{
				ID:    "pm_milestones_progress_chart",
				Type:  "ChartBlock",
				Title: "里程碑达成进度 (%)",
				Chart: &pmToneIRChart{
					ChartType: "Bar",
					Data:      chartPoints,
				},
				Binding: map[string]any{
					"x_field_key": "fld_milestone_title",
					"y_field_key": "fld_progress_pct",
				},
			},
			&pmToneIRBlock{
				ID:    "pm_milestones_timeline_grid",
				Type:  "DataGridBlock",
				Title: "里程碑时间轴明细",
				Binding: map[string]any{
					"ontology_uri": "ontology://pm/pm_milestone",
					"source":       "ontology://pm/pm_milestone",
					"field_keys":   []string{"fld_milestone_title", "fld_board_name", "fld_target_date", "fld_milestone_status", "fld_progress_pct"},
				},
				Columns: []pmToneIRColumn{
					{FieldKey: "fld_milestone_title", Label: "里程碑"},
					{FieldKey: "fld_board_name", Label: "所属项目板"},
					{FieldKey: "fld_target_date", Label: "目标日期"},
					{FieldKey: "fld_milestone_status", Label: "状态"},
					{FieldKey: "fld_progress_pct", Label: "完成度"},
				},
				Rows: rows,
			},
		)
	}

	if firstRiskMilestone != nil {
		children = append(children, &pmToneIRBlock{
			ID:    "pm_reschedule_risk_milestone",
			Type:  "RunAgentButton",
			Title: "发起风险里程碑调期审批",
			Action: map[string]any{
				"action_uri":     "action://pm/reschedule_milestone",
				"target":         "action://pm/reschedule_milestone",
				"context_fields": []string{"fld_milestone_title", "fld_target_date", "fld_milestone_status"},
				"params": map[string]any{
					"milestone":       firstRiskMilestone.ID,
					"new_target_date": sanitizePMToneIRText(firstRiskMilestone.TargetDate, 20),
					"reason":          "移动端风险里程碑调期申请",
				},
			},
		})
	} else {
		children = append(children, &pmToneIRBlock{
			ID:    "pm_milestones_refresh_action",
			Type:  "RunAgentButton",
			Title: "刷新里程碑时间轴",
			Action: map[string]any{
				"target": fmt.Sprintf("/api/v1/ext/routes/%s/mobile/milestones", p.cfg.Slug),
				"params": map[string]any{
					"space_id": sanitizePMToneIRText(spaceID, 64),
					"board_id": sanitizePMToneIRText(boardID, 64),
				},
			},
		})
	}

	desc := "实时追踪当前权限范围内各项目板的里程碑交付节奏与风险状态。"
	return wireclient.JSONResponse(http.StatusOK, pmToneIRDocument{
		SchemaVersion: extsdk.ToneBlocksSchemaVersionV1,
		Title:         "里程碑时间轴",
		Description:   desc,
		Root: &pmToneIRBlock{
			ID:          "ext_pm_mobile_milestones",
			Type:        "AppPage",
			Title:       "里程碑时间轴",
			Description: desc,
			Children:    children,
		},
	})
}

func priorityRank(p string) int {
	switch strings.ToUpper(strings.TrimSpace(p)) {
	case PriorityP0:
		return 0
	case PriorityP1:
		return 1
	case PriorityP2:
		return 2
	case PriorityP3:
		return 3
	default:
		return 4
	}
}

func translatePMStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case StatusBacklog:
		return "待规划"
	case StatusTodo:
		return "待开始"
	case StatusInProgress:
		return "进行中"
	case StatusInReview:
		return "评审中"
	case StatusBlocked:
		return "已阻塞"
	case StatusDone:
		return "已完成"
	case StatusCancelled:
		return "已取消"
	default:
		return "进行中"
	}
}

func translatePMBoardStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "planned":
		return "规划中"
	case "active":
		return "进行中"
	case "on_hold":
		return "已挂起"
	case "completed":
		return "已完成"
	case "cancelled":
		return "已取消"
	default:
		return "进行中"
	}
}

func translatePMMilestoneStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "planned":
		return "计划中"
	case "on_track":
		return "按期推进"
	case "at_risk":
		return "存在风险"
	case "delayed":
		return "已延期"
	case "achieved":
		return "已达成"
	case "cancelled":
		return "已取消"
	default:
		return "计划中"
	}
}
