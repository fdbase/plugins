package appstorekit

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

// memWirePipe implements a bidirectional in-memory wireclient.Transport pair for testing
// real Wire v2 JSON-RPC exchanges (host.db.*, host.ontology.*, host.vault.*).
type memWirePipe struct {
	in  chan []byte
	out chan []byte

	closeOnce sync.Once
	closed    chan struct{}
}

func newMemWirePipePair() (pluginSide *memWirePipe, hostSide *memWirePipe) {
	a2b := make(chan []byte, 32)
	b2a := make(chan []byte, 32)
	return &memWirePipe{in: b2a, out: a2b, closed: make(chan struct{})},
		&memWirePipe{in: a2b, out: b2a, closed: make(chan struct{})}
}

func (p *memWirePipe) Kind() extsdk.TransportType { return extsdk.TransportUnixSocket }

func (p *memWirePipe) ReadFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.closed:
		return nil, io.EOF
	case b := <-p.in:
		return b, nil
	}
}

func (p *memWirePipe) WriteFrame(ctx context.Context, payload []byte) error {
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

func (p *memWirePipe) Close() error {
	p.closeOnce.Do(func() { close(p.closed) })
	return nil
}

func TestStorageModeHostDB_FlagsAndEnvCoexistenceWithPG17(t *testing.T) {
	// 1. CLI --storage-mode=host-db requires zero DATABASE_URL and sets MaxConns=0.
	fs := flag.NewFlagSet("hostdb", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := RegisterDBFlags(fs, "app_demo")
	if err := fs.Parse([]string{"-storage-mode=host-db"}); err != nil {
		t.Fatalf("parse -storage-mode=host-db: %v", err)
	}
	cfg, err := f.resolveWithEnv(mapGetenv(nil))
	if err != nil {
		t.Fatalf("expected host-db mode to succeed without DSN, got: %v", err)
	}
	if cfg.Mode != StorageModeHostDB || cfg.DatabaseURL != "" || cfg.MaxConns != 0 || cfg.DevEphemeral {
		t.Fatalf("unexpected host-db cfg: %+v", cfg)
	}

	// 2. Env FDBASE_APP_STORAGE_MODE=host-db activates host-db mode even without CLI flag.
	cfgEnv, err := ResolveStorageConfigWithEnv("", false, mapGetenv(map[string]string{
		EnvStorageMode: StorageModeHostDB,
	}))
	if err != nil {
		t.Fatalf("expected FDBASE_APP_STORAGE_MODE=host-db to succeed, got: %v", err)
	}
	if cfgEnv.Mode != StorageModeHostDB || cfgEnv.MaxConns != 0 {
		t.Fatalf("unexpected env host-db cfg: %+v", cfgEnv)
	}

	// 3. Direct PG17 mode still defaults to MaxConns=3 and enforces DSN fail-closed.
	cfgPG, err := ResolveStorageConfigModeWithEnv("postgres://u:p@127.0.0.1:5432/fdb", StorageModePG17, false, mapGetenv(nil))
	if err != nil || cfgPG.Mode != StorageModePG17 || cfgPG.MaxConns != DefaultMaxConns {
		t.Fatalf("unexpected pg17 cfg: %+v err=%v", cfgPG, err)
	}
	if _, err := ResolveStorageConfigModeWithEnv("", StorageModePG17, true, mapGetenv(nil)); !errors.Is(err, ErrDatabaseURLRequired) {
		t.Fatalf("expected ErrDatabaseURLRequired for explicit pg17 mode without DSN, got: %v", err)
	}

	// 4. Unknown storage mode fails closed.
	if _, err := ResolveStorageConfigModeWithEnv("", "sqlite-magic", false, mapGetenv(nil)); !errors.Is(err, ErrInvalidStorageMode) {
		t.Fatalf("expected ErrInvalidStorageMode, got: %v", err)
	}
}

func TestHostDBClient_QueryExecTxBatchOverWireV2UDS(t *testing.T) {
	pluginPipe, hostPipe := newMemWirePipePair()
	defer pluginPipe.Close()
	defer hostPipe.Close()

	var (
		mu             sync.Mutex
		recordedCalls  []string
		recordedScopes []TenantScope
		recordedTokens []string
	)

	// Start mock host AppPlanePool RPC responder on hostPipe.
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
				result = wireclient.RegisterResult{Accepted: true, PluginSlug: "ext-demo-hostdb", ProtocolVersion: wireclient.WireProtocolVersion}
			case wireclient.MethodHostDBQuery:
				var p extsdk.WireHostDBQueryParams
				_ = json.Unmarshal(req.Params, &p)
				mu.Lock()
				recordedCalls = append(recordedCalls, req.Method)
				recordedScopes = append(recordedScopes, TenantScope{OrgID: p.OrgID, SpaceID: p.SpaceID})
				recordedTokens = append(recordedTokens, p.RunToken)
				mu.Unlock()
				result = extsdk.WireHostDBQueryResult{
					Columns: []string{"id", "title", "amount_cents"},
					Rows: []map[string]any{
						{"id": "ord-1", "title": "Widget A", "amount_cents": 12500},
					},
				}
			case wireclient.MethodHostDBExec:
				var p extsdk.WireHostDBExecParams
				_ = json.Unmarshal(req.Params, &p)
				mu.Lock()
				recordedCalls = append(recordedCalls, req.Method)
				recordedScopes = append(recordedScopes, TenantScope{OrgID: p.OrgID, SpaceID: p.SpaceID})
				recordedTokens = append(recordedTokens, p.RunToken)
				mu.Unlock()
				result = extsdk.WireHostDBExecResult{RowsAffected: 2}
			case wireclient.MethodHostDBTxBatch:
				var p extsdk.WireHostDBTxBatchParams
				_ = json.Unmarshal(req.Params, &p)
				mu.Lock()
				recordedCalls = append(recordedCalls, req.Method)
				recordedScopes = append(recordedScopes, TenantScope{OrgID: p.OrgID, SpaceID: p.SpaceID})
				recordedTokens = append(recordedTokens, p.RunToken)
				mu.Unlock()
				result = extsdk.WireHostDBTxBatchResult{
					Results: []extsdk.WireHostDBTxBatchItem{
						{RowsAffected: 1},
						{RowsAffected: 1, Columns: []string{"id"}, Rows: []map[string]any{{"id": "ord-2"}}},
					},
				}
			default:
				continue
			}
			resBytes, _ := json.Marshal(result)
			resp := wireclient.Frame{
				JSONRPC: wireclient.JSONRPCVersion,
				ID:      req.ID,
				Result:  resBytes,
			}
			out, _ := json.Marshal(resp)
			_ = hostPipe.WriteFrame(ctx, out)
		}
	}()

	wc := wireclient.New(wireclient.Config{
		Slug:              "ext-demo-hostdb",
		Version:           "0.12.0",
		Transport:         string(extsdk.TransportUnixSocket),
		HeartbeatInterval: -1,
		DisableReconnect:  true,
		Dialer: func(_ context.Context) (wireclient.Transport, error) {
			return pluginPipe, nil
		},
	})
	runErrCh := make(chan error, 1)
	go func() { runErrCh <- wc.Run(ctx) }()
	select {
	case <-wc.Ready():
	case <-ctx.Done():
		t.Fatalf("wireclient did not become ready: %v", ctx.Err())
	}

	hdb, err := NewHostDBClient("app_demo_hostdb", wc, "rtok_tenant_42")
	if err != nil {
		t.Fatalf("NewHostDBClient: %v", err)
	}
	if hdb.StorageMode() != StorageModeHostDB || hdb.Schema() != "app_demo_hostdb" || hdb.SDKClient() == nil {
		t.Fatalf("unexpected HostDBClient metadata: mode=%q schema=%q", hdb.StorageMode(), hdb.Schema())
	}

	// Fail-closed when tenant scope lacks org_id or space_id.
	if _, err := hdb.Query(ctx, TenantScope{OrgID: "org_a"}, "SELECT 1"); !errors.Is(err, ErrMissingTenantScope) {
		t.Fatalf("expected ErrMissingTenantScope for missing space_id, got: %v", err)
	}
	if _, err := hdb.Exec(ctx, TenantScope{SpaceID: "sp_1"}, "DELETE FROM t"); !errors.Is(err, ErrMissingTenantScope) {
		t.Fatalf("expected ErrMissingTenantScope for missing org_id, got: %v", err)
	}

	scope := TenantScope{OrgID: "org_acme", SpaceID: "sp_ops"}
	tenantCtx := WithTenant(ctx, scope)

	// 1. Typed QueryInto over host.db.query
	type rowItem struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		AmountCents int64  `json:"amount_cents"`
	}
	rows, err := HostDBQueryInto[rowItem](tenantCtx, hdb, scope, "SELECT id, title, amount_cents FROM items WHERE status = $1", "open")
	if err != nil {
		t.Fatalf("HostDBQueryInto: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != "ord-1" || rows[0].AmountCents != 12500 {
		t.Fatalf("unexpected QueryInto rows: %+v", rows)
	}

	// 2. ExecFromContext over host.db.exec
	affected, err := hdb.ExecFromContext(tenantCtx, "UPDATE items SET status = $1 WHERE id = $2", "closed", "ord-1")
	if err != nil || affected != 2 {
		t.Fatalf("ExecFromContext: affected=%d err=%v", affected, err)
	}

	// 3. TxBatchFromContext over host.db.tx_batch
	txRes, err := hdb.TxBatchFromContext(tenantCtx, []extsdk.WireHostDBTxStatement{
		{SQL: "INSERT INTO items(id) VALUES ($1)", Args: []any{"ord-2"}},
		{SQL: "SELECT id FROM items WHERE id = $1", Args: []any{"ord-2"}, ReturnRow: true},
	})
	if err != nil {
		t.Fatalf("TxBatchFromContext: %v", err)
	}
	if txRes == nil || len(txRes.Results) != 2 || len(txRes.Results[1].Rows) != 1 {
		t.Fatalf("unexpected TxBatch result: %+v", txRes)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(recordedCalls) != 3 {
		t.Fatalf("expected 3 host.db.* RPCs, got %v", recordedCalls)
	}
	for i, sc := range recordedScopes {
		if sc != scope {
			t.Fatalf("call %d scope=%+v want %+v", i, sc, scope)
		}
		if recordedTokens[i] != "rtok_tenant_42" {
			t.Fatalf("call %d run_token=%q want rtok_tenant_42", i, recordedTokens[i])
		}
	}

	cancel()
	<-hostDone
}

func TestToneIRV2_SchemaRoutingAndValidation(t *testing.T) {
	if got := RequestedToneIRSchema(""); got != extsdk.ToneBlocksSchemaVersionV1 {
		t.Fatalf("default schema = %q, want v1", got)
	}
	if got := RequestedToneIRSchema("schema=v2"); got != extsdk.ToneBlocksSchemaVersionV2 {
		t.Fatalf("schema=v2 -> %q, want v2", got)
	}
	if got := RequestedToneIRSchema("foo=bar&schema=tone.blocks/v2"); got != extsdk.ToneBlocksSchemaVersionV2 {
		t.Fatalf("schema=tone.blocks/v2 -> %q, want v2", got)
	}

	v1 := NewMobileSummaryDocument("demo_root", "Demo App", "Summary", []*ToneIRBlock{
		{
			ID:    "metrics",
			Type:  "MetricStrip",
			Items: []map[string]any{MetricItem("fld_total", "Total", "42")},
		},
	})
	if n, err := ValidateToneIRDocument(v1); err != nil || n != 2 {
		t.Fatalf("v1 validation failed: n=%d err=%v", n, err)
	}

	v2, err := UpgradeMobileSummaryToV2(
		v1,
		&extsdk.ToneDataQuery{
			Source:         "/api/v1/ext/routes/ext-demo/items",
			Method:         "GET",
			FieldKeys:      []string{"fld_total", "fld_status"},
			RefreshSeconds: 30,
		},
		"demo_action",
		"Refresh",
		&extsdk.ToneActionSubmit{
			Target:        "/api/v1/ext/routes/ext-demo/refresh",
			Method:        "POST",
			PayloadFields: []string{"fld_note"},
		},
	)
	if err != nil {
		t.Fatalf("UpgradeMobileSummaryToV2: %v", err)
	}
	if v2.SchemaVersion != extsdk.ToneBlocksSchemaVersionV2 {
		t.Fatalf("v2 schema = %q, want %q", v2.SchemaVersion, extsdk.ToneBlocksSchemaVersionV2)
	}
	if n, err := ValidateToneIRDocument(v2); err != nil || n != 3 {
		t.Fatalf("v2 validation failed: n=%d err=%v", n, err)
	}
}
