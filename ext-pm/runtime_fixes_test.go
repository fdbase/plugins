package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/wireenv"
)

type registerCaptureTransport struct {
	mu          sync.Mutex
	closed      bool
	regCh       chan wireclient.RegisterParams
	inCh        chan []byte
	closeCh     chan struct{}
	closeOnce   sync.Once
}

func newRegisterCaptureTransport() *registerCaptureTransport {
	return &registerCaptureTransport{
		regCh:   make(chan wireclient.RegisterParams, 1),
		inCh:    make(chan []byte, 4),
		closeCh: make(chan struct{}),
	}
}

func (t *registerCaptureTransport) Kind() extsdk.TransportType {
	return extsdk.TransportReverseWS
}

func (t *registerCaptureTransport) ReadFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.closeCh:
		return nil, io.EOF
	case frame := <-t.inCh:
		return frame, nil
	}
}

func (t *registerCaptureTransport) WriteFrame(_ context.Context, payload []byte) error {
	var frame wireclient.Frame
	if err := json.Unmarshal(payload, &frame); err != nil {
		return err
	}
	if frame.Method == wireclient.MethodPluginRegister {
		var params wireclient.RegisterParams
		if err := json.Unmarshal(frame.Params, &params); err != nil {
			return err
		}
		select {
		case t.regCh <- params:
		default:
		}
		resBody, _ := json.Marshal(wireclient.RegisterResult{
			Accepted:        true,
			PluginSlug:      params.PluginSlug,
			ProtocolVersion: "2.0",
		})
		resp, _ := json.Marshal(wireclient.Frame{
			JSONRPC: wireclient.JSONRPCVersion,
			ID:      frame.ID,
			Result:  resBody,
		})
		select {
		case t.inCh <- resp:
		default:
		}
	}
	return nil
}

func (t *registerCaptureTransport) Close() error {
	t.closeOnce.Do(func() {
		t.mu.Lock()
		t.closed = true
		t.mu.Unlock()
		close(t.closeCh)
	})
	return nil
}

func TestPluginRegister_MetadataDeclaresOpenAPIPath(t *testing.T) {
	tr := newRegisterCaptureTransport()
	p, err := NewPlugin(PluginConfig{
		Slug:              DefaultPluginSlug,
		Version:           DefaultPluginVersion,
		Endpoint:          "ws://127.0.0.1:18765/api/v1/ext/wire/ws",
		HeartbeatInterval: -1,
		Store:             NewMemStore(),
		Dialer: func(_ context.Context) (wireclient.Transport, error) {
			return tr, nil
		},
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer func() { _ = p.Close() }()

	if p.cfg.Transport != wireenv.TransportReverseWS {
		t.Fatalf("expected auto-detected transport %q, got %q", wireenv.TransportReverseWS, p.cfg.Transport)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runDone := make(chan error, 1)
	go func() {
		runDone <- p.Run(ctx)
	}()

	select {
	case reg := <-tr.regCh:
		gotPath := reg.Metadata["openapi_path"]
		if gotPath != "/openapi.json" {
			t.Fatalf("expected plugin.register Metadata[openapi_path]=%q, got %q (metadata=%+v)", "/openapi.json", gotPath, reg.Metadata)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for plugin.register handshake")
	}

	// Verify GET /openapi.json returns a valid OpenAPI 3.1 document for the declared path.
	res := invokeHTTP(t, p, adminPrincipal(), http.MethodGet, "/openapi.json", "", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /openapi.json expected 200, got %d", res.StatusCode)
	}
	var spec map[string]any
	if err := json.Unmarshal(res.Body, &spec); err != nil {
		t.Fatalf("unmarshal /openapi.json: %v", err)
	}
	paths, _ := spec["paths"].(map[string]any)
	if len(paths) == 0 {
		t.Fatalf("expected non-empty OpenAPI paths, got %+v", spec)
	}

	cancel()
	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("plugin.Run did not exit after cancel")
	}
}

func TestPluginConfig_AutoDetectsTransportWhenEmpty(t *testing.T) {
	tests := []struct {
		name      string
		cfg       PluginConfig
		wantTrans string
	}{
		{
			name:      "ws endpoint defaults to reverse_ws",
			cfg:       PluginConfig{Endpoint: "ws://127.0.0.1:18765/api/v1/ext/wire/ws"},
			wantTrans: wireenv.TransportReverseWS,
		},
		{
			name:      "wss endpoint defaults to reverse_ws",
			cfg:       PluginConfig{Endpoint: "wss://host.example.com/api/v1/ext/wire/ws"},
			wantTrans: wireenv.TransportReverseWS,
		},
		{
			name:      "https endpoint defaults to streamable_http",
			cfg:       PluginConfig{Endpoint: "https://host.example.com/api/v1/ext/wire/http"},
			wantTrans: wireenv.TransportStreamableHTTP,
		},
		{
			name:      "socket path selects unix_socket",
			cfg:       PluginConfig{Endpoint: "ws://127.0.0.1:18765/api/v1/ext/wire/ws", SocketPath: "/tmp/fdbase.sock"},
			wantTrans: wireenv.TransportUnixSocket,
		},
		{
			name:      "explicit transport preserved",
			cfg:       PluginConfig{Transport: wireenv.TransportUnixSocket, Endpoint: "ws://127.0.0.1:18765/api/v1/ext/wire/ws"},
			wantTrans: wireenv.TransportUnixSocket,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.cfg.Store = NewMemStore()
			p, err := NewPlugin(tc.cfg)
			if err != nil {
				t.Fatalf("NewPlugin: %v", err)
			}
			defer func() { _ = p.Close() }()
			if p.cfg.Transport != tc.wantTrans {
				t.Fatalf("got transport %q, want %q", p.cfg.Transport, tc.wantTrans)
			}
		})
	}
}

func TestOntologyYAML_OwnerAndAdminOSPPolicies(t *testing.T) {
	rawOnt, err := os.ReadFile("ontology.yaml")
	if err != nil {
		t.Fatalf("read ontology.yaml: %v", err)
	}
	ont, err := extsdk.ParseOntologyYAML(rawOnt)
	if err != nil {
		t.Fatalf("ParseOntologyYAML failed: %v", err)
	}

	const wantOwnerAdmin = "principal.role in ['owner', 'admin']"
	const staleAdminOnly = "principal.role == 'admin'"

	if len(ont.ObjectTypes) != 6 {
		t.Fatalf("expected 6 PM object types, got %d", len(ont.ObjectTypes))
	}

	maskCount := 0
	for _, obj := range ont.ObjectTypes {
		if obj.Policies == nil {
			t.Fatalf("objectType %s missing policies", obj.ID)
		}
		rf := obj.Policies.RowFilter
		if err := extsdk.ValidateOntologyPolicyExpr(rf); err != nil {
			t.Fatalf("objectType %s invalid rowFilter %q: %v", obj.ID, rf, err)
		}
		if !strings.Contains(rf, wantOwnerAdmin) {
			t.Errorf("objectType %s rowFilter %q must allow both owner and admin via %q", obj.ID, rf, wantOwnerAdmin)
		}
		if strings.Contains(rf, staleAdminOnly) {
			t.Errorf("objectType %s rowFilter %q still contains stale %q", obj.ID, rf, staleAdminOnly)
		}

		for _, mask := range obj.Policies.PropertyMasks {
			maskCount++
			if err := extsdk.ValidateOntologyPolicyExpr(mask.AllowWhen); err != nil {
				t.Fatalf("objectType %s mask %s invalid allowWhen %q: %v", obj.ID, mask.Property, mask.AllowWhen, err)
			}
			if !strings.Contains(mask.AllowWhen, wantOwnerAdmin) {
				t.Errorf("objectType %s mask %s allowWhen %q must allow both owner and admin via %q", obj.ID, mask.Property, mask.AllowWhen, wantOwnerAdmin)
			}
			if strings.Contains(mask.AllowWhen, staleAdminOnly) {
				t.Errorf("objectType %s mask %s allowWhen %q still contains stale %q", obj.ID, mask.Property, mask.AllowWhen, staleAdminOnly)
			}
		}
	}
	if maskCount != 5 {
		t.Fatalf("expected 5 propertyMasks across PM object types, got %d", maskCount)
	}
}

func TestOntologyWireProvider_OwnerCanQueryAllResources(t *testing.T) {
	p, _ := newTestPlugin(t)
	ctx := context.Background()
	admin := adminPrincipal()
	owner := extsdk.Principal{
		UserID: "usr_org_owner",
		OrgID:  "org_alpha",
		Role:   extsdk.RoleOwner,
	}
	outsider := extsdk.Principal{
		UserID: "usr_outsider",
		OrgID:  "org_alpha",
		Role:   extsdk.RoleMember,
	}

	// Create a private board owned by admin (NOT owner) and an unassigned work item inside it.
	board, err := p.service.CreateBoard(ctx, admin, CreateBoardInput{
		SpaceID:    "eng",
		KeyPrefix:  "OWN",
		Name:       "Owner Visibility Board",
		Visibility: "private",
	})
	if err != nil {
		t.Fatalf("CreateBoard: %v", err)
	}
	item, err := p.service.CreateWorkItem(ctx, admin, CreateWorkItemInput{
		BoardID:  board.ID,
		Title:    "Unassigned Owner-Visible Task",
		Priority: "P1",
	})
	if err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}

	// Org owner MUST see both private board and unassigned work item via ontology.query.
	for _, tc := range []struct {
		objType      string
		resourceType string
		wantID       string
	}{
		{"pm_board", "board", board.ID},
		{"pm_work_item", "work_item", item.ID},
	} {
		raw, rpcErr := p.Client().Dispatch(ctx, wireclient.MethodOntologyQuery, mustMarshal(t, wireclient.OntologyQueryParams{
			Request: extsdk.OntologyQueryRequest{
				SpaceSlug:    "eng",
				Namespace:    "pm",
				ObjectType:   tc.objType,
				ResourceType: tc.resourceType,
				Principal:    owner,
			},
		}))
		if rpcErr != nil {
			t.Fatalf("owner ontology.query %s failed: %v", tc.objType, rpcErr)
		}
		var resp extsdk.OntologyQueryResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("unmarshal owner query response: %v", err)
		}
		if len(resp.Records) != 1 || resp.Records[0].ID != tc.wantID {
			t.Fatalf("owner ontology.query %s expected [%s], got %+v", tc.objType, tc.wantID, resp.Records)
		}

		// Outsider member MUST see 0 objects on the private board.
		outRaw, outErr := p.Client().Dispatch(ctx, wireclient.MethodOntologyQuery, mustMarshal(t, wireclient.OntologyQueryParams{
			Request: extsdk.OntologyQueryRequest{
				SpaceSlug:    "eng",
				Namespace:    "pm",
				ObjectType:   tc.objType,
				ResourceType: tc.resourceType,
				Principal:    outsider,
			},
		}))
		if outErr != nil {
			t.Fatalf("outsider ontology.query %s failed: %v", tc.objType, outErr)
		}
		var outResp extsdk.OntologyQueryResponse
		_ = json.Unmarshal(outRaw, &outResp)
		if len(outResp.Records) != 0 {
			t.Fatalf("outsider ontology.query %s expected 0 objects, got %+v", tc.objType, outResp.Records)
		}
	}
}
