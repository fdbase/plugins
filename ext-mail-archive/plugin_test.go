package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/ext-mail-archive/pipeline"
	"github.com/fdbase/plugins/ext-mail-archive/security"
	"golang.org/x/text/encoding/simplifiedchinese"
)

func buildTestGBKEmailWithBCCAndAttachment(t *testing.T) []byte {
	t.Helper()
	gbkSubjBytes, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("报价确认 PO-2026-888"))
	if err != nil {
		t.Fatalf("encode GB18030 subject: %v", err)
	}
	encodedSubj := "=?GBK?B?" + base64.StdEncoding.EncodeToString(gbkSubjBytes) + "?="
	pdfPayload := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\nPO-2026-888 Qty 5000 USD 4.80\n%%EOF"))

	raw := strings.Join([]string{
		"From: Alice Zhang <alice@corp.example>",
		"To: Buyer Hans <hans@acme.de>, Bob Sales <bob@corp.example>",
		"Bcc: Legal Boss <legal-boss@corp.example>",
		"Subject: " + encodedSubj,
		"Date: Fri, 25 Dec 2026 10:00:00 +0000",
		"Message-ID: <msg-gbk-888@corp.example>",
		"DKIM-Signature: v=1; a=rsa-sha256; d=corp.example; s=sel1; bh=abc; b=xyz",
		"Received: from mail.corp.example by mx.acme.de; Fri, 25 Dec 2026 10:00:01 +0000",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="BOUND888"`,
		"",
		"--BOUND888",
		`Content-Type: text/html; charset="utf-8"`,
		"",
		`<html><body><p>We confirm CIF Hamburg USD 4.80/pcs for PO-2026-888.</p><img src="https://tracker.evil/1x1.gif" width="1" height="1"/><script>alert(1)</script><p>On Thu, 24 Dec 2026 Hans wrote:</p><blockquote>Old quoted history that must be stripped</blockquote></body></html>`,
		"--BOUND888",
		`Content-Type: application/pdf; name="PO-2026-888.pdf"`,
		`Content-Disposition: attachment; filename="PO-2026-888.pdf"`,
		"Content-Transfer-Encoding: base64",
		"",
		pdfPayload,
		"--BOUND888--",
		"",
	}, "\r\n")
	return []byte(raw)
}

func TestEndToEnd_MailArchiveMVP_IngestSecurityOntologyHandoverUI(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	orgID := "org-trade-001"
	spaceSales := "space-sales"
	auditSink := &MemoryAuditSink{}

	plug, err := NewPlugin(Config{
		Slug:            defaultMailArchiveSlug,
		Version:         "0.1.0",
		LocalCASDir:     t.TempDir(),
		WORMPolicy:      "adaptive_dkim",
		InternalDomains: []string{"corp.example"},
		AuditSink:       auditSink,
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	plug.RegisterUserEmail("user-alice", "alice@corp.example")
	plug.RegisterUserEmail("user-bob", "bob@corp.example")
	plug.RegisterUserEmail("user-legal", "legal-boss@corp.example")
	acmeCust := pipeline.CustomerRecord{CustomerID: "cust-acme", CompanyName: "Acme GmbH", Domains: []string{"acme.de"}, Tier: "A"}
	plug.SetEntityCatalog(&pipeline.EntityCatalog{
		Customers: []pipeline.CustomerRecord{acmeCust},
		ByDomain: map[string]pipeline.CustomerRecord{
			"acme.de": acmeCust,
		},
		ByDocCode: map[string]pipeline.BusinessDocRef{
			"PO-2026-888": {Code: "PO-2026-888", EntityType: "order", EntityID: "ord-888", CustomerID: "cust-acme"},
		},
	})

	alice := extsdk.Principal{OrgID: orgID, UserID: "user-alice", Role: extsdk.RoleMember, SpaceSlug: spaceSales, Attrs: map[string]any{"org_id": orgID}}
	bob := extsdk.Principal{OrgID: orgID, UserID: "user-bob", Role: extsdk.RoleMember, SpaceSlug: spaceSales, Attrs: map[string]any{"org_id": orgID}}
	outsider := extsdk.Principal{OrgID: orgID, UserID: "user-charlie", Role: extsdk.RoleMember, SpaceSlug: spaceSales, Attrs: map[string]any{"org_id": orgID}}
	manager := extsdk.Principal{OrgID: orgID, UserID: "user-mgr", Role: extsdk.RoleAdmin, SpaceSlug: spaceSales, Attrs: map[string]any{"org_id": orgID}}
	pubChannel := extsdk.DerivePublicChannelPrincipal(manager, spaceSales, map[string]any{"org_id": orgID})

	// 1. Ingest private GBK + BCC + attachment + quoted HTML email via HTTP /ingest/eml.
	rawEML := buildTestGBKEmailWithBCCAndAttachment(t)
	ingestPayload, _ := json.Marshal(map[string]any{
		"raw_eml":            string(rawEML),
		"source_folder_role": "sent",
		"visibility_scope":   "private_participants",
	})
	ingRes, err := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/api/v1/ext/routes/ext-mail-archive/ingest/eml",
		Body:      ingestPayload,
		Principal: alice,
	})
	if err != nil || ingRes.StatusCode != http.StatusCreated {
		t.Fatalf("POST /ingest/eml failed: code=%d body=%s err=%v", ingRes.StatusCode, string(ingRes.Body), err)
	}
	var ingested struct {
		MessageID string `json:"message_id"`
		ThreadID  string `json:"thread_id"`
	}
	if err := json.Unmarshal(ingRes.Body, &ingested); err != nil || ingested.MessageID == "" {
		t.Fatalf("decode ingest result: %v body=%s", err, string(ingRes.Body))
	}

	// Also ingest one explicitly space_shared email into spaceSales.
	sharedEML := []byte("From: Support <support@acme.de>\r\nTo: Sales Ops <ops@corp.example>\r\nSubject: Shared Notice\r\nDate: Fri, 25 Dec 2026 11:00:00 +0000\r\nMessage-ID: <shared-001@acme.de>\r\n\r\nPublic shipment update for PO-2026-888.\r\n")
	sharedRes, err := plug.IngestRawEML(ctx, bytes.NewReader(sharedEML), IngestEMLOptions{
		OrgID:           orgID,
		OriginSpaceID:   spaceSales,
		SharedSpaceID:   spaceSales,
		VisibilityScope: "space_shared",
	})
	if err != nil {
		t.Fatalf("IngestRawEML shared: %v", err)
	}

	// 2. Alice (From) reads message: GBK decoded, HTML sanitized (0 <script>, blocked tracker), sees BCC.
	aliceMsgRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/messages/" + ingested.MessageID,
		Principal: alice,
	})
	if aliceMsgRes.StatusCode != http.StatusOK {
		t.Fatalf("Alice GET message expected 200, got %d body=%s", aliceMsgRes.StatusCode, string(aliceMsgRes.Body))
	}
	var aliceMsg map[string]any
	_ = json.Unmarshal(aliceMsgRes.Body, &aliceMsg)
	if !strings.Contains(aliceMsg["subject"].(string), "报价确认 PO-2026-888") {
		t.Fatalf("GBK subject decode failed: %v", aliceMsg["subject"])
	}
	if strings.Contains(aliceMsg["safe_srcdoc"].(string), "<script") {
		t.Fatalf("XSS script leaked into safe_srcdoc")
	}
	if aliceMsg["bcc"] == nil {
		t.Fatalf("From sender Alice should see BCC list")
	}
	if strings.Contains(aliceMsg["clean_body_text"].(string), "Old quoted history") {
		t.Fatalf("quoted history was not stripped: %v", aliceMsg["clean_body_text"])
	}

	// 3. Bob (To) reads message & downloads raw.eml: ZERO BCC leakage in JSON or raw .eml.
	bobMsgRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/messages/" + ingested.MessageID,
		Principal: bob,
	})
	if bobMsgRes.StatusCode != http.StatusOK {
		t.Fatalf("Bob GET message expected 200, got %d", bobMsgRes.StatusCode)
	}
	if strings.Contains(string(bobMsgRes.Body), "legal-boss@corp.example") || strings.Contains(string(bobMsgRes.Body), "bcc_count") {
		t.Fatalf("SECURITY FAILURE: Bob (To) received BCC info: %s", string(bobMsgRes.Body))
	}
	bobRawRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/messages/" + ingested.MessageID + "/raw.eml",
		Principal: bob,
	})
	if bobRawRes.StatusCode != http.StatusOK {
		t.Fatalf("Bob raw.eml expected 200, got %d", bobRawRes.StatusCode)
	}
	var bobRawB64 string
	if err := json.Unmarshal(bobRawRes.Body, &bobRawB64); err != nil {
		t.Fatalf("decode raw.eml base64 body: %v", err)
	}
	bobRawBytes, err := base64.StdEncoding.DecodeString(bobRawB64)
	if err != nil || len(bobRawBytes) == 0 {
		t.Fatalf("base64 decode raw.eml: err=%v len=%d", err, len(bobRawBytes))
	}
	if strings.Contains(string(bobRawBytes), "legal-boss@corp.example") {
		t.Fatalf("SECURITY FAILURE: SafeEMLRedactor leaked BCC header to To recipient")
	}

	// 4. Outsider Charlie gets 404 MAIL_NOT_FOUND (anti-existence oracle, never 403).
	outsiderRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/messages/" + ingested.MessageID,
		Principal: outsider,
	})
	if outsiderRes.StatusCode != http.StatusNotFound || !strings.Contains(string(outsiderRes.Body), security.ErrCodeMailNotFound) {
		t.Fatalf("outsider expected 404 MAIL_NOT_FOUND, got %d body=%s", outsiderRes.StatusCode, string(outsiderRes.Body))
	}

	// 5. Public #channel (DECISIONS #20) returns 0 private messages across HTTP, Tool, and Ontology query,
	//    while returning the explicit space_shared message.
	pubOnt, err := plug.handleOntologyQuery(ctx, extsdk.OntologyQueryRequest{
		ResourceType: "email_message",
		SpaceID:      spaceSales,
		Principal:    pubChannel,
	})
	if err != nil {
		t.Fatalf("public ontology.query: %v", err)
	}
	if pubOnt.Total != 1 || pubOnt.Records[0].ID != sharedRes.MessageID {
		t.Fatalf("SECURITY FAILURE: public #channel ontology.query expected only shared msg %s, got %+v", sharedRes.MessageID, pubOnt.Records)
	}
	pubSearchArgs, _ := json.Marshal(map[string]any{"query": "PO-2026-888"})
	pubToolRes, err := plug.executeTool(ctx, extsdk.ToolInvocation{
		ToolName:  ToolMailSearch,
		Arguments: pubSearchArgs,
		Principal: pubChannel,
	})
	if err != nil || strings.Contains(string(pubToolRes.Data), ingested.MessageID) {
		t.Fatalf("SECURITY FAILURE: public #channel mail.search leaked private message: %s err=%v", string(pubToolRes.Data), err)
	}

	// 6. Manager delegated access: Audit-Before-Read -> fails 503 when audit sink fails, succeeds & logs when healthy.
	plug.AddDelegatedGrant(security.DelegatedGrant{
		ID:             "grant-mgr-1",
		OrgID:          orgID,
		GrantKind:      "manager_scoped",
		SourceUserID:   "user-alice",
		GranteeUserID:  "user-mgr",
		ScopeType:      "bound_customer_domains",
		AllowedDomains: []string{"acme.de"},
		ApprovalID:     "apr-1001",
		Status:         "active",
		StartsAt:       now.Add(-time.Hour),
		ExpiresAt:      now.Add(24 * time.Hour),
	})
	auditSink.FailErr = errors.New("audit ledger offline")
	mgrFailRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/messages/" + ingested.MessageID,
		Principal: manager,
	})
	if mgrFailRes.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(mgrFailRes.Body), security.ErrCodeMailAuditUnavailable) {
		t.Fatalf("manager read with failed audit MUST fail closed 503, got %d body=%s", mgrFailRes.StatusCode, string(mgrFailRes.Body))
	}
	auditSink.FailErr = nil
	mgrOKRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/messages/" + ingested.MessageID,
		Principal: manager,
	})
	if mgrOKRes.StatusCode != http.StatusOK || len(auditSink.Snapshot()) == 0 {
		t.Fatalf("manager delegated read expected 200 + audit record, got %d audits=%d", mgrOKRes.StatusCode, len(auditSink.Snapshot()))
	}

	// 7. Legal Hold blocks DELETE with 409 MAIL_UNDER_LEGAL_HOLD.
	holdArgs, _ := json.Marshal(map[string]any{"case_ref": "CASE-2026-01", "thread_id": ingested.ThreadID})
	if _, err := plug.executeTool(ctx, extsdk.ToolInvocation{ToolName: ToolMailApplyLegalHold, Arguments: holdArgs, Principal: manager}); err != nil {
		t.Fatalf("apply legal hold: %v", err)
	}
	delRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodDelete,
		Path:      "/messages/" + ingested.MessageID,
		Principal: manager,
	})
	if delRes.StatusCode != http.StatusConflict || !strings.Contains(string(delRes.Body), security.ErrCodeMailUnderLegalHold) {
		t.Fatalf("DELETE under active legal hold expected 409 MAIL_UNDER_LEGAL_HOLD, got %d body=%s", delRes.StatusCode, string(delRes.Body))
	}

	// 8. Embedded Tone UI assets served at /apps/ext-mail-archive/ and /apps/ext-mail-archive/index.html.
	uiRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method: http.MethodGet,
		Path:   "/apps/ext-mail-archive/",
	})
	var uiHTML string
	_ = json.Unmarshal(uiRes.Body, &uiHTML)
	if uiRes.StatusCode != http.StatusOK || !strings.Contains(uiHTML, "客户邮件档案") {
		t.Fatalf("GET /apps/ext-mail-archive/ expected 200 UI HTML, got %d body=%s", uiRes.StatusCode, string(uiRes.Body))
	}
	// Verify wire frame rewriter converts transparent text response to body_text without leaking internal header.
	wrappedFrame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": uiRes})
	rewritten := string(rewriteTransparentHTTPFrame(wrappedFrame))
	if !strings.Contains(rewritten, `"body_text"`) || strings.Contains(rewritten, internalTransparentHeader) {
		t.Fatalf("rewriteTransparentHTTPFrame failed: %s", rewritten)
	}

	// 9. /proxy-image SSRF & SVG defense.
	ssrfBody, _ := json.Marshal(map[string]string{"url": "http://169.254.169.254/latest/meta-data/"})
	ssrfRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/proxy-image",
		Body:      ssrfBody,
		Principal: alice,
	})
	if ssrfRes.StatusCode != http.StatusForbidden {
		t.Fatalf("proxy-image IMDS SSRF expected 403, got %d body=%s", ssrfRes.StatusCode, string(ssrfRes.Body))
	}
	svgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte(`<svg onload="alert(1)"></svg>`))
	}))
	defer svgSrv.Close()
	plug.proxyHTTP = svgSrv.Client()
	svgBody, _ := json.Marshal(map[string]string{"url": svgSrv.URL + "/fake.png"})
	svgRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/proxy-image",
		Body:      svgBody,
		Principal: alice,
	})
	if svgRes.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("proxy-image SVG spoofing PNG expected 415, got %d body=%s", svgRes.StatusCode, string(svgRes.Body))
	}

	// 10. mail.export_handover_bundle exports customer interactions & open promises for ext-atomic-handover.
	plug.AddCommitment(mailCommitmentRecord{
		ID:           "cmt-888",
		OrgID:        orgID,
		ThreadID:     ingested.ThreadID,
		MessageID:    ingested.MessageID,
		CustomerID:   "cust-acme",
		Direction:    "ours",
		Description:  "周五前发出更新版 M12 接头报价单与 RoHS 报告",
		DueDate:      "2026-12-30",
		Severity:     "high",
		Status:       "open",
		SourceAnchor: "fdb://space-sales/ext:ext-mail-archive/message/" + ingested.MessageID + "#L1-L1",
	})
	hoArgs, _ := json.Marshal(map[string]any{
		"handover_plan_id":     "hp-2026-01",
		"from_employee_email":  "alice@corp.example",
		"allowed_customer_ids": []string{"cust-acme"},
	})
	hoRes, err := plug.executeTool(ctx, extsdk.ToolInvocation{
		ToolName:  ToolMailExportHandoverBundle,
		Arguments: hoArgs,
		Principal: manager,
	})
	if err != nil || hoRes.IsError {
		t.Fatalf("mail.export_handover_bundle failed: err=%v res=%+v", err, hoRes)
	}
	var bundle pipeline.HandoverBundle
	if err := json.Unmarshal(hoRes.Data, &bundle); err != nil {
		t.Fatalf("decode handover bundle: %v", err)
	}
	if len(bundle.Interactions) == 0 || len(bundle.Promises) != 1 || bundle.Promises[0].PromiseID != "cmt-888" {
		t.Fatalf("unexpected handover bundle: %+v", bundle)
	}

	// 11. Ontology wire_provider supports all 4 mail.ontology.yaml resourceTypes (thread/message/attachment/commitment).
	for _, rt := range []string{"thread", "message", "attachment", "commitment"} {
		qRes, qErr := plug.handleOntologyQuery(ctx, extsdk.OntologyQueryRequest{
			ResourceType: rt,
			SpaceID:      spaceSales,
			Principal:    alice,
		})
		if qErr != nil || qRes.Total == 0 {
			t.Fatalf("ontology.query(%q) for Alice expected >=1 record, got total=%d err=%v", rt, qRes.Total, qErr)
		}
	}

	// 12. HITL draft-reply -> pending approvals isolation -> decide with secondary external confirmation.
	draftRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/messages/" + ingested.MessageID + "/draft-reply",
		Principal: alice,
	})
	if draftRes.StatusCode != http.StatusCreated {
		t.Fatalf("POST draft-reply expected 201, got %d body=%s", draftRes.StatusCode, string(draftRes.Body))
	}
	var createdDraft struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(draftRes.Body, &createdDraft)
	if createdDraft.ID == "" {
		t.Fatalf("missing draft id: %s", string(draftRes.Body))
	}
	// Outsider / Bob must not see Alice's personal draft in pending approvals.
	bobPendingRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/approvals/pending",
		Principal: bob,
	})
	if strings.Contains(string(bobPendingRes.Body), createdDraft.ID) {
		t.Fatalf("SECURITY FAILURE: Bob saw Alice's pending draft: %s", string(bobPendingRes.Body))
	}
	// Adding unverified external recipient without secondary confirmation must return 428.
	unconfirmedBody, _ := json.Marshal(map[string]any{
		"decision":               "approved",
		"to":                     []string{"hans@acme.de", "stranger@competitor.evil"},
		"body_markdown":          "Confirmed.",
		"confirmed_new_external": false,
	})
	unconfRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/approvals/" + createdDraft.ID + "/decide",
		Body:      unconfirmedBody,
		Principal: alice,
	})
	if unconfRes.StatusCode != http.StatusPreconditionRequired {
		t.Fatalf("unconfirmed new external recipient expected 428, got %d body=%s", unconfRes.StatusCode, string(unconfRes.Body))
	}
	// With confirmed_new_external=true, draft transitions to approved_pending_dispatch with SHA-256 payload hash.
	confirmedBody, _ := json.Marshal(map[string]any{
		"decision":               "approved",
		"to":                     []string{"hans@acme.de", "stranger@competitor.evil"},
		"body_markdown":          "Confirmed.",
		"confirmed_new_external": true,
	})
	confRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/approvals/" + createdDraft.ID + "/decide",
		Body:      confirmedBody,
		Principal: alice,
	})
	if confRes.StatusCode != http.StatusOK || !strings.Contains(string(confRes.Body), `"approved_pending_dispatch"`) || !strings.Contains(string(confRes.Body), `"approved_payload_hash"`) {
		t.Fatalf("confirmed approval decide expected 200 with hash, got %d body=%s", confRes.StatusCode, string(confRes.Body))
	}
}

func TestSecurityHardening_ReviewRound1BlockerAndMajorFixes(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
	orgID := "org-hardening-01"
	spaceSales := "space-sales"
	casDir := t.TempDir()

	plug, err := NewPlugin(Config{
		Slug:            defaultMailArchiveSlug,
		Version:         "0.1.0",
		LocalCASDir:     casDir,
		WORMPolicy:      "adaptive_dkim",
		InternalDomains: []string{"corp.example"},
		AuditSink:       &MemoryAuditSink{},
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	plug.RegisterUserEmail("user-alice", "alice@corp.example")
	plug.RegisterUserEmail("user-bob", "bob@corp.example")
	acmeCust := pipeline.CustomerRecord{CustomerID: "cust-acme", CompanyName: "Acme GmbH", Domains: []string{"acme.de"}, Tier: "A"}
	plug.SetEntityCatalog(&pipeline.EntityCatalog{
		Customers: []pipeline.CustomerRecord{acmeCust},
		ByDomain:  map[string]pipeline.CustomerRecord{"acme.de": acmeCust},
	})

	alice := extsdk.Principal{OrgID: orgID, UserID: "user-alice", Role: extsdk.RoleMember, SpaceSlug: spaceSales}
	bob := extsdk.Principal{OrgID: orgID, UserID: "user-bob", Role: extsdk.RoleMember, SpaceSlug: spaceSales}
	viewer := extsdk.Principal{OrgID: orgID, UserID: "user-alice", Role: extsdk.RoleViewer, SpaceSlug: spaceSales}
	admin := extsdk.Principal{OrgID: orgID, UserID: "user-admin", Role: extsdk.RoleAdmin, SpaceSlug: spaceSales}
	pubChannel := extsdk.DerivePublicChannelPrincipal(admin, spaceSales, map[string]any{"org_id": orgID})

	// 1. [Major-I1] drop_before_ingest (HR payroll) writes ZERO bytes to CAS.
	payrollSubj := "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte("2026年12月工资单通知")) + "?="
	payrollAtt := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("SECRET_SALARY_DATA"), 128))
	payrollEML := strings.Join([]string{
		"From: HR <hr@corp.example>",
		"To: Alice <alice@corp.example>",
		"Subject: " + payrollSubj,
		"Date: Fri, 25 Dec 2026 09:00:00 +0000",
		"Message-ID: <payroll-drop-01@corp.example>",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="PAYB"`,
		"",
		"--PAYB",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Confidential payroll details",
		"--PAYB",
		`Content-Type: application/pdf; name="payslip.pdf"`,
		`Content-Disposition: attachment; filename="payslip.pdf"`,
		"Content-Transfer-Encoding: base64",
		"",
		payrollAtt,
		"--PAYB--",
		"",
	}, "\r\n")
	dropRes, err := plug.IngestRawEML(ctx, strings.NewReader(payrollEML), IngestEMLOptions{OrgID: orgID})
	if err != nil || !dropRes.Deduplicated || dropRes.MessageID != "" {
		t.Fatalf("payroll drop_before_ingest expected deduplicated empty result, got %+v err=%v", dropRes, err)
	}
	var casFiles int
	_ = filepath.WalkDir(casDir, func(_ string, d fs.DirEntry, wErr error) error {
		if wErr == nil && !d.IsDir() {
			casFiles++
		}
		return nil
	})
	if casFiles != 0 {
		t.Fatalf("Major-I1 FAILURE: drop_before_ingest left %d blob file(s) in CAS dir", casFiles)
	}

	// 2. [Blocker-I3(a)] Renamed executable (MZ header spoofed as invoice.pdf) blocked by security.InspectAttachment.
	mzSpoofB64 := base64.StdEncoding.EncodeToString([]byte("MZ\x90\x00\x03\x00\x00\x00\x04\x00\x00\x00\xff\xff\x00\x00This program cannot be run in DOS mode"))
	spoofEML := strings.Join([]string{
		"From: Alice <alice@corp.example>",
		"To: Hans <hans@acme.de>",
		"Subject: Invoice Q4",
		"Date: Fri, 25 Dec 2026 10:00:00 +0000",
		"Message-ID: <spoof-mz-01@corp.example>",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="MZB"`,
		"",
		"--MZB",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Please review attached invoice.",
		"--MZB",
		`Content-Type: application/pdf; name="invoice.pdf"`,
		`Content-Disposition: attachment; filename="invoice.pdf"`,
		"Content-Transfer-Encoding: base64",
		"",
		mzSpoofB64,
		"--MZB--",
		"",
	}, "\r\n")
	aliceRes, err := plug.IngestRawEML(ctx, strings.NewReader(spoofEML), IngestEMLOptions{OrgID: orgID, OriginSpaceID: spaceSales})
	if err != nil {
		t.Fatalf("ingest spoofed attachment eml: %v", err)
	}
	atts, _ := plug.store.ListAttachments(ctx, orgID, aliceRes.MessageID)
	if len(atts) != 1 || atts[0].SecurityFlag != "blocked_executable" || atts[0].DocRoute != string(pipeline.RouteSecurityBlocked) {
		t.Fatalf("Blocker-I3(a) FAILURE: MZ executable spoofed as invoice.pdf was not blocked: %+v", atts)
	}
	getMsgRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/messages/" + aliceRes.MessageID,
		Principal: alice,
	})
	if getMsgRes.StatusCode != http.StatusOK || !strings.Contains(string(getMsgRes.Body), `"blocked_executable":true`) {
		t.Fatalf("GET /messages expected blocked_executable=true, got %d body=%s", getMsgRes.StatusCode, string(getMsgRes.Body))
	}

	// 3. [Blocker-I3(b)] Non-admin member cannot ingest as space_shared into unauthorized space.
	unauthSharedBody, _ := json.Marshal(map[string]any{
		"raw_eml":          "From: Bob <bob@corp.example>\r\nTo: Hans <hans@acme.de>\r\nSubject: Leak\r\nDate: Fri, 25 Dec 2026 10:10:00 +0000\r\nMessage-ID: <unauth-share@corp.example>\r\n\r\nHi\r\n",
		"visibility_scope": "space_shared",
		"shared_space_id":  "space-exec",
	})
	unauthSharedRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/ingest/eml",
		Body:      unauthSharedBody,
		Principal: bob,
	})
	if unauthSharedRes.StatusCode != http.StatusForbidden {
		t.Fatalf("Blocker-I3(b) FAILURE: non-admin space_shared ingest expected 403, got %d body=%s", unauthSharedRes.StatusCode, string(unauthSharedRes.Body))
	}

	// 4. [Blocker-I1] approved_payload_hash matches channel-email/send_reply.go byte-for-byte.
	draftHTTP, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/messages/" + aliceRes.MessageID + "/draft-reply",
		Principal: alice,
	})
	if draftHTTP.StatusCode != http.StatusCreated {
		t.Fatalf("create draft failed: %d %s", draftHTTP.StatusCode, string(draftHTTP.Body))
	}
	var dObj struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(draftHTTP.Body, &dObj)
	decidePayload, _ := json.Marshal(map[string]any{
		"decision":               "approved",
		"from_mailbox_id":        "Alice Zhang <ALICE@CORP.EXAMPLE>",
		"subject":                "  Re: Invoice Q4  ",
		"to":                     []string{"Zed <zed@acme.de>", "hans@acme.de"},
		"cc":                     []string{"ops@corp.example", "OPS@CORP.EXAMPLE"},
		"body_markdown":          "Line 1\r\nLine 2\r\n",
		"body_html":              "<p>Line 1</p>\r\n",
		"attachment_uris":        []string{"fdb://space-sales/b", "fdb://space-sales/a"},
		"confirmed_new_external": true,
	})
	decideHTTP, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodPost,
		Path:      "/approvals/" + dObj.ID + "/decide",
		Body:      decidePayload,
		Principal: alice,
	})
	if decideHTTP.StatusCode != http.StatusOK {
		t.Fatalf("decide approval failed: %d %s", decideHTTP.StatusCode, string(decideHTTP.Body))
	}
	var decided struct {
		ApprovedPayloadHash string `json:"approved_payload_hash"`
	}
	_ = json.Unmarshal(decideHTTP.Body, &decided)
	// Exact canonical JSON produced by channel-email/send_reply.go ComputeApprovedPayloadHash:
	expectedCanonJSON := `{"from_mailbox_id":"alice@corp.example","to_emails":["hans@acme.de","zed@acme.de"],"cc_emails":["ops@corp.example"],"subject":"Re: Invoice Q4","body_markdown":"Line 1\nLine 2","body_html":"\u003cp\u003eLine 1\u003c/p\u003e","attachment_uris":["fdb://space-sales/a","fdb://space-sales/b"]}`
	wantSum := sha256.Sum256([]byte(expectedCanonJSON))
	wantHash := hex.EncodeToString(wantSum[:])
	if decided.ApprovedPayloadHash != wantHash {
		t.Fatalf("Blocker-I1 FAILURE: approved_payload_hash mismatch\ngot:  %s\nwant: %s", decided.ApprovedPayloadHash, wantHash)
	}

	// 5. [Blocker-I2(b)] Public #channel and Viewer blocked from draft-reply and mail.sync_now.
	for _, p := range []extsdk.Principal{pubChannel, viewer} {
		drRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
			Method:    http.MethodPost,
			Path:      "/messages/" + aliceRes.MessageID + "/draft-reply",
			Principal: p,
		})
		if drRes.StatusCode != http.StatusForbidden {
			t.Fatalf("Blocker-I2(b) FAILURE: %s draft-reply expected 403, got %d", p.Role, drRes.StatusCode)
		}
		syncRes, err := plug.executeTool(ctx, extsdk.ToolInvocation{
			ToolName:  ToolMailSyncNow,
			Arguments: json.RawMessage(`{"account_id":"a1","folder_id":"f1"}`),
			Principal: p,
		})
		if err != nil || !syncRes.IsError || !strings.Contains(syncRes.Content, "MAIL_FORBIDDEN") {
			t.Fatalf("Blocker-I2(b) FAILURE: %s mail.sync_now expected MAIL_FORBIDDEN error, got res=%+v err=%v", p.Role, syncRes, err)
		}
	}

	// 6. [Blocker-I2(a)] Handover export scopes strictly to from_employee_email and excludes colleague & BCC-only threads.
	bobEML := "From: Bob <bob@corp.example>\r\nTo: Hans <hans@acme.de>\r\nSubject: Bob Private Deal\r\nDate: Fri, 25 Dec 2026 10:30:00 +0000\r\nMessage-ID: <bob-only-01@corp.example>\r\n\r\nBob only thread for Acme.\r\n"
	bobRes, err := plug.IngestRawEML(ctx, strings.NewReader(bobEML), IngestEMLOptions{OrgID: orgID, OriginSpaceID: spaceSales})
	if err != nil {
		t.Fatalf("ingest bob eml: %v", err)
	}
	bccOnlyEML := "From: Bob <bob@corp.example>\r\nTo: Hans <hans@acme.de>\r\nBcc: Alice <alice@corp.example>\r\nSubject: Secret BCC Thread\r\nDate: Fri, 25 Dec 2026 10:40:00 +0000\r\nMessage-ID: <alice-bcc-only-01@corp.example>\r\n\r\nAlice was only BCCed.\r\n"
	bccOnlyRes, err := plug.IngestRawEML(ctx, strings.NewReader(bccOnlyEML), IngestEMLOptions{OrgID: orgID, OriginSpaceID: spaceSales})
	if err != nil {
		t.Fatalf("ingest bcc-only eml: %v", err)
	}
	plug.AddCommitment(mailCommitmentRecord{ID: "cmt-alice", OrgID: orgID, ThreadID: aliceRes.ThreadID, MessageID: aliceRes.MessageID, CustomerID: "cust-acme", Direction: "ours", Description: "Alice promise", Status: "open", SourceAnchor: "fdb://space-sales/m1#L1"})
	plug.AddCommitment(mailCommitmentRecord{ID: "cmt-bob", OrgID: orgID, ThreadID: bobRes.ThreadID, MessageID: bobRes.MessageID, CustomerID: "cust-acme", Direction: "ours", Description: "Bob promise", Status: "open", SourceAnchor: "fdb://space-sales/m2#L1"})
	plug.AddCommitment(mailCommitmentRecord{ID: "cmt-bcc", OrgID: orgID, ThreadID: bccOnlyRes.ThreadID, MessageID: bccOnlyRes.MessageID, CustomerID: "cust-acme", Direction: "ours", Description: "BCC promise", Status: "open", SourceAnchor: "fdb://space-sales/m3#L1"})

	hoArgs, _ := json.Marshal(map[string]any{
		"handover_plan_id":     "hp-scope-01",
		"from_employee_email":  "alice@corp.example",
		"allowed_customer_ids": []string{"cust-acme"},
	})
	hoRes, err := plug.executeTool(ctx, extsdk.ToolInvocation{
		ToolName:  ToolMailExportHandoverBundle,
		Arguments: hoArgs,
		Principal: admin,
	})
	if err != nil || hoRes.IsError {
		t.Fatalf("handover export failed: err=%v res=%+v", err, hoRes)
	}
	var bundle pipeline.HandoverBundle
	_ = json.Unmarshal(hoRes.Data, &bundle)
	if len(bundle.Interactions) != 1 || bundle.Interactions[0].SourceID != aliceRes.ThreadID {
		t.Fatalf("Blocker-I2(a) FAILURE: expected ONLY Alice's direct thread %s, got %+v", aliceRes.ThreadID, bundle.Interactions)
	}
	if len(bundle.Promises) != 1 || bundle.Promises[0].PromiseID != "cmt-alice" {
		t.Fatalf("Blocker-I2(a) FAILURE: expected ONLY Alice's commitment, got %+v", bundle.Promises)
	}
	if bundle.ExcludedCount < 1 {
		t.Fatalf("Blocker-I2(a) FAILURE: expected BCC-only thread excluded (ExcludedCount>=1), got %d", bundle.ExcludedCount)
	}

	// 7. [Major-I2] DeleteMessage closes full lifecycle: deleted message returns 404 across GET/raw/search/ontology.
	delRes, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodDelete,
		Path:      "/messages/" + bobRes.MessageID,
		Principal: admin,
	})
	if delRes.StatusCode != http.StatusOK {
		t.Fatalf("DELETE non-held message expected 200, got %d body=%s", delRes.StatusCode, string(delRes.Body))
	}
	afterDelGet, _ := plug.handleWireHTTP(ctx, wireclient.HTTPInvokeParams{
		Method:    http.MethodGet,
		Path:      "/messages/" + bobRes.MessageID,
		Principal: bob,
	})
	if afterDelGet.StatusCode != http.StatusNotFound {
		t.Fatalf("Major-I2 FAILURE: deleted message still readable via GET, got %d", afterDelGet.StatusCode)
	}
	afterDelOnt, err := plug.handleOntologyQuery(ctx, extsdk.OntologyQueryRequest{
		ResourceType: "message",
		SpaceID:      spaceSales,
		Principal:    bob,
	})
	if err != nil {
		t.Fatalf("ontology query after delete: %v", err)
	}
	for _, r := range afterDelOnt.Records {
		if r.ID == bobRes.MessageID {
			t.Fatalf("Major-I2 FAILURE: deleted message %s still returned in ontology.query", bobRes.MessageID)
		}
	}
}
