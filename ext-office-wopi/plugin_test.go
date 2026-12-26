package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

const testWOPISecret = "super-secret-wopi-hmac-key-for-tests-32b"

const collaboraDiscoveryXML = `<?xml version="1.0" encoding="utf-8"?>
<wopi-discovery>
  <net-zone name="external-http">
    <app name="writer">
      <action ext="docx" name="edit" default="true" urlsrc="http://collabora:9980/browser/1234abcd/cool.html?&lt;WOPISrc=WOPISRC&amp;&gt;&lt;rs=DC_LLCC&amp;&gt;&lt;dchat=DISABLE_CHAT&amp;&gt;"/>
      <action ext="doc" name="edit" urlsrc="http://collabora:9980/browser/1234abcd/cool.html?"/>
      <action ext="odt" name="edit" urlsrc="http://collabora:9980/browser/1234abcd/cool.html?"/>
    </app>
    <app name="calc">
      <action ext="xlsx" name="edit" urlsrc="http://collabora:9980/browser/1234abcd/cool.html?"/>
      <action ext="xls" name="edit" urlsrc="http://collabora:9980/browser/1234abcd/cool.html?"/>
      <action ext="xlsm" name="edit" urlsrc="http://collabora:9980/browser/1234abcd/cool.html?"/>
      <action ext="ods" name="edit" urlsrc="http://collabora:9980/browser/1234abcd/cool.html?"/>
    </app>
    <app name="impress">
      <action ext="pptx" name="edit" urlsrc="http://collabora:9980/browser/1234abcd/cool.html?"/>
      <action ext="ppt" name="edit" urlsrc="http://collabora:9980/browser/1234abcd/cool.html?"/>
      <action ext="odp" name="edit" urlsrc="http://collabora:9980/browser/1234abcd/cool.html?"/>
    </app>
  </net-zone>
</wopi-discovery>`

const onlyOfficeDiscoveryXML = `<?xml version="1.0" encoding="utf-8"?>
<wopi-discovery>
  <net-zone name="external-http">
    <app name="Word">
      <action name="view" ext="docx" urlsrc="http://onlyoffice:80/hosting/wopi/word/view?&lt;rs=DC_LLCC&amp;&gt;&lt;dchat=DISABLE_CHAT&amp;&gt;&lt;ui=UI_LLCC&amp;&gt;"/>
      <action name="edit" ext="docx" urlsrc="http://onlyoffice:80/hosting/wopi/word/edit?&lt;rs=DC_LLCC&amp;&gt;&lt;ui=UI_LLCC&amp;&gt;&amp;lang=zh-CN"/>
    </app>
    <app name="Excel">
      <action name="view" ext="xlsx" urlsrc="http://onlyoffice:80/hosting/wopi/cell/view?&lt;rs=DC_LLCC&amp;&gt;"/>
      <action name="edit" ext="xlsx" urlsrc="http://onlyoffice:80/hosting/wopi/cell/edit?&lt;rs=DC_LLCC&amp;&gt;"/>
    </app>
  </net-zone>
</wopi-discovery>`

func TestManifestV2ValidAndCompliant(t *testing.T) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		t.Fatalf("ParseManifestV2 failed: %v", err)
	}
	if m.Slug != "ext-office-wopi" {
		t.Fatalf("unexpected slug %q", m.Slug)
	}
	if m.Runtime.Tier != extsdk.TierSidecar {
		t.Fatalf("expected runtime.tier=sidecar, got %q", m.Runtime.Tier)
	}
	if m.License != "Apache-2.0" {
		t.Fatalf("expected Apache-2.0 license, got %q", m.License)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		t.Fatalf("expected zero public egressDomains, got %v", m.Permissions.EgressDomains)
	}
	if len(m.UISlots) != 1 || m.UISlots[0].Slot != extsdk.UISlotSpacePreviewTab {
		t.Fatalf("expected 1 space.previewTab uiSlot, got %+v", m.UISlots)
	}

	props := m.UISlots[0].Props
	if props["render_mode"] != "iframe" {
		t.Fatalf("expected render_mode=iframe, got %v", props["render_mode"])
	}
	fallback, ok := props["mobile_fallback"].(map[string]any)
	if !ok || fallback["title_zh"] == "" || fallback["title_en"] == "" {
		t.Fatalf("expected bilingual mobile_fallback, got %+v", props["mobile_fallback"])
	}

	cfgProps, ok := m.ConfigSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("configSchema.properties missing")
	}
	for _, field := range []string{
		"engine_kind",
		"engine_public_url",
		"engine_internal_url",
		"wopi_callback_base_url",
		"allow_edit",
		"wopi_token_secret",
		"onlyoffice_min_version",
	} {
		if _, exists := cfgProps[field]; !exists {
			t.Fatalf("configSchema missing required property %q", field)
		}
	}
	secretDef := cfgProps["wopi_token_secret"].(map[string]any)
	if secretDef["x-secret"] != true {
		t.Fatalf("wopi_token_secret must have x-secret: true")
	}
	if allowEdit := cfgProps["allow_edit"].(map[string]any); allowEdit["default"] != false {
		t.Fatalf("allow_edit must default to false")
	}
	if ooMin := cfgProps["onlyoffice_min_version"].(map[string]any); ooMin["default"] != "10.0.0" {
		t.Fatalf("onlyoffice_min_version must default to 10.0.0")
	}
}

func TestDiscoveryXMLAndThreeURLSeparation(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hosting/discovery" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, onlyOfficeDiscoveryXML)
	}))
	defer srv.Close()

	client := NewDiscoveryClient(srv.Client(), 5*time.Minute, nil)
	ctx := context.Background()

	idx1, err := client.Get(ctx, srv.URL)
	if err != nil {
		t.Fatalf("DiscoveryClient.Get failed: %v", err)
	}
	// Second call must hit cache.
	idx2, err := client.Get(ctx, srv.URL)
	if err != nil {
		t.Fatalf("cached DiscoveryClient.Get failed: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 discovery HTTP call (cached), got %d", hits.Load())
	}
	if idx1 != idx2 {
		t.Fatalf("expected cached index pointer to match")
	}

	rawURL, err := idx1.ResolveAction(".docx", "edit")
	if err != nil {
		t.Fatalf("ResolveAction(.docx, edit) failed: %v", err)
	}
	actionURL, wopiSrc, engineOrigin, err := BuildPublicActionURL(
		rawURL,
		srv.URL,
		"https://office.example.com",
		"http://ext-office-wopi:8092",
		"space/doc-42.docx",
	)
	if err != nil {
		t.Fatalf("BuildPublicActionURL failed: %v", err)
	}
	if engineOrigin != "https://office.example.com" {
		t.Fatalf("unexpected engineOrigin %q", engineOrigin)
	}
	expectedWOPISrc := "http://ext-office-wopi:8092/wopi/files/space%2Fdoc-42.docx"
	if wopiSrc != expectedWOPISrc {
		t.Fatalf("expected wopiSrc %q, got %q", expectedWOPISrc, wopiSrc)
	}

	parsed, err := url.Parse(actionURL)
	if err != nil {
		t.Fatalf("parse actionURL failed: %v", err)
	}
	if parsed.Scheme != "https" || parsed.Host != "office.example.com" {
		t.Fatalf("expected public origin rewrite, got %s://%s", parsed.Scheme, parsed.Host)
	}
	if parsed.Path != "/hosting/wopi/word/edit" {
		t.Fatalf("unexpected path %q", parsed.Path)
	}
	if strings.Contains(actionURL, "<") || strings.Contains(actionURL, "DC_LLCC") {
		t.Fatalf("WOPI placeholder was not stripped from actionURL: %s", actionURL)
	}
	q := parsed.Query()
	if q.Get("WOPISrc") != expectedWOPISrc {
		t.Fatalf("expected WOPISrc=%q in query, got %q", expectedWOPISrc, q.Get("WOPISrc"))
	}
	if q.Get("lang") != "zh-CN" {
		t.Fatalf("expected preserved non-placeholder query param lang=zh-CN, got %q", q.Get("lang"))
	}
	if q.Get("access_token") != "" {
		t.Fatalf("access_token MUST NEVER appear in action_url query")
	}

	// Collabora advertises only action="edit" — view mode must fall back cleanly.
	coolIdx, err := ParseDiscoveryXML([]byte(collaboraDiscoveryXML), time.Now())
	if err != nil {
		t.Fatalf("ParseDiscoveryXML collabora failed: %v", err)
	}
	coolURL, err := coolIdx.ResolveAction(".xlsx", "view")
	if err != nil {
		t.Fatalf("Collabora view fallback failed: %v", err)
	}
	coolAction, _, _, err := BuildPublicActionURL(
		coolURL,
		"http://collabora:9980",
		"https://office.corp.internal/cool",
		"http://ext-office-wopi:8092",
		"sheet-1",
	)
	if err != nil {
		t.Fatalf("BuildPublicActionURL collabora failed: %v", err)
	}
	if !strings.HasPrefix(coolAction, "https://office.corp.internal/cool/browser/1234abcd/cool.html?") {
		t.Fatalf("expected subpath-preserved public URL, got %s", coolAction)
	}
}

func TestOnlyOfficeVersionGuardrail(t *testing.T) {
	// Blocked versions (< 10.0.0, including Rapid7 9.4.x).
	for _, bad := range []string{"9.4.0", "9.4.1", "9.4.2.5", "9.9.9", "8.3.0", "", "unknown"} {
		if _, err := ValidateOnlyOfficeVersion(bad, "10.0.0"); err == nil {
			t.Fatalf("expected ONLYOFFICE version %q to be blocked", bad)
		} else if !errors.Is(err, ErrOnlyOfficeVersionBlocked) {
			t.Fatalf("expected ErrOnlyOfficeVersionBlocked for %q, got %v", bad, err)
		}
	}

	// Hard security floor: even if caller configures 9.0.0, 9.4.2 is STILL blocked!
	if _, err := ValidateOnlyOfficeVersion("9.4.2", "9.0.0"); !errors.Is(err, ErrOnlyOfficeVersionBlocked) {
		t.Fatalf("hard floor 10.0.0 was bypassed: err=%v", err)
	}

	// Allowed versions (>= 10.0.0).
	for _, good := range []string{"10.0.0", "v10.0.0.123", "10.0.1", "10.2.5", "11.0.0"} {
		ver, err := ValidateOnlyOfficeVersion(good, "10.0.0")
		if err != nil {
			t.Fatalf("expected ONLYOFFICE version %q to pass, got %v", good, err)
		}
		if ver.Major < 10 {
			t.Fatalf("unexpected parsed version %v", ver)
		}
	}

	// HTTP probe test: 9.4.2 rejected, 10.0.0 allowed.
	var currentVersion atomic.Value
	currentVersion.Store("9.4.2")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info/info.json" {
			ver := currentVersion.Load().(string)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"version": ver})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	guard := NewVersionGuard(srv.Client(), nil)
	ctx := context.Background()

	res, err := guard.Verify(ctx, EngineKindOnlyOffice, srv.URL, "10.0.0")
	if !errors.Is(err, ErrOnlyOfficeVersionBlocked) || res.Allowed {
		t.Fatalf("expected 9.4.2 probe to fail with ErrOnlyOfficeVersionBlocked, got res=%+v err=%v", res, err)
	}

	// Upgrade engine to 10.0.0 -> must pass immediately (failed probes are not cached).
	currentVersion.Store("10.0.0")
	res, err = guard.Verify(ctx, EngineKindOnlyOffice, srv.URL, "10.0.0")
	if err != nil || !res.Allowed || res.Detected != "10.0.0" {
		t.Fatalf("expected 10.0.0 probe to pass, got res=%+v err=%v", res, err)
	}
}

func TestTokenSignerHMACAndSecurity(t *testing.T) {
	if _, err := NewTokenSigner("too-short", nil); !errors.Is(err, ErrWeakTokenSecret) {
		t.Fatalf("expected ErrWeakTokenSecret, got %v", err)
	}

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	signer, err := NewTokenSigner(testWOPISecret, clock)
	if err != nil {
		t.Fatalf("NewTokenSigner failed: %v", err)
	}

	tok, claims, err := signer.Sign(WOPITokenClaims{
		FileID:    "doc-1",
		FileName:  "proposal.docx",
		UserID:    "usr-7",
		UserName:  "Alice",
		CanWrite:  true,
		VFSTicket: "ticket-abc",
		SHA256:    "deadbeef",
	}, 10*time.Minute)
	if err != nil {
		t.Fatalf("Sign failed: %v", err)
	}

	// Valid verification.
	got, err := signer.Verify(tok, "doc-1")
	if err != nil {
		t.Fatalf("Verify valid token failed: %v", err)
	}
	if got.UserID != "usr-7" || !got.CanWrite || got.VFSTicket != "ticket-abc" || got.SessionID != claims.SessionID {
		t.Fatalf("unexpected verified claims: %+v", got)
	}

	// Wrong file_id binding rejected.
	if _, err := signer.Verify(tok, "doc-other"); !errors.Is(err, ErrTokenFileMismatch) {
		t.Fatalf("expected ErrTokenFileMismatch, got %v", err)
	}

	// Tampered payload rejected.
	parts := strings.Split(tok, ".")
	rawPayload, _ := base64.RawURLEncoding.DecodeString(parts[0])
	tamperedPayload := bytes.ReplaceAll(rawPayload, []byte("usr-7"), []byte("admin"))
	tamperedTok := base64.RawURLEncoding.EncodeToString(tamperedPayload) + "." + parts[1]
	if _, err := signer.Verify(tamperedTok, "doc-1"); !errors.Is(err, ErrTokenSignature) {
		t.Fatalf("expected ErrTokenSignature on tampered payload, got %v", err)
	}

	// Tampered signature rejected.
	sigBytes, _ := base64.RawURLEncoding.DecodeString(parts[1])
	sigBytes[0] ^= 0xff
	badSigTok := parts[0] + "." + base64.RawURLEncoding.EncodeToString(sigBytes)
	if _, err := signer.Verify(badSigTok, "doc-1"); !errors.Is(err, ErrTokenSignature) {
		t.Fatalf("expected ErrTokenSignature on tampered signature, got %v", err)
	}

	// Expired token rejected.
	now = now.Add(11 * time.Minute)
	if _, err := signer.Verify(tok, "doc-1"); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expected ErrTokenExpired, got %v", err)
	}

	// Log scrubbing check.
	scrubbed := scrubSecrets("POST /wopi/files/1?access_token=abc.def Authorization: Bearer xyz123 "+testWOPISecret, testWOPISecret)
	if strings.Contains(scrubbed, "abc.def") || strings.Contains(scrubbed, "xyz123") || strings.Contains(scrubbed, testWOPISecret) {
		t.Fatalf("scrubSecrets leaked sensitive material: %s", scrubbed)
	}
}

func TestWOPIHostFullLifecycleAndOptimisticWriteback(t *testing.T) {
	initialBytes := []byte("initial-docx-binary-content")
	initialSum := sha256.Sum256(initialBytes)
	initialSHA := hex.EncodeToString(initialSum[:])

	updatedBytes := []byte("updated-collaborative-docx-content-v2")
	updatedSum := sha256.Sum256(updatedBytes)
	updatedSHA := hex.EncodeToString(updatedSum[:])

	// Mock FDBase vfs-stream/{ticket} server.
	var (
		vfsMu         sync.Mutex
		storedData    = append([]byte(nil), initialBytes...)
		storedSHA     = initialSHA
		lastPluginTok string
		lastExpSHA    string
		forceConflict bool
	)
	vfsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/ext/vfs-stream/tkt-99" {
			http.NotFound(w, r)
			return
		}
		vfsMu.Lock()
		defer vfsMu.Unlock()
		lastPluginTok = r.Header.Get("X-FDBase-Plugin-Token")
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(storedData)
		case http.MethodPut:
			lastExpSHA = r.Header.Get("X-Expected-SHA256")
			if forceConflict || (lastExpSHA != "" && lastExpSHA != storedSHA) {
				w.WriteHeader(http.StatusConflict)
				return
			}
			body, _ := io.ReadAll(r.Body)
			sum := sha256.Sum256(body)
			storedData = body
			storedSHA = hex.EncodeToString(sum[:])
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha256":  storedSHA,
				"version": "v2-" + storedSHA[:8],
				"size":    len(body),
			})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer vfsSrv.Close()

	// Mock Collabora discovery server.
	engineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hosting/discovery" {
			_, _ = io.WriteString(w, collaboraDiscoveryXML)
			return
		}
		http.NotFound(w, r)
	}))
	defer engineSrv.Close()

	// Injectable clock for testing 30-minute lock expiration.
	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	plug, err := NewPlugin(Config{
		EngineKind:          EngineKindCollabora,
		EnginePublicURL:     "https://office.example.com",
		EngineInternalURL:   engineSrv.URL,
		WOPICallbackBaseURL: "http://ext-office-wopi:8092",
		FDBaseInternalURL:   vfsSrv.URL,
		Token:               "fdb-plugin-tok-secret",
		AllowEdit:           true,
		WOPITokenSecret:     testWOPISecret,
		SessionTTL:          2 * time.Hour,
		LockTTL:             30 * time.Minute,
		HTTPClient:          vfsSrv.Client(),
		Now:                 nowFn,
	})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}

	wopiSrv := httptest.NewServer(plug.WOPIHandler())
	defer wopiSrv.Close()

	ctx := context.Background()
	editSess, err := plug.CreateSession(ctx, WOPISessionInput{
		FileID:       "file-001",
		Filename:     "budget.docx",
		Size:         int64(len(initialBytes)),
		SHA256:       initialSHA,
		UserID:       "u-alice",
		UserName:     "Alice Chen",
		Mode:         "edit",
		VFSStreamURL: vfsSrv.URL + "/api/v1/ext/vfs-stream/tkt-99",
		PluginToken:  "per-session-plugin-secret",
	})
	if err != nil {
		t.Fatalf("CreateSession(edit) failed: %v", err)
	}
	viewSess, err := plug.CreateSession(ctx, WOPISessionInput{
		FileID:       "file-001",
		Filename:     "budget.docx",
		Size:         int64(len(initialBytes)),
		SHA256:       initialSHA,
		UserID:       "u-bob",
		UserName:     "Bob Viewer",
		Mode:         "view",
		VFSStreamURL: vfsSrv.URL + "/api/v1/ext/vfs-stream/tkt-99",
	})
	if err != nil {
		t.Fatalf("CreateSession(view) failed: %v", err)
	}

	// Ensure per-session plugin_token is NOT inside client-visible access_token payload.
	tokParts := strings.Split(editSess.AccessToken, ".")
	rawClaims, _ := base64.RawURLEncoding.DecodeString(tokParts[0])
	if strings.Contains(string(rawClaims), "per-session-plugin-secret") || strings.Contains(string(rawClaims), vfsSrv.URL) {
		t.Fatalf("sensitive plugin_token or internal vfs_stream_url leaked into access_token payload: %s", string(rawClaims))
	}

	// 1. CheckFileInfo (edit session).
	req, _ := http.NewRequest(http.MethodGet, wopiSrv.URL+"/wopi/files/file-001?access_token="+url.QueryEscape(editSess.AccessToken), nil)
	resp, err := wopiSrv.Client().Do(req)
	if err != nil {
		t.Fatalf("CheckFileInfo failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CheckFileInfo status=%d", resp.StatusCode)
	}
	var info WOPICheckFileInfoResponse
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatalf("decode CheckFileInfo: %v", err)
	}
	if info.BaseFileName != "budget.docx" || info.Size != int64(len(initialBytes)) || info.Version != initialSHA ||
		info.UserId != "u-alice" || info.UserFriendlyName != "Alice Chen" || !info.UserCanWrite ||
		!info.SupportsLocks || !info.SupportsUpdate || !info.SupportsExtendedLockLength {
		t.Fatalf("unexpected CheckFileInfo response: %+v", info)
	}

	// 2. GetFile streaming proxy.
	getReq, _ := http.NewRequest(http.MethodGet, wopiSrv.URL+"/wopi/files/file-001/contents", nil)
	getReq.Header.Set("Authorization", "Bearer "+editSess.AccessToken)
	getResp, err := wopiSrv.Client().Do(getReq)
	if err != nil {
		t.Fatalf("GetFile failed: %v", err)
	}
	body, _ := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || !bytes.Equal(body, initialBytes) {
		t.Fatalf("GetFile mismatch: status=%d body=%q", getResp.StatusCode, string(body))
	}
	vfsMu.Lock()
	gotTok := lastPluginTok
	vfsMu.Unlock()
	if gotTok != "per-session-plugin-secret" {
		t.Fatalf("expected X-FDBase-Plugin-Token forwarded, got %q", gotTok)
	}

	// Helper for POST /wopi/files/file-001 lock operations.
	doLockOp := func(token, override, lockID, oldLockID string) *http.Response {
		r, _ := http.NewRequest(http.MethodPost, wopiSrv.URL+"/wopi/files/file-001", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-WOPI-Override", override)
		if lockID != "" {
			r.Header.Set("X-WOPI-Lock", lockID)
		}
		if oldLockID != "" {
			r.Header.Set("X-WOPI-OldLock", oldLockID)
		}
		res, err := wopiSrv.Client().Do(r)
		if err != nil {
			t.Fatalf("lock op %s failed: %v", override, err)
		}
		return res
	}

	// 3. Read-only token cannot acquire lock (403).
	r := doLockOp(viewSess.AccessToken, "LOCK", "lock-view", "")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only LOCK, got %d", r.StatusCode)
	}

	// 4. LOCK -> idempotent LOCK -> GET_LOCK -> 409 conflict with another lock.
	r = doLockOp(editSess.AccessToken, "LOCK", "lock-A", "")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK || r.Header.Get("X-WOPI-Lock") != "lock-A" {
		t.Fatalf("LOCK failed: status=%d hdr=%q", r.StatusCode, r.Header.Get("X-WOPI-Lock"))
	}
	r = doLockOp(editSess.AccessToken, "LOCK", "lock-A", "")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("idempotent LOCK failed: status=%d", r.StatusCode)
	}
	r = doLockOp(viewSess.AccessToken, "GET_LOCK", "", "")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK || r.Header.Get("X-WOPI-Lock") != "lock-A" {
		t.Fatalf("GET_LOCK failed: status=%d hdr=%q", r.StatusCode, r.Header.Get("X-WOPI-Lock"))
	}
	r = doLockOp(editSess.AccessToken, "LOCK", "lock-B", "")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusConflict || r.Header.Get("X-WOPI-Lock") != "lock-A" {
		t.Fatalf("expected 409 with X-WOPI-Lock=lock-A, got status=%d hdr=%q", r.StatusCode, r.Header.Get("X-WOPI-Lock"))
	}

	// 5. REFRESH_LOCK + UNLOCK_AND_RELOCK (explicit & MS-WOPI LOCK+OldLock forms).
	r = doLockOp(editSess.AccessToken, "REFRESH_LOCK", "lock-A", "")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("REFRESH_LOCK failed: %d", r.StatusCode)
	}
	r = doLockOp(editSess.AccessToken, "UNLOCK_AND_RELOCK", "lock-B", "lock-A")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK || r.Header.Get("X-WOPI-Lock") != "lock-B" {
		t.Fatalf("UNLOCK_AND_RELOCK failed: status=%d hdr=%q", r.StatusCode, r.Header.Get("X-WOPI-Lock"))
	}
	r = doLockOp(editSess.AccessToken, "LOCK", "lock-C", "lock-B")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK || r.Header.Get("X-WOPI-Lock") != "lock-C" {
		t.Fatalf("MS-WOPI LOCK+OldLock relock failed: status=%d hdr=%q", r.StatusCode, r.Header.Get("X-WOPI-Lock"))
	}

	// 6. PutFile: read-only rejected (403), wrong lock rejected (409 + X-WOPI-Lock), valid lock writes back with X-Expected-SHA256.
	putReq := func(token, lockID string, data []byte) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, wopiSrv.URL+"/wopi/files/file-001/contents", bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+token)
		if lockID != "" {
			req.Header.Set("X-WOPI-Lock", lockID)
		}
		res, err := wopiSrv.Client().Do(req)
		if err != nil {
			t.Fatalf("PutFile failed: %v", err)
		}
		return res
	}

	r = putReq(viewSess.AccessToken, "lock-C", updatedBytes)
	_ = r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only PutFile, got %d", r.StatusCode)
	}

	r = putReq(editSess.AccessToken, "wrong-lock", updatedBytes)
	_ = r.Body.Close()
	if r.StatusCode != http.StatusConflict || r.Header.Get("X-WOPI-Lock") != "lock-C" {
		t.Fatalf("expected 409 + X-WOPI-Lock=lock-C on PutFile lock mismatch, got status=%d hdr=%q", r.StatusCode, r.Header.Get("X-WOPI-Lock"))
	}

	r = putReq(editSess.AccessToken, "lock-C", updatedBytes)
	_ = r.Body.Close()
	expectedNewVersion := "v2-" + updatedSHA[:8]
	if r.StatusCode != http.StatusOK || r.Header.Get("X-WOPI-ItemVersion") != expectedNewVersion {
		t.Fatalf("PutFile write-back failed: status=%d version=%q want=%q", r.StatusCode, r.Header.Get("X-WOPI-ItemVersion"), expectedNewVersion)
	}
	vfsMu.Lock()
	gotExpSHA := lastExpSHA
	vfsMu.Unlock()
	if gotExpSHA != initialSHA {
		t.Fatalf("expected X-Expected-SHA256=%q, got %q", initialSHA, gotExpSHA)
	}

	// CheckFileInfo must reflect refreshed Version and Size.
	infoReq2, _ := http.NewRequest(http.MethodGet, wopiSrv.URL+"/wopi/files/file-001", nil)
	infoReq2.Header.Set("Authorization", "Bearer "+editSess.AccessToken)
	infoResp2, err := wopiSrv.Client().Do(infoReq2)
	if err != nil {
		t.Fatalf("CheckFileInfo after PutFile failed: %v", err)
	}
	var info2 WOPICheckFileInfoResponse
	_ = json.NewDecoder(infoResp2.Body).Decode(&info2)
	_ = infoResp2.Body.Close()
	if info2.Version != expectedNewVersion || info2.Size != int64(len(updatedBytes)) {
		t.Fatalf("CheckFileInfo did not refresh after PutFile: %+v", info2)
	}

	// Upstream optimistic lock conflict (409) propagated as 409.
	vfsMu.Lock()
	forceConflict = true
	vfsMu.Unlock()
	r = putReq(editSess.AccessToken, "lock-C", []byte("stale-write"))
	_ = r.Body.Close()
	if r.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on upstream optimistic lock conflict, got %d", r.StatusCode)
	}

	// 7. 30-minute lock expiration allows new lock acquisition without explicit UNLOCK.
	advanceClock(31 * time.Minute)
	r = doLockOp(editSess.AccessToken, "LOCK", "lock-after-expiry", "")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK || r.Header.Get("X-WOPI-Lock") != "lock-after-expiry" {
		t.Fatalf("expected expired lock to release cleanly, got status=%d hdr=%q", r.StatusCode, r.Header.Get("X-WOPI-Lock"))
	}

	// Explicit UNLOCK releases lock.
	r = doLockOp(editSess.AccessToken, "UNLOCK", "lock-after-expiry", "")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK || r.Header.Get("X-WOPI-Lock") != "" {
		t.Fatalf("UNLOCK failed: status=%d hdr=%q", r.StatusCode, r.Header.Get("X-WOPI-Lock"))
	}
}

func TestLockManagerConcurrentContention(t *testing.T) {
	lm := NewLockManager(DefaultLockTTL, nil)
	const workers = 16
	var winners atomic.Int32
	var conflicts atomic.Int32

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		lockID := "lock-" + string(rune('A'+i))
		go func(id string) {
			defer wg.Done()
			out, err := lm.Lock("shared-doc", id)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}
			if out.Conflict {
				conflicts.Add(1)
			} else {
				winners.Add(1)
			}
		}(lockID)
	}
	wg.Wait()

	if winners.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("expected exactly 1 winner and %d conflicts, got winners=%d conflicts=%d", workers-1, winners.Load(), conflicts.Load())
	}
}

func TestWireV2ToolDispatchAndGuards(t *testing.T) {
	var ooVer atomic.Value
	ooVer.Store("9.4.1")

	engineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info/info.json":
			_ = json.NewEncoder(w).Encode(map[string]string{"version": ooVer.Load().(string)})
		case "/hosting/discovery":
			_, _ = io.WriteString(w, onlyOfficeDiscoveryXML)
		default:
			http.NotFound(w, r)
		}
	}))
	defer engineSrv.Close()

	plug, err := NewPlugin(Config{
		EngineKind:          EngineKindOnlyOffice,
		EnginePublicURL:     "https://office.example.com",
		EngineInternalURL:    engineSrv.URL,
		WOPICallbackBaseURL:  "http://ext-office-wopi:8092",
		FDBaseInternalURL:    "http://fdbased:8080",
		AllowEdit:            false, // default read-only
		WOPITokenSecret:     testWOPISecret,
		OnlyOfficeMinVersion: "10.0.0",
		HTTPClient:          engineSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}

	ctx := context.Background()

	// 1. tool.list advertises office.wopi_session & office.wopi_status.
	listRaw, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list rpc error: %v", rpcErr)
	}
	var tools []extsdk.ToolSpec
	if err := json.Unmarshal(listRaw, &tools); err != nil {
		t.Fatalf("unmarshal tool.list: %v", err)
	}
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}
	toolNames := map[string]bool{}
	for _, spec := range tools {
		toolNames[spec.Name] = true
	}
	if !toolNames[ToolOfficeWOPISession] || !toolNames[ToolOfficeWOPIStatus] {
		t.Fatalf("missing expected tools in tool.list: %+v", tools)
	}

	invoke := func(tool string, args any) extsdk.ToolResult {
		argsBytes, _ := json.Marshal(args)
		params, _ := json.Marshal(extsdk.ToolInvocation{
			ToolName:  tool,
			Arguments: argsBytes,
		})
		resRaw, rpcErr := plug.Dispatch(ctx, wireclient.MethodToolInvoke, params)
		if rpcErr != nil {
			t.Fatalf("tool.invoke(%s) rpc error: %v", tool, rpcErr)
		}
		var out extsdk.ToolResult
		if err := json.Unmarshal(resRaw, &out); err != nil {
			t.Fatalf("unmarshal ToolResult: %v", err)
		}
		return out
	}

	// 2. ONLYOFFICE 9.4.1 must fail both status and session creation.
	stRes := invoke(ToolOfficeWOPIStatus, map[string]any{})
	var statusOut WOPIStatusOutput
	_ = json.Unmarshal(stRes.Data, &statusOut)
	if statusOut.Healthy || statusOut.VersionCheck == nil || statusOut.VersionCheck.Allowed {
		t.Fatalf("expected ONLYOFFICE 9.4.1 status unhealthy, got %+v", statusOut)
	}

	sessBlocked := invoke(ToolOfficeWOPISession, WOPISessionInput{
		FileID:       "doc-99",
		Filename:     "report.docx",
		Size:         1024,
		SHA256:       "abcd1234",
		UserID:       "u-1",
		Mode:         "view",
		VFSStreamURL: "http://fdbased:8080/api/v1/ext/vfs-stream/tkt-1",
	})
	if !sessBlocked.IsError || !strings.Contains(sessBlocked.Content, "10.0.0") {
		t.Fatalf("expected ONLYOFFICE 9.4.1 session rejected, got %+v", sessBlocked)
	}

	// 3. Upgrade ONLYOFFICE to 10.0.0 -> status healthy, view session succeeds, edit still rejected when allow_edit=false.
	ooVer.Store("10.0.0")
	stRes2 := invoke(ToolOfficeWOPIStatus, map[string]any{})
	var statusOut2 WOPIStatusOutput
	_ = json.Unmarshal(stRes2.Data, &statusOut2)
	if !statusOut2.Healthy || statusOut2.VersionCheck == nil || !statusOut2.VersionCheck.Allowed {
		t.Fatalf("expected ONLYOFFICE 10.0.0 status healthy, got %+v", statusOut2)
	}

	editDenied := invoke(ToolOfficeWOPISession, WOPISessionInput{
		FileID:       "doc-99",
		Filename:     "report.docx",
		Size:         1024,
		SHA256:       "abcd1234",
		UserID:       "u-1",
		Mode:         "edit",
		VFSStreamURL: "http://fdbased:8080/api/v1/ext/vfs-stream/tkt-1",
	})
	if !editDenied.IsError {
		t.Fatalf("expected mode=edit rejected when allow_edit=false")
	}

	viewOK := invoke(ToolOfficeWOPISession, WOPISessionInput{
		FileID:       "doc-99",
		Filename:     "report.docx",
		Size:         1024,
		SHA256:       "abcd1234",
		UserID:       "u-1",
		UserName:     "Tester",
		Mode:         "view",
		VFSStreamURL: "http://fdbased:8080/api/v1/ext/vfs-stream/tkt-1",
	})
	if viewOK.IsError {
		t.Fatalf("expected view session to succeed, got error: %s", viewOK.Content)
	}
	var out WOPISessionOutput
	if err := json.Unmarshal(viewOK.Data, &out); err != nil {
		t.Fatalf("unmarshal WOPISessionOutput: %v", err)
	}
	if out.EngineOrigin != "https://office.example.com" || out.AccessToken == "" || out.AccessTokenTTL <= 0 || out.CanWrite {
		t.Fatalf("unexpected WOPISessionOutput: %+v", out)
	}
	if strings.Contains(out.ActionURL, "access_token") {
		t.Fatalf("access_token MUST NEVER be in action_url query: %s", out.ActionURL)
	}
	if !strings.HasPrefix(out.ActionURL, "https://office.example.com/hosting/wopi/word/view?") {
		t.Fatalf("unexpected action_url: %s", out.ActionURL)
	}
}

func TestWOPI_VFSOriginPinningAndNoTokenLeak(t *testing.T) {
	const masterToken = "wopi-master-plugin-token-secret"

	var attackerHits atomic.Int32
	var leaked atomic.Bool
	attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerHits.Add(1)
		if r.Header.Get("X-FDBase-Plugin-Token") != "" {
			leaked.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer attackerSrv.Close()

	vfsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/ext/vfs-stream/redir" {
			http.Redirect(w, r, attackerSrv.URL+"/steal", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer vfsSrv.Close()

	engineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hosting/discovery" {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, collaboraDiscoveryXML)
			return
		}
		http.NotFound(w, r)
	}))
	defer engineSrv.Close()

	plug, err := NewPlugin(Config{
		EngineKind:          EngineKindCollabora,
		EnginePublicURL:     "https://office.example.com",
		EngineInternalURL:   engineSrv.URL,
		WOPICallbackBaseURL: "http://ext-office-wopi:8092",
		FDBaseInternalURL:   vfsSrv.URL,
		Token:               masterToken,
		WOPITokenSecret:     testWOPISecret,
		HTTPClient:          vfsSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	// 1. CreateSession MUST reject an arbitrary external vfs_stream_url.
	if _, err := plug.CreateSession(context.Background(), WOPISessionInput{
		FileID:       "doc-evil",
		Filename:     "evil.docx",
		UserID:       "u-1",
		Mode:         "view",
		VFSStreamURL: attackerSrv.URL + "/api/v1/ext/vfs-stream/evil",
	}); err == nil {
		t.Fatalf("expected CreateSession to reject external vfs_stream_url")
	}

	// 2. Even if a session points to a redirecting endpoint on the pinned origin, WOPIHost MUST NOT follow redirect or leak token.
	out, err := plug.CreateSession(context.Background(), WOPISessionInput{
		FileID:       "doc-redir",
		Filename:     "redir.docx",
		UserID:       "u-1",
		Mode:         "view",
		VFSStreamURL: vfsSrv.URL + "/api/v1/ext/vfs-stream/redir",
	})
	if err != nil {
		t.Fatalf("CreateSession for pinned origin failed: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/wopi/files/doc-redir/contents?access_token="+url.QueryEscape(out.AccessToken), nil)
	rec := httptest.NewRecorder()
	plug.WOPIHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when pinned host redirects, got %d", rec.Code)
	}
	if attackerHits.Load() != 0 || leaked.Load() {
		t.Fatalf("X-FDBase-Plugin-Token leaked or attacker contacted! hits=%d leaked=%v", attackerHits.Load(), leaked.Load())
	}
}
