package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const matrixMobileMaxItems = 10

// handleMobileSummary serves GET /mobile/summary (host proxy: /api/v1/ext/routes/ext-matrix-extractor/mobile/summary)
// returning a tenant-scoped, RBAC-checked, XSS-sanitized `tone.blocks/v1` mobile summary card by default,
// or a validated `tone.blocks/v2` document with declarative `data_query` and `action_submit` when `?schema=v2` is requested.
func (p *Plugin) handleMobileSummary(ctx context.Context, principal extsdk.Principal, rawQuery string) wireclient.HTTPInvokeResult {
	if err := appstorekit.RequireReadAccess(principal); err != nil {
		return httpErrorResponse(err)
	}
	tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if err != nil {
		return httpErrorResponse(err)
	}

	q, _ := url.ParseQuery(rawQuery)
	queryFilter := strings.ToLower(strings.TrimSpace(q.Get("q")))
	allSummaries := p.store.List(tenantCtx, scope)

	totalDocs := 0
	totalHighRisk := 0
	riskyMatrices := 0
	visible := make([]MatrixSummary, 0, len(allSummaries))
	for _, s := range allSummaries {
		totalDocs += s.DocumentCount
		totalHighRisk += s.HighRiskRows
		if s.HighRiskRows > 0 {
			riskyMatrices++
		}
		if queryFilter == "" || strings.Contains(strings.ToLower(s.Name+" "+s.MatrixID), queryFilter) {
			visible = append(visible, s)
		}
	}

	children := []*appstorekit.ToneIRBlock{
		{
			ID:    "matrix_summary_metrics",
			Type:  "MetricStrip",
			Title: "批量合同对照概览",
			Binding: map[string]any{
				"ontology_uri": "ontology://matrix_extractor/matrix_task",
				"metrics": []map[string]any{
					{"field_key": "fld_matrix_total", "aggregate": "count", "label": "对照表总数"},
					{"field_key": "fld_doc_total", "aggregate": "sum", "label": "已核对文档"},
					{"field_key": "fld_high_risk_rows", "aggregate": "sum", "label": "高风险文档"},
					{"field_key": "fld_risky_matrices", "aggregate": "count", "label": "含风险对照表"},
				},
			},
			Items: []map[string]any{
				appstorekit.MetricItem("fld_matrix_total", "对照表总数", strconv.Itoa(len(allSummaries))),
				appstorekit.MetricItem("fld_doc_total", "已核对文档", strconv.Itoa(totalDocs)),
				appstorekit.MetricItem("fld_high_risk_rows", "高风险文档", strconv.Itoa(totalHighRisk)),
				appstorekit.MetricItem("fld_risky_matrices", "含风险对照表", strconv.Itoa(riskyMatrices)),
			},
		},
	}

	if totalDocs > 0 {
		safeDocs := totalDocs - totalHighRisk
		if safeDocs < 0 {
			safeDocs = 0
		}
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "matrix_risk_chart",
			Type:  "ChartBlock",
			Title: "文档风险分布",
			Chart: &appstorekit.ToneIRChart{
				ChartType: "BreakdownBar",
				Data: []appstorekit.ToneIRChartPoint{
					{Label: "正常/低中风险", Value: float64(safeDocs)},
					{Label: "高风险红线", Value: float64(totalHighRisk)},
				},
			},
			Binding: map[string]any{
				"x_field_key": "fld_risk_bucket",
				"y_field_key": "fld_doc_count",
			},
		})
	}

	if len(visible) == 0 {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "matrix_empty_state",
			Type:  "PropertyDrawer",
			Title: "暂无批量对照表",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_empty_hint", "当前状态", "当前空间内尚未创建合同或单据批量对照表"),
				appstorekit.MetricItem("fld_desktop_tip", "完整操作", "可在 Web 或桌面工作台上传多份合同/报价单，批量抽表并扫描条款红线"),
			},
		})
	} else {
		limit := len(visible)
		if limit > matrixMobileMaxItems {
			limit = matrixMobileMaxItems
		}
		rows := make([][]any, 0, limit)
		for _, item := range visible[:limit] {
			name := appstorekit.SanitizeToneIRText(item.Name, 80)
			if name == "" {
				name = appstorekit.SanitizeToneIRText(item.MatrixID, 48)
			}
			riskBadge := "正常"
			if item.HighRiskRows > 0 {
				riskBadge = fmt.Sprintf("%d 份高风险", item.HighRiskRows)
			}
			rows = append(rows, []any{
				name,
				strconv.Itoa(item.DocumentCount),
				strconv.Itoa(item.ColumnCount),
				riskBadge,
			})
		}
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "matrix_recent_grid",
			Type:  "DataGridBlock",
			Title: "近期文档对照表",
			Binding: map[string]any{
				"ontology_uri": "ontology://matrix_extractor/matrix_task",
				"source":       "ontology://matrix_extractor/matrix_task",
				"field_keys":   []string{"fld_matrix_name", "fld_doc_count", "fld_col_count", "fld_risk_summary"},
			},
			Columns: []appstorekit.ToneIRColumn{
				{FieldKey: "fld_matrix_name", Label: "对照表"},
				{FieldKey: "fld_doc_count", Label: "文档数"},
				{FieldKey: "fld_col_count", Label: "字段列"},
				{FieldKey: "fld_risk_summary", Label: "风险预警"},
			},
			Rows: rows,
		})
	}

	children = append(children, &appstorekit.ToneIRBlock{
		ID:    "matrix_refresh_action",
		Type:  "RunAgentButton",
		Title: "刷新对照表摘要",
		Action: map[string]any{
			"target": fmt.Sprintf("/api/v1/ext/routes/%s/mobile/summary", p.cfg.Slug),
			"params": map[string]any{
				"q": appstorekit.SanitizeToneIRText(queryFilter, 64),
			},
		},
	})

	doc := appstorekit.NewMobileSummaryDocument(
		"ext_matrix_extractor_mobile_summary",
		"批量合同与单据对照表",
		"展示当前空间内批量文档对照表数量、已核对文档数与高风险条款红线摘要。",
		children,
	)
	if appstorekit.IsToneIRV2(rawQuery) {
		slug := strings.TrimSpace(p.cfg.Slug)
		if slug == "" {
			slug = "ext-matrix-extractor"
		}
		matricesRoute := fmt.Sprintf("/api/v1/ext/routes/%s/matrices", slug)
		v2Doc, err := appstorekit.UpgradeMobileSummaryToV2(
			doc,
			&extsdk.ToneDataQuery{
				Source:         matricesRoute,
				Method:         "GET",
				FieldKeys:      []string{"fld_matrix_total", "fld_doc_total", "fld_high_risk_rows", "fld_risky_matrices"},
				RefreshSeconds: 30,
			},
			"matrix_create_action_form",
			"新建批量合同对照表",
			&extsdk.ToneActionSubmit{
				Target:         matricesRoute,
				Method:         "POST",
				ConfirmMessage: "确认提交文档并执行批量条款抽取与红线扫描？",
				PayloadFields:  []string{"fld_matrix_name", "fld_doc_content", "fld_schema_preset"},
				RefreshQueries: []string{matricesRoute},
			},
		)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": "failed to build tone.blocks/v2 summary"})
		}
		return wireclient.JSONResponse(http.StatusOK, v2Doc)
	}
	return wireclient.JSONResponse(http.StatusOK, doc)
}
