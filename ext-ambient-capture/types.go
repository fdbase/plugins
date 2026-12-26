package main

import (
	"fmt"
	"strings"
	"time"
)

// Supported unstructured input source types.
const (
	SourceTypeEmail           = "email"
	SourceTypeVoiceTranscript = "voice_transcript"
	SourceTypeOCRText         = "ocr_text"
	SourceTypeChatForward     = "chat_forward"
)

// Draft lifecycle states.
const (
	DraftStatusPending   = "pending"
	DraftStatusConfirmed = "confirmed"
	DraftStatusRejected  = "rejected"
)

// Redline alert severities and codes.
const (
	SeverityError   = "error"
	SeverityWarning = "warning"

	AlertMissingRequiredField = "missing_required_field"
	AlertAmountMismatch       = "amount_mismatch"
	AlertLowMargin            = "low_margin"
	AlertLowConfidence        = "low_confidence"
)

// Quote language options.
const (
	QuoteLangBilingual = "bilingual"
	QuoteLangZH        = "zh-CN"
	QuoteLangEN        = "en"
)

// FieldEvidence records where a parsed field came from and its confidence score.
type FieldEvidence struct {
	Value      string  `json:"value"`
	Confidence float64 `json:"confidence"`
	Excerpt    string  `json:"excerpt"`
	SourceLine int     `json:"source_line,omitempty"`
}

// LineItem represents a single product line on an order draft.
// All monetary fields are stored as exact integer minor units (cents/分) to eliminate floating-point drift.
type LineItem struct {
	SKU                 string `json:"sku,omitempty"`
	Name                string `json:"name"`
	Quantity            int64  `json:"quantity"`
	Unit                string `json:"unit"`
	UnitPriceCents      int64  `json:"unit_price_cents"`
	CostPriceCents      int64  `json:"cost_price_cents,omitempty"`
	StatedSubtotalCents int64  `json:"stated_subtotal_cents,omitempty"`
	SubtotalCents       int64  `json:"subtotal_cents"`
	MarginPct           string `json:"margin_pct,omitempty"`
	Evidence            string `json:"evidence,omitempty"`
}

// RedlineAlert describes an automatic pre-check finding in plain language.
type RedlineAlert struct {
	Code      string `json:"code"`
	Severity  string `json:"severity"` // "error" | "warning"
	Field     string `json:"field"`
	MessageZH string `json:"message_zh"`
	MessageEN string `json:"message_en"`
	Expected  string `json:"expected,omitempty"`
	Actual    string `json:"actual,omitempty"`
}

// QuoteArtifacts holds the generated Markdown and print-ready HTML quotation/confirmation sheet.
type QuoteArtifacts struct {
	QuoteNo       string `json:"quote_no"`
	Language      string `json:"language"`
	CompanyName   string `json:"company_name"`
	CompanyNameZH string `json:"company_name_zh"`
	IssuedDate    string `json:"issued_date"`
	ValidUntil    string `json:"valid_until"`
	Markdown      string `json:"markdown"`
	HTML          string `json:"html"`
}

// ReconciliationLine is a single accounting-ready item line in the reconciliation output.
type ReconciliationLine struct {
	LineNo            int    `json:"line_no"`
	SKU               string `json:"sku,omitempty"`
	Name              string `json:"name"`
	Quantity          int64  `json:"quantity"`
	Unit              string `json:"unit"`
	UnitPriceCents    int64  `json:"unit_price_cents"`
	UnitPriceDisplay  string `json:"unit_price_display"`
	SubtotalCents     int64  `json:"subtotal_cents"`
	SubtotalDisplay   string `json:"subtotal_display"`
	CostPriceCents    int64  `json:"cost_price_cents,omitempty"`
	CostSubtotalCents int64  `json:"cost_subtotal_cents,omitempty"`
}

// ReconciliationRecord is the structured pending-settlement JSON emitted upon confirmation.
type ReconciliationRecord struct {
	ReconciliationID     string               `json:"reconciliation_id"`
	DraftID              string               `json:"draft_id"`
	QuoteNo              string               `json:"quote_no"`
	ConfirmedAt          time.Time            `json:"confirmed_at"`
	Owner                string               `json:"owner"`
	CustomerName         string               `json:"customer_name"`
	ContactName          string               `json:"contact_name,omitempty"`
	ContactPhone         string               `json:"contact_phone,omitempty"`
	ContactEmail         string               `json:"contact_email,omitempty"`
	Currency             string               `json:"currency"`
	DeliveryDate         string               `json:"delivery_date,omitempty"`
	LineCount            int                  `json:"line_count"`
	TotalQuantity        int64                `json:"total_quantity"`
	TotalCents           int64                `json:"total_cents"`
	TotalDisplay         string               `json:"total_display"`
	TotalCostCents       int64                `json:"total_cost_cents,omitempty"`
	GrossProfitCents     int64                `json:"gross_profit_cents,omitempty"`
	MarginPct            string               `json:"margin_pct,omitempty"`
	ReconciliationStatus string               `json:"reconciliation_status"`
	SourceType           string               `json:"source_type"`
	Lines                []ReconciliationLine `json:"lines"`
}

// ConfirmedArtifacts bundles all three immediate outputs produced when a draft is confirmed.
type ConfirmedArtifacts struct {
	Quote          QuoteArtifacts       `json:"quote"`
	Reconciliation ReconciliationRecord `json:"reconciliation"`
	WeeklyReport   WeeklyReport         `json:"weekly_report"`
}

// OrderDraft represents a captured, pre-checked, and confirmable order record.
type OrderDraft struct {
	ID                string                   `json:"id"`
	OrgID             string                   `json:"org_id,omitempty"`
	SpaceID           string                   `json:"space_id,omitempty"`
	QuoteNo           string                   `json:"quote_no"`
	IdempotencyKey    string                   `json:"idempotency_key,omitempty"`
	Status            string                   `json:"status"` // pending | confirmed | rejected
	SourceType        string                   `json:"source_type"`
	SourceRef         string                   `json:"source_ref,omitempty"`
	Owner             string                   `json:"owner"`
	RawText           string                   `json:"raw_text"`
	CustomerName      string                   `json:"customer_name"`
	ContactName       string                   `json:"contact_name,omitempty"`
	ContactPhone      string                   `json:"contact_phone,omitempty"`
	ContactEmail      string                   `json:"contact_email,omitempty"`
	Currency          string                   `json:"currency"`
	DeliveryDate      string                   `json:"delivery_date,omitempty"`
	Items             []LineItem               `json:"items"`
	StatedTotalCents  int64                    `json:"stated_total_cents,omitempty"`
	TotalCents        int64                    `json:"total_cents"`
	TotalDisplay      string                   `json:"total_display"`
	TotalCostCents    int64                    `json:"total_cost_cents,omitempty"`
	GrossProfitCents  int64                    `json:"gross_profit_cents,omitempty"`
	MarginPct         string                   `json:"margin_pct,omitempty"`
	Notes             string                   `json:"notes,omitempty"`
	FieldEvidence     map[string]FieldEvidence `json:"field_evidence"`
	OverallConfidence float64                  `json:"overall_confidence"`
	Alerts            []RedlineAlert           `json:"alerts"`
	BlockingAlerts    int                      `json:"blocking_alerts"`
	NeedsReview       bool                     `json:"needs_review"`
	CreatedAt         time.Time                `json:"created_at"`
	UpdatedAt         time.Time                `json:"updated_at"`
	ConfirmedAt       *time.Time               `json:"confirmed_at,omitempty"`
	ConfirmedBy       string                   `json:"confirmed_by,omitempty"`
	RejectedAt        *time.Time               `json:"rejected_at,omitempty"`
	RejectedBy        string                   `json:"rejected_by,omitempty"`
	RejectReason      string                   `json:"reject_reason,omitempty"`
	Artifacts         *ConfirmedArtifacts      `json:"artifacts,omitempty"`
}

// Clone returns a deep copy of OrderDraft so concurrent callers never share mutable slices or maps.
func (d *OrderDraft) Clone() *OrderDraft {
	if d == nil {
		return nil
	}
	cp := *d
	if d.Items != nil {
		cp.Items = make([]LineItem, len(d.Items))
		copy(cp.Items, d.Items)
	}
	if d.FieldEvidence != nil {
		cp.FieldEvidence = make(map[string]FieldEvidence, len(d.FieldEvidence))
		for k, v := range d.FieldEvidence {
			cp.FieldEvidence[k] = v
		}
	}
	if d.Alerts != nil {
		cp.Alerts = make([]RedlineAlert, len(d.Alerts))
		copy(cp.Alerts, d.Alerts)
	}
	if d.ConfirmedAt != nil {
		t := *d.ConfirmedAt
		cp.ConfirmedAt = &t
	}
	if d.RejectedAt != nil {
		t := *d.RejectedAt
		cp.RejectedAt = &t
	}
	if d.Artifacts != nil {
		artCopy := *d.Artifacts
		if d.Artifacts.Reconciliation.Lines != nil {
			artCopy.Reconciliation.Lines = make([]ReconciliationLine, len(d.Artifacts.Reconciliation.Lines))
			copy(artCopy.Reconciliation.Lines, d.Artifacts.Reconciliation.Lines)
		}
		artCopy.WeeklyReport = d.Artifacts.WeeklyReport.Clone()
		cp.Artifacts = &artCopy
	}
	return &cp
}

// IngestInput is the payload for tool `capture.ingest` and `POST /ingest`.
type IngestInput struct {
	SourceType     string           `json:"source_type"`
	RawText        string           `json:"raw_text"`
	Owner          string           `json:"owner,omitempty"`
	SourceRef      string           `json:"source_ref,omitempty"`
	DefaultCurr    string           `json:"default_currency,omitempty"`
	MinMarginPct   *float64         `json:"min_margin_pct,omitempty"`
	CostCatalog    map[string]int64 `json:"cost_catalog,omitempty"` // SKU or item name -> cost_price_cents
	IdempotencyKey string           `json:"idempotency_key,omitempty"`
	Notes          string           `json:"notes,omitempty"`
}

// IngestOutput is returned by `capture.ingest`.
type IngestOutput struct {
	Draft      *OrderDraft `json:"draft"`
	Idempotent bool        `json:"idempotent,omitempty"`
}

// ListDraftsInput filters drafts for `capture.list_drafts` and `GET /drafts`.
type ListDraftsInput struct {
	Status     string `json:"status,omitempty"`      // pending | confirmed | rejected | all
	Owner      string `json:"owner,omitempty"`       // exact or case-insensitive match
	SourceType string `json:"source_type,omitempty"` // email | voice_transcript | ocr_text | chat_forward
	Customer   string `json:"customer,omitempty"`    // substring match
	Limit      int    `json:"limit,omitempty"`
	Offset     int    `json:"offset,omitempty"`
}

// ListDraftsOutput is returned by `capture.list_drafts`.
type ListDraftsOutput struct {
	Total     int           `json:"total"`
	Pending   int           `json:"pending"`
	Confirmed int           `json:"confirmed"`
	Rejected  int           `json:"rejected"`
	Returned  int           `json:"returned"`
	Drafts    []*OrderDraft `json:"drafts"`
}

// DraftPatch carries optional manual edits applied during `capture.confirm_draft`.
type DraftPatch struct {
	CustomerName     *string          `json:"customer_name,omitempty"`
	ContactName      *string          `json:"contact_name,omitempty"`
	ContactPhone     *string          `json:"contact_phone,omitempty"`
	ContactEmail     *string          `json:"contact_email,omitempty"`
	Currency         *string          `json:"currency,omitempty"`
	DeliveryDate     *string          `json:"delivery_date,omitempty"`
	Owner            *string          `json:"owner,omitempty"`
	Notes            *string          `json:"notes,omitempty"`
	Items            []LineItem       `json:"items,omitempty"`
	StatedTotalCents *int64           `json:"stated_total_cents,omitempty"`
	CostCatalog      map[string]int64 `json:"cost_catalog,omitempty"`
}

// ConfirmDraftInput is the payload for `capture.confirm_draft` and `POST /drafts/{id}/confirm`.
type ConfirmDraftInput struct {
	DraftID       string      `json:"draft_id"`
	ConfirmedBy   string      `json:"confirmed_by,omitempty"`
	Patch         *DraftPatch `json:"patch,omitempty"`
	Force         bool        `json:"force,omitempty"` // allow confirming despite math/margin error alerts (still requires customer + >=1 valid item)
	Language      string      `json:"language,omitempty"`
	CompanyName   string      `json:"company_name,omitempty"`
	CompanyNameZH string      `json:"company_name_zh,omitempty"`
	ValidDays     int         `json:"valid_days,omitempty"`
}

// ConfirmDraftOutput is returned by `capture.confirm_draft`.
type ConfirmDraftOutput struct {
	Draft      *OrderDraft        `json:"draft"`
	Artifacts  ConfirmedArtifacts `json:"artifacts"`
	Idempotent bool               `json:"idempotent,omitempty"`
}

// RejectDraftInput is the payload for `capture.reject_draft` and `POST /drafts/{id}/reject`.
type RejectDraftInput struct {
	DraftID    string `json:"draft_id"`
	RejectedBy string `json:"rejected_by,omitempty"`
	Reason     string `json:"reason"`
}

// RejectDraftOutput is returned by `capture.reject_draft`.
type RejectDraftOutput struct {
	Draft      *OrderDraft `json:"draft"`
	Idempotent bool        `json:"idempotent,omitempty"`
}

// RenderQuoteInput is the payload for `capture.render_quote` and `GET/POST /drafts/{id}/quote`.
type RenderQuoteInput struct {
	DraftID       string `json:"draft_id"`
	Language      string `json:"language,omitempty"` // bilingual | zh-CN | en
	CompanyName   string `json:"company_name,omitempty"`
	CompanyNameZH string `json:"company_name_zh,omitempty"`
	ValidDays     int    `json:"valid_days,omitempty"`
}

// WeeklyReportInput is the payload for `capture.weekly_report` and `GET/POST /reports/weekly`.
type WeeklyReportInput struct {
	Week  string `json:"week,omitempty"`  // ISO week e.g. "2026-W20"
	Date  string `json:"date,omitempty"`  // Any date YYYY-MM-DD inside the target week
	Owner string `json:"owner,omitempty"` // Optional salesperson filter
}

// CurrencyTotal holds exact integer totals per currency.
type CurrencyTotal struct {
	Currency         string `json:"currency"`
	OrderCount       int    `json:"order_count"`
	TotalCents       int64  `json:"total_cents"`
	TotalDisplay     string `json:"total_display"`
	TotalCostCents   int64  `json:"total_cost_cents,omitempty"`
	GrossProfitCents int64  `json:"gross_profit_cents,omitempty"`
	MarginPct        string `json:"margin_pct,omitempty"`
}

// ProductSummary ranks top products in a weekly report.
type ProductSummary struct {
	SKU           string `json:"sku,omitempty"`
	Name          string `json:"name"`
	TotalQuantity int64  `json:"total_quantity"`
	Unit          string `json:"unit"`
	Currency      string `json:"currency"`
	RevenueCents  int64  `json:"revenue_cents"`
	RevenueText   string `json:"revenue_display"`
}

// OwnerSummary breaks down weekly results per salesperson.
type OwnerSummary struct {
	Owner          string          `json:"owner"`
	ConfirmedCount int             `json:"confirmed_count"`
	PendingCount   int             `json:"pending_count"`
	RejectedCount  int             `json:"rejected_count"`
	Totals         []CurrencyTotal `json:"totals"`
}

// WeeklyOrderBrief is a compact confirmed-order row in a weekly report.
type WeeklyOrderBrief struct {
	DraftID      string `json:"draft_id"`
	QuoteNo      string `json:"quote_no"`
	ConfirmedAt  string `json:"confirmed_at"`
	Owner        string `json:"owner"`
	CustomerName string `json:"customer_name"`
	SourceType   string `json:"source_type"`
	ItemCount    int    `json:"item_count"`
	Currency     string `json:"currency"`
	TotalCents   int64  `json:"total_cents"`
	TotalDisplay string `json:"total_display"`
	DeliveryDate string `json:"delivery_date,omitempty"`
}

// WeeklyReport is the structured + Markdown personal/team weekly summary.
type WeeklyReport struct {
	Week           string             `json:"week"`
	WeekStart      string             `json:"week_start"`
	WeekEnd        string             `json:"week_end"`
	Owner          string             `json:"owner,omitempty"`
	ConfirmedCount int                `json:"confirmed_count"`
	PendingCount   int                `json:"pending_count"`
	RejectedCount  int                `json:"rejected_count"`
	Customers      []string           `json:"customers"`
	Totals         []CurrencyTotal    `json:"totals"`
	TopProducts    []ProductSummary   `json:"top_products"`
	ByOwner        []OwnerSummary     `json:"by_owner"`
	Orders         []WeeklyOrderBrief `json:"orders"`
	Markdown       string             `json:"markdown"`
}

// Clone returns a deep copy of WeeklyReport.
func (w WeeklyReport) Clone() WeeklyReport {
	cp := w
	if w.Customers != nil {
		cp.Customers = append([]string(nil), w.Customers...)
	}
	if w.Totals != nil {
		cp.Totals = append([]CurrencyTotal(nil), w.Totals...)
	}
	if w.TopProducts != nil {
		cp.TopProducts = append([]ProductSummary(nil), w.TopProducts...)
	}
	if w.ByOwner != nil {
		cp.ByOwner = make([]OwnerSummary, len(w.ByOwner))
		for i, o := range w.ByOwner {
			cp.ByOwner[i] = o
			if o.Totals != nil {
				cp.ByOwner[i].Totals = append([]CurrencyTotal(nil), o.Totals...)
			}
		}
	}
	if w.Orders != nil {
		cp.Orders = append([]WeeklyOrderBrief(nil), w.Orders...)
	}
	return cp
}

// currencySymbol returns the common display symbol for supported currencies.
func currencySymbol(code string) string {
	switch strings.ToUpper(strings.TrimSpace(code)) {
	case "USD":
		return "$"
	case "EUR":
		return "€"
	case "GBP":
		return "£"
	case "HKD":
		return "HK$"
	case "JPY":
		return "JP¥"
	case "CNY", "RMB", "":
		return "¥"
	default:
		return strings.ToUpper(strings.TrimSpace(code)) + " "
	}
}

// normalizeCurrency standardizes currency codes and aliases.
func normalizeCurrency(raw, fallback string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	switch s {
	case "CNY", "RMB", "¥", "￥", "元", "块", "人民币":
		return "CNY"
	case "USD", "US$", "$", "美元", "美金":
		return "USD"
	case "EUR", "€", "欧元":
		return "EUR"
	case "GBP", "£", "英镑":
		return "GBP"
	case "HKD", "HK$", "港币", "港元":
		return "HKD"
	case "JPY", "JP¥", "日元":
		return "JPY"
	case "":
		if fb := strings.ToUpper(strings.TrimSpace(fallback)); fb != "" {
			return fb
		}
		return "CNY"
	default:
		return s
	}
}

// formatCents formats exact integer cents with thousand separators (e.g. 1425000 -> "14,250.00").
func formatCents(cents int64) string {
	neg := cents < 0
	var abs uint64
	if neg {
		abs = uint64(-(cents + 1)) + 1
	} else {
		abs = uint64(cents)
	}
	whole := abs / 100
	frac := abs % 100
	wStr := fmt.Sprintf("%d", whole)
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(wStr) % 3
	if rem > 0 {
		b.WriteString(wStr[:rem])
		if len(wStr) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(wStr); i += 3 {
		b.WriteString(wStr[i : i+3])
		if i+3 < len(wStr) {
			b.WriteByte(',')
		}
	}
	b.WriteString(fmt.Sprintf(".%02d", frac))
	return b.String()
}

// formatMoney formats currency symbol + exact amount (e.g. "USD", 1425000 -> "$14,250.00").
func formatMoney(currency string, cents int64) string {
	sym := currencySymbol(currency)
	if cents < 0 {
		return "-" + sym + formatCents(-cents)
	}
	return sym + formatCents(cents)
}

// formatBpsPct formats basis points (100 bps = 1.00%) into a percentage string like "15.25%".
func formatBpsPct(bps int64) string {
	neg := bps < 0
	if neg {
		bps = -bps
	}
	whole := bps / 100
	frac := bps % 100
	if neg {
		return fmt.Sprintf("-%d.%02d%%", whole, frac)
	}
	return fmt.Sprintf("%d.%02d%%", whole, frac)
}

// sourceTypeLabelZH returns a plain-language Chinese label for a source type.
func sourceTypeLabelZH(st string) string {
	switch st {
	case SourceTypeEmail:
		return "询盘/订单邮件"
	case SourceTypeVoiceTranscript:
		return "口述语音转文字"
	case SourceTypeOCRText:
		return "单据拍照识别"
	case SourceTypeChatForward:
		return "聊天记录转发"
	default:
		return st
	}
}

// isValidSourceType checks if the input source type is one of the 4 supported modes.
func isValidSourceType(st string) bool {
	switch st {
	case SourceTypeEmail, SourceTypeVoiceTranscript, SourceTypeOCRText, SourceTypeChatForward:
		return true
	default:
		return false
	}
}
