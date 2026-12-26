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

const cockpitMobileMaxRows = 8

// handleMobileSummary serves GET /mobile/summary (host proxy: /api/v1/ext/routes/ext-ceo-cockpit/mobile/summary)
// returning a live RBAC-gated, tenant-scoped `tone.blocks/v1` (default) or `tone.blocks/v2` (`?schema=v2`) mobile summary document.
func (p *Plugin) handleMobileSummary(ctx context.Context, principal extsdk.Principal, rawQuery string) wireclient.HTTPInvokeResult {
	if err := appstorekit.RequireReadAccess(principal); err != nil {
		return cockpitAuthErrorResponse(err)
	}
	ctx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if err != nil {
		return cockpitAuthErrorResponse(err)
	}

	thresholds, err := p.store.Thresholds(ctx, scope)
	if err != nil {
		return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": "failed to load cockpit thresholds"})
	}
	latestBrief, hasBrief, err := p.store.LatestBrief(ctx, scope)
	if err != nil {
		return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": "failed to load latest brief"})
	}
	briefs, err := p.store.ListBriefs(ctx, scope, cockpitMobileMaxRows)
	if err != nil {
		briefs = nil
	}
	runCount, _, _ := p.store.Stats(ctx, scope)

	healthLabel := "暂无晨报"
	profitVal := "未核算"
	overdueVal := "未核算"
	stagnantVal := "未核算"
	if hasBrief && latestBrief != nil {
		healthLabel = translateCockpitHealth(latestBrief.HealthSignal)
		if latestBrief.Sections.Profit != nil {
			profitVal = fmt.Sprintf("%s (%s)",
				latestBrief.Sections.Profit.Summary.TrueNetProfitDisplay,
				latestBrief.Sections.Profit.Summary.TrueMarginPct,
			)
		}
		if latestBrief.Sections.Receivables != nil {
			overdueVal = latestBrief.Sections.Receivables.HighRiskOverdueDisplay
		}
		if latestBrief.Sections.Inventory != nil {
			stagnantVal = latestBrief.Sections.Inventory.InventorySummary.StagnantValueDisplay
		}
	}

	children := []*appstorekit.ToneIRBlock{
		{
			ID:    "cockpit_summary_metrics",
			Type:  "MetricStrip",
			Title: "经营核心指标",
			Binding: map[string]any{
				"ontology_uri": "ontology://ceo_cockpit/cockpit_brief_snapshot",
				"metrics": []map[string]any{
					{"field_key": "fld_health_signal", "aggregate": "last", "label": "经营状态"},
					{"field_key": "fld_true_net_profit", "aggregate": "sum", "label": "真实净毛利"},
					{"field_key": "fld_high_risk_overdue", "aggregate": "sum", "label": "高危逾期应收"},
					{"field_key": "fld_analysis_runs", "aggregate": "count", "label": "累计核算次数"},
				},
			},
			Items: []map[string]any{
				appstorekit.MetricItem("fld_health_signal", "经营状态", healthLabel),
				appstorekit.MetricItem("fld_true_net_profit", "真实净毛利", profitVal),
				appstorekit.MetricItem("fld_high_risk_overdue", "高危逾期应收", overdueVal),
				appstorekit.MetricItem("fld_analysis_runs", "累计核算次数", strconv.Itoa(runCount)),
			},
		},
	}

	if hasBrief && latestBrief != nil {
		headline := appstorekit.SanitizeToneIRText(latestBrief.Headline, 140)
		company := appstorekit.SanitizeToneIRText(latestBrief.CompanyName, 64)
		asOf := appstorekit.SanitizeToneIRText(latestBrief.AsOfDate, 20)
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "cockpit_latest_brief_overview",
			Type:  "PropertyDrawer",
			Title: "最新老板晨报结论",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_company_name", "企业名称", company),
				appstorekit.MetricItem("fld_as_of_date", "基准日期", asOf),
				appstorekit.MetricItem("fld_stagnant_value", "呆滞库存占款", stagnantVal),
				appstorekit.MetricItem("fld_brief_headline", "核心结论", headline),
			},
		})

		if latestBrief.Sections.Receivables != nil && len(latestBrief.Sections.Receivables.Buckets) > 0 {
			pts := make([]appstorekit.ToneIRChartPoint, 0, len(latestBrief.Sections.Receivables.Buckets))
			for _, b := range latestBrief.Sections.Receivables.Buckets {
				pts = append(pts, appstorekit.ToneIRChartPoint{
					Label: appstorekit.SanitizeToneIRText(b.Label, 24),
					Value: float64(b.AmountCents) / 100.0,
				})
			}
			children = append(children, &appstorekit.ToneIRBlock{
				ID:    "cockpit_receivables_aging_chart",
				Type:  "ChartBlock",
				Title: "应收账龄分布",
				Chart: &appstorekit.ToneIRChart{
					ChartType: "Bar",
					Data:      pts,
				},
				Binding: map[string]any{
					"x_field_key": "fld_aging_bucket",
					"y_field_key": "fld_aging_amount",
				},
			})
		}

		if len(briefs) > 0 {
			rows := make([][]any, 0, len(briefs))
			for _, b := range briefs {
				rows = append(rows, []any{
					appstorekit.SanitizeToneIRText(b.AsOfDate, 20),
					appstorekit.SanitizeToneIRText(b.CompanyName, 48),
					translateCockpitHealth(b.HealthSignal),
					appstorekit.SanitizeToneIRText(b.Headline, 90),
				})
			}
			children = append(children, &appstorekit.ToneIRBlock{
				ID:    "cockpit_recent_briefs_grid",
				Type:  "DataGridBlock",
				Title: "近期晨报快照",
				Binding: map[string]any{
					"ontology_uri": "ontology://ceo_cockpit/cockpit_brief_snapshot",
					"source":       "ontology://ceo_cockpit/cockpit_brief_snapshot",
					"field_keys":   []string{"fld_as_of_date", "fld_company_name", "fld_health_signal", "fld_brief_headline"},
				},
				Columns: []appstorekit.ToneIRColumn{
					{FieldKey: "fld_as_of_date", Label: "基准日"},
					{FieldKey: "fld_company_name", Label: "企业"},
					{FieldKey: "fld_health_signal", Label: "健康灯号"},
					{FieldKey: "fld_brief_headline", Label: "结论摘要"},
				},
				Rows: rows,
			})
		}
	} else {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "cockpit_empty_state",
			Type:  "PropertyDrawer",
			Title: "暂无已生成的经营晨报",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_empty_hint", "当前状态", "当前空间尚未生成老板经营晨报"),
				appstorekit.MetricItem("fld_default_currency", "默认币种", thresholds.DefaultCurrency),
				appstorekit.MetricItem("fld_low_margin_pct", "低毛利警戒线", FormatBpsPercent(thresholds.LowMarginThresholdBps, true)),
				appstorekit.MetricItem("fld_desktop_tip", "完整操作", "可在 Web 端或桌面端导入经营数据并一键生成 60 秒老板晨报"),
			},
		})
	}

	children = append(children, &appstorekit.ToneIRBlock{
		ID:    "cockpit_refresh_summary_action",
		Type:  "RunAgentButton",
		Title: "刷新经营驾驶舱摘要",
		Action: map[string]any{
			"target": fmt.Sprintf("/api/v1/ext/routes/%s/mobile/summary", p.cfg.Slug),
		},
	})

	doc := appstorekit.NewMobileSummaryDocument(
		"ext_ceo_cockpit_mobile_summary",
		"老板真实毛利驾驶舱",
		"展示当前空间真实毛利、高危逾期应收与近期经营晨报摘要。",
		children,
	)
	if appstorekit.IsToneIRV2(rawQuery) {
		v2Doc, err := appstorekit.UpgradeMobileSummaryToV2(
			doc,
			&extsdk.ToneDataQuery{
				Source:         "ontology://ceo_cockpit/cockpit_brief_snapshot",
				Method:         "GET",
				FieldKeys:      []string{"fld_as_of_date", "fld_company_name", "fld_health_signal", "fld_brief_headline"},
				RefreshSeconds: 60,
			},
			"cockpit_v2_brief_action",
			"一键生成最新老板晨报",
			&extsdk.ToneActionSubmit{
				Target:         fmt.Sprintf("/api/v1/ext/routes/%s/morning-brief", p.cfg.Slug),
				Method:         "POST",
				PayloadFields:  []string{"fld_as_of_date", "fld_company_name"},
				ConfirmMessage: "确认拉取最新经营数据生成 60 秒老板晨报？",
			},
		)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": "failed to build tone.blocks/v2 summary"})
		}
		doc = v2Doc
	}
	return wireclient.JSONResponse(http.StatusOK, doc)
}

func translateCockpitHealth(sig string) string {
	switch strings.ToLower(strings.TrimSpace(sig)) {
	case "red":
		return "红灯高危"
	case "yellow":
		return "黄灯预警"
	case "green":
		return "绿灯稳健"
	default:
		return "绿灯稳健"
	}
}
