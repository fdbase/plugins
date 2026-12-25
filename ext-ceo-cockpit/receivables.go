package main

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ReceivableInvoiceInput represents a single accounts receivable invoice.
type ReceivableInvoiceInput struct {
	InvoiceID       string `json:"invoice_id"`
	OrderID         string `json:"order_id,omitempty"`
	CustomerID      string `json:"customer_id,omitempty"`
	CustomerName    string `json:"customer_name,omitempty"`
	SalespersonName string `json:"salesperson_name,omitempty"`
	IssueDate       string `json:"issue_date,omitempty"`
	DueDate         string `json:"due_date"`
	Currency        string `json:"currency,omitempty"`

	TotalAmountCents *int64    `json:"total_amount_cents,omitempty"`
	TotalAmount      FlexCents `json:"total_amount,omitempty"`
	PaidAmountCents  *int64    `json:"paid_amount_cents,omitempty"`
	PaidAmount       FlexCents `json:"paid_amount,omitempty"`
	OutstandingCents *int64    `json:"outstanding_cents,omitempty"`
	Outstanding      FlexCents `json:"outstanding,omitempty"`

	CreditLimitCents *int64    `json:"credit_limit_cents,omitempty"`
	CreditLimit      FlexCents `json:"credit_limit,omitempty"`
}

// ReceivablesAgingRequest is the input for cockpit.receivables_aging.
type ReceivablesAgingRequest struct {
	AsOfDate            string                   `json:"as_of_date,omitempty"`
	Currency            string                   `json:"currency,omitempty"`
	HighRiskOverdueDays *int                     `json:"high_risk_overdue_days,omitempty"`
	TopN                *int                     `json:"top_n,omitempty"`
	Invoices            []ReceivableInvoiceInput `json:"invoices"`
}

// AgingBucketSummary aggregates receivables in one of the 5 standard aging brackets.
type AgingBucketSummary struct {
	Key           string `json:"key"`
	Label         string `json:"label"`
	InvoiceCount  int    `json:"invoice_count"`
	AmountCents   int64  `json:"amount_cents"`
	AmountDisplay string `json:"amount_display"`
	ShareBps      int64  `json:"share_bps"`
	SharePct      string `json:"share_pct"`
	RiskLevel     string `json:"risk_level"` // "normal" | "low" | "medium" | "high" | "critical"
}

// OverdueInvoiceDetail represents an unpaid invoice past its due date.
type OverdueInvoiceDetail struct {
	InvoiceID          string `json:"invoice_id"`
	OrderID            string `json:"order_id,omitempty"`
	CustomerID         string `json:"customer_id"`
	CustomerName       string `json:"customer_name"`
	SalespersonName    string `json:"salesperson_name,omitempty"`
	DueDate            string `json:"due_date"`
	OverdueDays        int    `json:"overdue_days"`
	BucketKey          string `json:"bucket_key"`
	BucketLabel        string `json:"bucket_label"`
	OutstandingCents   int64  `json:"outstanding_cents"`
	OutstandingDisplay string `json:"outstanding_display"`
	RiskLevel          string `json:"risk_level"`
}

// HighRiskCustomerAging summarizes overdue exposure for one customer.
type HighRiskCustomerAging struct {
	CustomerID             string   `json:"customer_id"`
	CustomerName           string   `json:"customer_name"`
	OpenInvoiceCount       int      `json:"open_invoice_count"`
	OverdueInvoiceCount    int      `json:"overdue_invoice_count"`
	MaxOverdueDays         int      `json:"max_overdue_days"`
	TotalReceivablesCents  int64    `json:"total_receivables_cents"`
	TotalOverdueCents      int64    `json:"total_overdue_cents"`
	HighRiskOverdueCents   int64    `json:"high_risk_overdue_cents"`
	Overdue90PlusCents     int64    `json:"overdue_90_plus_cents"`
	CreditLimitCents       int64    `json:"credit_limit_cents,omitempty"`
	TotalReceivablesDisp   string   `json:"total_receivables_display"`
	TotalOverdueDisplay    string   `json:"total_overdue_display"`
	HighRiskOverdueDisplay string   `json:"high_risk_overdue_display"`
	RiskLevel              string   `json:"risk_level"`
	OverdueInvoiceIDs      []string `json:"overdue_invoice_ids"`
}

// ReceivablesAgingResult is the structured output of cockpit.receivables_aging.
type ReceivablesAgingResult struct {
	AsOfDate                  string                  `json:"as_of_date"`
	Currency                  string                  `json:"currency"`
	HighRiskOverdueDays       int                     `json:"high_risk_overdue_days"`
	TotalInvoiceCount         int                     `json:"total_invoice_count"`
	SettledInvoiceCount       int                     `json:"settled_invoice_count"`
	OpenInvoiceCount          int                     `json:"open_invoice_count"`
	OverdueInvoiceCount       int                     `json:"overdue_invoice_count"`
	TotalReceivablesCents     int64                   `json:"total_receivables_cents"`
	TotalOverdueCents         int64                   `json:"total_overdue_cents"`
	HighRiskOverdueCents      int64                   `json:"high_risk_overdue_cents"`
	OverdueRateBps            int64                   `json:"overdue_rate_bps"`
	OverdueRatePct            string                  `json:"overdue_rate_pct"`
	TotalReceivablesDisplay   string                  `json:"total_receivables_display"`
	TotalOverdueDisplay       string                  `json:"total_overdue_display"`
	HighRiskOverdueDisplay    string                  `json:"high_risk_overdue_display"`
	Buckets                   []AgingBucketSummary    `json:"buckets"`
	TopRiskCustomers          []HighRiskCustomerAging `json:"top_risk_customers"`
	OverdueInvoices           []OverdueInvoiceDetail  `json:"overdue_invoices"`
}

const (
	BucketCurrent       = "current"
	BucketOverdue1To30  = "overdue_1_30"
	BucketOverdue31To60 = "overdue_31_60"
	BucketOverdue61To90 = "overdue_61_90"
	BucketOverdue90Plus = "overdue_90_plus"
)

// AnalyzeReceivablesAging classifies unpaid invoices into 5 standard aging buckets
// relative to as_of_date and produces a ranked high-risk overdue customer Top list.
func AnalyzeReceivablesAging(req ReceivablesAgingRequest, defaults CockpitThresholds, now func() time.Time) (*ReceivablesAgingResult, error) {
	if len(req.Invoices) == 0 {
		return nil, errors.New("invoices must not be empty")
	}
	asOf, err := ResolveAsOfDate(req.AsOfDate, now)
	if err != nil {
		return nil, fmt.Errorf("invalid as_of_date: %w", err)
	}
	currency := normalizeCurrency(firstNonEmpty(req.Currency, defaults.DefaultCurrency))
	highRiskDays := defaults.HighRiskOverdueDays
	if req.HighRiskOverdueDays != nil {
		if *req.HighRiskOverdueDays < 1 || *req.HighRiskOverdueDays > 3650 {
			return nil, fmt.Errorf("high_risk_overdue_days must be between 1 and 3650, got %d", *req.HighRiskOverdueDays)
		}
		highRiskDays = *req.HighRiskOverdueDays
	}
	topN := 10
	if req.TopN != nil {
		if *req.TopN < 1 || *req.TopN > 100 {
			return nil, fmt.Errorf("top_n must be between 1 and 100, got %d", *req.TopN)
		}
		topN = *req.TopN
	}

	buckets := []AgingBucketSummary{
		{Key: BucketCurrent, Label: "未到期", RiskLevel: "normal"},
		{Key: BucketOverdue1To30, Label: "逾期 1-30 天", RiskLevel: "low"},
		{Key: BucketOverdue31To60, Label: "逾期 31-60 天", RiskLevel: "medium"},
		{Key: BucketOverdue61To90, Label: "逾期 61-90 天", RiskLevel: "high"},
		{Key: BucketOverdue90Plus, Label: "逾期 90 天以上", RiskLevel: "critical"},
	}

	var (
		settledCount         int
		openCount            int
		overdueCount         int
		totalReceivables     int64
		totalOverdue         int64
		highRiskOverdue      int64
		overdueInvoices      = make([]OverdueInvoiceDetail, 0)
		custAgg              = make(map[string]*HighRiskCustomerAging)
	)

	for i, inv := range req.Invoices {
		invID := strings.TrimSpace(inv.InvoiceID)
		if invID == "" {
			return nil, fmt.Errorf("invoices[%d]: invoice_id is required", i)
		}
		dueDate, err := ParseBusinessDate(inv.DueDate)
		if err != nil {
			return nil, fmt.Errorf("invoices[%d] (%s): invalid due_date: %w", i, invID, err)
		}

		var outstanding int64
		if inv.OutstandingCents != nil || inv.Outstanding.Set {
			outstanding = resolveCents(inv.OutstandingCents, inv.Outstanding)
		} else {
			totalAmt := resolveCents(inv.TotalAmountCents, inv.TotalAmount)
			paidAmt := resolveCents(inv.PaidAmountCents, inv.PaidAmount)
			if totalAmt < 0 || paidAmt < 0 {
				return nil, fmt.Errorf("invoices[%d] (%s): total_amount and paid_amount must be >= 0", i, invID)
			}
			outstanding = totalAmt - paidAmt
		}
		if outstanding < 0 {
			return nil, fmt.Errorf("invoices[%d] (%s): outstanding amount must be >= 0", i, invID)
		}
		if outstanding == 0 {
			settledCount++
			continue
		}

		openCount++
		totalReceivables += outstanding

		overdueDays := DaysBetween(dueDate, asOf)
		bucketIdx := classifyAgingBucket(overdueDays)
		buckets[bucketIdx].InvoiceCount++
		buckets[bucketIdx].AmountCents += outstanding

		custID, custName := normalizeDimension(inv.CustomerID, inv.CustomerName, "未标注客户")
		ca, ok := custAgg[custID]
		if !ok {
			ca = &HighRiskCustomerAging{
				CustomerID:   custID,
				CustomerName: custName,
			}
			custAgg[custID] = ca
		}
		ca.OpenInvoiceCount++
		ca.TotalReceivablesCents += outstanding
		if creditLim := resolveCents(inv.CreditLimitCents, inv.CreditLimit); creditLim > 0 {
			ca.CreditLimitCents = creditLim
		}

		if overdueDays > 0 {
			overdueCount++
			totalOverdue += outstanding
			ca.OverdueInvoiceCount++
			ca.TotalOverdueCents += outstanding
			ca.OverdueInvoiceIDs = append(ca.OverdueInvoiceIDs, invID)
			if overdueDays > ca.MaxOverdueDays {
				ca.MaxOverdueDays = overdueDays
			}
			if overdueDays >= highRiskDays {
				highRiskOverdue += outstanding
				ca.HighRiskOverdueCents += outstanding
			}
			if overdueDays > 90 {
				ca.Overdue90PlusCents += outstanding
			}
			overdueInvoices = append(overdueInvoices, OverdueInvoiceDetail{
				InvoiceID:          invID,
				OrderID:            strings.TrimSpace(inv.OrderID),
				CustomerID:         custID,
				CustomerName:       custName,
				SalespersonName:    strings.TrimSpace(inv.SalespersonName),
				DueDate:            dueDate.Format("2006-01-02"),
				OverdueDays:        overdueDays,
				BucketKey:          buckets[bucketIdx].Key,
				BucketLabel:        buckets[bucketIdx].Label,
				OutstandingCents:   outstanding,
				OutstandingDisplay: FormatMoneyCents(outstanding, currency),
				RiskLevel:          buckets[bucketIdx].RiskLevel,
			})
		}
	}

	for i := range buckets {
		shareBps, valid := CalcRatioBps(buckets[i].AmountCents, totalReceivables)
		buckets[i].ShareBps = shareBps
		buckets[i].SharePct = FormatBpsPercent(shareBps, valid)
		buckets[i].AmountDisplay = FormatMoneyCents(buckets[i].AmountCents, currency)
	}

	sort.Slice(overdueInvoices, func(i, j int) bool {
		if overdueInvoices[i].OverdueDays != overdueInvoices[j].OverdueDays {
			return overdueInvoices[i].OverdueDays > overdueInvoices[j].OverdueDays
		}
		if overdueInvoices[i].OutstandingCents != overdueInvoices[j].OutstandingCents {
			return overdueInvoices[i].OutstandingCents > overdueInvoices[j].OutstandingCents
		}
		return overdueInvoices[i].InvoiceID < overdueInvoices[j].InvoiceID
	})

	topCustomers := make([]HighRiskCustomerAging, 0, len(custAgg))
	for _, ca := range custAgg {
		if ca.TotalOverdueCents == 0 {
			continue
		}
		sort.Strings(ca.OverdueInvoiceIDs)
		ca.TotalReceivablesDisp = FormatMoneyCents(ca.TotalReceivablesCents, currency)
		ca.TotalOverdueDisplay = FormatMoneyCents(ca.TotalOverdueCents, currency)
		ca.HighRiskOverdueDisplay = FormatMoneyCents(ca.HighRiskOverdueCents, currency)
		switch {
		case ca.MaxOverdueDays > 90:
			ca.RiskLevel = "critical"
		case ca.MaxOverdueDays >= highRiskDays:
			ca.RiskLevel = "high"
		case ca.MaxOverdueDays > 30:
			ca.RiskLevel = "medium"
		default:
			ca.RiskLevel = "low"
		}
		topCustomers = append(topCustomers, *ca)
	}
	sort.Slice(topCustomers, func(i, j int) bool {
		if topCustomers[i].HighRiskOverdueCents != topCustomers[j].HighRiskOverdueCents {
			return topCustomers[i].HighRiskOverdueCents > topCustomers[j].HighRiskOverdueCents
		}
		if topCustomers[i].TotalOverdueCents != topCustomers[j].TotalOverdueCents {
			return topCustomers[i].TotalOverdueCents > topCustomers[j].TotalOverdueCents
		}
		if topCustomers[i].MaxOverdueDays != topCustomers[j].MaxOverdueDays {
			return topCustomers[i].MaxOverdueDays > topCustomers[j].MaxOverdueDays
		}
		return topCustomers[i].CustomerID < topCustomers[j].CustomerID
	})
	if len(topCustomers) > topN {
		topCustomers = topCustomers[:topN]
	}

	overdueRateBps, rateValid := CalcRatioBps(totalOverdue, totalReceivables)
	return &ReceivablesAgingResult{
		AsOfDate:                asOf.Format("2006-01-02"),
		Currency:                currency,
		HighRiskOverdueDays:     highRiskDays,
		TotalInvoiceCount:       len(req.Invoices),
		SettledInvoiceCount:     settledCount,
		OpenInvoiceCount:        openCount,
		OverdueInvoiceCount:     overdueCount,
		TotalReceivablesCents:   totalReceivables,
		TotalOverdueCents:       totalOverdue,
		HighRiskOverdueCents:    highRiskOverdue,
		OverdueRateBps:          overdueRateBps,
		OverdueRatePct:          FormatBpsPercent(overdueRateBps, rateValid),
		TotalReceivablesDisplay: FormatMoneyCents(totalReceivables, currency),
		TotalOverdueDisplay:     FormatMoneyCents(totalOverdue, currency),
		HighRiskOverdueDisplay:  FormatMoneyCents(highRiskOverdue, currency),
		Buckets:                 buckets,
		TopRiskCustomers:        topCustomers,
		OverdueInvoices:         overdueInvoices,
	}, nil
}

func classifyAgingBucket(overdueDays int) int {
	switch {
	case overdueDays <= 0:
		return 0
	case overdueDays <= 30:
		return 1
	case overdueDays <= 60:
		return 2
	case overdueDays <= 90:
		return 3
	default:
		return 4
	}
}
