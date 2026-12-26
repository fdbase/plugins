package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const captureMobileMaxDrafts = 10

// handleMobileSummary serves GET /mobile/summary returning a tenant-scoped, RBAC-checked
// `tone.blocks/v1` L1 Tone IR summary document by default (`mobile_fallback: "tone_ir_compact"`),
// or a validated `tone.blocks/v2` document with declarative `data_query` and `action_submit` when `?schema=v2` is requested.
func (p *Plugin) handleMobileSummary(principal extsdk.Principal, rawQuery string) wireclient.HTTPInvokeResult {
	scope, err := authorizeCaptureRead(principal)
	if err != nil {
		return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL)
	}

	q, _ := url.ParseQuery(rawQuery)
	listOut, err := p.store.List(scope, ListDraftsInput{
		Status: q.Get("status"),
		Owner:  q.Get("owner"),
		Limit:  captureMobileMaxDrafts,
	})
	if err != nil {
		return httpErrorResponse(err, p.cfg.Token, p.cfg.DatabaseURL)
	}

	blockingCount := 0
	for _, d := range listOut.Drafts {
		if d.Status == DraftStatusPending && d.BlockingAlerts > 0 {
			blockingCount++
		}
	}
	totalAll := listOut.Pending + listOut.Confirmed + listOut.Rejected

	children := []*appstorekit.ToneIRBlock{
		{
			ID:    "capture_summary_metrics",
			Type:  "MetricStrip",
			Title: "录单草稿概览",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_pending_drafts", "待确认草稿", strconv.Itoa(listOut.Pending)),
				appstorekit.MetricItem("fld_confirmed_orders", "已确认订单", strconv.Itoa(listOut.Confirmed)),
				appstorekit.MetricItem("fld_rejected_drafts", "已驳回", strconv.Itoa(listOut.Rejected)),
				appstorekit.MetricItem("fld_blocking_drafts", "需人工核验", strconv.Itoa(blockingCount)),
			},
		},
	}

	if totalAll > 0 {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "capture_status_breakdown",
			Type:  "ChartBlock",
			Title: "单据状态分布",
			Chart: &appstorekit.ToneIRChart{
				ChartType: "BreakdownBar",
				Data: []appstorekit.ToneIRChartPoint{
					{Label: "待确认", Value: float64(listOut.Pending)},
					{Label: "已确认", Value: float64(listOut.Confirmed)},
					{Label: "已驳回", Value: float64(listOut.Rejected)},
				},
			},
		})
	}

	if len(listOut.Drafts) == 0 {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "capture_empty_state",
			Type:  "PropertyDrawer",
			Title: "暂无订单草稿",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_empty_hint", "当前状态", "当前空间还没有采集到的询盘、语音或送货单草稿"),
				appstorekit.MetricItem("fld_desktop_tip", "完整操作", "可在 Web 端或桌面端粘贴邮件/语音转写/送货单文本一键录单并生成报价单"),
			},
		})
	} else {
		rows := make([][]any, 0, len(listOut.Drafts))
		for _, d := range listOut.Drafts {
			cust := appstorekit.SanitizeToneIRText(d.CustomerName, 64)
			if cust == "" {
				cust = "待补充客户"
			}
			totalDisp := appstorekit.SanitizeToneIRText(d.TotalDisplay, 32)
			if totalDisp == "" {
				totalDisp = formatMoney(d.Currency, d.TotalCents)
			}
			rows = append(rows, []any{
				appstorekit.SanitizeToneIRText(d.QuoteNo, 32),
				cust,
				totalDisp,
				translateCaptureStatus(d.Status),
			})
		}
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "capture_recent_drafts_grid",
			Type:  "DataGridBlock",
			Title: "最近录单草稿",
			Columns: []appstorekit.ToneIRColumn{
				{FieldKey: "fld_quote_no", Label: "单号"},
				{FieldKey: "fld_customer_name", Label: "客户"},
				{FieldKey: "fld_total_display", Label: "金额"},
				{FieldKey: "fld_status", Label: "状态"},
			},
			Rows: rows,
		})
	}

	children = append(children, &appstorekit.ToneIRBlock{
		ID:    "capture_refresh_action",
		Type:  "RunAgentButton",
		Title: "刷新录单概览",
		Action: map[string]any{
			"target": fmt.Sprintf("/api/v1/ext/routes/%s/mobile/summary", p.cfg.Slug),
			"params": map[string]any{
				"status": appstorekit.SanitizeToneIRText(q.Get("status"), 24),
			},
		},
	})

	doc := appstorekit.NewMobileSummaryDocument(
		"ext_ambient_capture_mobile_summary",
		"拍照语音录单",
		"展示当前空间待确认草稿、红线核验提醒与已确认订单摘要。",
		children,
	)
	if appstorekit.IsToneIRV2(rawQuery) {
		slug := strings.TrimSpace(p.cfg.Slug)
		if slug == "" {
			slug = "ext-ambient-capture"
		}
		draftsRoute := fmt.Sprintf("/api/v1/ext/routes/%s/drafts", slug)
		ingestRoute := fmt.Sprintf("/api/v1/ext/routes/%s/ingest", slug)
		v2Doc, err := appstorekit.UpgradeMobileSummaryToV2(
			doc,
			&extsdk.ToneDataQuery{
				Source:         draftsRoute,
				Method:         "GET",
				FieldKeys:      []string{"fld_pending_drafts", "fld_confirmed_orders", "fld_rejected_drafts", "fld_blocking_drafts"},
				RefreshSeconds: 30,
			},
			"capture_ingest_action_form",
			"快速提交录单文本",
			&extsdk.ToneActionSubmit{
				Target:         ingestRoute,
				Method:         "POST",
				ConfirmMessage: "确认提交文本解析为订单草稿并进行红线核验？",
				PayloadFields:  []string{"fld_source_type", "fld_raw_text", "fld_customer_name"},
				RefreshQueries: []string{draftsRoute},
			},
		)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": "failed to build tone.blocks/v2 summary"})
		}
		return wireclient.JSONResponse(http.StatusOK, v2Doc)
	}
	return wireclient.JSONResponse(http.StatusOK, doc)
}

func translateCaptureStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case DraftStatusPending:
		return "待确认"
	case DraftStatusConfirmed:
		return "已确认"
	case DraftStatusRejected:
		return "已驳回"
	default:
		return "待确认"
	}
}
