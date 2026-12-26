package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

type cockpitMemWirePipe struct {
	in        chan []byte
	out       chan []byte
	closeOnce sync.Once
	closed    chan struct{}
}

func newCockpitWirePipePair() (*cockpitMemWirePipe, *cockpitMemWirePipe) {
	a2b := make(chan []byte, 32)
	b2a := make(chan []byte, 32)
	return &cockpitMemWirePipe{in: b2a, out: a2b, closed: make(chan struct{})},
		&cockpitMemWirePipe{in: a2b, out: b2a, closed: make(chan struct{})}
}

func (p *cockpitMemWirePipe) Kind() extsdk.TransportType { return extsdk.TransportUnixSocket }

func (p *cockpitMemWirePipe) ReadFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.closed:
		return nil, io.EOF
	case b := <-p.in:
		return b, nil
	}
}

func (p *cockpitMemWirePipe) WriteFrame(ctx context.Context, payload []byte) error {
	cp := append([]byte(nil), payload...)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.closed:
		return io.EOF
	case p.out <- cp:
		return nil
	}
}

func (p *cockpitMemWirePipe) Close() error {
	p.closeOnce.Do(func() { close(p.closed) })
	return nil
}

func TestCockpit_LiveHostOntologyAutoFetchOrdersAndInvoices(t *testing.T) {
	pluginPipe, hostPipe := newCockpitWirePipePair()
	defer pluginPipe.Close()
	defer hostPipe.Close()

	var (
		mu             sync.Mutex
		queriedObjects []string
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		for {
			raw, err := hostPipe.ReadFrame(ctx)
			if err != nil {
				return
			}
			var req wireclient.Frame
			if err := json.Unmarshal(raw, &req); err != nil {
				continue
			}
			var result any
			switch req.Method {
			case wireclient.MethodPluginRegister:
				result = wireclient.RegisterResult{Accepted: true, PluginSlug: defaultCockpitSlug, ProtocolVersion: wireclient.WireProtocolVersion}
			case wireclient.MethodHostOntologyQuery:
				var qp wireclient.OntologyQueryParams
				_ = json.Unmarshal(req.Params, &qp)
				q := qp.Request
				mu.Lock()
				queriedObjects = append(queriedObjects, q.Namespace+"/"+q.ObjectType)
				mu.Unlock()
				switch q.ObjectType {
				case "order":
					result = extsdk.OntologyQueryResponse{
						Total: 2,
						Records: []extsdk.WireOntologyRecord{
							{
								ID: "ORD-ONT-1",
								Properties: map[string]any{
									"order_id":               "ORD-ONT-1",
									"order_date":             "2026-04-01",
									"customer_id":            "CUST-1",
									"customer_name":          "Acme Co",
									"sku":                    "SKU-A",
									"product_name":           "Precision Valve",
									"salesperson_id":         "SP-1",
									"salesperson_name":       "Alice",
									"gross_revenue_cents":    int64(100000),
									"procurement_cost_cents": int64(60000),
									"freight_cost_cents":     int64(5000),
								},
							},
							{
								ID: "ORD-ONT-2",
								Properties: map[string]any{
									"order_id":               "ORD-ONT-2",
									"order_date":             "2026-04-02",
									"customer_id":            "CUST-2",
									"customer_name":          "Beta Corp",
									"sku":                    "SKU-B",
									"product_name":           "Sensor Pack",
									"salesperson_id":         "SP-2",
									"salesperson_name":       "Bob",
									"gross_revenue_cents":    int64(50000),
									"procurement_cost_cents": int64(55000),
								},
							},
						},
					}
				case "invoice":
					result = extsdk.OntologyQueryResponse{
						Total: 1,
						Records: []extsdk.WireOntologyRecord{
							{
								ID: "INV-ONT-1",
								Properties: map[string]any{
									"invoice_id":         "INV-ONT-1",
									"order_id":           "ORD-ONT-1",
									"customer_id":        "CUST-1",
									"customer_name":      "Acme Co",
									"due_date":           "2026-01-15",
									"total_amount_cents": int64(100000),
									"paid_amount_cents":  int64(20000),
								},
							},
						},
					}
				default:
					result = extsdk.OntologyQueryResponse{}
				}
			default:
				continue
			}
			resBytes, _ := json.Marshal(result)
			out, _ := json.Marshal(wireclient.Frame{
				JSONRPC: wireclient.JSONRPCVersion,
				ID:      req.ID,
				Result:  resBytes,
			})
			_ = hostPipe.WriteFrame(ctx, out)
		}
	}()

	fixedNow := func() time.Time { return time.Date(2026, 4, 15, 9, 0, 0, 0, time.UTC) }
	plug, err := NewPlugin(Config{
		Transport:         string(extsdk.TransportUnixSocket),
		HeartbeatInterval: -1,
		Now:               fixedNow,
		Dialer: func(_ context.Context) (wireclient.Transport, error) {
			return pluginPipe, nil
		},
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	go func() { _ = plug.Run(ctx) }()
	select {
	case <-plug.Ready():
	case <-ctx.Done():
		t.Fatalf("plugin did not become ready: %v", ctx.Err())
	}

	pr := extsdk.Principal{
		UserID:    "u_ceo",
		OrgID:     "org_acme",
		SpaceSlug: "sp_exec",
		Role:      extsdk.RoleAdmin,
	}

	// 1. cockpit.profit_breakdown with OMITTED orders -> automatically queries host.ontology.query!
	profitRes, err := plug.executeTool(ctx, extsdk.ToolInvocation{
		ToolName:  ToolProfitBreakdown,
		Principal: pr,
		SpaceSlug: "sp_exec",
		Arguments: json.RawMessage(`{}`),
	})
	if err != nil || profitRes.IsError {
		t.Fatalf("profit_breakdown via ontology failed: err=%v res=%+v", err, profitRes)
	}
	var profitData ProfitBreakdownResult
	if err := json.Unmarshal(profitRes.Data, &profitData); err != nil {
		t.Fatalf("unmarshal profit data: %v", err)
	}
	if profitData.Summary.OrderCount != 2 || profitData.Summary.LossOrderCount != 1 {
		t.Fatalf("unexpected ontology profit summary: %+v", profitData.Summary)
	}

	// 2. cockpit.receivables_aging with OMITTED invoices -> automatically queries host.ontology.query!
	recRes, err := plug.executeTool(ctx, extsdk.ToolInvocation{
		ToolName:  ToolReceivablesAging,
		Principal: pr,
		SpaceSlug: "sp_exec",
		Arguments: json.RawMessage(`{"as_of_date":"2026-04-15"}`),
	})
	if err != nil || recRes.IsError {
		t.Fatalf("receivables_aging via ontology failed: err=%v res=%+v", err, recRes)
	}
	var recData ReceivablesAgingResult
	if err := json.Unmarshal(recRes.Data, &recData); err != nil {
		t.Fatalf("unmarshal receivables data: %v", err)
	}
	if recData.TotalInvoiceCount != 1 || recData.TotalOverdueCents != 80000 {
		t.Fatalf("unexpected ontology receivables summary: %+v", recData)
	}

	// 3. cockpit.morning_brief with OMITTED orders & invoices -> automatically populates both!
	briefRes, err := plug.executeTool(ctx, extsdk.ToolInvocation{
		ToolName:  ToolMorningBrief,
		Principal: pr,
		SpaceSlug: "sp_exec",
		Arguments: json.RawMessage(`{"as_of_date":"2026-04-15","company_name":"Acme"}`),
	})
	if err != nil || briefRes.IsError {
		t.Fatalf("morning_brief via ontology failed: err=%v res=%+v", err, briefRes)
	}

	mu.Lock()
	if len(queriedObjects) < 4 {
		t.Fatalf("expected >=4 host.ontology.query calls, got %v", queriedObjects)
	}
	mu.Unlock()

	// 4. Tone IR v1 default & Tone IR v2 (?schema=v2) validation on GET /mobile/summary
	v1Resp, err := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
		Principal: pr,
	})
	if err != nil || v1Resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary v1 failed: status=%d err=%v", v1Resp.StatusCode, err)
	}
	if _, err := extsdk.ValidateToneIRDocument(v1Resp.Body); err != nil {
		t.Fatalf("ValidateToneIRDocument v1 failed: %v", err)
	}
	var v1Doc map[string]any
	_ = json.Unmarshal(v1Resp.Body, &v1Doc)
	if v1Doc["schema_version"] != extsdk.ToneBlocksSchemaVersionV1 {
		t.Fatalf("expected v1 schema_version, got %v", v1Doc["schema_version"])
	}

	v2Resp, err := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
		Query:     "schema=v2",
		Principal: pr,
	})
	if err != nil || v2Resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary?schema=v2 failed: status=%d err=%v", v2Resp.StatusCode, err)
	}
	if _, err := extsdk.ValidateToneIRDocument(v2Resp.Body); err != nil {
		t.Fatalf("ValidateToneIRDocument v2 failed: %v\nbody=%s", err, string(v2Resp.Body))
	}
	var v2Doc map[string]any
	_ = json.Unmarshal(v2Resp.Body, &v2Doc)
	if v2Doc["schema_version"] != extsdk.ToneBlocksSchemaVersionV2 {
		t.Fatalf("expected v2 schema_version, got %v", v2Doc["schema_version"])
	}
	rawV2 := string(v2Resp.Body)
	if !containsAll(rawV2, `"data_query"`, `"action_submit"`, `ontology://ceo_cockpit/cockpit_brief_snapshot`, `/api/v1/ext/routes/ext-ceo-cockpit/morning-brief`) {
		t.Fatalf("v2 document missing declarative bindings: %s", rawV2)
	}

	cancel()
	<-hostDone
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) > 0 && !stringContains(s, sub) {
			return false
		}
	}
	return true
}

func stringContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
