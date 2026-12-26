package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func testMemberPrincipal(userID string) extsdk.Principal {
	return extsdk.Principal{
		UserID:    userID,
		OrgID:     "org_acme",
		SpaceSlug: "space_sales",
		Role:      extsdk.RoleMember,
		Scopes:    []string{"space:read", "space:write"},
	}
}

func fixedNow() time.Time {
	return time.Date(2026, time.May, 11, 10, 30, 0, 0, time.UTC) // 2026-W20 (Monday)
}

func TestManifestComplianceAndWireTools(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	m := plug.ManifestV2()
	if err := m.Validate(); err != nil {
		t.Fatalf("ManifestV2.Validate: %v", err)
	}
	if m.ID != "fdbase.ext-ambient-capture" || m.Slug != "ext-ambient-capture" || m.Version != "0.9.0" {
		t.Fatalf("unexpected manifest identity: id=%q slug=%q ver=%q", m.ID, m.Slug, m.Version)
	}
	if m.License != "Apache-2.0" {
		t.Fatalf("expected Apache-2.0, got %q", m.License)
	}
	if m.Runtime.Tier != extsdk.TierSidecar {
		t.Fatalf("expected sidecar tier, got %q", m.Runtime.Tier)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		t.Fatalf("expected empty egressDomains, got %v", m.Permissions.EgressDomains)
	}
	if m.Name["zh-CN"] != "拍照语音自动录单" || m.Name["en"] != "Instant Capture & Auto-Fill" {
		t.Fatalf("unexpected localized names: %+v", m.Name)
	}

	// Ensure zero technical jargon in user-facing descriptions.
	banned := []string{"ontology", "ambient capture", "shadow draft", "hitl", "kinetic", "sidecar"}
	for _, field := range []string{m.Name["zh-CN"], m.Name["en"], m.Description["zh-CN"], m.Description["en"]} {
		lower := strings.ToLower(field)
		for _, word := range banned {
			if strings.Contains(lower, word) {
				t.Fatalf("user-facing text %q contains forbidden jargon %q", field, word)
			}
		}
	}

	ctx := context.Background()
	rawList, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list rpcErr: %v", rpcErr)
	}
	var specs []extsdk.ToolSpec
	if err := json.Unmarshal(rawList, &specs); err != nil {
		t.Fatalf("unmarshal tool.list: %v", err)
	}
	if len(specs) != 6 {
		t.Fatalf("expected 6 tools, got %d", len(specs))
	}
	byName := make(map[string]extsdk.ToolSpec, 6)
	for _, s := range specs {
		if err := s.Validate(); err != nil {
			t.Fatalf("invalid ToolSpec %s: %v", s.Name, err)
		}
		byName[s.Name] = s
	}
	for _, ro := range []string{ToolCaptureListDrafts, ToolCaptureRenderQuote, ToolCaptureWeeklyReport} {
		if !byName[ro].ReadOnly || byName[ro].RiskLevel != extsdk.RiskL0 {
			t.Fatalf("tool %s must be ReadOnly L0, got %+v", ro, byName[ro])
		}
	}
	for _, rw := range []string{ToolCaptureIngest, ToolCaptureConfirmDraft, ToolCaptureRejectDraft} {
		if byName[rw].ReadOnly || byName[rw].RiskLevel != extsdk.RiskL1 {
			t.Fatalf("tool %s must be Write L1, got %+v", rw, byName[rw])
		}
	}

	rawHealth, rpcErr := plug.Dispatch(ctx, wireclient.MethodPluginHealth, nil)
	if rpcErr != nil {
		t.Fatalf("plugin.health rpcErr: %v", rpcErr)
	}
	var health extsdk.HealthStatus
	if err := json.Unmarshal(rawHealth, &health); err != nil {
		t.Fatalf("unmarshal health: %v", err)
	}
	if !health.Healthy || health.State != "ready" {
		t.Fatalf("unexpected health: %+v", health)
	}
}

func TestParseMoneyToCents_ExactIntegerArithmetic(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"0.01", 1},
		{"0.10", 10},
		{"0.29", 29},
		{"19.99", 1999},
		{"18.50", 1850},
		{"$14,250.00", 1425000},
		{"￥19,960.00", 1996000},
		{"5.1万", 5100000},
		{"12.5k", 1250000},
		{"1.235", 124},
		{"-12.34", -1234},
		{"RMB 120.5元", 12050},
	}
	for _, tc := range cases {
		got, err := parseMoneyToCents(tc.in)
		if err != nil {
			t.Fatalf("parseMoneyToCents(%q) unexpected err: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("parseMoneyToCents(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
	if formatMoney("USD", 1425000) != "$14,250.00" {
		t.Fatalf("unexpected formatMoney USD: %s", formatMoney("USD", 1425000))
	}
	if formatMoney("CNY", 1996000) != "¥19,960.00" {
		t.Fatalf("unexpected formatMoney CNY: %s", formatMoney("CNY", 1996000))
	}
}

func TestFourUnstructuredSourcesParsing(t *testing.T) {
	now := fixedNow()

	t.Run("email_english_po", func(t *testing.T) {
		raw := `From: Sarah Miller <sarah.miller@acme-trading.de>
Subject: PO / Inquiry - Bluetooth Speakers & Chargers
Date: Mon, 11 May 2026 09:15:00 +0200

Hi Team,
We (Acme Trading GmbH) would like to order the following items for delivery by 2026-06-01:
1. SKU: BT-200 Wireless Speaker - 500 pcs x $18.50 = $9,250.00
2. SKU: CH-065 GaN 65W Charger - 200 pcs @ $25.00 = $5,000.00
Total: $14,250.00
Contact: Sarah Miller, Tel: +49-30-5550192`

		p, err := ParseUnstructuredOrder(SourceTypeEmail, raw, "CNY", now)
		if err != nil {
			t.Fatalf("ParseUnstructuredOrder(email): %v", err)
		}
		if p.CustomerName != "Acme Trading GmbH" {
			t.Fatalf("customer_name = %q, want Acme Trading GmbH", p.CustomerName)
		}
		if p.ContactName != "Sarah Miller" {
			t.Fatalf("contact_name = %q, want Sarah Miller", p.ContactName)
		}
		if p.ContactEmail != "sarah.miller@acme-trading.de" {
			t.Fatalf("contact_email = %q", p.ContactEmail)
		}
		if p.ContactPhone != "+49-30-5550192" {
			t.Fatalf("contact_phone = %q", p.ContactPhone)
		}
		if p.Currency != "USD" {
			t.Fatalf("currency = %q, want USD", p.Currency)
		}
		if p.DeliveryDate != "2026-06-01" {
			t.Fatalf("delivery_date = %q, want 2026-06-01", p.DeliveryDate)
		}
		if len(p.Items) != 2 {
			t.Fatalf("expected 2 items, got %d: %+v", len(p.Items), p.Items)
		}
		if p.Items[0].SKU != "BT-200" || p.Items[0].Quantity != 500 || p.Items[0].UnitPriceCents != 1850 || p.Items[0].SubtotalCents != 925000 {
			t.Fatalf("unexpected item[0]: %+v", p.Items[0])
		}
		if p.TotalCents != 1425000 || p.StatedTotalCents != 1425000 {
			t.Fatalf("total=%d stated=%d, want 1425000", p.TotalCents, p.StatedTotalCents)
		}
		if p.OverallConfidence < 0.85 || p.FieldEvidence["customer_name"].Excerpt == "" {
			t.Fatalf("expected high confidence and evidence, got conf=%.2f ev=%+v", p.OverallConfidence, p.FieldEvidence)
		}
	})

	t.Run("email_chinese_kv", func(t *testing.T) {
		raw := `发件人：张伟 <zhangwei@huacheng.cn>
主题：2026年5月采购订单确认
客户名称：深圳华诚科技有限公司
联系人：张伟 13800138000
交期：2026年5月25日
明细：
- 工业温控传感器（型号 S-100），数量 100 个，单价 120.50 元，小计 12050 元
- 防水接线盒（型号 B-20），数量 50 套，单价 45 元，小计 2250 元
合计：14300元`

		p, err := ParseUnstructuredOrder(SourceTypeEmail, raw, "CNY", now)
		if err != nil {
			t.Fatalf("ParseUnstructuredOrder(zh email): %v", err)
		}
		if p.CustomerName != "深圳华诚科技有限公司" || p.ContactPhone != "13800138000" || p.DeliveryDate != "2026-05-25" {
			t.Fatalf("unexpected zh email fields: %+v", p)
		}
		if len(p.Items) != 2 || p.Items[0].SKU != "S-100" || p.TotalCents != 1430000 {
			t.Fatalf("unexpected zh email items/total: total=%d items=%+v", p.TotalCents, p.Items)
		}
	})

	t.Run("voice_transcript_spoken_with_costs", func(t *testing.T) {
		raw := `喂记一下啊，刚才深圳星辰贸易的陈总来电话了，电话是13912345678，邮箱chen@xingchen.com。
他们要订300台智能台灯单价128元，还有150个无线充电底座单价65.5元，
交货日期定在2026年5月20号，总金额大概48225元，成本这边台灯是95元底座是40元。`

		p, err := ParseUnstructuredOrder(SourceTypeVoiceTranscript, raw, "CNY", now)
		if err != nil {
			t.Fatalf("ParseUnstructuredOrder(voice): %v", err)
		}
		if p.CustomerName != "深圳星辰贸易" || p.ContactName != "陈总" {
			t.Fatalf("unexpected customer/contact: %q / %q", p.CustomerName, p.ContactName)
		}
		if p.ContactPhone != "13912345678" || p.ContactEmail != "chen@xingchen.com" {
			t.Fatalf("unexpected phone/email: %q / %q", p.ContactPhone, p.ContactEmail)
		}
		if p.DeliveryDate != "2026-05-20" || p.Currency != "CNY" {
			t.Fatalf("unexpected date/curr: %q / %q", p.DeliveryDate, p.Currency)
		}
		if len(p.Items) != 2 {
			t.Fatalf("expected 2 spoken items, got %d: %+v", len(p.Items), p.Items)
		}
		if p.Items[0].Name != "智能台灯" || p.Items[0].Quantity != 300 || p.Items[0].UnitPriceCents != 12800 || p.Items[0].CostPriceCents != 9500 {
			t.Fatalf("unexpected spoken item[0]: %+v", p.Items[0])
		}
		if p.Items[1].Name != "无线充电底座" || p.Items[1].Quantity != 150 || p.Items[1].UnitPriceCents != 6550 || p.Items[1].CostPriceCents != 4000 {
			t.Fatalf("unexpected spoken item[1]: %+v", p.Items[1])
		}
		if p.TotalCents != 4822500 || p.StatedTotalCents != 4822500 {
			t.Fatalf("total=%d stated=%d, want 4822500", p.TotalCents, p.StatedTotalCents)
		}
	})

	t.Run("ocr_text_delivery_slip_table", func(t *testing.T) {
		raw := `送 货 单
购货单位：宁波远航机械有限公司
联系人：王建国   电话：136-8888-9999
交货日期：2026/05/18
品名          规格型号   数量   单位   单价(元)   金额(元)
精密轴承      BR-302     400    套     32.50      13000.00
不锈钢法兰    FL-88      120    件     58.00      6960.00
合计金额：￥19,960.00`

		p, err := ParseUnstructuredOrder(SourceTypeOCRText, raw, "CNY", now)
		if err != nil {
			t.Fatalf("ParseUnstructuredOrder(ocr): %v", err)
		}
		if p.CustomerName != "宁波远航机械有限公司" || p.ContactName != "王建国" || p.ContactPhone != "136-8888-9999" {
			t.Fatalf("unexpected ocr header: %+v", p)
		}
		if p.DeliveryDate != "2026-05-18" || p.Currency != "CNY" {
			t.Fatalf("unexpected ocr date/currency: %q / %q", p.DeliveryDate, p.Currency)
		}
		if len(p.Items) != 2 {
			t.Fatalf("expected 2 ocr items, got %d: %+v", len(p.Items), p.Items)
		}
		if p.Items[0].SKU != "BR-302" || p.Items[0].SubtotalCents != 1300000 || p.Items[1].SKU != "FL-88" || p.Items[1].SubtotalCents != 696000 {
			t.Fatalf("unexpected ocr items: %+v", p.Items)
		}
		if p.TotalCents != 1996000 || p.StatedTotalCents != 1996000 {
			t.Fatalf("total=%d stated=%d, want 1996000", p.TotalCents, p.StatedTotalCents)
		}
	})

	t.Run("chat_forward_wechat", func(t *testing.T) {
		raw := `———— 转发的聊天记录 ————
[2026-05-10 10:15] 客户-周敏（苏州锦绣纺织）:
你好，这批货我们确认下单了
[2026-05-10 10:16] 客户-周敏（苏州锦绣纺织）:
纯棉坯布 SKU: FAB-01 600 米 单价 24.5元
防静电里布 SKU: FAB-09 300 米 单价 18元
5月28日前送到苏州仓，收货人周敏 13511112222
[2026-05-10 10:17] 客户-周敏（苏州锦绣纺织）:
总价 20100 元，请发一下正式报价确认单`

		p, err := ParseUnstructuredOrder(SourceTypeChatForward, raw, "CNY", now)
		if err != nil {
			t.Fatalf("ParseUnstructuredOrder(chat): %v", err)
		}
		if p.CustomerName != "苏州锦绣纺织" || p.ContactName != "周敏" || p.ContactPhone != "13511112222" {
			t.Fatalf("unexpected chat header: customer=%q contact=%q phone=%q", p.CustomerName, p.ContactName, p.ContactPhone)
		}
		if p.DeliveryDate != "2026-05-28" || len(p.Items) != 2 {
			t.Fatalf("unexpected chat date/items: date=%q items=%+v", p.DeliveryDate, p.Items)
		}
		if p.Items[0].SKU != "FAB-01" || p.Items[0].SubtotalCents != 1470000 || p.Items[1].SKU != "FAB-09" || p.Items[1].SubtotalCents != 540000 {
			t.Fatalf("unexpected chat items: %+v", p.Items)
		}
		if p.TotalCents != 2010000 || p.StatedTotalCents != 2010000 {
			t.Fatalf("total=%d stated=%d, want 2010000", p.TotalCents, p.StatedTotalCents)
		}
	})
}

func TestRedlinePreCheckAlerts(t *testing.T) {
	plug, err := NewPlugin(Config{
		MinMarginPct:    15.0,
		HasMinMarginPct: true,
		Now:             fixedNow,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	ctx := context.Background()

	// Case 1: Math mismatch + low margin (10% < 15%)
	args1, _ := json.Marshal(IngestInput{
		SourceType: SourceTypeVoiceTranscript,
		Owner:      "王磊",
		RawText:    "刚跟杭州绿洲电商的林经理聊完，手机13700001111，要200箱有机燕麦片单价80块，总共15000块，成本72块，5月18日发货。",
	})
	res1 := invokeWireTool(t, plug, ctx, ToolCaptureIngest, args1)
	if res1.IsError {
		t.Fatalf("ingest failed: %s", res1.Content)
	}
	var out1 IngestOutput
	if err := json.Unmarshal(res1.Data, &out1); err != nil {
		t.Fatalf("unmarshal ingest1: %v", err)
	}
	if out1.Draft.TotalCents != 1600000 || out1.Draft.StatedTotalCents != 1500000 {
		t.Fatalf("expected computed 1600000 vs stated 1500000, got %d vs %d", out1.Draft.TotalCents, out1.Draft.StatedTotalCents)
	}
	if out1.Draft.MarginPct != "10.00%" {
		t.Fatalf("expected margin 10.00%%, got %q", out1.Draft.MarginPct)
	}
	hasMath, hasMargin := false, false
	for _, a := range out1.Draft.Alerts {
		if a.Code == AlertAmountMismatch {
			hasMath = true
		}
		if a.Code == AlertLowMargin {
			hasMargin = true
		}
	}
	if !hasMath || !hasMargin || out1.Draft.BlockingAlerts == 0 {
		t.Fatalf("expected both math mismatch and low margin alerts, got %+v", out1.Draft.Alerts)
	}

	// Case 2: Missing customer + missing items + cost_catalog negative margin test
	args2, _ := json.Marshal(IngestInput{
		SourceType: SourceTypeOCRText,
		Owner:      "王磊",
		RawText:    "这是一段模糊不清无法提取客户和商品的文字",
	})
	res2 := invokeWireTool(t, plug, ctx, ToolCaptureIngest, args2)
	if res2.IsError {
		t.Fatalf("ingest2 unexpected error: %s", res2.Content)
	}
	var out2 IngestOutput
	_ = json.Unmarshal(res2.Data, &out2)
	if out2.Draft.BlockingAlerts < 2 {
		t.Fatalf("expected >= 2 blocking missing-field alerts, got %+v", out2.Draft.Alerts)
	}

	// Case 3: Cost catalog triggers below-cost error alert
	args3, _ := json.Marshal(IngestInput{
		SourceType:  SourceTypeEmail,
		Owner:       "王磊",
		CostCatalog: map[string]int64{"BT-200": 2000}, // cost $20.00 > unit price $18.50
		RawText:     "Customer: Demo Co\n1. SKU: BT-200 Speaker - 10 pcs x $18.50 = $185.00\nTotal: $185.00",
	})
	res3 := invokeWireTool(t, plug, ctx, ToolCaptureIngest, args3)
	var out3 IngestOutput
	_ = json.Unmarshal(res3.Data, &out3)
	belowCostErr := false
	for _, a := range out3.Draft.Alerts {
		if a.Code == AlertLowMargin && a.Severity == SeverityError {
			belowCostErr = true
		}
	}
	if !belowCostErr {
		t.Fatalf("expected below-cost SeverityError alert, got %+v", out3.Draft.Alerts)
	}
}

func TestDraftStateMachine_ConfirmPatch_Reject_Idempotency_AndArtifacts(t *testing.T) {
	plug, err := NewPlugin(Config{
		CompanyName:   "StarCore Export Co., Ltd.",
		CompanyNameZH: "星核外贸有限公司",
		MinMarginPct:  15.0,
		Now:           fixedNow,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	ctx := context.Background()

	// 1. Ingest with idempotency key and a math mismatch (stated 15000 vs computed 16000)
	ingestArgs, _ := json.Marshal(IngestInput{
		SourceType:     SourceTypeVoiceTranscript,
		Owner:          "李明",
		IdempotencyKey: "voice-msg-001",
		RawText:        `刚跟杭州绿洲电商<VIP>的林经理聊完，手机13700001111，要200箱有机燕麦片单价80块，总共15000块，成本60块，5月18日发货。`,
	})
	resIngest := invokeWireTool(t, plug, ctx, ToolCaptureIngest, ingestArgs)
	if resIngest.IsError {
		t.Fatalf("ingest error: %s", resIngest.Content)
	}
	var inOut IngestOutput
	_ = json.Unmarshal(resIngest.Data, &inOut)
	draftID := inOut.Draft.ID

	// Duplicate ingest with same idempotency_key returns same draft idempotently.
	resIngestDup := invokeWireTool(t, plug, ctx, ToolCaptureIngest, ingestArgs)
	var inOutDup IngestOutput
	_ = json.Unmarshal(resIngestDup.Data, &inOutDup)
	if !inOutDup.Idempotent || inOutDup.Draft.ID != draftID {
		t.Fatalf("expected idempotent ingest returning %s, got %+v", draftID, inOutDup)
	}

	// 2. Confirm without patch/force fails because of blocking math mismatch.
	badConfirmArgs, _ := json.Marshal(ConfirmDraftInput{DraftID: draftID})
	resBadConfirm := invokeWireTool(t, plug, ctx, ToolCaptureConfirmDraft, badConfirmArgs)
	if !resBadConfirm.IsError {
		t.Fatalf("expected confirm to be blocked by math mismatch alert")
	}

	// 3. Confirm with manual patch fixing customer name (including HTML special chars) and clearing stated total mismatch.
	fixedCustomer := `杭州绿洲电商 <VIP> & "直营"`
	zeroStated := int64(0)
	confirmArgs, _ := json.Marshal(ConfirmDraftInput{
		DraftID:     draftID,
		ConfirmedBy: "李明",
		Language:    QuoteLangBilingual,
		Patch: &DraftPatch{
			CustomerName:     &fixedCustomer,
			StatedTotalCents: &zeroStated,
		},
	})
	resConfirm := invokeWireTool(t, plug, ctx, ToolCaptureConfirmDraft, confirmArgs)
	if resConfirm.IsError {
		t.Fatalf("confirm with patch failed: %s", resConfirm.Content)
	}
	var confOut ConfirmDraftOutput
	if err := json.Unmarshal(resConfirm.Data, &confOut); err != nil {
		t.Fatalf("unmarshal confirm: %v", err)
	}
	if confOut.Draft.Status != DraftStatusConfirmed || confOut.Idempotent {
		t.Fatalf("unexpected confirm state: status=%s idem=%v", confOut.Draft.Status, confOut.Idempotent)
	}
	// Verify all 3 generated artifacts:
	// (1) Quote Markdown & escaped HTML
	if !strings.Contains(confOut.Artifacts.Quote.Markdown, "星核外贸有限公司") || !strings.Contains(confOut.Artifacts.Quote.Markdown, "¥16,000.00") {
		t.Fatalf("quote markdown missing expected content:\n%s", confOut.Artifacts.Quote.Markdown)
	}
	if !strings.Contains(confOut.Artifacts.Quote.HTML, `杭州绿洲电商 &lt;VIP&gt; &amp; &#34;直营&#34;`) {
		t.Fatalf("quote HTML did not properly escape customer name:\n%s", confOut.Artifacts.Quote.HTML)
	}
	// (2) Reconciliation JSON
	rec := confOut.Artifacts.Reconciliation
	if rec.ReconciliationStatus != "pending_settlement" || rec.TotalCents != 1600000 || rec.GrossProfitCents != 400000 || rec.MarginPct != "25.00%" {
		t.Fatalf("unexpected reconciliation record: %+v", rec)
	}
	// (3) Weekly Report
	wk := confOut.Artifacts.WeeklyReport
	if wk.Week != "2026-W20" || wk.ConfirmedCount != 1 || len(wk.Totals) != 1 || wk.Totals[0].TotalCents != 1600000 {
		t.Fatalf("unexpected weekly report on confirm: %+v", wk)
	}

	// 4. Idempotent second confirm returns same artifacts without error.
	resConfirm2 := invokeWireTool(t, plug, ctx, ToolCaptureConfirmDraft, confirmArgs)
	if resConfirm2.IsError {
		t.Fatalf("second confirm should be idempotent, got error: %s", resConfirm2.Content)
	}
	var confOut2 ConfirmDraftOutput
	_ = json.Unmarshal(resConfirm2.Data, &confOut2)
	if !confOut2.Idempotent || confOut2.Draft.QuoteNo != confOut.Draft.QuoteNo {
		t.Fatalf("expected idempotent second confirm, got %+v", confOut2)
	}

	// 5. Rejecting an already confirmed draft must fail.
	rejConfirmedArgs, _ := json.Marshal(RejectDraftInput{DraftID: draftID, Reason: "mistake"})
	resRejConf := invokeWireTool(t, plug, ctx, ToolCaptureRejectDraft, rejConfirmedArgs)
	if !resRejConf.IsError {
		t.Fatalf("expected rejecting a confirmed draft to fail")
	}

	// 6. Ingest second draft -> reject -> idempotent second reject -> confirming rejected draft must fail.
	ingest2Args, _ := json.Marshal(IngestInput{
		SourceType: SourceTypeEmail,
		Owner:      "李明",
		RawText:    "Customer: Test Reject Co\n1. Sample Widget - 10 pcs x $5.00 = $50.00",
	})
	resIng2 := invokeWireTool(t, plug, ctx, ToolCaptureIngest, ingest2Args)
	var inOut2 IngestOutput
	_ = json.Unmarshal(resIng2.Data, &inOut2)
	draft2ID := inOut2.Draft.ID

	rejArgs, _ := json.Marshal(RejectDraftInput{DraftID: draft2ID, RejectedBy: "李明", Reason: "客户取消询盘"})
	resRej := invokeWireTool(t, plug, ctx, ToolCaptureRejectDraft, rejArgs)
	if resRej.IsError {
		t.Fatalf("reject failed: %s", resRej.Content)
	}
	var rejOut RejectDraftOutput
	_ = json.Unmarshal(resRej.Data, &rejOut)
	if rejOut.Draft.Status != DraftStatusRejected || rejOut.Draft.RejectReason != "客户取消询盘" || rejOut.Idempotent {
		t.Fatalf("unexpected reject output: %+v", rejOut)
	}

	// Second reject is idempotent.
	resRej2 := invokeWireTool(t, plug, ctx, ToolCaptureRejectDraft, rejArgs)
	var rejOut2 RejectDraftOutput
	_ = json.Unmarshal(resRej2.Data, &rejOut2)
	if !rejOut2.Idempotent || rejOut2.Draft.Status != DraftStatusRejected {
		t.Fatalf("expected idempotent reject, got %+v", rejOut2)
	}

	// Confirming a rejected draft must fail.
	confRejArgs, _ := json.Marshal(ConfirmDraftInput{DraftID: draft2ID})
	resConfRej := invokeWireTool(t, plug, ctx, ToolCaptureConfirmDraft, confRejArgs)
	if !resConfRej.IsError {
		t.Fatalf("expected confirming rejected draft to fail")
	}
}

func TestRenderQuoteLanguagesAndWeeklyReportAggregation(t *testing.T) {
	plug, err := NewPlugin(Config{Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	ctx := context.Background()

	// Alice USD order + Alice CNY order + Bob CNY order
	inputs := []IngestInput{
		{
			SourceType: SourceTypeEmail,
			Owner:      "alice",
			RawText:    "Customer: Acme GmbH\n1. SKU: BT-200 Speaker - 100 pcs x $20.00 = $2,000.00\nTotal: $2,000.00",
		},
		{
			SourceType: SourceTypeChatForward,
			Owner:      "alice",
			RawText:    "[2026-05-11 09:00] 客户-张总（上海宏达贸易）:\n无线耳机 SKU: EP-01 50 件 单价 200元\n总价 10000元",
		},
		{
			SourceType: SourceTypeOCRText,
			Owner:      "bob",
			RawText:    "购货单位：宁波远航机械\n精密轴承   BR-302   100   套   30.00   3000.00\n合计：3000元",
		},
	}

	var firstDraftID string
	for i, inp := range inputs {
		raw, _ := json.Marshal(inp)
		res := invokeWireTool(t, plug, ctx, ToolCaptureIngest, raw)
		if res.IsError {
			t.Fatalf("ingest %d error: %s", i, res.Content)
		}
		var out IngestOutput
		_ = json.Unmarshal(res.Data, &out)
		if i == 0 {
			firstDraftID = out.Draft.ID
		}
		confRaw, _ := json.Marshal(ConfirmDraftInput{DraftID: out.Draft.ID, ConfirmedBy: inp.Owner})
		cres := invokeWireTool(t, plug, ctx, ToolCaptureConfirmDraft, confRaw)
		if cres.IsError {
			t.Fatalf("confirm %d error: %s", i, cres.Content)
		}
	}

	// Render quote in all 3 languages
	for _, lang := range []string{QuoteLangBilingual, QuoteLangZH, QuoteLangEN} {
		qArgs, _ := json.Marshal(RenderQuoteInput{
			DraftID:       firstDraftID,
			Language:      lang,
			CompanyName:   "Global Co",
			CompanyNameZH: "环球公司",
			ValidDays:     30,
		})
		qRes := invokeWireTool(t, plug, ctx, ToolCaptureRenderQuote, qArgs)
		if qRes.IsError {
			t.Fatalf("render_quote(%s) error: %s", lang, qRes.Content)
		}
		var qOut QuoteArtifacts
		_ = json.Unmarshal(qRes.Data, &qOut)
		if qOut.Language != lang || qOut.ValidUntil != "2026-06-10" || !strings.Contains(qOut.HTML, "<table") {
			t.Fatalf("unexpected render_quote(%s): %+v", lang, qOut)
		}
	}

	// Team weekly report for 2026-W20
	wkAllArgs, _ := json.Marshal(WeeklyReportInput{Week: "2026-W20"})
	wkAllRes := invokeWireTool(t, plug, ctx, ToolCaptureWeeklyReport, wkAllArgs)
	if wkAllRes.IsError {
		t.Fatalf("weekly_report all error: %s", wkAllRes.Content)
	}
	var wkAll WeeklyReport
	_ = json.Unmarshal(wkAllRes.Data, &wkAll)
	if wkAll.ConfirmedCount != 3 || len(wkAll.Totals) != 2 || len(wkAll.ByOwner) != 2 {
		t.Fatalf("unexpected team weekly report: confirmed=%d totals=%+v owners=%+v", wkAll.ConfirmedCount, wkAll.Totals, wkAll.ByOwner)
	}
	// CNY total = 10000 + 3000 = 13000.00 (1300000 cents), USD total = 2000.00 (200000 cents)
	if wkAll.Totals[0].Currency != "CNY" || wkAll.Totals[0].TotalCents != 1300000 || wkAll.Totals[1].Currency != "USD" || wkAll.Totals[1].TotalCents != 200000 {
		t.Fatalf("unexpected currency totals: %+v", wkAll.Totals)
	}

	// Owner-filtered weekly report for alice
	wkAliceArgs, _ := json.Marshal(WeeklyReportInput{Week: "2026-W20", Owner: "alice"})
	wkAliceRes := invokeWireTool(t, plug, ctx, ToolCaptureWeeklyReport, wkAliceArgs)
	var wkAlice WeeklyReport
	_ = json.Unmarshal(wkAliceRes.Data, &wkAlice)
	if wkAlice.ConfirmedCount != 2 || !strings.Contains(wkAlice.Markdown, "alice") {
		t.Fatalf("unexpected alice weekly report: %+v", wkAlice)
	}
}

func TestAtomicJSONPersistenceAcrossRestart(t *testing.T) {
	storeFile := filepath.Join(t.TempDir(), "nested", "capture-store.json")
	ctx := context.Background()

	plug1, err := NewPlugin(Config{StorePath: storeFile, Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin #1: %v", err)
	}

	in1, _ := json.Marshal(IngestInput{
		SourceType:     SourceTypeEmail,
		Owner:          "chen",
		IdempotencyKey: "idem-restart-1",
		RawText:        "Customer: Persist Corp\n1. Item A - 10 pcs x $15.00 = $150.00\nTotal: $150.00",
	})
	res1 := invokeWireTool(t, plug1, ctx, ToolCaptureIngest, in1)
	var out1 IngestOutput
	_ = json.Unmarshal(res1.Data, &out1)

	conf1, _ := json.Marshal(ConfirmDraftInput{DraftID: out1.Draft.ID})
	resConf := invokeWireTool(t, plug1, ctx, ToolCaptureConfirmDraft, conf1)
	if resConf.IsError {
		t.Fatalf("confirm before restart failed: %s", resConf.Content)
	}
	plug1.Close()

	// Restart a fresh Plugin pointing to the same JSON file.
	plug2, err := NewPlugin(Config{StorePath: storeFile, Now: fixedNow})
	if err != nil {
		t.Fatalf("NewPlugin #2: %v", err)
	}
	defer plug2.Close()

	// Idempotency key survived restart.
	resDup := invokeWireTool(t, plug2, ctx, ToolCaptureIngest, in1)
	var outDup IngestOutput
	_ = json.Unmarshal(resDup.Data, &outDup)
	if !outDup.Idempotent || outDup.Draft.ID != out1.Draft.ID || outDup.Draft.Status != DraftStatusConfirmed {
		t.Fatalf("expected persisted confirmed draft across restart, got %+v", outDup)
	}

	// Next new draft gets sequence 2 (no ID collision).
	in2, _ := json.Marshal(IngestInput{
		SourceType: SourceTypeEmail,
		Owner:      "chen",
		RawText:    "Customer: Second Corp\n1. Item B - 5 pcs x $20.00 = $100.00",
	})
	res2 := invokeWireTool(t, plug2, ctx, ToolCaptureIngest, in2)
	var out2 IngestOutput
	_ = json.Unmarshal(res2.Data, &out2)
	if out2.Draft.ID != "drf_000002" {
		t.Fatalf("expected monotonic next ID drf_000002 after restart, got %q", out2.Draft.ID)
	}
}

func TestHTTPInvokeRoutesAndConcurrentRace(t *testing.T) {
	storeFile := filepath.Join(t.TempDir(), "race-store.json")
	plug, err := NewPlugin(Config{
		StorePath: storeFile,
		Token:     "tok-secret-xyz",
		Now:       fixedNow,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	ctx := context.Background()

	// 1. GET /healthz
	hRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/healthz",
	})
	if hRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status=%d body=%s", hRes.StatusCode, string(hRes.Body))
	}

	// 2. POST /ingest using Principal.UserID fallback for owner
	pHTTP := testMemberPrincipal("user_http_1")
	bodyIn, _ := json.Marshal(IngestInput{
		SourceType: SourceTypeEmail,
		RawText:    "Customer: HTTP Client Ltd\n1. Widget X - 20 pcs x $30.00 = $600.00\nTotal: $600.00",
	})
	ingRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pHTTP,
		Method:    http.MethodPost,
		Path:      "/ingest",
		Body:      bodyIn,
	})
	if ingRes.StatusCode != http.StatusCreated {
		t.Fatalf("POST /ingest status=%d body=%s", ingRes.StatusCode, string(ingRes.Body))
	}
	var ingOut IngestOutput
	_ = json.Unmarshal(ingRes.Body, &ingOut)
	if ingOut.Draft.Owner != "user_http_1" {
		t.Fatalf("expected owner from Principal.UserID, got %q", ingOut.Draft.Owner)
	}

	// 3. GET /drafts & GET /drafts/{id}
	listRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pHTTP,
		Method:    http.MethodGet,
		Path:      "/drafts",
		Query:     "status=pending&owner=user_http_1",
	})
	if listRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /drafts status=%d", listRes.StatusCode)
	}
	getRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pHTTP,
		Method:    http.MethodGet,
		Path:      "/drafts/" + ingOut.Draft.ID,
	})
	if getRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /drafts/{id} status=%d", getRes.StatusCode)
	}

	// 4. POST /drafts/{id}/confirm
	confRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: testMemberPrincipal("approver_1"),
		Method:    http.MethodPost,
		Path:      "/drafts/" + ingOut.Draft.ID + "/confirm",
		Body:      json.RawMessage(`{"language":"zh-CN"}`),
	})
	if confRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /drafts/{id}/confirm status=%d body=%s", confRes.StatusCode, string(confRes.Body))
	}

	// 5. POST /drafts/{id}/reject on confirmed draft -> 409 Conflict
	rejRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pHTTP,
		Method:    http.MethodPost,
		Path:      "/drafts/" + ingOut.Draft.ID + "/reject",
		Body:      json.RawMessage(`{"reason":"too late"}`),
	})
	if rejRes.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict rejecting confirmed draft, got %d", rejRes.StatusCode)
	}

	// 6. GET /drafts/{id}/quote & GET /reports/weekly
	qRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pHTTP,
		Method:    http.MethodGet,
		Path:      "/drafts/" + ingOut.Draft.ID + "/quote",
		Query:     "lang=en&valid_days=20",
	})
	if qRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /quote status=%d", qRes.StatusCode)
	}
	wRes := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Principal: pHTTP,
		Method:    http.MethodGet,
		Path:      "/reports/weekly",
		Query:     "week=2026-W20&owner=user_http_1",
	})
	if wRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /reports/weekly status=%d", wRes.StatusCode)
	}

	// 7. Unknown route -> 404
	notFound := invokeWireHTTP(t, plug, ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/does-not-exist",
	})
	if notFound.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", notFound.StatusCode)
	}

	// 8. Concurrent stress test under -race (tools + HTTP + atomic disk persistence).
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			args, _ := json.Marshal(IngestInput{
				SourceType: SourceTypeEmail,
				Owner:      fmt.Sprintf("worker_%d", idx),
				RawText:    fmt.Sprintf("Customer: Race Co %d\n1. Part-%d - %d pcs x $10.00 = $%d.00", idx, idx, idx+1, (idx+1)*10),
			})
			res := invokeWireTool(t, plug, ctx, ToolCaptureIngest, args)
			if res.IsError {
				t.Errorf("worker %d ingest error: %s", idx, res.Content)
				return
			}
			var out IngestOutput
			_ = json.Unmarshal(res.Data, &out)

			cArgs, _ := json.Marshal(ConfirmDraftInput{DraftID: out.Draft.ID})
			cRes := invokeWireTool(t, plug, ctx, ToolCaptureConfirmDraft, cArgs)
			if cRes.IsError {
				t.Errorf("worker %d confirm error: %s", idx, cRes.Content)
				return
			}

			lArgs, _ := json.Marshal(ListDraftsInput{Status: "all"})
			_ = invokeWireTool(t, plug, ctx, ToolCaptureListDrafts, lArgs)

			wArgs, _ := json.Marshal(WeeklyReportInput{Week: "2026-W20"})
			_ = invokeWireTool(t, plug, ctx, ToolCaptureWeeklyReport, wArgs)
		}(i)
	}
	wg.Wait()
}

func invokeWireTool(t *testing.T, plug *Plugin, ctx context.Context, toolName string, args json.RawMessage) extsdk.ToolResult {
	t.Helper()
	return invokeWireToolWithPrincipal(t, plug, ctx, testMemberPrincipal("user_test"), toolName, args)
}

func invokeWireToolWithPrincipal(t *testing.T, plug *Plugin, ctx context.Context, principal extsdk.Principal, toolName string, args json.RawMessage) extsdk.ToolResult {
	t.Helper()
	invBytes, err := json.Marshal(extsdk.ToolInvocation{
		ToolName:  toolName,
		Arguments: args,
		Principal: principal,
	})
	if err != nil {
		t.Fatalf("marshal invocation: %v", err)
	}
	raw, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolInvoke, invBytes)
	if rpcErr != nil {
		t.Fatalf("dispatch %s rpcErr: %v", toolName, rpcErr)
	}
	var out extsdk.ToolResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal tool result: %v", err)
	}
	return out
}

func invokeWireHTTP(t *testing.T, plug *Plugin, ctx context.Context, req wireclient.HTTPInvokeParams) wireclient.HTTPInvokeResult {
	t.Helper()
	reqBytes, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal http invoke: %v", err)
	}
	raw, rpcErr := plug.Dispatch(ctx, wireclient.MethodHTTPInvoke, reqBytes)
	if rpcErr != nil {
		t.Fatalf("dispatch http.invoke rpcErr: %v", rpcErr)
	}
	var out wireclient.HTTPInvokeResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal http result: %v", err)
	}
	return out
}

func TestStorePathTraversalRejected(t *testing.T) {
	badPaths := []string{
		"../escape.json",
		"nested/../../escape.json",
		"bad\x00store.json",
		"bad\r\nstore.json",
		".",
		"/",
	}
	for _, p := range badPaths {
		if _, err := NewDraftStore(StoreConfig{StorePath: p}); err == nil {
			t.Fatalf("expected NewDraftStore(%q) to fail, got nil", p)
		}
	}
}
