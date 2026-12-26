package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

type handoverMemWirePipe struct {
	in        chan []byte
	out       chan []byte
	closeOnce sync.Once
	closed    chan struct{}
}

func newHandoverWirePipePair() (*handoverMemWirePipe, *handoverMemWirePipe) {
	a2b := make(chan []byte, 32)
	b2a := make(chan []byte, 32)
	return &handoverMemWirePipe{in: b2a, out: a2b, closed: make(chan struct{})},
		&handoverMemWirePipe{in: a2b, out: b2a, closed: make(chan struct{})}
}

func (p *handoverMemWirePipe) Kind() extsdk.TransportType { return extsdk.TransportUnixSocket }

func (p *handoverMemWirePipe) ReadFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.closed:
		return nil, io.EOF
	case b := <-p.in:
		return b, nil
	}
}

func (p *handoverMemWirePipe) WriteFrame(ctx context.Context, payload []byte) error {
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

func (p *handoverMemWirePipe) Close() error {
	p.closeOnce.Do(func() { close(p.closed) })
	return nil
}

func TestAtomicHandover_LiveOntologyDryRunExecuteRollbackAndToneIRV2(t *testing.T) {
	pluginPipe, hostPipe := newHandoverWirePipePair()
	defer pluginPipe.Close()
	defer hostPipe.Close()

	var (
		mu             sync.Mutex
		liveOwners     = map[string]string{"CUST-ONT-1": "emp_departing", "ORD-ONT-9": "emp_departing"}
		mutationLog    []extsdk.OntologyMutateRequest
		queryNamespaces []string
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
				result = wireclient.RegisterResult{Accepted: true, PluginSlug: defaultHandoverSlug, ProtocolVersion: wireclient.WireProtocolVersion}
			case wireclient.MethodHostOntologyQuery:
				var qp wireclient.OntologyQueryParams
				_ = json.Unmarshal(req.Params, &qp)
				q := qp.Request
				mu.Lock()
				queryNamespaces = append(queryNamespaces, q.Namespace+"/"+q.ObjectType)
				var recs []extsdk.WireOntologyRecord
				if q.Namespace == "crm" && q.ObjectType == "customer" && liveOwners["CUST-ONT-1"] == "emp_departing" {
					recs = append(recs, extsdk.WireOntologyRecord{
						ID:         "CUST-ONT-1",
						BackingURI: "fdb://sp_ops/ext:crm/customer/CUST-ONT-1",
						Properties: map[string]any{
							"title":         "Acme Key Account",
							"owner_id":      liveOwners["CUST-ONT-1"],
							"customer_id":   "CUST-ONT-1",
							"customer_name": "Acme Key Account",
							"status":        "active",
						},
					})
				}
				if q.Namespace == "erp" && q.ObjectType == "order" && liveOwners["ORD-ONT-9"] == "emp_departing" {
					recs = append(recs, extsdk.WireOntologyRecord{
						ID:         "ORD-ONT-9",
						BackingURI: "fdb://sp_ops/ext:erp/order/ORD-ONT-9",
						Properties: map[string]any{
							"title":         "Q2 Supply Order",
							"owner_id":      liveOwners["ORD-ONT-9"],
							"customer_id":   "CUST-ONT-1",
							"customer_name": "Acme Key Account",
							"amount_cents":  int64(250000),
							"status":        "in_progress",
						},
					})
				}
				mu.Unlock()
				result = extsdk.OntologyQueryResponse{Total: len(recs), Records: recs}
			case wireclient.MethodHostOntologyMutate:
				var mp wireclient.OntologyMutateParams
				_ = json.Unmarshal(req.Params, &mp)
				m := mp.Request
				mu.Lock()
				mutationLog = append(mutationLog, m)
				if newOwner, ok := m.Patch["owner_id"].(string); ok && newOwner != "" {
					liveOwners[m.ObjectID] = newOwner
				}
				mu.Unlock()
				result = extsdk.OntologyMutateResponse{
					ObjectID: m.ObjectID,
					Record: &extsdk.WireOntologyRecord{
						ID:         m.ObjectID,
						Properties: m.Patch,
					},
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

	plug, err := NewPlugin(Config{
		Transport:         string(extsdk.TransportUnixSocket),
		HeartbeatInterval: -1,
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
		UserID:    "u_hr_admin",
		OrgID:     "org_acme",
		SpaceSlug: "sp_ops",
		Role:      extsdk.RoleAdmin,
	}

	// 1. Dry-run CreatePlan with OMITTED assets -> auto-discovers real cross-plugin assets via host.ontology.query!
	planRes, err := plug.executeTool(ctx, extsdk.ToolInvocation{
		ToolName:  ToolCreatePlan,
		Principal: pr,
		SpaceSlug: "sp_ops",
		Arguments: json.RawMessage(`{
			"handover_type": "offboarding",
			"from_employee": {"id": "emp_departing", "name": "Zhang San"},
			"to_employee": {"id": "emp_successor", "name": "Li Si"}
		}`),
	})
	if err != nil || planRes.IsError {
		t.Fatalf("CreatePlan via live ontology failed: err=%v res=%+v", err, planRes)
	}
	var plan HandoverPlan
	if err := json.Unmarshal(planRes.Data, &plan); err != nil {
		t.Fatalf("unmarshal plan: %v", err)
	}
	if plan.Summary.TotalAssets != 2 || !plan.Summary.CanExecute {
		t.Fatalf("expected 2 discovered assets and CanExecute=true, got %+v", plan.Summary)
	}

	// Dry-run must NOT mutate live cross-plugin ownership.
	mu.Lock()
	if liveOwners["CUST-ONT-1"] != "emp_departing" || liveOwners["ORD-ONT-9"] != "emp_departing" {
		t.Fatalf("dry-run mutated live owners: %+v", liveOwners)
	}
	mu.Unlock()

	// 2. ExecutePlan -> mutates cross-plugin ownership via host.ontology.mutate & records audited results!
	execArgs, _ := json.Marshal(ExecutePlanRequest{
		PlanID:         plan.PlanID,
		IdempotencyKey: "exec-ont-1",
		Note:           "approved by HR",
	})
	execRes, err := plug.executeTool(ctx, extsdk.ToolInvocation{
		ToolName:  ToolExecute,
		Principal: pr,
		SpaceSlug: "sp_ops",
		Arguments: execArgs,
	})
	if err != nil || execRes.IsError {
		t.Fatalf("ExecutePlan failed: err=%v res=%+v", err, execRes)
	}
	var execOut ExecutePlanResult
	_ = json.Unmarshal(execRes.Data, &execOut)
	if execOut.Execution == nil || len(execOut.Execution.OntologyMutations) != 2 {
		t.Fatalf("expected 2 audited ontology mutations on execute, got %+v", execOut.Execution)
	}
	mu.Lock()
	if liveOwners["CUST-ONT-1"] != "emp_successor" || liveOwners["ORD-ONT-9"] != "emp_successor" {
		t.Fatalf("expected live owners transferred to emp_successor, got %+v", liveOwners)
	}
	mu.Unlock()

	// 3. RollbackPlan -> restores cross-plugin ownership back to emp_departing via host.ontology.mutate!
	rbArgs, _ := json.Marshal(RollbackPlanRequest{
		PlanID:         plan.PlanID,
		Reason:         "employee rescinded resignation",
		IdempotencyKey: "rb-ont-1",
	})
	rbRes, err := plug.executeTool(ctx, extsdk.ToolInvocation{
		ToolName:  ToolRollback,
		Principal: pr,
		SpaceSlug: "sp_ops",
		Arguments: rbArgs,
	})
	if err != nil || rbRes.IsError {
		t.Fatalf("RollbackPlan failed: err=%v res=%+v", err, rbRes)
	}
	var rbOut RollbackPlanResult
	_ = json.Unmarshal(rbRes.Data, &rbOut)
	if rbOut.Rollback == nil || len(rbOut.Rollback.OntologyMutations) != 2 {
		t.Fatalf("expected 2 audited ontology mutations on rollback, got %+v", rbOut.Rollback)
	}
	mu.Lock()
	if liveOwners["CUST-ONT-1"] != "emp_departing" || liveOwners["ORD-ONT-9"] != "emp_departing" {
		t.Fatalf("expected live owners restored to emp_departing, got %+v", liveOwners)
	}
	if len(mutationLog) != 4 {
		t.Fatalf("expected 4 total host.ontology.mutate calls (2 execute + 2 rollback), got %d", len(mutationLog))
	}
	mu.Unlock()

	// 4. Verify hash-chained audit trail integrity includes ontology events.
	auditArgs, _ := json.Marshal(AuditReportRequest{PlanID: plan.PlanID})
	auditRes, err := plug.executeTool(ctx, extsdk.ToolInvocation{
		ToolName:  ToolGetAuditReport,
		Principal: pr,
		SpaceSlug: "sp_ops",
		Arguments: auditArgs,
	})
	if err != nil || auditRes.IsError {
		t.Fatalf("GetAuditReport failed: err=%v res=%+v", err, auditRes)
	}
	var auditOut AuditReportResult
	_ = json.Unmarshal(auditRes.Data, &auditOut)
	if !auditOut.ChainValid {
		t.Fatalf("expected tamper-evident audit chain to remain valid, msg=%s", auditOut.ChainCheckMessage)
	}

	// 5. Tone IR v1 default & Tone IR v2 (?schema=v2) on GET /mobile/summary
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
	bodyV2 := string(v2Resp.Body)
	if !strings.Contains(bodyV2, `"tone.blocks/v2"`) || !strings.Contains(bodyV2, `"data_query"`) || !strings.Contains(bodyV2, `"action_submit"`) {
		t.Fatalf("expected v2 schema with data_query and action_submit, got: %s", bodyV2)
	}

	cancel()
	<-hostDone
}
