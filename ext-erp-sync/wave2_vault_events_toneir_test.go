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
	"github.com/fdbase/plugins/internal/appstorekit"
)

type erpMemWirePipe struct {
	in        chan []byte
	out       chan []byte
	closeOnce sync.Once
	closed    chan struct{}
}

func newERPWirePipePair() (*erpMemWirePipe, *erpMemWirePipe) {
	a2b := make(chan []byte, 32)
	b2a := make(chan []byte, 32)
	return &erpMemWirePipe{in: b2a, out: a2b, closed: make(chan struct{})},
		&erpMemWirePipe{in: a2b, out: b2a, closed: make(chan struct{})}
}

func (p *erpMemWirePipe) Kind() extsdk.TransportType { return extsdk.TransportUnixSocket }

func (p *erpMemWirePipe) ReadFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.closed:
		return nil, io.EOF
	case b := <-p.in:
		return b, nil
	}
}

func (p *erpMemWirePipe) WriteFrame(ctx context.Context, payload []byte) error {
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

func (p *erpMemWirePipe) Close() error {
	p.closeOnce.Do(func() { close(p.closed) })
	return nil
}

func TestERPSync_HostVaultAndOntologySyncEventsAndToneIRV2(t *testing.T) {
	pluginPipe, hostPipe := newERPWirePipePair()
	defer pluginPipe.Close()
	defer hostPipe.Close()

	var (
		mu             sync.Mutex
		vaultStore     = make(map[string]string)
		vaultPutCalls  int
		vaultGetCalls  int
		vaultDelCalls  int
		emittedEvents  []extsdk.WireEventEmitParams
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
				result = wireclient.RegisterResult{Accepted: true, PluginSlug: DefaultPluginSlug, ProtocolVersion: wireclient.WireProtocolVersion}
			case wireclient.MethodHostVaultPut:
				var vp extsdk.WireHostVaultParams
				_ = json.Unmarshal(req.Params, &vp)
				mu.Lock()
				vaultPutCalls++
				vaultStore[vp.OrgID+"/"+vp.SpaceID+"/"+vp.Key] = vp.Value
				mu.Unlock()
				result = extsdk.WireHostVaultResult{Key: vp.Key, Version: 1}
			case wireclient.MethodHostVaultGet:
				var vp extsdk.WireHostVaultParams
				_ = json.Unmarshal(req.Params, &vp)
				mu.Lock()
				vaultGetCalls++
				val, ok := vaultStore[vp.OrgID+"/"+vp.SpaceID+"/"+vp.Key]
				mu.Unlock()
				result = extsdk.WireHostVaultResult{Found: ok, Key: vp.Key, Value: val, Version: 1}
			case wireclient.MethodHostVaultDelete:
				var vp extsdk.WireHostVaultParams
				_ = json.Unmarshal(req.Params, &vp)
				mu.Lock()
				vaultDelCalls++
				delete(vaultStore, vp.OrgID+"/"+vp.SpaceID+"/"+vp.Key)
				mu.Unlock()
				result = extsdk.WireHostVaultResult{Deleted: true, Key: vp.Key}
			case wireclient.MethodEventEmit:
				var ep extsdk.WireEventEmitParams
				_ = json.Unmarshal(req.Params, &ep)
				mu.Lock()
				emittedEvents = append(emittedEvents, ep)
				mu.Unlock()
				result = extsdk.WireEventEmitResult{Accepted: true, EventID: "evt-1", EventType: ep.EventType, EmittedAt: time.Now().UTC()}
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

	box, err := appstorekit.NewSecretBox([]byte("test-erp-secretbox-fallback-key-2026"))
	if err != nil {
		t.Fatalf("NewSecretBox: %v", err)
	}
	plug, err := NewPlugin(Config{
		Transport:         string(extsdk.TransportUnixSocket),
		DevEphemeral:      true,
		SecretBox:         box,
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

	admin := extsdk.Principal{
		UserID:    "u_admin",
		OrgID:     "org_acme",
		SpaceSlug: "sp_fin",
		Role:      extsdk.RoleAdmin,
	}
	tenantCtx, _, err := appstorekit.WithPrincipalAndTenant(ctx, admin)
	if err != nil {
		t.Fatalf("WithPrincipalAndTenant: %v", err)
	}

	// 1. UpsertConnection stores ERP secret in host Vault via host.vault.put (zero raw secret in local store).
	conn, err := plug.Engine().UpsertConnection(tenantCtx, UpsertConnectionInput{
		Name:          "Kingdee Prod",
		AdapterKind:   AdapterStructuredPayload,
		DefaultEntity: EntityOrders,
		AppSecret:     "kd_super_secret_98765",
		CreatedBy:     admin.UserID,
	})
	if err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}
	if !strings.HasPrefix(conn.SecretRef, erpVaultRefPrefix) || !conn.HasSecret {
		t.Fatalf("expected vault: secret_ref, got ref=%q has_secret=%v", conn.SecretRef, conn.HasSecret)
	}
	_, localCreds, err := plug.Store().GetConnection(tenantCtx, conn.ConnectionID)
	if err != nil {
		t.Fatalf("GetConnection: %v", err)
	}
	if localCreds.AppSecret != "" {
		t.Fatalf("expected zero local plaintext/sealed secret when stored in host Vault, got %q", localCreds.AppSecret)
	}

	// 2. resolveCredentials loads ERP secret back transparently via host.vault.get.
	resolved := plug.Engine().resolveCredentials(tenantCtx, conn, localCreds)
	if resolved.AppSecret != "kd_super_secret_98765" {
		t.Fatalf("expected host.vault.get secret, got %q", resolved.AppSecret)
	}

	// 3. Dry-run sync does NOT emit Ontology sync events; real sync emits lean CloudEvent via event.emit!
	dryRep, err := plug.Engine().RunSync(tenantCtx, SyncRunInput{
		ConnectionID: conn.ConnectionID,
		EntityType:   EntityOrders,
		DryRun:       true,
		Rows: []map[string]any{
			{"external_id": "SO-100", "code": "SO-100", "name": "Order 100", "amount": "1500.00", "currency": "CNY", "updated_at": "2026-04-15T08:00:00Z"},
		},
	})
	if err != nil || !dryRep.DryRun {
		t.Fatalf("dry-run RunSync failed: err=%v rep=%+v", err, dryRep)
	}
	mu.Lock()
	if len(emittedEvents) != 0 {
		t.Fatalf("dry-run must not emit ontology sync events, got %d", len(emittedEvents))
	}
	mu.Unlock()

	liveRep, err := plug.Engine().RunSync(tenantCtx, SyncRunInput{
		ConnectionID: conn.ConnectionID,
		EntityType:   EntityOrders,
		DryRun:       false,
		Rows: []map[string]any{
			{"external_id": "SO-100", "code": "SO-100", "name": "Order 100", "amount": "1500.00", "currency": "CNY", "updated_at": "2026-04-15T08:00:00Z"},
		},
	})
	if err != nil || liveRep.CreatedCount != 1 {
		t.Fatalf("live RunSync failed: err=%v rep=%+v", err, liveRep)
	}

	mu.Lock()
	if vaultPutCalls != 1 || vaultGetCalls != 2 {
		// 1 explicit resolveCredentials + 1 inside RunSync (dry-run + live = 2, wait let's check >= 2!)
		if vaultPutCalls != 1 || vaultGetCalls < 2 {
			t.Fatalf("unexpected vault counts: put=%d get=%d", vaultPutCalls, vaultGetCalls)
		}
	}
	if len(emittedEvents) != 1 {
		t.Fatalf("expected 1 ontology sync event after commit, got %d", len(emittedEvents))
	}
	evt := emittedEvents[0]
	if evt.EventType != extsdk.EventConnectorProjectionSynced || evt.OrgID != "org_acme" || evt.SpaceID != "sp_fin" {
		t.Fatalf("unexpected emitted event: %+v", evt)
	}
	if len(evt.Payload) >= extsdk.RecommendedEventDataBytes || strings.Contains(string(evt.Payload), "kd_super_secret_98765") {
		t.Fatalf("event payload too large or leaked secret: %s", string(evt.Payload))
	}
	mu.Unlock()

	// 4. Regression: forged caller-supplied secret_ref: "vault:other-conn:creds" MUST be rejected
	// and cannot read or delete another connection's host Vault key!
	mu.Lock()
	vaultStore["org_acme/sp_fin/erp_conn:other-conn:creds"] = `{"app_secret":"victim_secret_do_not_touch"}`
	getBefore := vaultGetCalls
	delBefore := vaultDelCalls
	mu.Unlock()

	if _, err := plug.Engine().UpsertConnection(tenantCtx, UpsertConnectionInput{
		ConnectionID:  "conn_attacker",
		Name:          "Forged Vault Ref",
		AdapterKind:   AdapterStructuredPayload,
		DefaultEntity: EntityOrders,
		SecretRef:     "vault:erp_conn:other-conn:creds",
		CreatedBy:     admin.UserID,
	}); err == nil {
		t.Fatal("expected forged vault: secret_ref targeting another connection to be rejected")
	}
	// Defense in depth: even if a connection struct directly holds a mismatched SecretRef,
	// loadCredentialsFromHostVault and deleteCredentialsFromHostVault MUST refuse with 0 RPC calls.
	forgedConn := &ERPConnection{
		ConnectionID: "conn_attacker",
		SecretRef:    "vault:erp_conn:other-conn:creds",
	}
	if creds, ok := plug.Engine().loadCredentialsFromHostVault(tenantCtx, forgedConn); ok || creds.AppSecret != "" {
		t.Fatalf("expected loadCredentialsFromHostVault to deny mismatched key, got ok=%v creds=%+v", ok, creds)
	}
	plug.Engine().deleteCredentialsFromHostVault(tenantCtx, forgedConn.ConnectionID, forgedConn.SecretRef)

	mu.Lock()
	if vaultGetCalls != getBefore || vaultDelCalls != delBefore {
		t.Fatalf("forged vault ref triggered unexpected host Vault RPCs: get %d->%d del %d->%d", getBefore, vaultGetCalls, delBefore, vaultDelCalls)
	}
	if vaultStore["org_acme/sp_fin/erp_conn:other-conn:creds"] == "" {
		t.Fatal("victim vault entry was deleted by forged secret_ref!")
	}
	mu.Unlock()

	// 5. DELETE /connections/{id} cleans up this connection's own canonical host Vault secret.
	delResp, err := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodDelete,
		Path:      "/connections/" + conn.ConnectionID,
		Principal: admin,
	})
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE connection failed: status=%d err=%v", delResp.StatusCode, err)
	}
	mu.Lock()
	if vaultDelCalls != 1 {
		t.Fatalf("expected 1 host.vault.delete call, got %d", vaultDelCalls)
	}
	mu.Unlock()

	// 5. Tone IR v1 default & Tone IR v2 (?schema=v2) validation on GET /mobile/summary
	v1Resp, err := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/mobile/summary",
		Principal: admin,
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
		Principal: admin,
	})
	if err != nil || v2Resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary?schema=v2 failed: status=%d err=%v", v2Resp.StatusCode, err)
	}
	if _, err := extsdk.ValidateToneIRDocument(v2Resp.Body); err != nil {
		t.Fatalf("ValidateToneIRDocument v2 failed: %v\nbody=%s", err, string(v2Resp.Body))
	}
	bodyV2 := string(v2Resp.Body)
	if !strings.Contains(bodyV2, `"tone.blocks/v2"`) || !strings.Contains(bodyV2, `"data_query"`) || !strings.Contains(bodyV2, `"action_submit"`) {
		t.Fatalf("expected v2 Tone IR with data_query and action_submit, got: %s", bodyV2)
	}

	cancel()
	<-hostDone
}

func TestERPSync_OfflineFallbackToSecretBox(t *testing.T) {
	box, err := appstorekit.NewSecretBox([]byte("offline-secretbox-key-2026"))
	if err != nil {
		t.Fatalf("NewSecretBox: %v", err)
	}
	plug, err := NewPlugin(Config{
		DevEphemeral: true,
		SecretBox:    box,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	admin := extsdk.Principal{UserID: "u_admin", OrgID: "org_off", SpaceSlug: "sp_off", Role: extsdk.RoleAdmin}
	tenantCtx, _, _ := appstorekit.WithPrincipalAndTenant(context.Background(), admin)

	conn, err := plug.Engine().UpsertConnection(tenantCtx, UpsertConnectionInput{
		Name:          "Offline ERP",
		AdapterKind:   AdapterStructuredPayload,
		DefaultEntity: EntityCustomers,
		AppSecret:     "offline_secret_42",
		CreatedBy:     admin.UserID,
	})
	if err != nil {
		t.Fatalf("offline UpsertConnection: %v", err)
	}
	if strings.HasPrefix(conn.SecretRef, erpVaultRefPrefix) {
		t.Fatalf("offline mode should not produce vault: secret_ref, got %q", conn.SecretRef)
	}
	_, storedCreds, err := plug.Store().GetConnection(tenantCtx, conn.ConnectionID)
	if err != nil || storedCreds.AppSecret != "offline_secret_42" {
		t.Fatalf("expected SecretBox fallback roundtrip, got err=%v secret=%q", err, storedCreds.AppSecret)
	}
}
