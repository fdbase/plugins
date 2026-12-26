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

const approvalMobileMaxItems = 10

// handleMobileSummary serves GET /mobile/summary (host proxy: /api/v1/ext/routes/ext-approval-flow/mobile/summary)
// returning a tenant-scoped, RBAC-checked, XSS-sanitized `tone.blocks/v1` mobile summary card by default,
// or a validated `tone.blocks/v2` document with declarative `data_query` and `action_submit` when `?schema=v2` is requested.
func (p *Plugin) handleMobileSummary(ctx context.Context, principal extsdk.Principal, rawQuery string) wireclient.HTTPInvokeResult {
	if err := requireInternalPrincipal(principal, false); err != nil {
		return p.jsonError(err)
	}
	tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if err != nil {
		return p.jsonError(err)
	}

	q, _ := url.ParseQuery(rawQuery)
	scopeFilter := strings.TrimSpace(q.Get("scope"))
	if scopeFilter == "" {
		scopeFilter = "all"
	}
	res, err := p.store.ListInbox(tenantCtx, ListInboxFilter{
		Actor:    principal.UserID,
		Scope:    scopeFilter,
		Status:   strings.TrimSpace(q.Get("status")),
		Category: strings.TrimSpace(q.Get("category")),
		Query:    strings.TrimSpace(q.Get("q")),
	})
	if err != nil {
		return p.jsonError(err)
	}

	children := []*appstorekit.ToneIRBlock{
		{
			ID:    "approval_summary_metrics",
			Type:  "MetricStrip",
			Title: "公司审批概览",
			Binding: map[string]any{
				"ontology_uri": "ontology://approval_flow/approval_request",
				"metrics": []map[string]any{
					{"field_key": "fld_pending_my_action", "aggregate": "count", "label": "待我审批"},
					{"field_key": "fld_total_pending", "aggregate": "count", "label": "审批中总数"},
					{"field_key": "fld_overdue_count", "aggregate": "count", "label": "超时预警"},
					{"field_key": "fld_total_approved", "aggregate": "count", "label": "已通过"},
				},
			},
			Items: []map[string]any{
				appstorekit.MetricItem("fld_pending_my_action", "待我审批", strconv.Itoa(res.Summary.PendingMyAction)),
				appstorekit.MetricItem("fld_total_pending", "审批中总数", strconv.Itoa(res.Summary.TotalPending)),
				appstorekit.MetricItem("fld_overdue_count", "超时预警", strconv.Itoa(res.Summary.OverdueCount)),
				appstorekit.MetricItem("fld_total_approved", "已通过", strconv.Itoa(res.Summary.TotalApproved)),
			},
		},
	}

	totalAll := res.Summary.TotalPending + res.Summary.TotalApproved + res.Summary.TotalRejected + res.Summary.TotalReturned + res.Summary.TotalCancelled
	if totalAll > 0 {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "approval_status_chart",
			Type:  "ChartBlock",
			Title: "审批状态分布",
			Chart: &appstorekit.ToneIRChart{
				ChartType: "BreakdownBar",
				Data: []appstorekit.ToneIRChartPoint{
					{Label: "审批中", Value: float64(res.Summary.TotalPending)},
					{Label: "已通过", Value: float64(res.Summary.TotalApproved)},
					{Label: "已驳回", Value: float64(res.Summary.TotalRejected)},
					{Label: "已退回", Value: float64(res.Summary.TotalReturned)},
				},
			},
			Binding: map[string]any{
				"x_field_key": "fld_status",
				"y_field_key": "fld_count",
			},
		})
	}

	if len(res.Requests) == 0 {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "approval_empty_state",
			Type:  "PropertyDrawer",
			Title: "当前暂无审批单",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_empty_hint", "当前状态", "当前空间内暂无符合条件的审批单"),
				appstorekit.MetricItem("fld_audit_state", "审计链状态", formatAuditStatus(res.Summary.AuditVerified)),
			},
		})
	} else {
		limit := len(res.Requests)
		if limit > approvalMobileMaxItems {
			limit = approvalMobileMaxItems
		}
		rows := make([][]any, 0, limit)
		for _, r := range res.Requests[:limit] {
			title := appstorekit.SanitizeToneIRText(r.RequestNo+" "+r.Title, 80)
			applicant := appstorekit.SanitizeToneIRText(r.Applicant, 32)
			amount := formatApprovalAmount(r.Currency, r.AmountCents)
			statusText := translateApprovalStatus(r.Status, r.SLAOverdue)
			rows = append(rows, []any{title, applicant, amount, statusText})
		}
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "approval_requests_grid",
			Type:  "DataGridBlock",
			Title: "近期审批申请单",
			Binding: map[string]any{
				"ontology_uri": "ontology://approval_flow/approval_request",
				"source":       "ontology://approval_flow/approval_request",
				"field_keys":   []string{"fld_title", "fld_applicant", "fld_amount", "fld_status"},
			},
			Columns: []appstorekit.ToneIRColumn{
				{FieldKey: "fld_title", Label: "审批单"},
				{FieldKey: "fld_applicant", Label: "发起人"},
				{FieldKey: "fld_amount", Label: "金额"},
				{FieldKey: "fld_status", Label: "状态"},
			},
			Rows: rows,
		})
	}

	children = append(children, &appstorekit.ToneIRBlock{
		ID:    "approval_refresh_action",
		Type:  "RunAgentButton",
		Title: "刷新我的待办审批",
		Action: map[string]any{
			"target": fmt.Sprintf("/api/v1/ext/routes/%s/mobile/summary", p.cfg.Slug),
			"params": map[string]any{
				"scope": "inbox",
			},
		},
	})

	doc := appstorekit.NewMobileSummaryDocument(
		"ext_approval_flow_mobile_summary",
		"公司通用审批流",
		"展示当前空间待办审批、超时预警、审批单摘要与哈希审计链状态。",
		children,
	)
	if appstorekit.IsToneIRV2(rawQuery) {
		slug := strings.TrimSpace(p.cfg.Slug)
		if slug == "" {
			slug = "ext-approval-flow"
		}
		requestsRoute := fmt.Sprintf("/api/v1/ext/routes/%s/requests", slug)
		v2Doc, err := appstorekit.UpgradeMobileSummaryToV2(
			doc,
			&extsdk.ToneDataQuery{
				Source:         requestsRoute,
				Method:         "GET",
				FieldKeys:      []string{"fld_pending_my_action", "fld_total_pending", "fld_overdue_count", "fld_total_approved"},
				RefreshSeconds: 30,
			},
			"approval_submit_action_form",
			"发起审批申请",
			&extsdk.ToneActionSubmit{
				Target:         requestsRoute,
				Method:         "POST",
				ConfirmMessage: "确认提交新的审批申请单？",
				PayloadFields:  []string{"fld_template_id", "fld_title", "fld_amount", "fld_reason"},
				RefreshQueries: []string{requestsRoute},
				RequiresHITL:   true,
			},
		)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": "failed to build tone.blocks/v2 summary"})
		}
		return wireclient.JSONResponse(http.StatusOK, v2Doc)
	}
	return wireclient.JSONResponse(http.StatusOK, doc)
}

func formatAuditStatus(ok bool) string {
	if ok {
		return "SHA-256 审计链校验通过"
	}
	return "审计链异常，请立即核查"
}

func formatApprovalAmount(currency string, cents int64) string {
	cur := appstorekit.SanitizeToneIRText(currency, 8)
	if cur == "" {
		cur = DefaultCurrency
	}
	sign := ""
	v := cents
	if v < 0 {
		sign = "-"
		v = -v
	}
	return fmt.Sprintf("%s %s%d.%02d", cur, sign, v/100, v%100)
}

func translateApprovalStatus(status string, overdue bool) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case StatusPending:
		if overdue {
			return "审批中（超时）"
		}
		return "审批中"
	case StatusApproved:
		return "已通过"
	case StatusRejected:
		return "已驳回"
	case StatusReturned:
		return "已退回"
	case StatusCancelled:
		return "已撤回"
	default:
		return "审批中"
	}
}
