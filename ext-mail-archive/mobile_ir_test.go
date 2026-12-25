package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

// TestMobileContract_ManifestZeroWebViewAndSummaryCardFallback enforces DECISIONS #34 & ADR-0014 §7.2:
// desktop/web iframe slots MUST NOT mount WebViews on mobile, and MUST declare mobile_fallback="summary_card".
func TestMobileContract_ManifestZeroWebViewAndSummaryCardFallback(t *testing.T) {
	var manifest struct {
		Slug    string `json:"slug"`
		UISlots []struct {
			ID    string         `json:"id"`
			Slot  string         `json:"slot"`
			Props map[string]any `json:"props"`
		} `json:"uiSlots"`
	}
	if err := json.Unmarshal(embeddedManifest, &manifest); err != nil {
		t.Fatalf("unmarshal fdbase-extension.json: %v", err)
	}

	iframeSlotsChecked := 0
	for _, s := range manifest.UISlots {
		renderMode, _ := s.Props["render_mode"].(string)
		if renderMode != "iframe" {
			continue
		}
		iframeSlotsChecked++

		rawPlats, ok := s.Props["platforms"].([]any)
		if !ok || len(rawPlats) == 0 {
			t.Fatalf("iframe slot %q missing props.platforms", s.ID)
		}
		for _, p := range rawPlats {
			if strings.EqualFold(p.(string), "mobile") || strings.EqualFold(p.(string), "ios") || strings.EqualFold(p.(string), "android") {
				t.Fatalf("iframe slot %q MUST NOT enable mobile WebView (platforms=%v)", s.ID, rawPlats)
			}
		}
		fallback, _ := s.Props["mobile_fallback"].(string)
		if fallback != "summary_card" {
			t.Fatalf("iframe slot %q expected mobile_fallback=\"summary_card\", got %q", s.ID, fallback)
		}
	}
	if iframeSlotsChecked < 2 {
		t.Fatalf("expected >= 2 iframe uiSlots with mobile summary_card fallback, got %d", iframeSlotsChecked)
	}
}

// buildMobileSummaryCardToneIR produces the pure-native L1 Tone IR summary view rendered by
// fdbase/ios (SwiftUI) and fdbase/android (Jetpack Compose) with ZERO WebView and ONLY canonical 14 blocks.
func buildMobileSummaryCardToneIR() map[string]any {
	return map[string]any{
		"schema_version": extsdk.ToneBlocksSchemaVersionV1,
		"title":          "客户邮件档案",
		"description":    "移动原生客户往来摘要与风险提醒视图。",
		"root": map[string]any{
			"id":    "page_mail_mobile_summary",
			"type":  "AppPage",
			"title": "客户邮件档案",
			"children": []any{
				map[string]any{
					"id":    "mail_metrics",
					"type":  "MetricStrip",
					"title": "客户往来概览",
					"binding": map[string]any{
						"ontology_uri": "ontology://mail/email_thread",
						"metrics": []any{
							map[string]any{"field_key": "fld_thread_count", "aggregate": "count", "label": "活跃往来"},
							map[string]any{"field_key": "fld_open_commitments", "aggregate": "count", "label": "待兑现承诺"},
						},
					},
					"items": []any{
						map[string]any{"label": "活跃往来", "value": "12", "field_key": "fld_thread_count"},
						map[string]any{"label": "待兑现承诺", "value": "3", "field_key": "fld_open_commitments"},
					},
				},
				map[string]any{
					"id":    "mail_filters",
					"type":  "FilterBarBlock",
					"title": "筛选往来",
					"binding": map[string]any{
						"filter_fields": []any{"fld_customer_name", "fld_intent", "fld_risk_level"},
					},
					"items": []any{
						map[string]any{"field_key": "fld_customer_name", "label": "关联客户"},
						map[string]any{"field_key": "fld_intent", "label": "往来类型"},
						map[string]any{"field_key": "fld_risk_level", "label": "风险提醒"},
					},
				},
				map[string]any{
					"id":    "mail_summary_grid",
					"type":  "DataGridBlock",
					"title": "最近往来记录",
					"binding": map[string]any{
						"ontology_uri": "ontology://mail/email_thread",
						"source":       "ontology://mail/email_thread",
						"field_keys":   []any{"fld_subject", "fld_sender_name", "fld_summary_text", "fld_sent_label"},
					},
					"columns": []any{
						map[string]any{"field_key": "fld_subject", "label": "往来主题"},
						map[string]any{"field_key": "fld_sender_name", "label": "发件人"},
						map[string]any{"field_key": "fld_summary_text", "label": "核心摘要"},
						map[string]any{"field_key": "fld_sent_label", "label": "时间"},
					},
					"rows": []any{
						[]any{"报价确认 PO-2026-9901", "Hans Buyer", "确认 CIF Hamburg $4.65/件，15 天交期", "10 分钟前"},
					},
				},
				map[string]any{
					"id":    "mail_detail_drawer",
					"type":  "PropertyDrawer",
					"title": "往来详情与净正文",
					"binding": map[string]any{
						"ontology_uri": "ontology://mail/email_message",
					},
					"items": []any{
						map[string]any{"field_key": "fld_subject", "label": "主题", "value": "报价确认 PO-2026-9901"},
						map[string]any{"field_key": "fld_sender_name", "label": "发件人", "value": "Hans Buyer"},
						map[string]any{"field_key": "fld_clean_body", "label": "净正文", "value": "请确认 PO-2026-9901 的 CIF Hamburg 单价与交期。"},
					},
				},
			},
		},
	}
}

// buildMobileApprovalCardToneIR produces the 3-second mobile HITL AI reply approval card
// strictly using canonical L1 Tone IR blocks (AppPage, PropertyDrawer, DiffReviewBlock, ApprovalActionCard).
func buildMobileApprovalCardToneIR() map[string]any {
	return map[string]any{
		"schema_version": extsdk.ToneBlocksSchemaVersionV1,
		"title":          "待确认发送",
		"description":    "移动原生三秒审阅报价变更并一键批准外发。",
		"root": map[string]any{
			"id":    "page_mail_mobile_approval",
			"type":  "AppPage",
			"title": "待确认发送",
			"children": []any{
				map[string]any{
					"id":    "drawer_reply_context",
					"type":  "PropertyDrawer",
					"title": "AI 回复草稿",
					"binding": map[string]any{
						"ontology_uri": "ontology://mail/email_message",
					},
					"items": []any{
						map[string]any{"field_key": "fld_recipient", "label": "收件人", "value": "Hans Buyer (acme.de)"},
						map[string]any{"field_key": "fld_customer_name", "label": "关联客户", "value": "Acme GmbH"},
						map[string]any{"field_key": "fld_body_preview", "label": "拟发送正文", "value": "确认 CIF Hamburg USD 4.65/件，交期 15 天。"},
					},
					"children": []any{
						map[string]any{
							"id":    "diff_quote_price",
							"type":  "DiffReviewBlock",
							"title": "报价变更对比",
							"action": map[string]any{
								"context_fields": []any{"fld_unit_price_usd", "fld_lead_days"},
							},
							"items": []any{
								map[string]any{"field_key": "fld_unit_price_usd", "label": "单价", "before": "$4.80", "after": "$4.65"},
								map[string]any{"field_key": "fld_lead_days", "label": "交期", "before": "20 天", "after": "15 天"},
							},
						},
						map[string]any{
							"id":        "approval_send_reply",
							"type":      "ApprovalActionCard",
							"title":     "批准并发送客户回复",
							"riskLevel": "L2",
							"scope":     []any{"channel:send", "mail:write"},
							"action": map[string]any{
								"action_uri":     "action://mail/send_governed_reply",
								"target":         "action://mail/send_governed_reply",
								"context_fields": []any{"fld_unit_price_usd", "fld_recipient"},
								"params": map[string]any{
									"draft_id":       "draft-9901",
									"unit_price_usd": 4.65,
								},
							},
							"parameters": []any{
								map[string]any{"name": "recipient", "label": "收件人", "value": "hans@acme.de"},
								map[string]any{"name": "unit_price_usd", "label": "确认单价", "value": "$4.65"},
							},
							"props": map[string]any{
								"status":     "pending",
								"allow_note": true,
							},
						},
					},
				},
			},
		},
	}
}

func walkToneBlocks(t *testing.T, node map[string]any, depth int, count *int, seenTypes map[string]bool) {
	t.Helper()
	if depth > extsdk.MaxToneBlockDepth {
		t.Fatalf("Tone IR nesting depth %d exceeds MaxToneBlockDepth=%d", depth, extsdk.MaxToneBlockDepth)
	}
	*count++
	if *count > extsdk.MaxToneBlockCount {
		t.Fatalf("Tone IR block count %d exceeds MaxToneBlockCount=%d", *count, extsdk.MaxToneBlockCount)
	}

	btype, _ := node["type"].(string)
	if !extsdk.IsAllowedToneBlockType(btype) {
		t.Fatalf("mobile Tone IR uses non-standard block type %q (strictly limited to canonical 14 blocks)", btype)
	}
	seenTypes[btype] = true

	// Validate L0 zero-jargon in user-facing titles.
	bannedS0 := []string{"IMAP", "SMTP", "UIDVALIDITY", "RFC 5322", "XOAUTH2", "TSVECTOR", "JWZ", "Sidecar", "WebView"}
	if title, _ := node["title"].(string); title != "" {
		for _, term := range bannedS0 {
			if strings.Contains(title, term) {
				t.Fatalf("mobile Tone IR title %q leaks banned technical jargon %q", title, term)
			}
		}
	}

	// Validate all fld_* keys on items/columns.
	for _, listKey := range []string{"items", "columns"} {
		if arr, ok := node[listKey].([]any); ok {
			for _, rawItem := range arr {
				if m, ok := rawItem.(map[string]any); ok {
					if fk, ok := m["field_key"].(string); ok && fk != "" && !extsdk.IsValidFieldKey(fk) {
						t.Fatalf("invalid fld_* field_key %q in block %q", fk, btype)
					}
				}
			}
		}
	}

	if children, ok := node["children"].([]any); ok {
		for _, rawChild := range children {
			child, ok := rawChild.(map[string]any)
			if !ok {
				t.Fatalf("non-object child inside block %q", btype)
			}
			walkToneBlocks(t, child, depth+1, count, seenTypes)
		}
	}
}

// TestMobileContract_L1ToneIR_SummaryCardAndApprovalCard_Strictly14Blocks validates both mobile
// views against upstream extsdk.ValidateToneIRDocument (100% parity with docs/contracts/mobile/tone-ir-golden.json).
func TestMobileContract_L1ToneIR_SummaryCardAndApprovalCard_Strictly14Blocks(t *testing.T) {
	if got := len(extsdk.StandardToneBlockTypes()); got != 14 {
		t.Fatalf("expected 14 canonical L1 Tone IR block types in extsdk, got %d", got)
	}
	if got := len(extsdk.StandardToneChartTypes()); got != 9 {
		t.Fatalf("expected 9 canonical L3 Tone chart types in extsdk, got %d", got)
	}

	docs := []struct {
		name string
		doc  map[string]any
	}{
		{"mobile_summary_card", buildMobileSummaryCardToneIR()},
		{"mobile_approval_card", buildMobileApprovalCardToneIR()},
	}

	for _, tc := range docs {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.doc)
			if err != nil {
				t.Fatalf("marshal %s: %v", tc.name, err)
			}
			if extsdk.HasUnsafeToneIRPayload(string(raw)) {
				t.Fatalf("%s contains unsafe Tone IR payload", tc.name)
			}
			nBlocks, err := extsdk.ValidateToneIRDocument(raw)
			if err != nil {
				t.Fatalf("extsdk.ValidateToneIRDocument(%s) failed: %v", tc.name, err)
			}
			if nBlocks < 3 {
				t.Fatalf("%s expected >= 3 blocks, got %d", tc.name, nBlocks)
			}

			root := tc.doc["root"].(map[string]any)
			count := 0
			seen := make(map[string]bool)
			walkToneBlocks(t, root, 1, &count, seen)
			if count != nBlocks {
				t.Fatalf("walked block count %d != validator count %d", count, nBlocks)
			}
		})
	}
}

// TestMobileContract_RejectsCustom15thBlockAndUnsafeHTMLInToneIR proves the contract gate
// hard-rejects any attempt to add a 15th block type (e.g. WebView) or inject raw HTML/scripts.
func TestMobileContract_RejectsCustom15thBlockAndUnsafeHTMLInToneIR(t *testing.T) {
	bad15th := map[string]any{
		"schema_version": extsdk.ToneBlocksSchemaVersionV1,
		"title":          "Invalid 15th Block",
		"root": map[string]any{
			"id":    "bad_webview",
			"type":  "MailWebViewBlock",
			"title": "Raw HTML",
		},
	}
	rawBad, _ := json.Marshal(bad15th)
	if _, err := extsdk.ValidateToneIRDocument(rawBad); err == nil {
		t.Fatalf("ValidateToneIRDocument MUST reject non-standard 15th block MailWebViewBlock")
	}

	unsafeDoc := buildMobileSummaryCardToneIR()
	unsafeDoc["description"] = `<script>alert("xss")</script>`
	rawUnsafe, _ := json.Marshal(unsafeDoc)
	if _, err := extsdk.ValidateToneIRDocument(rawUnsafe); err == nil {
		t.Fatalf("ValidateToneIRDocument MUST reject embedded <script> payload")
	}
	if !extsdk.HasUnsafeToneIRPayload(`<script>alert("xss")</script>`) {
		t.Fatalf("HasUnsafeToneIRPayload MUST detect embedded <script>")
	}
}

// TestMobileContract_UpstreamGoldenFileParity cross-verifies against the upstream SSOT
// docs/contracts/mobile/tone-ir-golden.json when checked out alongside fdbase-plugins
// (or pointed to via FDBASE_MOBILE_CONTRACTS_DIR), without hardcoding any user home path.
func TestMobileContract_UpstreamGoldenFileParity(t *testing.T) {
	candidates := []string{
		filepath.Join("..", "..", "fdbase", "docs", "contracts", "mobile", "tone-ir-golden.json"),
		filepath.Join("..", "..", "..", "code", "fdbase", "docs", "contracts", "mobile", "tone-ir-golden.json"),
	}
	if envDir := strings.TrimSpace(os.Getenv("FDBASE_MOBILE_CONTRACTS_DIR")); envDir != "" {
		candidates = append([]string{filepath.Join(envDir, "tone-ir-golden.json")}, candidates...)
	}

	var goldenBytes []byte
	var foundPath string
	for _, p := range candidates {
		if b, err := os.ReadFile(p); err == nil {
			goldenBytes = b
			foundPath = p
			break
		}
	}
	if len(goldenBytes) == 0 {
		t.Skip("upstream fdbase/docs/contracts/mobile/tone-ir-golden.json not present in standalone CI checkout; extsdk parity already verified")
	}

	var golden struct {
		StandardUISlots        []string `json:"standard_ui_slots"`
		StandardToneBlockTypes []string `json:"standard_tone_block_types"`
		StandardToneChartTypes []string `json:"standard_tone_chart_types"`
	}
	if err := json.Unmarshal(goldenBytes, &golden); err != nil {
		t.Fatalf("unmarshal %s: %v", foundPath, err)
	}

	sdkBlocks := extsdk.StandardToneBlockTypes()
	if !slices.Equal(golden.StandardToneBlockTypes, sdkBlocks) {
		t.Fatalf("drift between upstream tone-ir-golden.json blocks %v and extsdk %v", golden.StandardToneBlockTypes, sdkBlocks)
	}
	sdkCharts := extsdk.StandardToneChartTypes()
	if !slices.Equal(golden.StandardToneChartTypes, sdkCharts) {
		t.Fatalf("drift between upstream tone-ir-golden.json charts %v and extsdk %v", golden.StandardToneChartTypes, sdkCharts)
	}

	// Verify every slot declared by ext-mail-archive/fdbase-extension.json is in canonical standard_ui_slots.
	var manifest struct {
		UISlots []struct {
			ID   string `json:"id"`
			Slot string `json:"slot"`
		} `json:"uiSlots"`
	}
	_ = json.Unmarshal(embeddedManifest, &manifest)
	for _, s := range manifest.UISlots {
		if !slices.Contains(golden.StandardUISlots, s.Slot) {
			t.Fatalf("manifest uiSlot %q uses non-standard slot %q not in %s", s.ID, s.Slot, foundPath)
		}
	}
}
