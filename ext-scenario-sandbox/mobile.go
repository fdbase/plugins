package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const sandboxMobileMaxItems = 8

// handleMobileSummary serves GET /mobile/summary (host proxy: /api/v1/ext/routes/ext-scenario-sandbox/mobile/summary)
// returning a tenant-scoped, RBAC-checked, XSS-sanitized `tone.blocks/v1` summary card by default,
// or a validated `tone.blocks/v2` document with declarative `data_query` and `action_submit` when `?schema=v2` is requested.
func (p *Plugin) handleMobileSummary(ctx context.Context, principal extsdk.Principal, rawQuery string) wireclient.HTTPInvokeResult {
	if err := appstorekit.RequireReadAccess(principal); err != nil {
		return sandboxAuthErrorResponse(err)
	}
	tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if err != nil {
		return sandboxAuthErrorResponse(err)
	}

	baselines := p.store.ListBaselines(tenantCtx, 50)
	snapshots := p.store.ListSnapshots(tenantCtx, "", sandboxMobileMaxItems)
	comparisons := p.store.ListComparisons(tenantCtx, 20)
	th := p.store.Thresholds(tenantCtx)

	greenCount, yellowCount, redCount := 0, 0, 0
	for _, s := range snapshots {
		switch s.VerdictColor {
		case "green":
			greenCount++
		case "yellow":
			yellowCount++
		case "red":
			redCount++
		}
	}

	children := []*appstorekit.ToneIRBlock{
		{
			ID:    "sandbox_summary_metrics",
			Type:  "MetricStrip",
			Title: "经营模拟沙盘概览",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_baseline_count", "经营基线数", strconv.Itoa(len(baselines))),
				appstorekit.MetricItem("fld_snapshot_count", "推演快照数", strconv.Itoa(len(snapshots))),
				appstorekit.MetricItem("fld_comparison_count", "多方案对比", strconv.Itoa(len(comparisons))),
				appstorekit.MetricItem("fld_default_currency", "默认币种", th.DefaultCurrency),
			},
		},
	}

	if len(snapshots) > 0 {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "sandbox_verdict_chart",
			Type:  "ChartBlock",
			Title: "近期方案风险分布",
			Chart: &appstorekit.ToneIRChart{
				ChartType: "BreakdownBar",
				Data: []appstorekit.ToneIRChartPoint{
					{Label: "稳健可干", Value: float64(greenCount)},
					{Label: "谨慎微调", Value: float64(yellowCount)},
					{Label: "风险预警", Value: float64(redCount)},
				},
			},
			Binding: map[string]any{
				"x_field_key": "fld_verdict",
				"y_field_key": "fld_count",
			},
		})

		rows := make([][]any, 0, len(snapshots))
		for _, sn := range snapshots {
			rows = append(rows, []any{
				appstorekit.SanitizeToneIRText(sn.ScenarioName, 64),
				appstorekit.SanitizeToneIRText(sn.ProjectedProfitDisp, 32),
				appstorekit.SanitizeToneIRText(sn.MinCashDisp, 32),
				appstorekit.SanitizeToneIRText(sn.VerdictLabel, 24),
			})
		}
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "sandbox_snapshots_grid",
			Type:  "DataGridBlock",
			Title: "最近推演方案快照",
			Columns: []appstorekit.ToneIRColumn{
				{FieldKey: "fld_scenario", Label: "方案名称"},
				{FieldKey: "fld_profit", Label: "预计净利"},
				{FieldKey: "fld_min_cash", Label: "12周最低现金"},
				{FieldKey: "fld_verdict", Label: "评估结论"},
			},
			Rows: rows,
		})
	} else {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "sandbox_empty_state",
			Type:  "PropertyDrawer",
			Title: "暂无推演方案快照",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_empty_hint", "当前状态", "当前空间尚未保存经营模拟方案快照"),
				appstorekit.MetricItem("fld_desktop_tip", "完整操作", "请在 Web 端或桌面端创建经营基线并开展调价、账期与现金流推演"),
			},
		})
	}

	children = append(children, &appstorekit.ToneIRBlock{
		ID:    "sandbox_refresh_action",
		Type:  "RunAgentButton",
		Title: "刷新经营沙盘摘要",
		Action: map[string]any{
			"target": fmt.Sprintf("/api/v1/ext/routes/%s/mobile/summary", p.cfg.Slug),
		},
	})

	doc := appstorekit.NewMobileSummaryDocument(
		"ext_scenario_sandbox_mobile_summary",
		"经营模拟沙盘",
		"展示当前空间经营基线、近期模拟快照净利、12周最低现金槽位与风险结论。",
		children,
	)
	if appstorekit.IsToneIRV2(rawQuery) {
		slug := strings.TrimSpace(p.cfg.Slug)
		if slug == "" {
			slug = "ext-scenario-sandbox"
		}
		snapshotsRoute := fmt.Sprintf("/api/v1/ext/routes/%s/snapshots", slug)
		simulateRoute := fmt.Sprintf("/api/v1/ext/routes/%s/simulate", slug)
		v2Doc, err := appstorekit.UpgradeMobileSummaryToV2(
			doc,
			&extsdk.ToneDataQuery{
				Source:         snapshotsRoute,
				Method:         "GET",
				FieldKeys:      []string{"fld_baseline_count", "fld_snapshot_count", "fld_comparison_count", "fld_default_currency"},
				RefreshSeconds: 60,
			},
			"sandbox_simulate_action_form",
			"发起经营模拟推演",
			&extsdk.ToneActionSubmit{
				Target:         simulateRoute,
				Method:         "POST",
				ConfirmMessage: "确认基于当前基线运行经营模拟并保存快照？",
				PayloadFields:  []string{"fld_baseline_id", "fld_scenario_name", "fld_price_delta_pct"},
				RefreshQueries: []string{snapshotsRoute},
			},
		)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": "failed to build tone.blocks/v2 summary"})
		}
		return wireclient.JSONResponse(http.StatusOK, v2Doc)
	}
	return wireclient.JSONResponse(http.StatusOK, doc)
}
