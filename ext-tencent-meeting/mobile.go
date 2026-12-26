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
	"github.com/fdbase/plugins/ext-tencent-meeting/store"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const wemeetMobileMaxItems = 10

// handleMobileSummary serves GET /mobile/summary (host proxy: /api/v1/ext/routes/ext-tencent-meeting/mobile/summary)
// returning a live tenant+RBAC-filtered `tone.blocks/v1` summary card by default,
// or a validated `tone.blocks/v2` document with declarative `data_query` and `action_submit` when `?schema=v2` is requested.
func (p *Plugin) handleMobileSummary(ctx context.Context, principal extsdk.Principal, rawQuery string) wireclient.HTTPInvokeResult {
	if err := appstorekit.RequireReadAccess(principal); err != nil {
		return wireclient.JSONResponse(http.StatusUnauthorized, map[string]string{"error": "authentication required"})
	}
	scope := appstorekit.ExtractTenant(principal)
	if scope.IsEmpty() {
		return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": "missing tenant org_id or space_id"})
	}
	q, _ := url.ParseQuery(rawQuery)
	reqSpace := strings.TrimSpace(q.Get("space_id"))
	if reqSpace == "" {
		reqSpace = strings.TrimSpace(q.Get("space_slug"))
	}
	if reqSpace != "" && reqSpace != scope.SpaceID {
		return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"error": "cross-space access forbidden"})
	}

	txCtx := appstorekit.WithTenant(extsdk.WithPrincipal(ctx, principal), scope)
	recs, _, err := p.store.ListMeetingImports(txCtx, store.ListMeetingsFilter{
		OrgID:     scope.OrgID,
		SpaceID:   scope.SpaceID,
		SpaceSlug: scope.SpaceID,
		Limit:     50,
	})
	if err != nil {
		return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": p.scrub(err.Error())})
	}
	jobs, _ := p.store.ListIngestJobs(txCtx, scope.SpaceID, 20)

	aiSummaryCount := 0
	syncedCount := 0
	for _, r := range recs {
		if r.Payload.AISummary != nil && strings.TrimSpace(r.Payload.AISummary.Overview) != "" {
			aiSummaryCount++
		}
		if r.VFSRelPath != "" || r.FDBMeetingID != "" {
			syncedCount++
		}
	}
	activeJobs := 0
	for _, j := range jobs {
		if j.Status == "queued" || j.Status == "running" {
			activeJobs++
		}
	}

	children := []*appstorekit.ToneIRBlock{
		{
			ID:    "wemeet_summary_metrics",
			Type:  "MetricStrip",
			Title: "腾讯会议导入概览",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_meeting_total", "已导入会议", strconv.Itoa(len(recs))),
				appstorekit.MetricItem("fld_ai_summary_total", "含 AI 纪要", strconv.Itoa(aiSummaryCount)),
				appstorekit.MetricItem("fld_synced_total", "已同步沉淀", strconv.Itoa(syncedCount)),
				appstorekit.MetricItem("fld_active_jobs", "进行中任务", strconv.Itoa(activeJobs)),
			},
		},
	}

	if len(recs) == 0 {
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "wemeet_empty_state",
			Type:  "PropertyDrawer",
			Title: "暂无已导入会议记录",
			Items: []map[string]any{
				appstorekit.MetricItem("fld_empty_hint", "当前空间", scope.SpaceID),
				appstorekit.MetricItem("fld_desktop_tip", "操作提示", "可在 Web 端或桌面端导入腾讯会议逐字稿、纪要或配置企业同步"),
			},
		})
	} else {
		limit := len(recs)
		if limit > wemeetMobileMaxItems {
			limit = wemeetMobileMaxItems
		}
		rows := make([][]any, 0, limit)
		for _, r := range recs[:limit] {
			title := appstorekit.SanitizeToneIRText(r.Payload.Title, 80)
			if title == "" {
				title = appstorekit.SanitizeToneIRText(r.CanonicalKey, 48)
			}
			sinkState := "待同步"
			if r.VFSRelPath != "" || r.FDBMeetingID != "" {
				sinkState = "已沉淀"
			}
			rows = append(rows, []any{
				title,
				fmt.Sprintf("Q%d", int(r.QualityRank)),
				sinkState,
				r.UpdatedAt.UTC().Format("2006-01-02 15:04"),
			})
		}
		children = append(children, &appstorekit.ToneIRBlock{
			ID:    "wemeet_recent_meetings_grid",
			Type:  "DataGridBlock",
			Title: "近期导入会议",
			Columns: []appstorekit.ToneIRColumn{
				{FieldKey: "fld_meeting_title", Label: "会议主题"},
				{FieldKey: "fld_quality_rank", Label: "来源质量"},
				{FieldKey: "fld_sink_status", Label: "同步状态"},
				{FieldKey: "fld_updated_at", Label: "更新时间"},
			},
			Rows: rows,
		})
	}

	doc := appstorekit.NewMobileSummaryDocument(
		"ext_tencent_meeting_mobile_summary",
		"腾讯会议导入",
		"展示当前空间已导入的腾讯会议逐字稿、AI 纪要与同步任务摘要。",
		children,
	)
	if appstorekit.IsToneIRV2(rawQuery) {
		slug := strings.TrimSpace(p.cfg.Slug)
		if slug == "" {
			slug = "ext-tencent-meeting"
		}
		meetingsRoute := fmt.Sprintf("/api/v1/ext/routes/%s/meetings", slug)
		syncRoute := fmt.Sprintf("/api/v1/ext/routes/%s/sync/trigger", slug)
		v2Doc, err := appstorekit.UpgradeMobileSummaryToV2(
			doc,
			&extsdk.ToneDataQuery{
				Source:         meetingsRoute,
				Method:         "GET",
				FieldKeys:      []string{"fld_meeting_total", "fld_ai_summary_total", "fld_synced_total", "fld_active_jobs"},
				RefreshSeconds: 30,
			},
			"wemeet_sync_action_form",
			"触发腾讯会议同步",
			&extsdk.ToneActionSubmit{
				Target:         syncRoute,
				Method:         "POST",
				ConfirmMessage: "确认立即拉取当前空间的腾讯会议最新逐字稿与 AI 纪要？",
				PayloadFields:  []string{"fld_space_id", "fld_sync_window_days"},
				RefreshQueries: []string{meetingsRoute},
			},
		)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"error": "failed to build tone.blocks/v2 summary"})
		}
		return wireclient.JSONResponse(http.StatusOK, v2Doc)
	}
	return wireclient.JSONResponse(http.StatusOK, doc)
}
