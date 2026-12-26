package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fdbase/plugins/internal/appstorekit"
)

var (
	ErrDraftNotFound     = errors.New("draft not found")
	ErrInvalidTransition = errors.New("invalid draft status transition")
	ErrBlockingRedlines  = errors.New("draft has blocking pre-check errors")
)

const (
	StorageModeMemory = "memory"
	StorageModePG17   = "pg17"
)

// StoreConfig controls persistence and business defaults for DraftStorage implementations.
type StoreConfig struct {
	StorePath       string
	CompanyName     string
	CompanyNameZH   string
	DefaultCurrency string
	MinMarginPct    float64
	Now             func() time.Time
}

// DraftStorage is the dual-mode persistence contract for ext-ambient-capture
// (isolated PostgreSQL 17 app_ambient_capture schema or local memory/atomic-JSON fallback).
type DraftStorage interface {
	Ingest(scope appstorekit.TenantScope, in IngestInput) (*IngestOutput, error)
	Get(scope appstorekit.TenantScope, id string) (*OrderDraft, error)
	List(scope appstorekit.TenantScope, in ListDraftsInput) (*ListDraftsOutput, error)
	Update(scope appstorekit.TenantScope, id string, patch *DraftPatch) (*OrderDraft, error)
	Confirm(scope appstorekit.TenantScope, in ConfirmDraftInput) (*ConfirmDraftOutput, error)
	Reject(scope appstorekit.TenantScope, in RejectDraftInput) (*RejectDraftOutput, error)
	RenderQuote(scope appstorekit.TenantScope, in RenderQuoteInput) (*QuoteArtifacts, error)
	WeeklyReport(scope appstorekit.TenantScope, in WeeklyReportInput) (*WeeklyReport, error)
	Stats() (total, pending, confirmed, rejected int)
	Mode() string
	Close()
}

func normalizeStoreConfig(cfg StoreConfig) StoreConfig {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if strings.TrimSpace(cfg.CompanyName) == "" {
		cfg.CompanyName = defaultCompanyNameEN
	}
	if strings.TrimSpace(cfg.CompanyNameZH) == "" {
		cfg.CompanyNameZH = defaultCompanyNameZH
	}
	cfg.DefaultCurrency = normalizeCurrency(cfg.DefaultCurrency, defaultFallbackCurrency)
	if cfg.MinMarginPct < 0 {
		cfg.MinMarginPct = defaultMinMarginPct
	}
	return cfg
}

func normalizeListPagination(limit, offset int) (int, int) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	return limit, offset
}

func validateConfirmInvariants(cand *OrderDraft, force bool) error {
	// Hard invariants: customer name and at least one valid line item must be present even if Force=true.
	if strings.TrimSpace(cand.CustomerName) == "" {
		return fmt.Errorf("%w: 缺少客户名称，请通过 patch.customer_name 补充后再确认", ErrBlockingRedlines)
	}
	if len(cand.Items) == 0 {
		return fmt.Errorf("%w: 缺少商品明细，请通过 patch.items 补充后再确认", ErrBlockingRedlines)
	}
	for i, it := range cand.Items {
		if strings.TrimSpace(it.Name) == "" || it.Quantity <= 0 || it.UnitPriceCents <= 0 {
			return fmt.Errorf("%w: 第 %d 行商品缺少有效品名、数量或单价", ErrBlockingRedlines, i+1)
		}
	}

	if cand.BlockingAlerts > 0 && !force {
		var msgs []string
		for _, a := range cand.Alerts {
			if a.Severity == SeverityError {
				msgs = append(msgs, a.MessageZH)
			}
		}
		return fmt.Errorf("%w: %s（若已人工核实无误，可传入 force=true 强制确认）", ErrBlockingRedlines, strings.Join(msgs, "；"))
	}
	return nil
}

func applyDraftPatch(d *OrderDraft, p *DraftPatch) {
	if p == nil || d == nil {
		return
	}
	if p.CustomerName != nil {
		d.CustomerName = strings.TrimSpace(*p.CustomerName)
	}
	if p.ContactName != nil {
		d.ContactName = strings.TrimSpace(*p.ContactName)
	}
	if p.ContactPhone != nil {
		d.ContactPhone = strings.TrimSpace(*p.ContactPhone)
	}
	if p.ContactEmail != nil {
		d.ContactEmail = strings.TrimSpace(*p.ContactEmail)
	}
	if p.Currency != nil && strings.TrimSpace(*p.Currency) != "" {
		d.Currency = normalizeCurrency(*p.Currency, d.Currency)
	}
	if p.DeliveryDate != nil {
		d.DeliveryDate = strings.TrimSpace(*p.DeliveryDate)
	}
	if p.Owner != nil && strings.TrimSpace(*p.Owner) != "" {
		d.Owner = strings.TrimSpace(*p.Owner)
	}
	if p.Notes != nil {
		d.Notes = strings.TrimSpace(*p.Notes)
	}
	if len(p.Items) > 0 {
		items := make([]LineItem, len(p.Items))
		copy(items, p.Items)
		d.Items = items
		// If caller patched line items without setting a new stated_total_cents, clear old stated total mismatch.
		if p.StatedTotalCents == nil {
			d.StatedTotalCents = 0
		}
	}
	if p.StatedTotalCents != nil {
		d.StatedTotalCents = *p.StatedTotalCents
	}
}
