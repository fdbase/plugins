package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func TestP06_EncryptedCredentialPersistenceAndColdStartReload(t *testing.T) {
	box, err := appstorekit.NewSecretBox([]byte("erp-test-master-key-32-bytes-ok"))
	if err != nil {
		t.Fatalf("NewSecretBox: %v", err)
	}

	orig := ConnectionCredentials{
		AppKey:    "kd_live_key_100",
		AppSecret: "kd_ultra_secret_987654",
		Password:  "erp_pwd_secret!@#",
		Token:     "tok_live_bearer_xyz",
		DSN:       "postgres://ro:SuperSecretPgPass@erp.corp.example:5432/erp?sslmode=require",
	}

	sealed, err := sealERPCredentials(box, orig)
	if err != nil {
		t.Fatalf("sealERPCredentials: %v", err)
	}
	if !appstorekit.IsSealed(sealed) {
		t.Fatalf("expected enc:v1: ciphertext prefix, got %q", sealed)
	}
	// Zero plaintext secrets allowed in persisted ciphertext!
	for _, secret := range []string{orig.AppSecret, orig.Password, orig.Token, orig.DSN, "SuperSecretPgPass"} {
		if strings.Contains(sealed, secret) {
			t.Fatalf("PLAINTEXT LEAK in sealed credentials: %q found in %q", secret, sealed)
		}
	}

	// Simulate cold-start reload with fresh SecretBox derived from same key material
	boxReloaded, err := appstorekit.NewSecretBox([]byte("erp-test-master-key-32-bytes-ok"))
	if err != nil {
		t.Fatalf("NewSecretBox reloaded: %v", err)
	}
	recovered, err := unsealERPCredentials(boxReloaded, sealed)
	if err != nil {
		t.Fatalf("unsealERPCredentials: %v", err)
	}
	if recovered != orig {
		t.Fatalf("recovered credentials mismatch: got %+v want %+v", recovered, orig)
	}

	// Verify MemStoreWithSecretBox seals on UpsertConnection and recovers on GetConnection without keeping raw plaintext
	store := NewMemStoreWithSecretBox(box)
	ctx := testERPTenantCtx()
	now := time.Now().UTC()
	_, err = store.UpsertConnection(ctx, &ERPConnection{
		ConnectionID:  "conn_enc_01",
		Name:          "Encrypted ERP",
		AdapterKind:   AdapterKingdeeK3Cloud,
		DefaultEntity: EntityOrders,
		HasSecret:     true,
		SecretMask:    MaskSecret(orig.AppSecret),
		CreatedAt:     now,
		UpdatedAt:     now,
	}, &orig)
	if err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}

	// Inspect internal storage: must have enc:v1: ciphertext and zero rawCreds
	scope, _ := appstorekit.TenantFromContext(ctx)
	part := store.partitionReadLocked(scope)
	storedCipher := part.encCreds["conn_enc_01"]
	if !appstorekit.IsSealed(storedCipher) || len(part.rawCreds) != 0 {
		t.Fatalf("expected sealed ciphertext with 0 rawCreds, got cipher=%q rawLen=%d", storedCipher, len(part.rawCreds))
	}

	_, gotCreds, err := store.GetConnection(ctx, "conn_enc_01")
	if err != nil {
		t.Fatalf("GetConnection: %v", err)
	}
	if gotCreds != orig {
		t.Fatalf("GetConnection recovered creds mismatch: got %+v want %+v", gotCreds, orig)
	}

	// Verify SQL migration defines encrypted_credentials column
	migs, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	allSQL := ""
	for _, m := range migs {
		allSQL += m.SQL + "\n"
	}
	if !strings.Contains(allSQL, "encrypted_credentials TEXT NOT NULL DEFAULT ''") {
		t.Fatalf("migrations missing encrypted_credentials column on erp_connections")
	}
}

func TestERPFailClosed_CrossTenant_MobileToneIR_AndOntology(t *testing.T) {
	// 1. Fail-closed boot without DSN or DevEphemeral
	if _, err := NewPlugin(Config{}); !errors.Is(err, appstorekit.ErrDatabaseURLRequired) {
		t.Fatalf("expected ErrDatabaseURLRequired on fail-closed boot, got %v", err)
	}

	plug, err := NewPlugin(Config{DevEphemeral: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	adminA := extsdk.Principal{UserID: "admin_a", OrgID: "org_a", SpaceSlug: "fin_a", Role: extsdk.RoleAdmin}
	adminB := extsdk.Principal{UserID: "admin_b", OrgID: "org_b", SpaceSlug: "fin_b", Role: extsdk.RoleAdmin}

	// Create connection & sync record with XSS payload in Tenant A
	createRes := invokeInternalHTTP(t, plug, adminA, http.MethodPost, "/connections", "", map[string]any{
		"name":           "ERP <script>alert(1)</script> javascript:bad()",
		"adapter_kind":   AdapterStructuredPayload,
		"default_entity": EntityCustomers,
	})
	if createRes.StatusCode != http.StatusCreated {
		t.Fatalf("POST /connections failed: %d %s", createRes.StatusCode, string(createRes.Body))
	}
	var conn ERPConnection
	_ = json.Unmarshal(createRes.Body, &conn)

	runRes := invokeInternalHTTP(t, plug, adminA, http.MethodPost, "/sync/run", "", map[string]any{
		"connection_id": conn.ConnectionID,
		"entity_type":   EntityCustomers,
		"dry_run":       false,
		"rows": []map[string]any{
			{"external_id": "C-100", "code": "C100", "name": "核心客户 <img onerror=alert(1)>", "currency": "CNY", "amount": "12000.00", "updated_at": "2026-12-26T00:00:00Z"},
		},
	})
	if runRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /sync/run failed: %d %s", runRes.StatusCode, string(runRes.Body))
	}

	// 2. Cross-tenant isolation: Tenant B sees 0 connections and 0 records
	listB := invokeInternalHTTP(t, plug, adminB, http.MethodGet, "/connections", "", nil)
	if listB.StatusCode != http.StatusOK {
		t.Fatalf("Tenant B GET /connections failed: %d", listB.StatusCode)
	}
	var outB struct {
		Count int `json:"count"`
	}
	_ = json.Unmarshal(listB.Body, &outB)
	if outB.Count != 0 {
		t.Fatalf("cross-tenant leak! Tenant B saw %d connections", outB.Count)
	}

	// 3. Mobile Tone IR (`GET /mobile/summary`) + XSS sanitization
	mobRes := invokeInternalHTTP(t, plug, adminA, http.MethodGet, "/api/v1/ext/routes/ext-erp-sync/mobile/summary", "", nil)
	if mobRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /mobile/summary expected 200, got %d: %s", mobRes.StatusCode, string(mobRes.Body))
	}
	if strings.Contains(string(mobRes.Body), "<script>") || strings.Contains(string(mobRes.Body), "javascript:") {
		t.Fatalf("XSS leaked into ERP mobile summary: %s", string(mobRes.Body))
	}
	var doc appstorekit.ToneIRDocument
	if err := json.Unmarshal(mobRes.Body, &doc); err != nil {
		t.Fatalf("unmarshal ToneIRDocument: %v", err)
	}
	if doc.SchemaVersion != extsdk.ToneBlocksSchemaVersionV1 || doc.Root == nil || len(doc.Root.Children) < 2 {
		t.Fatalf("unexpected ToneIRDocument: %+v", doc)
	}

	// 4. Declarative ontology.yaml + ontology.query / ontology.get
	rawOnt, err := os.ReadFile("ontology.yaml")
	if err != nil {
		t.Fatalf("read ontology.yaml: %v", err)
	}
	ont, err := extsdk.ParseOntologyYAML(rawOnt)
	if err != nil {
		t.Fatalf("ParseOntologyYAML failed: %v", err)
	}
	if ont.Namespace != "erp_sync" || len(ont.ObjectTypes) != 3 {
		t.Fatalf("unexpected ontology schema: ns=%s objs=%d", ont.Namespace, len(ont.ObjectTypes))
	}

	qParams, _ := json.Marshal(wireclient.OntologyQueryParams{
		Request: extsdk.OntologyQueryRequest{
			SpaceID:      "fin_a",
			SpaceSlug:    "fin_a",
			Namespace:    "erp_sync",
			ObjectType:   "erp_connection",
			ResourceType: "connection",
			Principal:    adminA,
		},
	})
	qRaw, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodOntologyQuery, qParams)
	if rpcErr != nil {
		t.Fatalf("ontology.query rpcErr: %+v", rpcErr)
	}
	var qRes extsdk.OntologyQueryResponse
	_ = json.Unmarshal(qRaw, &qRes)
	if qRes.Total != 1 || len(qRes.Records) != 1 || qRes.Records[0].ID != conn.ConnectionID {
		t.Fatalf("unexpected ontology.query response: %+v", qRes)
	}

	gParams, _ := json.Marshal(wireclient.OntologyGetParams{
		Request: extsdk.OntologyGetRequest{
			SpaceID:      "fin_a",
			SpaceSlug:    "fin_a",
			Namespace:    "erp_sync",
			ObjectType:   "erp_connection",
			ResourceType: "connection",
			ObjectID:     conn.ConnectionID,
			Principal:    adminA,
		},
	})
	gRaw, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodOntologyGet, gParams)
	if rpcErr != nil {
		t.Fatalf("ontology.get rpcErr: %+v", rpcErr)
	}
	var gRes extsdk.OntologyGetResponse
	_ = json.Unmarshal(gRaw, &gRes)
	if !gRes.Found || gRes.Record == nil || gRes.Record.ID != conn.ConnectionID {
		t.Fatalf("unexpected ontology.get response: %+v", gRes)
	}
}
