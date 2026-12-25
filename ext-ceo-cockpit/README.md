# Executive Profit Cockpit (`ext-ceo-cockpit`)

Offline executive financial analytics and risk radar plugin for FDBase. Calculates exact integer-cent pass-through true net profit across orders, customers, products/SKUs, and salespeople, tracks five-bucket overdue receivables aging, scans stagnant inventory and delayed deliveries, detects low-margin or credit-overrun shipment anomalies, and generates a 60-second executive morning brief with render-ready dashboard structures.

## Tools

| Tool | Risk Level | Access | Description |
| --- | --- | --- | --- |
| `cockpit.profit_breakdown` | `L0` | Read-only | Computes exact integer-cent net revenue, pass-through costs (procurement, freight, refunds, rebates, FX gain/loss, misc), true net profit, and true margin across customer, product/SKU, salesperson, and order dimensions, flagging loss orders in red. |
| `cockpit.receivables_aging` | `L0` | Read-only | Buckets unpaid invoices into Current, 1–30d, 31–60d, 61–90d, and 90+d overdue tiers and ranks high-risk overdue customers. |
| `cockpit.stagnant_inventory` | `L0` | Read-only | Quantifies working capital locked in idle inventory beyond a day threshold and lists overdue or at-risk fulfillment orders. |
| `cockpit.anomaly_alerts` | `L0` | Read-only | Flags loss orders, low-margin breaches, consecutive-loss customers, credit-overrun shipments, overdue-customer releases, and severe hidden-cost erosion with order-level evidence. |
| `cockpit.morning_brief` | `L0` | Read-only | Runs all analyses together to output a 60-second executive Markdown brief plus a declarative dashboard JSON (KPI cards, charts, and detail tables). |

## HTTP Invoke Routes

In addition to `tool.invoke`, the plugin exposes `http.invoke` endpoints over `ext/wire` v2:

- `GET /healthz` — Health status and analysis history summary.
- `GET /config` — Inspect current threshold settings.
- `POST /config` — Atomically update thresholds (`default_currency`, `low_margin_threshold_bps`, `stagnant_days_threshold`, `high_risk_overdue_days`, `consecutive_loss_min_orders`, `max_history_records`).
- `GET /history?limit=50` — List recent analysis runs (newest first).
- `GET /brief/latest` — Retrieve the most recently generated morning brief and dashboard payload.
- `POST /profit-breakdown` — Run true profit breakdown.
- `POST /receivables-aging` — Run receivables aging analysis.
- `POST /stagnant-inventory` — Run stagnant inventory and delivery risk scan.
- `POST /anomaly-alerts` — Run risk anomaly detection.
- `POST /morning-brief` — Generate a 60-second morning brief and dashboard JSON.

## Exact Integer-Cent Accounting

All monetary calculations use `int64` minor units (cents) and `math/big` ratio math—never binary floating-point money arithmetic. Each monetary input accepts either exact `*_cents` integers (recommended for ERP pipelines) or decimal strings/numbers (parsed directly to integer cents without `float64`).

### Pass-Through Profit Formula

```text
Net Revenue     = Gross Revenue - Return Refund - Customer Rebate
Total Cost      = Procurement Cost + Freight Cost + FX Loss (+loss / -gain) + Misc Cost
True Net Profit = Net Revenue - Total Cost
Book Profit     = Gross Revenue - Procurement Cost
Hidden Leakage  = Book Profit - True Net Profit
```

## Example: `cockpit.profit_breakdown`

```json
{
  "currency": "CNY",
  "low_margin_threshold_bps": 1500,
  "group_by": "all",
  "orders": [
    {
      "order_id": "SO-2026-1001",
      "order_date": "2026-12-01",
      "customer_id": "C-ACME",
      "customer_name": "Acme Trading GmbH",
      "sku": "SKU-BL400",
      "product_name": "Industrial Motor BL400",
      "salesperson_id": "S-LIN",
      "salesperson_name": "Lin Wei",
      "gross_revenue_cents": 10000000,
      "procurement_cost_cents": 6800000,
      "freight_cost_cents": 1600000,
      "return_refund_cents": 800000,
      "customer_rebate_cents": 500000,
      "fx_loss_cents": 450000,
      "misc_cost_cents": 200000
    }
  ]
}
```

## Security & Network

- **100% Offline (`egressDomains: []`)**: Pure Go stdlib financial calculation engine; requires no outbound network access.
- **Read-Only Risk Classification (`L0`)**: All 5 analytical tools are read-only and never mutate external ERP ledgers.
- **License**: Apache-2.0.
