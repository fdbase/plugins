package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const erpMobileMaxItems = 10

// handleMobileSummary serves GET /mobile/summary (host proxy: /api/v1/ext/routes/ext-erp-sync/mobile/summary)
// returning a tenant-scoped, RBAC-checked, XSS-sanitized `tone.blocks/v1` (default) or `tone.blocks/v2` (`?schema=v2`) summary card.
func (p *Plugin) handleMobileSummary(ctx context.Context, principal extsdk.Principal, queryVals url.Values) wireclient.HTTPInvokeResult {
	if err := checkAuth(principal, false); err != nil {
		return p.errorHTTPResult(err)
	}
	tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if err != nil {
		return p.errorHTTPResult(err)
	}

	conns, err := p.store.ListConnections(tenantCtx)
	if err != nil {
		return p.errorHTTPResult(err)
	}
	sum, err := p.store.Summary(tenantCtx)
	if err != nil {
		return p.errorHTTPResult(err)
	}
	conflicts, _ := p.store.ListRecords(tenantCtx, ListRecordsFilter{
		ConflictState: ConflictPending,
		Limit:         erpMobileMaxItems,
	})

	children := []*appstorekit.ToneIRBlock{
		{
			ID:    "erp_summary_metrics",
			Type:  "MetricStrip",
			Title: "ERP 与数据源同步概览",
			Binding: map[string]any{
				"ontology_uri": "ontology://erp_sync/erp_connection",
				"metrics": []map[string]any{
					{"field_key": "fld_connections_total", "aggregate": "count", "label": "已配置数据源"},
					{"field_key": "fld_records_total", "aggregate": "count", "label": "已同步记录"},
					{"field_key": "fld_conflicts_open", "aggregate": "count", "label": "待裁决冲突"},
					{"field_key": "fld_total_amount", "aggregate": "sum", "label": "同步金额合计"},
				},
			},
			Items: []map[string]any{
				appstorekit.MetricItem("fld_connections_total", "已配置数据源", strconv.Itoa(sum.ConnectionsTotal)),
				appstorekit.MetricItem("fld_records_total", "已同步记录", strconv.Itoa(sum.RecordsTotal)),
				appstorekit.MetricItem("fld_conflicts_open", "待裁决冲突", strconv.Itoa(sum.ConflictsOpen)),
				appstorekit.MetricItem("fld_total_amount", "同步金额合计", "CNY "+FormatCents(sum.TotalAmountCents)),
			},
		},
	}

	if sum.RecordsTotal > 0 {
		cleanRecords := sum.RecordsTotal - sum.ConflictsOpen
		if cleanRecords < 0 {
			cleanRecords = 0
		}
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "erp_health_chart",
			Type:  "ChartBlock",
			Title: "记录对账健康度",
			Chart: &appstorekit.ToneIRChart{
				ChartType: "BreakdownBar",
				Data: []appstorekit.ToneIRChartPoint{
					{Label: "已对齐记录", Value: float64(cleanRecords)},
					{Label: "待裁决冲突", Value: float64(sum.ConflictsOpen)},
				},
			},
			Binding: map[string]any{
				"x_field_key": "fld_state",
				"y_field_key": "fld_count",
			},
		})
	}

	if len(conflicts) > 0 {
		rows := make([][]any, 0, len(conflicts))
		for _, rec := range conflicts {
			rows = append(rows, []any{
				appstorekit.SanitizeToneIRText(rec.Name, 64),
				appstorekit.SanitizeToneIRText(rec.EntityType, 24),
				appstorekit.SanitizeToneIRText(rec.Currency+" "+FormatCents(rec.AmountCents), 32),
				"待裁决冲突",
			})
		}
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "erp_conflicts_grid",
			Type:  "DataGridBlock",
			Title: "待裁决同步冲突",
			Binding: map[string]any{
				"ontology_uri": "ontology://erp_sync/erp_record",
				"source":       "ontology://erp_sync/erp_record",
				"field_keys":   []string{"fld_name", "fld_entity_type", "fld_amount", "fld_conflict_state"},
			},
			Columns: []appstorekit.ToneIRColumn{
				{FieldKey: "fld_name", Label: "业务记录"},
				{FieldKey: "fld_entity_type", Label: "实体类型"},
				{FieldKey: "fld_amount", Label: "金额"},
				{FieldKey: "fld_conflict_state", Label: "状态"},
			},
			Rows: rows,
		})
	} else if len(conns) > 0 {
		limit := len(conns)
		if limit > erpMobileMaxItems {
			limit = erpMobileMaxItems
		}
		rows := make([][]any, 0, limit)
		for _, c := range conns[:limit] {
			statusLabel := "正常"
			if c.LastTestStatus == "failed" {
				statusLabel = "连接异常"
			} else if c.LastTestStatus == "untested" || c.LastTestStatus == "" {
				statusLabel = "未测试"
			}
			rows = append(rows, []any{
				appstorekit.SanitizeToneIRText(c.Name, 64),
				appstorekit.SanitizeToneIRText(c.AdapterKind, 32),
				appstorekit.SanitizeToneIRText(c.DefaultEntity, 24),
				statusLabel,
			})
		}
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "erp_connections_grid",
			Type:  "DataGridBlock",
			Title: "ERP 与数据源连接列表",
			Binding: map[string]any{
				"ontology_uri": "ontology://erp_sync/erp_connection",
				"source":       "ontology://erp_sync/erp_connection",
				"field_keys":   []string{"fld_name", "fld_adapter", "fld_entity", "fld_status"},
			},
			Columns: []appstorekit.ToneIRColumn{
				{FieldKey: "fld_name", Label: "连接名称"},
				{FieldKey: "fld_adapter", Label: "适配器"},
				{FieldKey: "fld_entity", Label: "默认实体"},
				{FieldKey: "fld_status", Label: "状态"},
			},
			Rows: rows,
		})
	} else {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "erp_empty_state",
			Type:  "PropertyDrawer",
			Title: "暂未配置 ERP 数据源",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_empty_hint", "当前状态", "当前空间尚未配置金蝶、用友或只读数据库连接"),
				appstorekit.MetricItem("fld_desktop_tip", "完整操作", "请在 Web 端或桌面端配置加密凭据并试跑对账"),
			},
		})
	}

	children = append(children, &appstorekit.ToneIRBlock{
		ID:    "erp_refresh_action",
		Type:  "RunAgentButton",
		Title: "刷新 ERP 同步状态",
		Action: map[string]any{
			"target": fmt.Sprintf("/api/v1/ext/routes/%s/mobile/summary", p.cfg.Slug),
		},
	})

	doc := appstorekit.NewMobileSummaryDocument(
		"ext_erp_sync_mobile_summary",
		"金蝶用友与库同步",
		"展示当前空间 ERP 数据源健康度、同步记录总量与待裁决冲突摘要。",
		children,
	)
	if queryVals != nil && appstorekit.IsToneIRV2(queryVals.Encode()) {
		v2Doc, err := appstorekit.UpgradeMobileSummaryToV2(
			doc,
			&extsdk.ToneDataQuery{
				Source:         "ontology://erp_sync/erp_record",
				Method:         "GET",
				FieldKeys:      []string{"fld_name", "fld_entity_type", "fld_amount", "fld_conflict_state"},
				RefreshSeconds: 30,
			},
			"erp_v2_sync_action",
			"执行增量对账同步",
			&extsdk.ToneActionSubmit{
				Target:         fmt.Sprintf("/api/v1/ext/routes/%s/sync/run", p.cfg.Slug),
				Method:         "POST",
				PayloadFields:  []string{"fld_connection_id", "fld_entity_type"},
				StaticPayload:  map[string]any{"dry_run": true},
				ConfirmMessage: "确认触发 ERP 增量对账试跑？",
			},
		)
		if err != nil {
			return jsonHTTPResult(http.StatusInternalServerError, map[string]any{"error": "failed to build tone.blocks/v2 summary"})
		}
		doc = v2Doc
	}
	return jsonHTTPResult(http.StatusOK, doc)
}
