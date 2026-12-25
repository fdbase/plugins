package main

import (
	"fmt"
	"html"
	"sort"
	"strings"
	"time"
)

// RenderQuotation generates a clean Markdown and print-ready HTML quotation/confirmation sheet.
func RenderQuotation(d *OrderDraft, companyEN, companyZH, lang string, validDays int, now time.Time) QuoteArtifacts {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if strings.TrimSpace(companyEN) == "" {
		companyEN = "FDBase Trading Co., Ltd."
	}
	if strings.TrimSpace(companyZH) == "" {
		companyZH = "星核商贸有限公司"
	}
	if validDays <= 0 {
		validDays = 15
	}
	lang = normalizeQuoteLang(lang)
	issuedDate := now.UTC().Format("2006-01-02")
	validUntil := now.UTC().AddDate(0, 0, validDays).Format("2006-01-02")

	return QuoteArtifacts{
		QuoteNo:       d.QuoteNo,
		Language:      lang,
		CompanyName:   companyEN,
		CompanyNameZH: companyZH,
		IssuedDate:    issuedDate,
		ValidUntil:    validUntil,
		Markdown:      buildQuoteMarkdown(d, companyEN, companyZH, lang, issuedDate, validUntil),
		HTML:          buildQuoteHTML(d, companyEN, companyZH, lang, issuedDate, validUntil),
	}
}

func normalizeQuoteLang(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "zh", "zh-cn", "zh_cn", "cn":
		return QuoteLangZH
	case "en", "en-us":
		return QuoteLangEN
	default:
		return QuoteLangBilingual
	}
}

func buildQuoteMarkdown(d *OrderDraft, companyEN, companyZH, lang, issuedDate, validUntil string) string {
	var b strings.Builder

	switch lang {
	case QuoteLangZH:
		fmt.Fprintf(&b, "# %s\n\n", companyZH)
		fmt.Fprintf(&b, "## 报价确认单（单号：%s）\n\n", d.QuoteNo)
		fmt.Fprintf(&b, "- **开具日期**：%s\n", issuedDate)
		fmt.Fprintf(&b, "- **有效期至**：%s\n", validUntil)
		fmt.Fprintf(&b, "- **客户名称**：%s\n", fallbackStr(d.CustomerName, "待补充"))
		if d.ContactName != "" || d.ContactPhone != "" || d.ContactEmail != "" {
			fmt.Fprintf(&b, "- **联系方式**：%s\n", joinNonEmpty(" / ", d.ContactName, d.ContactPhone, d.ContactEmail))
		}
		fmt.Fprintf(&b, "- **结算币种**：%s\n", d.Currency)
		fmt.Fprintf(&b, "- **交货日期**：%s\n", fallbackStr(d.DeliveryDate, "双方另行确认"))
		fmt.Fprintf(&b, "- **经办业务员**：%s\n\n", fallbackStr(d.Owner, "默认业务员"))
		b.WriteString("| 序号 | 型号/SKU | 品名 | 数量 | 单位 | 单价 | 小计 |\n")
		b.WriteString("| ---: | --- | --- | ---: | --- | ---: | ---: |\n")
		for i, it := range d.Items {
			fmt.Fprintf(&b, "| %d | %s | %s | %d | %s | %s | %s |\n",
				i+1,
				escapeMDCell(fallbackStr(it.SKU, "-")),
				escapeMDCell(it.Name),
				it.Quantity,
				escapeMDCell(it.Unit),
				formatMoney(d.Currency, it.UnitPriceCents),
				formatMoney(d.Currency, it.SubtotalCents),
			)
		}
		fmt.Fprintf(&b, "\n**合计金额：%s（%s）**\n", formatMoney(d.Currency, d.TotalCents), d.Currency)
		if strings.TrimSpace(d.Notes) != "" {
			fmt.Fprintf(&b, "\n> 备注：%s\n", strings.TrimSpace(d.Notes))
		}
		b.WriteString("\n### 条款说明\n")
		b.WriteString("1. 本报价确认单自开具之日起在有效期内有效，逾期请重新核价。\n")
		b.WriteString("2. 货物按约定交期交付，验收如有异议请在签收后 3 个工作日内反馈。\n")
		b.WriteString("3. 买方确认签字或回传后即作为备货与对账依据。\n")

	case QuoteLangEN:
		fmt.Fprintf(&b, "# %s\n\n", companyEN)
		fmt.Fprintf(&b, "## Quotation & Order Confirmation (%s)\n\n", d.QuoteNo)
		fmt.Fprintf(&b, "- **Issue Date**: %s\n", issuedDate)
		fmt.Fprintf(&b, "- **Valid Until**: %s\n", validUntil)
		fmt.Fprintf(&b, "- **Customer**: %s\n", fallbackStr(d.CustomerName, "TBD"))
		if d.ContactName != "" || d.ContactPhone != "" || d.ContactEmail != "" {
			fmt.Fprintf(&b, "- **Contact**: %s\n", joinNonEmpty(" / ", d.ContactName, d.ContactPhone, d.ContactEmail))
		}
		fmt.Fprintf(&b, "- **Currency**: %s\n", d.Currency)
		fmt.Fprintf(&b, "- **Delivery Date**: %s\n", fallbackStr(d.DeliveryDate, "To be confirmed"))
		fmt.Fprintf(&b, "- **Account Owner**: %s\n\n", fallbackStr(d.Owner, "Default Owner"))
		b.WriteString("| # | SKU | Item Description | Qty | Unit | Unit Price | Subtotal |\n")
		b.WriteString("| ---: | --- | --- | ---: | --- | ---: | ---: |\n")
		for i, it := range d.Items {
			fmt.Fprintf(&b, "| %d | %s | %s | %d | %s | %s | %s |\n",
				i+1,
				escapeMDCell(fallbackStr(it.SKU, "-")),
				escapeMDCell(it.Name),
				it.Quantity,
				escapeMDCell(it.Unit),
				formatMoney(d.Currency, it.UnitPriceCents),
				formatMoney(d.Currency, it.SubtotalCents),
			)
		}
		fmt.Fprintf(&b, "\n**Grand Total: %s (%s)**\n", formatMoney(d.Currency, d.TotalCents), d.Currency)
		if strings.TrimSpace(d.Notes) != "" {
			fmt.Fprintf(&b, "\n> Notes: %s\n", strings.TrimSpace(d.Notes))
		}
		b.WriteString("\n### Terms & Conditions\n")
		b.WriteString("1. This quotation remains valid until the expiration date listed above.\n")
		b.WriteString("2. Delivery follows the agreed schedule; please report any discrepancy within 3 business days of receipt.\n")
		b.WriteString("3. Written confirmation serves as the basis for fulfillment and settlement.\n")

	default: // Bilingual
		fmt.Fprintf(&b, "# %s / %s\n\n", companyZH, companyEN)
		fmt.Fprintf(&b, "## 报价确认单 · Quotation & Order Confirmation (%s)\n\n", d.QuoteNo)
		fmt.Fprintf(&b, "- **开具日期 / Issue Date**：%s\n", issuedDate)
		fmt.Fprintf(&b, "- **有效期至 / Valid Until**：%s\n", validUntil)
		fmt.Fprintf(&b, "- **客户名称 / Customer**：%s\n", fallbackStr(d.CustomerName, "待补充 / TBD"))
		if d.ContactName != "" || d.ContactPhone != "" || d.ContactEmail != "" {
			fmt.Fprintf(&b, "- **联系方式 / Contact**：%s\n", joinNonEmpty(" / ", d.ContactName, d.ContactPhone, d.ContactEmail))
		}
		fmt.Fprintf(&b, "- **结算币种 / Currency**：%s\n", d.Currency)
		fmt.Fprintf(&b, "- **交货日期 / Delivery Date**：%s\n", fallbackStr(d.DeliveryDate, "待确认 / TBD"))
		fmt.Fprintf(&b, "- **业务负责人 / Owner**：%s\n\n", fallbackStr(d.Owner, "默认业务员"))
		b.WriteString("| # | SKU/型号 | 品名 / Description | 数量 / Qty | 单位 / Unit | 单价 / Unit Price | 小计 / Subtotal |\n")
		b.WriteString("| ---: | --- | --- | ---: | --- | ---: | ---: |\n")
		for i, it := range d.Items {
			fmt.Fprintf(&b, "| %d | %s | %s | %d | %s | %s | %s |\n",
				i+1,
				escapeMDCell(fallbackStr(it.SKU, "-")),
				escapeMDCell(it.Name),
				it.Quantity,
				escapeMDCell(it.Unit),
				formatMoney(d.Currency, it.UnitPriceCents),
				formatMoney(d.Currency, it.SubtotalCents),
			)
		}
		fmt.Fprintf(&b, "\n**合计金额 / Grand Total：%s (%s)**\n", formatMoney(d.Currency, d.TotalCents), d.Currency)
		if strings.TrimSpace(d.Notes) != "" {
			fmt.Fprintf(&b, "\n> 备注 / Notes：%s\n", strings.TrimSpace(d.Notes))
		}
		b.WriteString("\n### 条款说明 / Terms & Conditions\n")
		b.WriteString("1. 本单据在有效期内有效 / Valid until the expiration date above.\n")
		b.WriteString("2. 双方确认后即作为备货、发货与财务对账凭证 / Serves as fulfillment and settlement reference upon confirmation.\n")
	}

	return b.String()
}

func buildQuoteHTML(d *OrderDraft, companyEN, companyZH, lang, issuedDate, validUntil string) string {
	esc := html.EscapeString
	var title, headerTitle, subtitle string
	switch lang {
	case QuoteLangZH:
		title = fmt.Sprintf("报价确认单 - %s", d.QuoteNo)
		headerTitle = companyZH
		subtitle = "报价确认单"
	case QuoteLangEN:
		title = fmt.Sprintf("Quotation - %s", d.QuoteNo)
		headerTitle = companyEN
		subtitle = "Quotation & Order Confirmation"
	default:
		title = fmt.Sprintf("报价确认单 / Quotation - %s", d.QuoteNo)
		headerTitle = fmt.Sprintf("%s · %s", companyZH, companyEN)
		subtitle = "报价确认单 · Quotation & Order Confirmation"
	}

	contact := joinNonEmpty(" / ", d.ContactName, d.ContactPhone, d.ContactEmail)
	if contact == "" {
		contact = "-"
	}

	var rows strings.Builder
	for i, it := range d.Items {
		fmt.Fprintf(&rows,
			`<tr><td class="num">%d</td><td>%s</td><td>%s</td><td class="num">%d</td><td>%s</td><td class="num">%s</td><td class="num">%s</td></tr>`,
			i+1,
			esc(fallbackStr(it.SKU, "-")),
			esc(it.Name),
			it.Quantity,
			esc(it.Unit),
			esc(formatMoney(d.Currency, it.UnitPriceCents)),
			esc(formatMoney(d.Currency, it.SubtotalCents)),
		)
	}

	notesBlock := ""
	if strings.TrimSpace(d.Notes) != "" {
		notesBlock = fmt.Sprintf(`<div class="notes"><strong>备注 / Notes:</strong> %s</div>`, esc(strings.TrimSpace(d.Notes)))
	}

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="UTF-8">
<title>%s</title>
<style>
body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif;color:#18181B;margin:0;padding:24px;background:#FAFAFA;}
.sheet{max-width:860px;margin:0 auto;background:#FFFFFF;border:1px solid #E4E4E7;border-radius:10px;padding:32px;}
.hdr{display:flex;justify-content:space-between;align-items:flex-start;border-bottom:2px solid #2563EB;padding-bottom:16px;margin-bottom:20px;}
.hdr h1{margin:0;font-size:20px;color:#0F172A;}
.hdr p{margin:4px 0 0;font-size:13px;color:#52525B;}
.badge{text-align:right;font-size:13px;color:#334155;}
.badge strong{display:block;font-size:15px;color:#1D4ED8;}
.meta{display:grid;grid-template-columns:1fr 1fr;gap:8px 24px;font-size:13px;margin-bottom:20px;background:#F8FAFC;padding:14px 16px;border-radius:8px;}
table{width:100%%;border-collapse:collapse;font-size:13px;margin-top:8px;}
th{background:#EFF6FF;color:#1E3A8A;text-align:left;padding:10px 8px;border-bottom:1px solid #BFDBFE;}
td{padding:9px 8px;border-bottom:1px solid #E4E4E7;}
.num{text-align:right;font-variant-numeric:tabular-nums;}
.total{margin-top:16px;text-align:right;font-size:16px;font-weight:700;color:#0F172A;}
.notes{margin-top:14px;padding:10px 14px;background:#FFFBEB;border:1px solid #FDE68A;border-radius:6px;font-size:13px;}
.footer{margin-top:28px;padding-top:14px;border-top:1px dashed #D4D4D8;display:flex;justify-content:space-between;font-size:12px;color:#71717A;}
</style>
</head>
<body>
<div class="sheet">
  <div class="hdr">
    <div><h1>%s</h1><p>%s</p></div>
    <div class="badge"><strong>%s</strong><span>Issue: %s · Valid Until: %s</span></div>
  </div>
  <div class="meta">
    <div><strong>Customer / 客户：</strong>%s</div>
    <div><strong>Contact / 联系方式：</strong>%s</div>
    <div><strong>Delivery / 交期：</strong>%s</div>
    <div><strong>Currency / 币种：</strong>%s</div>
    <div><strong>Owner / 业务员：</strong>%s</div>
    <div><strong>Status / 状态：</strong>%s</div>
  </div>
  <table>
    <thead><tr><th class="num">#</th><th>SKU</th><th>Item / 品名</th><th class="num">Qty / 数量</th><th>Unit / 单位</th><th class="num">Unit Price / 单价</th><th class="num">Subtotal / 小计</th></tr></thead>
    <tbody>%s</tbody>
  </table>
  <div class="total">Grand Total / 合计金额：%s (%s)</div>
  %s
  <div class="footer">
    <div>Seller Signature / 卖方签章：__________________</div>
    <div>Buyer Confirmation / 买方确认：__________________</div>
  </div>
</div>
</body>
</html>`,
		esc(title),
		esc(headerTitle),
		esc(subtitle),
		esc(d.QuoteNo),
		esc(issuedDate),
		esc(validUntil),
		esc(fallbackStr(d.CustomerName, "-")),
		esc(contact),
		esc(fallbackStr(d.DeliveryDate, "-")),
		esc(d.Currency),
		esc(fallbackStr(d.Owner, "-")),
		esc(d.Status),
		rows.String(),
		esc(formatMoney(d.Currency, d.TotalCents)),
		esc(d.Currency),
		notesBlock,
	)
}

// BuildReconciliationRecord builds the structured pending-settlement accounting JSON for a confirmed order.
func BuildReconciliationRecord(d *OrderDraft, confirmedAt time.Time) ReconciliationRecord {
	lines := make([]ReconciliationLine, 0, len(d.Items))
	var totalQty int64
	for i, it := range d.Items {
		totalQty += it.Quantity
		var lineCost int64
		if it.CostPriceCents > 0 {
			lineCost = it.Quantity * it.CostPriceCents
		}
		lines = append(lines, ReconciliationLine{
			LineNo:            i + 1,
			SKU:               it.SKU,
			Name:              it.Name,
			Quantity:          it.Quantity,
			Unit:              it.Unit,
			UnitPriceCents:    it.UnitPriceCents,
			UnitPriceDisplay:  formatMoney(d.Currency, it.UnitPriceCents),
			SubtotalCents:     it.SubtotalCents,
			SubtotalDisplay:   formatMoney(d.Currency, it.SubtotalCents),
			CostPriceCents:    it.CostPriceCents,
			CostSubtotalCents: lineCost,
		})
	}
	return ReconciliationRecord{
		ReconciliationID:     "rec_" + strings.TrimPrefix(d.ID, "drf_"),
		DraftID:              d.ID,
		QuoteNo:              d.QuoteNo,
		ConfirmedAt:          confirmedAt.UTC(),
		Owner:                d.Owner,
		CustomerName:         d.CustomerName,
		ContactName:          d.ContactName,
		ContactPhone:         d.ContactPhone,
		ContactEmail:         d.ContactEmail,
		Currency:             d.Currency,
		DeliveryDate:         d.DeliveryDate,
		LineCount:            len(lines),
		TotalQuantity:        totalQty,
		TotalCents:           d.TotalCents,
		TotalDisplay:         formatMoney(d.Currency, d.TotalCents),
		TotalCostCents:       d.TotalCostCents,
		GrossProfitCents:     d.GrossProfitCents,
		MarginPct:            d.MarginPct,
		ReconciliationStatus: "pending_settlement",
		SourceType:           d.SourceType,
		Lines:                lines,
	}
}

// BuildWeeklyReport aggregates orders by ISO week and optional owner into structured stats + Markdown report.
func BuildWeeklyReport(drafts []*OrderDraft, weekStr, dateStr, owner string, now time.Time) (WeeklyReport, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	weekID, start, end, err := resolveWeekRange(weekStr, dateStr, now)
	if err != nil {
		return WeeklyReport{}, err
	}
	ownerFilter := strings.TrimSpace(owner)

	report := WeeklyReport{
		Week:        weekID,
		WeekStart:   start.Format("2006-01-02"),
		WeekEnd:     end.Format("2006-01-02"),
		Owner:       ownerFilter,
		Customers:   []string{},
		Totals:      []CurrencyTotal{},
		TopProducts: []ProductSummary{},
		ByOwner:     []OwnerSummary{},
		Orders:      []WeeklyOrderBrief{},
	}

	customerSet := make(map[string]struct{})
	currMap := make(map[string]*CurrencyTotal)
	type prodKey struct {
		currency string
		sku      string
		name     string
		unit     string
	}
	prodMap := make(map[prodKey]*ProductSummary)
	ownerMap := make(map[string]*ownerAcc)

	for _, d := range drafts {
		if ownerFilter != "" && !strings.EqualFold(strings.TrimSpace(d.Owner), ownerFilter) {
			continue
		}
		refTime := d.CreatedAt
		if d.Status == DraftStatusConfirmed && d.ConfirmedAt != nil {
			refTime = *d.ConfirmedAt
		} else if d.Status == DraftStatusRejected && d.RejectedAt != nil {
			refTime = *d.RejectedAt
		}
		refDay := time.Date(refTime.UTC().Year(), refTime.UTC().Month(), refTime.UTC().Day(), 0, 0, 0, 0, time.UTC)
		if refDay.Before(start) || refDay.After(end) {
			continue
		}

		oName := fallbackStr(d.Owner, "未分配")
		oa := ownerMap[oName]
		if oa == nil {
			oa = &ownerAcc{owner: oName, totals: make(map[string]*CurrencyTotal)}
			ownerMap[oName] = oa
		}

		switch d.Status {
		case DraftStatusPending:
			report.PendingCount++
			oa.pending++
		case DraftStatusRejected:
			report.RejectedCount++
			oa.rejected++
		case DraftStatusConfirmed:
			report.ConfirmedCount++
			oa.confirmed++
			if d.CustomerName != "" {
				customerSet[d.CustomerName] = struct{}{}
			}
			addCurrencyTotal(currMap, d)
			addCurrencyTotal(oa.totals, d)

			for _, it := range d.Items {
				pk := prodKey{currency: d.Currency, sku: it.SKU, name: it.Name, unit: it.Unit}
				ps := prodMap[pk]
				if ps == nil {
					ps = &ProductSummary{SKU: it.SKU, Name: it.Name, Unit: it.Unit, Currency: d.Currency}
					prodMap[pk] = ps
				}
				ps.TotalQuantity += it.Quantity
				ps.RevenueCents += it.SubtotalCents
			}

			confStr := refTime.UTC().Format("2006-01-02 15:04")
			report.Orders = append(report.Orders, WeeklyOrderBrief{
				DraftID:      d.ID,
				QuoteNo:      d.QuoteNo,
				ConfirmedAt:  confStr,
				Owner:        oName,
				CustomerName: d.CustomerName,
				SourceType:   d.SourceType,
				ItemCount:    len(d.Items),
				Currency:     d.Currency,
				TotalCents:   d.TotalCents,
				TotalDisplay: formatMoney(d.Currency, d.TotalCents),
				DeliveryDate: d.DeliveryDate,
			})
		}
	}

	// Deterministic sorting.
	for c := range customerSet {
		report.Customers = append(report.Customers, c)
	}
	sort.Strings(report.Customers)

	report.Totals = finalizeCurrencyTotals(currMap)

	for _, ps := range prodMap {
		ps.RevenueText = formatMoney(ps.Currency, ps.RevenueCents)
		report.TopProducts = append(report.TopProducts, *ps)
	}
	sort.Slice(report.TopProducts, func(i, j int) bool {
		if report.TopProducts[i].RevenueCents != report.TopProducts[j].RevenueCents {
			return report.TopProducts[i].RevenueCents > report.TopProducts[j].RevenueCents
		}
		return report.TopProducts[i].Name < report.TopProducts[j].Name
	})
	if len(report.TopProducts) > 10 {
		report.TopProducts = report.TopProducts[:10]
	}

	for _, oa := range ownerMap {
		report.ByOwner = append(report.ByOwner, OwnerSummary{
			Owner:          oa.owner,
			ConfirmedCount: oa.confirmed,
			PendingCount:   oa.pending,
			RejectedCount:  oa.rejected,
			Totals:         finalizeCurrencyTotals(oa.totals),
		})
	}
	sort.Slice(report.ByOwner, func(i, j int) bool {
		if report.ByOwner[i].ConfirmedCount != report.ByOwner[j].ConfirmedCount {
			return report.ByOwner[i].ConfirmedCount > report.ByOwner[j].ConfirmedCount
		}
		return report.ByOwner[i].Owner < report.ByOwner[j].Owner
	})

	sort.Slice(report.Orders, func(i, j int) bool {
		if report.Orders[i].ConfirmedAt != report.Orders[j].ConfirmedAt {
			return report.Orders[i].ConfirmedAt < report.Orders[j].ConfirmedAt
		}
		return report.Orders[i].QuoteNo < report.Orders[j].QuoteNo
	})

	report.Markdown = buildWeeklyReportMarkdown(report)
	return report, nil
}

type ownerAcc struct {
	owner     string
	confirmed int
	pending   int
	rejected  int
	totals    map[string]*CurrencyTotal
}

func addCurrencyTotal(m map[string]*CurrencyTotal, d *OrderDraft) {
	ct := m[d.Currency]
	if ct == nil {
		ct = &CurrencyTotal{Currency: d.Currency}
		m[d.Currency] = ct
	}
	ct.OrderCount++
	ct.TotalCents += d.TotalCents
	if d.TotalCostCents > 0 {
		ct.TotalCostCents += d.TotalCostCents
		ct.GrossProfitCents += d.GrossProfitCents
	}
}

func finalizeCurrencyTotals(m map[string]*CurrencyTotal) []CurrencyTotal {
	out := make([]CurrencyTotal, 0, len(m))
	for _, ct := range m {
		c := *ct
		c.TotalDisplay = formatMoney(c.Currency, c.TotalCents)
		if c.TotalCostCents > 0 && c.TotalCents > 0 {
			bps := (c.GrossProfitCents * 10000) / c.TotalCents
			c.MarginPct = formatBpsPct(bps)
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Currency < out[j].Currency })
	return out
}

func resolveWeekRange(weekStr, dateStr string, now time.Time) (string, time.Time, time.Time, error) {
	if s := strings.TrimSpace(weekStr); s != "" {
		// Expect YYYY-Www
		var y, w int
		if _, err := fmt.Sscanf(strings.ToUpper(s), "%d-W%d", &y, &w); err != nil || y < 2000 || y > 2100 || w < 1 || w > 53 {
			return "", time.Time{}, time.Time{}, fmt.Errorf("invalid week format %q: expected YYYY-Www (e.g. 2026-W20)", weekStr)
		}
		// ISO week 1 always contains January 4.
		jan4 := time.Date(y, time.January, 4, 0, 0, 0, 0, time.UTC)
		wd := int(jan4.Weekday())
		if wd == 0 {
			wd = 7
		}
		week1Mon := jan4.AddDate(0, 0, -(wd - 1))
		start := week1Mon.AddDate(0, 0, (w-1)*7)
		end := start.AddDate(0, 0, 6)
		isoY, isoW := start.ISOWeek()
		return fmt.Sprintf("%04d-W%02d", isoY, isoW), start, end, nil
	}

	ref := now.UTC()
	if s := strings.TrimSpace(dateStr); s != "" {
		t, err := time.Parse("2006-01-02", s)
		if err != nil {
			return "", time.Time{}, time.Time{}, fmt.Errorf("invalid date %q: expected YYYY-MM-DD", dateStr)
		}
		ref = t.UTC()
	}
	wd := int(ref.Weekday())
	if wd == 0 {
		wd = 7
	}
	start := time.Date(ref.Year(), ref.Month(), ref.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -(wd - 1))
	end := start.AddDate(0, 0, 6)
	isoY, isoW := start.ISOWeek()
	return fmt.Sprintf("%04d-W%02d", isoY, isoW), start, end, nil
}

func buildWeeklyReportMarkdown(r WeeklyReport) string {
	var b strings.Builder
	scope := "全员汇总"
	if r.Owner != "" {
		scope = r.Owner
	}
	fmt.Fprintf(&b, "# 个人工作周报（%s · %s ~ %s）\n\n", r.Week, r.WeekStart, r.WeekEnd)
	fmt.Fprintf(&b, "- **统计范围**：%s\n", scope)
	fmt.Fprintf(&b, "- **单据进展**：已确认 **%d** 单｜待确认草稿 **%d** 单｜已驳回 **%d** 单\n", r.ConfirmedCount, r.PendingCount, r.RejectedCount)
	if len(r.Customers) > 0 {
		fmt.Fprintf(&b, "- **覆盖客户（%d 家）**：%s\n", len(r.Customers), strings.Join(r.Customers, "、"))
	}

	if len(r.Totals) > 0 {
		b.WriteString("\n## 成交金额汇总\n\n")
		b.WriteString("| 币种 | 确认单数 | 成交总额 | 参考毛利率 |\n")
		b.WriteString("| --- | ---: | ---: | ---: |\n")
		for _, t := range r.Totals {
			fmt.Fprintf(&b, "| %s | %d | %s | %s |\n", t.Currency, t.OrderCount, t.TotalDisplay, fallbackStr(t.MarginPct, "-"))
		}
	}

	if len(r.Orders) > 0 {
		b.WriteString("\n## 已确认订单明细\n\n")
		b.WriteString("| 报价单号 | 客户名称 | 来源 | 金额 | 交期 | 业务员 |\n")
		b.WriteString("| --- | --- | --- | ---: | --- | --- |\n")
		for _, o := range r.Orders {
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n",
				o.QuoteNo,
				escapeMDCell(o.CustomerName),
				sourceTypeLabelZH(o.SourceType),
				o.TotalDisplay,
				fallbackStr(o.DeliveryDate, "-"),
				escapeMDCell(o.Owner),
			)
		}
	} else {
		b.WriteString("\n> 本周暂无已确认入库的单据。\n")
	}

	if len(r.TopProducts) > 0 {
		b.WriteString("\n## 重点成交商品\n\n")
		for i, p := range r.TopProducts {
			label := p.Name
			if p.SKU != "" {
				label = fmt.Sprintf("%s (%s)", p.Name, p.SKU)
			}
			fmt.Fprintf(&b, "%d. **%s**：%d %s，合计 %s\n", i+1, label, p.TotalQuantity, p.Unit, p.RevenueText)
		}
	}

	return b.String()
}

func escapeMDCell(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func joinNonEmpty(sep string, vals ...string) string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, sep)
}
