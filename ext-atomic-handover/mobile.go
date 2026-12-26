package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const handoverMobileMaxPlans = 8

// handleMobileSummary serves GET /mobile/summary (host proxy: /api/v1/ext/routes/ext-atomic-handover/mobile/summary)
// returning a live RBAC-gated, tenant-scoped `tone.blocks/v1` (default) or `tone.blocks/v2` (`?schema=v2`) mobile summary document.
func (p *Plugin) handleMobileSummary(ctx context.Context, principal extsdk.Principal, rawQuery string) wireclient.HTTPInvokeResult {
	if err := appstorekit.RequireReadAccess(principal); err != nil {
		return handoverAuthErrorResponse(err)
	}
	txCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if err != nil {
		return handoverAuthErrorResponse(err)
	}

	stats := p.store.Stats(txCtx, scope)
	plans := p.store.ListPlans(txCtx, scope)

	children := []*appstorekit.ToneIRBlock{
		{
			ID:    "handover_summary_metrics",
			Type:  "MetricStrip",
			Title: "交接计划总览",
			Binding: map[string]any{
				"ontology_uri": "ontology://atomic_handover/handover_plan",
				"metrics": []map[string]any{
					{"field_key": "fld_total_plans", "aggregate": "count", "label": "交接计划总数"},
					{"field_key": "fld_blocked_plans", "aggregate": "count", "label": "阻断待处理"},
					{"field_key": "fld_executed_plans", "aggregate": "count", "label": "已完成交接"},
					{"field_key": "fld_tracked_assets", "aggregate": "count", "label": "托管业务资产"},
				},
			},
			Items: []map[string]any{
				appstorekit.MetricItem("fld_total_plans", "交接计划总数", strconv.Itoa(stats.TotalPlans)),
				appstorekit.MetricItem("fld_blocked_plans", "阻断待处理", strconv.Itoa(stats.BlockedPlans)),
				appstorekit.MetricItem("fld_executed_plans", "已完成交接", strconv.Itoa(stats.ExecutedPlans)),
				appstorekit.MetricItem("fld_tracked_assets", "托管业务资产", strconv.Itoa(stats.TrackedAssets)),
			},
		},
	}

	if stats.TotalPlans > 0 {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "handover_status_breakdown",
			Type:  "ChartBlock",
			Title: "交接计划状态分布",
			Chart: &appstorekit.ToneIRChart{
				ChartType: "BreakdownBar",
				Data: []appstorekit.ToneIRChartPoint{
					{Label: "预演待执行", Value: float64(stats.DraftPlans)},
					{Label: "阻断待修复", Value: float64(stats.BlockedPlans)},
					{Label: "已完成交接", Value: float64(stats.ExecutedPlans)},
					{Label: "已原子回滚", Value: float64(stats.RolledBackPlans)},
				},
			},
			Binding: map[string]any{
				"x_field_key": "fld_plan_status",
				"y_field_key": "fld_plan_count",
			},
		})
	}

	if len(plans) == 0 {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "handover_empty_state",
			Type:  "PropertyDrawer",
			Title: "暂无员工交接计划",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_empty_hint", "当前状态", "当前空间尚未创建任何员工离职或转岗交接计划"),
				appstorekit.MetricItem("fld_desktop_tip", "完整操作", "可在 Web 端或桌面端盘点资产、执行一键原子交接并生成《客户交接手册》"),
			},
		})
	} else {
		limit := len(plans)
		if limit > handoverMobileMaxPlans {
			limit = handoverMobileMaxPlans
		}
		rows := make([][]any, 0, limit)
		for _, pl := range plans[:limit] {
			fromName := appstorekit.SanitizeToneIRText(pl.FromEmployee.displayName(), 48)
			toName := appstorekit.SanitizeToneIRText(pl.ToEmployee.displayName(), 48)
			if toName == "" {
				toName = "未指定接任人"
			}
			rows = append(rows, []any{
				appstorekit.SanitizeToneIRText(pl.PlanID, 40),
				fromName + " -> " + toName,
				appstorekit.SanitizeToneIRText(planStatusLabel(pl.Status), 24),
				strconv.Itoa(pl.TotalAssets),
				strconv.Itoa(pl.BlockerCount),
			})
		}
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "handover_recent_plans_grid",
			Type:  "DataGridBlock",
			Title: "近期交接计划列表",
			Binding: map[string]any{
				"ontology_uri": "ontology://atomic_handover/handover_plan",
				"source":       "ontology://atomic_handover/handover_plan",
				"field_keys":   []string{"fld_plan_id", "fld_handover_pair", "fld_plan_status", "fld_total_assets", "fld_blocker_count"},
			},
			Columns: []appstorekit.ToneIRColumn{
				{FieldKey: "fld_plan_id", Label: "计划编号"},
				{FieldKey: "fld_handover_pair", Label: "交接双方"},
				{FieldKey: "fld_plan_status", Label: "状态"},
				{FieldKey: "fld_total_assets", Label: "资产数"},
				{FieldKey: "fld_blocker_count", Label: "阻断项"},
			},
			Rows: rows,
		})
	}

	children = append(children, &appstorekit.ToneIRBlock{
		ID:    "handover_refresh_summary_action",
		Type:  "RunAgentButton",
		Title: "刷新交接计划摘要",
		Action: map[string]any{
			"target": fmt.Sprintf("/api/v1/ext/routes/%s/mobile/summary", p.cfg.Slug),
		},
	})

	doc := appstorekit.NewMobileSummaryDocument(
		"ext_atomic_handover_mobile_summary",
		"员工离职一键交接",
		"展示当前空间员工离职与转岗交接计划状态、阻断项与托管资产摘要。",
		children,
	)
	if appstorekit.IsToneIRV2(rawQuery) {
		v2Doc, err := appstorekit.UpgradeMobileSummaryToV2(
			doc,
			&extsdk.ToneDataQuery{
				Source:         "ontology://atomic_handover/handover_plan",
				Method:         "GET",
				FieldKeys:      []string{"fld_plan_id", "fld_plan_status", "fld_total_assets", "fld_blocker_count"},
				RefreshSeconds: 30,
			},
			"handover_v2_create_action",
			"创建员工交接预演计划",
			&extsdk.ToneActionSubmit{
				Target:         fmt.Sprintf("/api/v1/ext/routes/%s/plans", p.cfg.Slug),
				Method:         "POST",
				PayloadFields:  []string{"fld_from_employee_id", "fld_to_employee_id", "fld_reason"},
				ConfirmMessage: "确认发起员工资产交接预演计划？",
				RequiresHITL:   true,
			},
		)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": "failed to build tone.blocks/v2 summary"})
		}
		doc = v2Doc
	}
	return wireclient.JSONResponse(http.StatusOK, doc)
}
