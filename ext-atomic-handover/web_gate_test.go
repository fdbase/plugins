package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

func TestWebStaticAssetsServing_AndSecurityAndToneUIGates(t *testing.T) {
	plug, err := NewPlugin(Config{
		Now: fixedClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	// 1. Serving /apps/ext-atomic-handover/* via http.invoke
	for _, tc := range []struct {
		path string
		mime string
		cc   string
	}{
		{"/apps/ext-atomic-handover", "text/html", "no-cache"},
		{"/apps/ext-atomic-handover/index.html", "text/html", "no-cache"},
		{"/apps/ext-atomic-handover/styles.css", "text/css", "public, max-age=300"},
		{"/apps/ext-atomic-handover/rpc.js", "text/javascript", "public, max-age=300"},
		{"/apps/ext-atomic-handover/app.js", "text/javascript", "public, max-age=300"},
	} {
		res := invokeHTTP(t, plug, http.MethodGet, tc.path, nil, extsdk.Principal{})
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d", tc.path, res.StatusCode)
		}
		if !strings.HasPrefix(res.Headers["Content-Type"], tc.mime) {
			t.Fatalf("GET %s expected Content-Type %s*, got %q", tc.path, tc.mime, res.Headers["Content-Type"])
		}
		if res.Headers["Cache-Control"] != tc.cc {
			t.Fatalf("GET %s expected Cache-Control %q, got %q", tc.path, tc.cc, res.Headers["Cache-Control"])
		}
		if res.Headers[internalTransparentHeader] != "text" {
			t.Fatalf("GET %s expected %s=text header", tc.path, internalTransparentHeader)
		}
	}

	// Path traversal MUST fail closed with 404, non-GET/HEAD MUST return 405
	for _, badPath := range []string{
		"/apps/ext-atomic-handover/../main.go",
		"/apps/ext-atomic-handover/..\\main.go",
		"/apps/ext-atomic-handover/sub/index.html",
		"/apps/ext-atomic-handover/does-not-exist.js",
	} {
		trav := invokeHTTP(t, plug, http.MethodGet, badPath, nil, extsdk.Principal{})
		if trav.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s expected 404, got %d", badPath, trav.StatusCode)
		}
	}
	postAsset := invokeHTTP(t, plug, http.MethodPost, "/apps/ext-atomic-handover/index.html", nil, extsdk.Principal{})
	if postAsset.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST static asset expected 405, got %d", postAsset.StatusCode)
	}

	// 2. Transparent HTTP frame rewrite (text and base64 modes)
	textRes := transparentTextResponse(http.StatusOK, "text/html; charset=utf-8", "<h1>ok</h1>", map[string]string{"Cache-Control": "no-cache"})
	textFrame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": textRes})
	rewrittenText := rewriteTransparentHTTPFrame(textFrame)
	if strings.Contains(string(rewrittenText), internalTransparentHeader) {
		t.Fatalf("rewritten text frame leaked internal header: %s", string(rewrittenText))
	}
	var parsedText struct {
		Result struct {
			StatusCode int               `json:"status_code"`
			Headers    map[string]string `json:"headers"`
			BodyText   string            `json:"body_text"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rewrittenText, &parsedText); err != nil {
		t.Fatalf("unmarshal rewritten text frame: %v", err)
	}
	if parsedText.Result.BodyText != "<h1>ok</h1>" || parsedText.Result.Headers["Cache-Control"] != "no-cache" {
		t.Fatalf("unexpected rewritten text result: %+v", parsedText.Result)
	}

	binRes := transparentBytesResponse(http.StatusOK, "application/octet-stream", []byte{1, 2, 3}, nil)
	binFrame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "result": binRes})
	rewrittenBin := rewriteTransparentHTTPFrame(binFrame)
	if !strings.Contains(string(rewrittenBin), `"body_base64":"AQID"`) {
		t.Fatalf("unexpected rewritten binary frame: %s", string(rewrittenBin))
	}

	// 3. Total gzip size budget STRICTLY <= 35 KiB
	infos, totalGzip, err := MeasureEmbeddedWebAssets()
	if err != nil {
		t.Fatalf("MeasureEmbeddedWebAssets: %v", err)
	}
	if len(infos) < 4 {
		t.Fatalf("expected >= 4 embedded web assets, got %d", len(infos))
	}
	if totalGzip > MaxWebAssetsGzipBytes {
		t.Fatalf("embedded web assets gzip size %d exceeds %d byte budget (35 KiB)", totalGzip, MaxWebAssetsGzipBytes)
	}
	t.Logf("ext-atomic-handover/web total gzip size: %d bytes (%.2f KiB / 35 KiB budget)", totalGzip, float64(totalGzip)/1024.0)

	// 4. Tone UI v1.3 + sandboxed iframe security static gates across all web/* files
	hexColorRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	fontSizeRe := regexp.MustCompile(`font-size:\s*(\d+)px`)
	externalURLRe := regexp.MustCompile(`https?://`)
	directFetchRe := regexp.MustCompile(`\bfetch\s*\(`)
	innerHTMLRe := regexp.MustCompile(`\.innerHTML\s*=`)

	entries, err := fs.ReadDir(embeddedWebFS, "web")
	if err != nil {
		t.Fatalf("read web dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := fs.ReadFile(embeddedWebFS, "web/"+e.Name())
		if err != nil {
			t.Fatalf("read web/%s: %v", e.Name(), err)
		}
		text := string(raw)

		if strings.Contains(text, "transition-all") {
			t.Fatalf("web/%s contains forbidden 'transition-all'", e.Name())
		}
		if strings.Contains(text, "document.cookie") {
			t.Fatalf("web/%s contains forbidden 'document.cookie'", e.Name())
		}
		if m := externalURLRe.FindString(text); m != "" {
			t.Fatalf("web/%s contains forbidden external URL %q (offline invariant)", e.Name(), m)
		}
		if innerHTMLRe.MatchString(text) {
			t.Fatalf("web/%s contains forbidden innerHTML assignment (XSS safety gate)", e.Name())
		}
		if m := hexColorRe.FindString(text); m != "" {
			t.Fatalf("web/%s contains forbidden hardcoded hex color %q", e.Name(), m)
		}
		if e.Name() == "app.js" && directFetchRe.MatchString(text) {
			t.Fatalf("web/app.js contains forbidden direct fetch() call; must route via rpc.js")
		}
		if strings.HasSuffix(e.Name(), ".css") {
			for _, m := range fontSizeRe.FindAllStringSubmatch(text, -1) {
				px, _ := strconv.Atoi(m[1])
				if px < 12 {
					t.Fatalf("web/%s has font-size %dpx < 12px minimum", e.Name(), px)
				}
			}
		}
		if e.Name() == "index.html" {
			start := strings.Index(text, `class="ho-l0-fields"`)
			end := strings.Index(text, `class="l2-disclosure"`)
			if start < 0 || end <= start {
				t.Fatalf("web/index.html missing ho-l0-fields or l2-disclosure progressive disclosure markers")
			}
			l0Block := text[start:end]
			controls := strings.Count(l0Block, "<input") + strings.Count(l0Block, "<select") + strings.Count(l0Block, "<textarea")
			if controls > 4 {
				t.Fatalf("Create Handover L0 form has %d controls (max 4 allowed)", controls)
			}
		}
	}
}

func TestMigrationsSQLLint_AndL2ManifestContract(t *testing.T) {
	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if len(migrations) == 0 {
		t.Fatal("expected at least one embedded SQL migration")
	}
	var allSQL strings.Builder
	for _, m := range migrations {
		if strings.Contains(strings.ToLower(m.SQL), "public.") {
			t.Fatalf("migration %s must not reference public schema", m.Name)
		}
		allSQL.WriteString(m.SQL)
		allSQL.WriteByte('\n')
	}
	sqlText := allSQL.String()
	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS handover_plans",
		"CREATE TABLE IF NOT EXISTS handover_live_assets",
		"CREATE TABLE IF NOT EXISTS handover_snapshots",
		"CREATE TABLE IF NOT EXISTS handover_audit_logs",
		"CREATE TABLE IF NOT EXISTS handover_playbooks",
		"total_amount_cents BIGINT",
		"amount_cents     BIGINT",
		"amount_cents  BIGINT",
		"prev_hash",
		"event_hash",
	} {
		if !strings.Contains(sqlText, required) {
			t.Fatalf("migrations SQL missing required DDL token %q", required)
		}
	}
	if err := appstorekit.AuditRLSMigrations(AppHandoverSchemaName, migrations, AppHandoverTableNames); err != nil {
		t.Fatalf("AuditRLSMigrations failed: %v", err)
	}

	// Verify L2 ManifestV2 contract
	plug, err := NewPlugin(Config{})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()
	m := plug.ManifestV2()
	if m.Runtime.Transport != extsdk.TransportUnixSocket || m.Runtime.Endpoint != "" {
		t.Fatalf("expected unix_socket with empty endpoint, got transport=%q endpoint=%q", m.Runtime.Transport, m.Runtime.Endpoint)
	}
	if m.Storage == nil || m.Storage.PGIsolation != "app_schema" || m.Storage.SchemaName != AppHandoverSchemaName || m.Storage.MigrationsDir != "./migrations" {
		t.Fatalf("unexpected storage spec: %+v", m.Storage)
	}
	hasProvides := map[string]bool{}
	for _, tok := range m.Provides {
		hasProvides[tok] = true
	}
	for _, req := range []string{"cap.wire.ontology_provider/v1", "http.invoke", "http.assets", "fdb.tool.provider"} {
		if !hasProvides[req] {
			t.Fatalf("manifest provides missing %q", req)
		}
	}
	if len(m.UISlots) < 2 {
		t.Fatalf("expected >= 2 uiSlots (nav.workspace + view.route), got %d", len(m.UISlots))
	}
	if m.UISlots[0].ID != "atomic-handover-nav" || m.UISlots[0].Path != "/apps/ext-atomic-handover" || m.UISlots[0].Order != 48 {
		t.Fatalf("unexpected nav.workspace slot: %+v", m.UISlots[0])
	}
	if m.UISlots[1].ID != "atomic-handover-workspace" || m.UISlots[1].Entry != "/apps/ext-atomic-handover/index.html" {
		t.Fatalf("unexpected view.route slot: %+v", m.UISlots[1])
	}
}

func TestHTTPPrefixStripping_PlaybookAndAuditRoutes_PermsAndSecretScrubbing(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "secure-state")
	statePath := filepath.Join(stateDir, "handover.json")

	plug, err := NewPlugin(Config{
		Now:         fixedClock(time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)),
		StateFile:   statePath,
		Token:       "handover-secret-token-999",
		DatabaseURL: "",
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	principal := testHandoverPrincipal("hr_lead", extsdk.RoleAdmin)

	// 1. Prefixed GET /api/v1/ext/routes/ext-atomic-handover/healthz
	hRes := invokeHTTP(t, plug, http.MethodGet, routeAPIPrefix+"/healthz", nil, principal)
	if hRes.StatusCode != http.StatusOK {
		t.Fatalf("prefixed /healthz expected 200, got %d", hRes.StatusCode)
	}
	var hBody map[string]any
	_ = json.Unmarshal(hRes.Body, &hBody)
	if hBody["schema"] != AppHandoverSchemaName || hBody["storage_mode"] != StorageModeFile {
		t.Fatalf("unexpected healthz payload: %+v", hBody)
	}

	// 2. Prefixed POST /plans -> creates state file with 0700 dir / 0600 file perms
	cRes := invokeHTTP(t, plug, http.MethodPost, routeAPIPrefix+"/plans", CreatePlanRequest{
		PlanID:       "hdp_l2_route_01",
		FromEmployee: EmployeeInfo{ID: "emp_lin", Name: "林敏", Department: "海外销售部"},
		ToEmployee:   EmployeeInfo{ID: "emp_chen", Name: "陈浩", Department: "海外销售部"},
		Assets:       sampleSixTypeAssets(),
	}, principal)
	if cRes.StatusCode != http.StatusCreated {
		t.Fatalf("prefixed POST /plans expected 201, got %d (%s)", cRes.StatusCode, string(cRes.Body))
	}

	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(stateDir)
		if err != nil {
			t.Fatalf("stat stateDir: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("expected stateDir perms 0700, got %04o", dirInfo.Mode().Perm())
		}
		fileInfo, err := os.Stat(statePath)
		if err != nil {
			t.Fatalf("stat statePath: %v", err)
		}
		if fileInfo.Mode().Perm() != 0o600 {
			t.Fatalf("expected statePath perms 0600, got %04o", fileInfo.Mode().Perm())
		}
	}

	// 3. Prefixed GET /plans/{id}/playbook auto-compiles playbook and persists it
	pbRes := invokeHTTP(t, plug, http.MethodGet, routeAPIPrefix+"/plans/hdp_l2_route_01/playbook", nil, principal)
	if pbRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /plans/{id}/playbook expected 200, got %d (%s)", pbRes.StatusCode, string(pbRes.Body))
	}
	var pb PlaybookResult
	if err := json.Unmarshal(pbRes.Body, &pb); err != nil {
		t.Fatalf("unmarshal playbook: %v", err)
	}
	if pb.PlanID != "hdp_l2_route_01" || !strings.Contains(pb.Markdown, "# 《客户交接手册》") {
		t.Fatalf("unexpected playbook response: %+v", pb)
	}

	// Second GET without refresh returns the exact cached playbook_id
	pbRes2 := invokeHTTP(t, plug, http.MethodGet, routeAPIPrefix+"/plans/hdp_l2_route_01/playbook", nil, principal)
	var pb2 PlaybookResult
	_ = json.Unmarshal(pbRes2.Body, &pb2)
	if pb2.PlaybookID != pb.PlaybookID {
		t.Fatalf("expected cached playbook %q, got %q", pb.PlaybookID, pb2.PlaybookID)
	}

	// 4. Prefixed GET /plans/{id}/audit returns full verified audit report
	auRes := invokeHTTP(t, plug, http.MethodGet, routeAPIPrefix+"/plans/hdp_l2_route_01/audit", nil, principal)
	if auRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /plans/{id}/audit expected 200, got %d (%s)", auRes.StatusCode, string(auRes.Body))
	}
	var audit AuditReportResult
	if err := json.Unmarshal(auRes.Body, &audit); err != nil {
		t.Fatalf("unmarshal audit: %v", err)
	}
	if !audit.ChainValid || !audit.HasPlaybook || len(audit.Assets) != 6 || len(audit.Actions) != 6 {
		t.Fatalf("unexpected audit report: valid=%v hasPb=%v assets=%d actions=%d", audit.ChainValid, audit.HasPlaybook, len(audit.Assets), len(audit.Actions))
	}

	// 5. Reject traversal in plan_id / asset_id
	badPlan := invokeHTTP(t, plug, http.MethodGet, routeAPIPrefix+"/plans/..secret", nil, principal)
	if badPlan.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for traversal plan_id, got %d", badPlan.StatusCode)
	}

	// 6. Verify secret scrubbing redacts both token and PostgreSQL DSN
	rawErr := "dial postgres://handover:superpass@127.0.0.1:5432/fdbase failed with handover-secret-token-999"
	scrubbed := scrubSecrets(rawErr, "handover-secret-token-999", "postgres://handover:superpass@127.0.0.1:5432/fdbase")
	if strings.Contains(scrubbed, "superpass") || strings.Contains(scrubbed, "handover-secret-token-999") {
		t.Fatalf("scrubSecrets failed to redact credentials: %q", scrubbed)
	}
	// Also test URL userinfo regex fallback even when DSN itself wasn't passed as explicit secret
	scrubbedFallback := scrubSecrets("connect postgresql://appuser:topsecret@db.internal:5432/fdbase refused")
	if strings.Contains(scrubbedFallback, "topsecret") {
		t.Fatalf("scrubSecrets regex failed to redact postgres userinfo: %q", scrubbedFallback)
	}

	// 7. Verify wireclient health details include schema and storage_mode
	rawHealth, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodPluginHealth, nil)
	if rpcErr != nil {
		t.Fatalf("plugin.health rpcErr: %v", rpcErr)
	}
	var hs extsdk.HealthStatus
	_ = json.Unmarshal(rawHealth, &hs)
	if hs.Details["schema"] != AppHandoverSchemaName || hs.Details["storage_mode"] != StorageModeFile {
		t.Fatalf("unexpected health details: %+v", hs.Details)
	}
}
