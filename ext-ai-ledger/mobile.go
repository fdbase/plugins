package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const ledgerMobileMaxRows = 8

// handleMobileSummary serves GET /mobile/summary (host proxy: /api/v1/ext/routes/ext-ai-ledger/mobile/summary)
// returning a tenant-scoped, RBAC-checked, XSS-sanitized `tone.blocks/v1` summary card by default,
// or a validated `tone.blocks/v2` document with declarative `data_query` and `action_submit` when `?schema=v2` is requested.
func (p *Plugin) handleMobileSummary(ctx context.Context, principal extsdk.Principal, rawQuery string) wireclient.HTTPInvokeResult {
	if err := appstorekit.RequireReadAccess(principal); err != nil {
		return ledgerAuthErrorResponse(err)
	}
	tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if err != nil {
		return ledgerAuthErrorResponse(err)
	}

	q, _ := url.ParseQuery(rawQuery)
	period, err := ParsePeriodMonth(strings.TrimSpace(q.Get("period_month")), p.now)
	if err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	events, err := p.store.ListUsageByPeriod(tenantCtx, period)
	if err != nil {
		return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)})
	}
	budgets, err := p.store.ListBudgets(tenantCtx)
	if err != nil {
		return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": scrubSecrets(err.Error(), p.cfg.DatabaseURL, p.cfg.Token)})
	}
	settings := p.store.Settings(tenantCtx)
	sum := BuildSummary(period, events, budgets, settings, nil)
	bd := BuildBreakdown(period, "department", events, budgets, settings, nil, ledgerMobileMaxRows)

	children := []*appstorekit.ToneIRBlock{
		{
			ID:    "ledger_summary_metrics",
			Type:  "MetricStrip",
			Title: fmt.Sprintf("%s AI 花费与 ROI 总览", period),
			Items: []map[string]any{
				appstorekit.MetricItem("fld_total_cost", "本月 AI 花费", sum.TotalCostDisplay),
				appstorekit.MetricItem("fld_completed_tasks", "完成任务数", fmt.Sprintf("%d/%d", sum.CompletedTasks, sum.TotalTasks)),
				appstorekit.MetricItem("fld_saved_hours", "折算节省工时", sum.ROI.SavedHoursDisplay+"h"),
				appstorekit.MetricItem("fld_roi_multiple", "回本倍数", sum.ROI.ROIMultipleDisplay),
			},
		},
	}

	if len(bd.Rows) > 0 {
		chartData := make([]appstorekit.ToneIRChartPoint, 0, len(bd.Rows))
		rows := make([][]any, 0, len(bd.Rows))
		for _, r := range bd.Rows {
			deptName := appstorekit.SanitizeToneIRText(r.Key, 48)
			chartData = append(chartData, appstorekit.ToneIRChartPoint{
				Label: deptName,
				Value: float64(r.CostCents) / 100.0,
			})
			rows = append(rows, []any{
				deptName,
				appstorekit.SanitizeToneIRText(r.CostDisplay, 32),
				appstorekit.SanitizeToneIRText(r.SharePct, 16),
				appstorekit.SanitizeToneIRText(r.ROI.ROIMultipleDisplay, 16),
			})
		}
		children = append(children,
			&appstorekit.ToneIRBlock{
				ID:    "ledger_dept_chart",
				Type:  "ChartBlock",
				Title: "部门 AI 花费分布",
				Chart: &appstorekit.ToneIRChart{
					ChartType: "Bar",
					Data:      chartData,
				},
				Binding: map[string]any{
					"x_field_key": "fld_department",
					"y_field_key": "fld_cost",
				},
			},
			&appstorekit.ToneIRBlock{
				ID:    "ledger_dept_grid",
				Type:  "DataGridBlock",
				Title: "部门成本分摊与 ROI",
				Columns: []appstorekit.ToneIRColumn{
					{FieldKey: "fld_department", Label: "部门"},
					{FieldKey: "fld_cost", Label: "AI 花费"},
					{FieldKey: "fld_share", Label: "占比"},
					{FieldKey: "fld_roi", Label: "回本倍数"},
				},
				Rows: rows,
			},
		)
	} else {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "ledger_empty_state",
			Type:  "PropertyDrawer",
			Title: "本月暂无 AI 用量入账",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_empty_hint", "当前账期", period),
				appstorekit.MetricItem("fld_desktop_tip", "操作提示", "可在 Web 端录入用量、配置预算红线并导出财务分摊对账单"),
			},
		})
	}

	children = append(children, &appstorekit.ToneIRBlock{
		ID:    "ledger_refresh_action",
		Type:  "RunAgentButton",
		Title: "刷新本月 AI 账本摘要",
		Action: map[string]any{
			"target": fmt.Sprintf("/api/v1/ext/routes/%s/mobile/summary", p.cfg.Slug),
			"params": map[string]any{
				"period_month": period,
			},
		},
	})

	doc := appstorekit.NewMobileSummaryDocument(
		"ext_ai_ledger_mobile_summary",
		"AI 花费与工作账本",
		"展示当前空间当月 AI 真实花费、节省工时 ROI 与部门分摊摘要。",
		children,
	)
	if appstorekit.IsToneIRV2(rawQuery) {
		slug := strings.TrimSpace(p.cfg.Slug)
		if slug == "" {
			slug = "ext-ai-ledger"
		}
		summaryRoute := fmt.Sprintf("/api/v1/ext/routes/%s/summary", slug)
		usageRoute := fmt.Sprintf("/api/v1/ext/routes/%s/usage", slug)
		v2Doc, err := appstorekit.UpgradeMobileSummaryToV2(
			doc,
			&extsdk.ToneDataQuery{
				Source:         summaryRoute,
				Method:         "GET",
				Params:         map[string]any{"period_month": period},
				FieldKeys:      []string{"fld_total_cost", "fld_completed_tasks", "fld_saved_hours", "fld_roi_multiple"},
				RefreshSeconds: 60,
			},
			"ledger_usage_action_form",
			"记录 AI 用量入账",
			&extsdk.ToneActionSubmit{
				Target:         usageRoute,
				Method:         "POST",
				ConfirmMessage: "确认将该笔 AI 调用成本计入本月账本？",
				PayloadFields:  []string{"fld_department", "fld_model_name", "fld_input_tokens", "fld_output_tokens"},
				RefreshQueries: []string{summaryRoute},
			},
		)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": "failed to build tone.blocks/v2 summary"})
		}
		return wireclient.JSONResponse(http.StatusOK, v2Doc)
	}
	return wireclient.JSONResponse(http.StatusOK, doc)
}
