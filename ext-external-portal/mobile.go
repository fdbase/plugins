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

const portalMobileMaxItems = 10

// handleMobileSummary serves GET /mobile/summary (host proxy: /api/v1/ext/routes/ext-external-portal/mobile/summary)
// returning a tenant-scoped, RBAC-checked, XSS-sanitized `tone.blocks/v1` mobile summary card by default,
// or a validated `tone.blocks/v2` document with declarative `data_query` and `action_submit` when `?schema=v2` is requested.
// Internal whispers, stripped confidential field lists, and guest link tokens are NEVER exposed here.
func (p *Plugin) handleMobileSummary(ctx context.Context, principal extsdk.Principal, rawQuery string) wireclient.HTTPInvokeResult {
	if err := requireInternalPrincipal(principal, false); err != nil {
		return p.internalJSONError(err)
	}
	tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if err != nil {
		return p.internalJSONError(err)
	}

	q, _ := url.ParseQuery(rawQuery)
	statusFilter := strings.TrimSpace(q.Get("status"))
	roleFilter := strings.TrimSpace(q.Get("role"))
	queryFilter := strings.TrimSpace(q.Get("q"))

	allPortals, err := p.store.ListPortals(tenantCtx, scope, "", "", "")
	if err != nil {
		return p.internalJSONError(err)
	}
	summary := computePortalSummary(allPortals)

	visible := allPortals
	if statusFilter != "" || roleFilter != "" || queryFilter != "" {
		visible = make([]PortalRecord, 0, len(allPortals))
		for _, rec := range allPortals {
			if matchesPortalFilter(rec, statusFilter, roleFilter, queryFilter) {
				visible = append(visible, rec)
			}
		}
	}

	children := []*appstorekit.ToneIRBlock{
		{
			ID:    "portal_summary_metrics",
			Type:  "MetricStrip",
			Title: "外部对账链接概览",
			Binding: map[string]any{
				"ontology_uri": "ontology://external_portal/portal_link",
				"metrics": []map[string]any{
					{"field_key": "fld_portal_total", "aggregate": "count", "label": "累计对账页"},
					{"field_key": "fld_portal_active", "aggregate": "count", "label": "待对方确认"},
					{"field_key": "fld_open_disputes", "aggregate": "count", "label": "待处理争议"},
					{"field_key": "fld_portal_signed", "aggregate": "count", "label": "已电子签认"},
				},
			},
			Items: []map[string]any{
				appstorekit.MetricItem("fld_portal_total", "累计对账页", strconv.Itoa(summary.Total)),
				appstorekit.MetricItem("fld_portal_active", "待对方确认", strconv.Itoa(summary.Active)),
				appstorekit.MetricItem("fld_open_disputes", "待处理争议", strconv.Itoa(summary.OpenDisputes)),
				appstorekit.MetricItem("fld_portal_signed", "已电子签认", strconv.Itoa(summary.Signed)),
			},
		},
	}

	if summary.Total > 0 {
		inactive := summary.Revoked + summary.Expired
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "portal_status_chart",
			Type:  "ChartBlock",
			Title: "对账单状态分布",
			Chart: &appstorekit.ToneIRChart{
				ChartType: "BreakdownBar",
				Data: []appstorekit.ToneIRChartPoint{
					{Label: "待确认", Value: float64(summary.Active)},
					{Label: "有争议", Value: float64(summary.Disputed)},
					{Label: "已签认", Value: float64(summary.Signed)},
					{Label: "已失效", Value: float64(inactive)},
				},
			},
			Binding: map[string]any{
				"x_field_key": "fld_portal_status",
				"y_field_key": "fld_portal_count",
			},
		})
	}

	if len(visible) == 0 {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "portal_empty_state",
			Type:  "PropertyDrawer",
			Title: "暂无外部对账链接",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_empty_hint", "当前状态", "当前空间尚未发出免登录对账页"),
				appstorekit.MetricItem("fld_desktop_tip", "完整操作", "可在 Web 或桌面工作台一键生成免登录对账链接与查看电子签认存证"),
			},
		})
	} else {
		limit := len(visible)
		if limit > portalMobileMaxItems {
			limit = portalMobileMaxItems
		}
		rows := make([][]any, 0, limit)
		for _, rec := range visible[:limit] {
			docLabel := appstorekit.SanitizeToneIRText(rec.DocNo+" "+rec.Title, 80)
			partner := appstorekit.SanitizeToneIRText(rec.PartnerName, 48)
			openDisputes := 0
			for _, d := range rec.Disputes {
				if d.Status == "open" {
					openDisputes++
				}
			}
			amount := appstorekit.SanitizeToneIRText(strings.TrimSpace(rec.Currency+" "+rec.TotalAmount), 32)
			if amount == "" {
				amount = "—"
			}
			rows = append(rows, []any{
				docLabel,
				partner,
				translatePortalMobileStatus(rec.Status),
				fmt.Sprintf("%d 争议 / %s", openDisputes, amount),
			})
		}
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "portal_recent_grid",
			Type:  "DataGridBlock",
			Title: "近期外部对账单",
			Binding: map[string]any{
				"ontology_uri": "ontology://external_portal/portal_link",
				"source":       "ontology://external_portal/portal_link",
				"field_keys":   []string{"fld_doc_label", "fld_partner_name", "fld_portal_status", "fld_dispute_amount"},
			},
			Columns: []appstorekit.ToneIRColumn{
				{FieldKey: "fld_doc_label", Label: "对账单据"},
				{FieldKey: "fld_partner_name", Label: "对账对象"},
				{FieldKey: "fld_portal_status", Label: "状态"},
				{FieldKey: "fld_dispute_amount", Label: "争议 / 金额"},
			},
			Rows: rows,
		})
	}

	children = append(children, &appstorekit.ToneIRBlock{
		ID:    "portal_refresh_action",
		Type:  "RunAgentButton",
		Title: "刷新对账进展",
		Action: map[string]any{
			"target": fmt.Sprintf("/api/v1/ext/routes/%s/mobile/summary", p.cfg.Slug),
			"params": map[string]any{
				"status": appstorekit.SanitizeToneIRText(statusFilter, 32),
				"role":   appstorekit.SanitizeToneIRText(roleFilter, 32),
			},
		},
	})

	doc := appstorekit.NewMobileSummaryDocument(
		"ext_external_portal_mobile_summary",
		"客户与供应商免登录对账页",
		"展示当前空间发出的外部对账链接进度、待处理争议与电子签认统计。",
		children,
	)
	if appstorekit.IsToneIRV2(rawQuery) {
		slug := strings.TrimSpace(p.cfg.Slug)
		if slug == "" {
			slug = "ext-external-portal"
		}
		portalsRoute := fmt.Sprintf("/api/v1/ext/routes/%s/portals", slug)
		v2Doc, err := appstorekit.UpgradeMobileSummaryToV2(
			doc,
			&extsdk.ToneDataQuery{
				Source:         portalsRoute,
				Method:         "GET",
				FieldKeys:      []string{"fld_portal_total", "fld_portal_active", "fld_open_disputes", "fld_portal_signed"},
				RefreshSeconds: 30,
			},
			"portal_create_action_form",
			"发起外部对账页",
			&extsdk.ToneActionSubmit{
				Target:         portalsRoute,
				Method:         "POST",
				ConfirmMessage: "确认生成新的免登录外部对账链接？",
				PayloadFields:  []string{"fld_doc_no", "fld_title", "fld_partner_name", "fld_total_amount"},
				RefreshQueries: []string{portalsRoute},
			},
		)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": "failed to build tone.blocks/v2 summary"})
		}
		return wireclient.JSONResponse(http.StatusOK, v2Doc)
	}
	return wireclient.JSONResponse(http.StatusOK, doc)
}

func translatePortalMobileStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case StatusActive:
		return "待确认"
	case StatusDisputed:
		return "有争议"
	case StatusSigned:
		return "已签认"
	case StatusRevoked:
		return "已撤销"
	case StatusExpired:
		return "已过期"
	default:
		return "待确认"
	}
}
