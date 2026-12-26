package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const examMobileMaxRows = 8

// handleMobileSummary serves GET /mobile/summary (host proxy: /api/v1/ext/routes/ext-ai-exam-bench/mobile/summary)
// returning a tenant-scoped, RBAC-checked, XSS-sanitized `tone.blocks/v1` summary card by default,
// or a validated `tone.blocks/v2` document with declarative `data_query` and `action_submit` when `?schema=v2` is requested.
func (p *Plugin) handleMobileSummary(ctx context.Context, principal extsdk.Principal, rawQuery string) wireclient.HTTPInvokeResult {
	if err := appstorekit.RequireReadAccess(principal); err != nil {
		return examAuthErrorResponse(err)
	}
	tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if err != nil {
		return examAuthErrorResponse(err)
	}

	suites, err := p.store.ListSuites(tenantCtx)
	if err != nil {
		return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL)
	}
	runsOut, err := p.store.ListRuns(tenantCtx, ListRunsInput{Limit: examMobileMaxRows})
	if err != nil {
		return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL)
	}

	passRateDisplay := "—"
	if runsOut.Total > 0 {
		passRateBps := (runsOut.Passed * 10000) / runsOut.Total
		passRateDisplay = FormatBps(passRateBps)
	}

	children := []*appstorekit.ToneIRBlock{
		{
			ID:    "exam_summary_metrics",
			Type:  "MetricStrip",
			Title: "AI 上岗考试与红线准入概览",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_suite_count", "可用考卷数", fmt.Sprintf("%d 套", len(suites))),
				appstorekit.MetricItem("fld_run_total", "累计考试次数", fmt.Sprintf("%d 次", runsOut.Total)),
				appstorekit.MetricItem("fld_pass_rate", "准予上岗率", passRateDisplay),
				appstorekit.MetricItem("fld_redline_blocked", "红牌拦停次数", fmt.Sprintf("%d 次", runsOut.Blocked)),
			},
		},
	}

	if len(runsOut.Runs) > 0 {
		chartData := make([]appstorekit.ToneIRChartPoint, 0, len(runsOut.Runs))
		rows := make([][]any, 0, len(runsOut.Runs))
		for _, r := range runsOut.Runs {
			candLabel := appstorekit.SanitizeToneIRText(r.CandidateName, 36)
			if r.CandidateVersion != "" {
				candLabel = appstorekit.SanitizeToneIRText(r.CandidateName+" "+r.CandidateVersion, 40)
			}
			chartData = append(chartData, appstorekit.ToneIRChartPoint{
				Label: candLabel,
				Value: float64(r.WeightedScoreBps) / 100.0,
			})
			rows = append(rows, []any{
				candLabel,
				appstorekit.SanitizeToneIRText(r.SuiteName, 36),
				FormatBps(r.WeightedScoreBps),
				appstorekit.SanitizeToneIRText(r.VerdictLabelZH, 24),
			})
		}
		children = append(children,
			&appstorekit.ToneIRBlock{
				ID:    "exam_score_chart",
				Type:  "ChartBlock",
				Title: "近期候选 AI 加权得分趋势 (%)",
				Chart: &appstorekit.ToneIRChart{
					ChartType: "Bar",
					Data:      chartData,
				},
				Binding: map[string]any{
					"x_field_key": "fld_candidate",
					"y_field_key": "fld_score_pct",
				},
			},
			&appstorekit.ToneIRBlock{
				ID:    "exam_recent_runs_grid",
				Type:  "DataGridBlock",
				Title: "最近考试结论与红线状态",
				Columns: []appstorekit.ToneIRColumn{
					{FieldKey: "fld_candidate", Label: "候选 AI"},
					{FieldKey: "fld_suite", Label: "考卷"},
					{FieldKey: "fld_score_pct", Label: "加权总分"},
					{FieldKey: "fld_verdict", Label: "准入结论"},
				},
				Rows: rows,
			},
		)
	} else {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "exam_empty_state",
			Type:  "PropertyDrawer",
			Title: "当前空间暂无模拟考试记录",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_builtin_suites", "预置考卷", fmt.Sprintf("%d 套即用考卷已就绪", len(suites))),
				appstorekit.MetricItem("fld_desktop_tip", "操作提示", "可在 Web 端发起五维模拟考试、校验红线拦截与生成上岗体检报告"),
			},
		})
	}

	children = append(children, &appstorekit.ToneIRBlock{
		ID:    "exam_refresh_action",
		Type:  "RunAgentButton",
		Title: "刷新 AI 上岗考试台摘要",
		Action: map[string]any{
			"target": fmt.Sprintf("/api/v1/ext/routes/%s/mobile/summary", p.cfg.Slug),
		},
	})

	doc := appstorekit.NewMobileSummaryDocument(
		"ext_ai_exam_bench_mobile_summary",
		"AI 上岗前模拟考试台",
		"查看当前空间 AI 助手上岗考试通过率、红线一票否决拦截次数与最近考试得分。",
		children,
	)
	if appstorekit.IsToneIRV2(rawQuery) {
		slug := strings.TrimSpace(p.cfg.Slug)
		if slug == "" {
			slug = "ext-ai-exam-bench"
		}
		runsRoute := fmt.Sprintf("/api/v1/ext/routes/%s/runs", slug)
		v2Doc, err := appstorekit.UpgradeMobileSummaryToV2(
			doc,
			&extsdk.ToneDataQuery{
				Source:         runsRoute,
				Method:         "GET",
				FieldKeys:      []string{"fld_suite_count", "fld_run_total", "fld_pass_rate", "fld_redline_blocked"},
				RefreshSeconds: 60,
			},
			"exam_run_action_form",
			"发起 AI 上岗模拟考试",
			&extsdk.ToneActionSubmit{
				Target:         runsRoute,
				Method:         "POST",
				ConfirmMessage: "确认为该候选 AI 执行五维模拟考试与红线准入校验？",
				PayloadFields:  []string{"fld_suite_id", "fld_candidate_name", "fld_candidate_version"},
				RefreshQueries: []string{runsRoute},
			},
		)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": "failed to build tone.blocks/v2 summary"})
		}
		return wireclient.JSONResponse(http.StatusOK, v2Doc)
	}
	return wireclient.JSONResponse(http.StatusOK, doc)
}
