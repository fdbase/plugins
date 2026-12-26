package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const (
	cockpitOntologyOrderNamespace   = "erp"
	cockpitOntologyOrderObjectType  = "order"
	cockpitOntologyInvoiceObject    = "invoice"
	cockpitOntologyDefaultQueryLim  = 500
)

// fetchLiveOntologyOrders queries canonical order objects from the host Ontology Fabric via
// Wire v2 `host.ontology.query` when tool callers omit manual `orders` arrays.
// When offline (wireclient.ErrNotConnected), it returns (nil, false, nil) gracefully.
func (p *Plugin) fetchLiveOntologyOrders(ctx context.Context, scope appstorekit.TenantScope, principal extsdk.Principal) ([]ProfitOrderInput, bool, error) {
	if p == nil || p.client == nil {
		return nil, false, nil
	}
	pr := principal
	if pr.OrgID == "" {
		pr.OrgID = scope.OrgID
	}
	if pr.SpaceSlug == "" {
		pr.SpaceSlug = scope.SpaceID
	}
	resp, err := p.client.HostOntologyQuery(ctx, extsdk.OntologyQueryRequest{
		SpaceID:      scope.SpaceID,
		SpaceSlug:    scope.SpaceID,
		Namespace:    cockpitOntologyOrderNamespace,
		ObjectType:   cockpitOntologyOrderObjectType,
		ResourceType: cockpitOntologyOrderObjectType,
		Principal:    pr,
		Limit:        cockpitOntologyDefaultQueryLim,
	})
	if err != nil {
		if errors.Is(err, wireclient.ErrNotConnected) {
			return nil, false, nil
		}
		return nil, true, fmt.Errorf("host.ontology.query orders failed: %w", err)
	}
	if resp == nil || len(resp.Records) == 0 {
		return nil, true, nil
	}
	orders := make([]ProfitOrderInput, 0, len(resp.Records))
	for _, rec := range resp.Records {
		order, ok := wireRecordToProfitOrder(rec)
		if ok {
			orders = append(orders, order)
		}
	}
	return orders, true, nil
}

// fetchLiveOntologyInvoices queries canonical invoice/receivable objects from the host Ontology Fabric
// via Wire v2 `host.ontology.query` when tool callers omit manual `invoices` arrays.
// When offline (wireclient.ErrNotConnected), it returns (nil, false, nil) gracefully.
func (p *Plugin) fetchLiveOntologyInvoices(ctx context.Context, scope appstorekit.TenantScope, principal extsdk.Principal) ([]ReceivableInvoiceInput, bool, error) {
	if p == nil || p.client == nil {
		return nil, false, nil
	}
	pr := principal
	if pr.OrgID == "" {
		pr.OrgID = scope.OrgID
	}
	if pr.SpaceSlug == "" {
		pr.SpaceSlug = scope.SpaceID
	}
	resp, err := p.client.HostOntologyQuery(ctx, extsdk.OntologyQueryRequest{
		SpaceID:      scope.SpaceID,
		SpaceSlug:    scope.SpaceID,
		Namespace:    cockpitOntologyOrderNamespace,
		ObjectType:   cockpitOntologyInvoiceObject,
		ResourceType: cockpitOntologyInvoiceObject,
		Principal:    pr,
		Limit:        cockpitOntologyDefaultQueryLim,
	})
	if err != nil {
		if errors.Is(err, wireclient.ErrNotConnected) {
			return nil, false, nil
		}
		return nil, true, fmt.Errorf("host.ontology.query invoices failed: %w", err)
	}
	if resp == nil || len(resp.Records) == 0 {
		return nil, true, nil
	}
	invoices := make([]ReceivableInvoiceInput, 0, len(resp.Records))
	for _, rec := range resp.Records {
		inv, ok := wireRecordToReceivableInvoice(rec)
		if ok {
			invoices = append(invoices, inv)
		}
	}
	return invoices, true, nil
}

func wireRecordToProfitOrder(rec extsdk.WireOntologyRecord) (ProfitOrderInput, bool) {
	props := rec.Properties
	if len(props) == 0 && strings.TrimSpace(rec.ID) == "" {
		return ProfitOrderInput{}, false
	}
	orderID := firstNonEmpty(propString(props, "order_id"), propString(props, "code"), propString(props, "external_id"), rec.ID)
	if orderID == "" {
		return ProfitOrderInput{}, false
	}
	out := ProfitOrderInput{
		OrderID:               orderID,
		OrderDate:             firstNonEmpty(propString(props, "order_date"), propString(props, "record_date")),
		CustomerID:            propString(props, "customer_id"),
		CustomerName:          firstNonEmpty(propString(props, "customer_name"), propString(props, "customer")),
		SKU:                   propString(props, "sku"),
		ProductName:           firstNonEmpty(propString(props, "product_name"), propString(props, "name")),
		SalespersonID:         propString(props, "salesperson_id"),
		SalespersonName:       propString(props, "salesperson_name"),
		Currency:              propString(props, "currency"),
		FulfillmentStatus:     firstNonEmpty(propString(props, "fulfillment_status"), propString(props, "status")),
		ApprovedBy:            propString(props, "approved_by"),
		ReleaseOverrideReason: propString(props, "release_override_reason"),
		Shipped:               propBool(props, "shipped"),
	}
	if v, ok := propInt64(props, "gross_revenue_cents", "amount_cents"); ok {
		out.GrossRevenueCents = &v
	}
	if v, ok := propInt64(props, "procurement_cost_cents"); ok {
		out.ProcurementCostCents = &v
	}
	if v, ok := propInt64(props, "freight_cost_cents"); ok {
		out.FreightCostCents = &v
	}
	if v, ok := propInt64(props, "return_refund_cents"); ok {
		out.ReturnRefundCents = &v
	}
	if v, ok := propInt64(props, "customer_rebate_cents"); ok {
		out.CustomerRebateCents = &v
	}
	if v, ok := propInt64(props, "fx_loss_cents"); ok {
		out.FXLossCents = &v
	}
	if v, ok := propInt64(props, "misc_cost_cents"); ok {
		out.MiscCostCents = &v
	}
	if v, ok := propInt64(props, "customer_credit_limit_cents"); ok {
		out.CustomerCreditLimitCents = &v
	}
	if v, ok := propInt64(props, "customer_ar_balance_cents"); ok {
		out.CustomerARBalanceCents = &v
	}
	return out, true
}

func wireRecordToReceivableInvoice(rec extsdk.WireOntologyRecord) (ReceivableInvoiceInput, bool) {
	props := rec.Properties
	if len(props) == 0 && strings.TrimSpace(rec.ID) == "" {
		return ReceivableInvoiceInput{}, false
	}
	invoiceID := firstNonEmpty(propString(props, "invoice_id"), propString(props, "code"), propString(props, "external_id"), rec.ID)
	dueDate := firstNonEmpty(propString(props, "due_date"), propString(props, "record_date"))
	if invoiceID == "" || dueDate == "" {
		return ReceivableInvoiceInput{}, false
	}
	out := ReceivableInvoiceInput{
		InvoiceID:       invoiceID,
		OrderID:         propString(props, "order_id"),
		CustomerID:      propString(props, "customer_id"),
		CustomerName:    firstNonEmpty(propString(props, "customer_name"), propString(props, "name")),
		SalespersonName: propString(props, "salesperson_name"),
		IssueDate:       propString(props, "issue_date"),
		DueDate:         dueDate,
		Currency:        propString(props, "currency"),
	}
	if v, ok := propInt64(props, "total_amount_cents", "amount_cents"); ok {
		out.TotalAmountCents = &v
	}
	if v, ok := propInt64(props, "paid_amount_cents"); ok {
		out.PaidAmountCents = &v
	}
	if v, ok := propInt64(props, "outstanding_cents"); ok {
		out.OutstandingCents = &v
	}
	if v, ok := propInt64(props, "credit_limit_cents"); ok {
		out.CreditLimitCents = &v
	}
	return out, true
}

func propString(props map[string]any, key string) string {
	if len(props) == 0 {
		return ""
	}
	v, ok := props[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func propBool(props map[string]any, key string) bool {
	if len(props) == 0 {
		return false
	}
	v, ok := props[key]
	if !ok || v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		b, _ := strconv.ParseBool(strings.TrimSpace(x))
		return b
	default:
		return false
	}
}

func propInt64(props map[string]any, keys ...string) (int64, bool) {
	if len(props) == 0 {
		return 0, false
	}
	for _, key := range keys {
		v, ok := props[key]
		if !ok || v == nil {
			continue
		}
		switch x := v.(type) {
		case int64:
			return x, true
		case int:
			return int64(x), true
		case float64:
			return int64(x), true
		case json.Number:
			if n, err := x.Int64(); err == nil {
				return n, true
			}
		case string:
			if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
				return n, true
			}
		}
	}
	return 0, false
}
