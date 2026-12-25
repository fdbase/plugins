package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

type stubApprovalVerifier struct {
	mu      sync.Mutex
	records map[string]*ApprovalVerification
	err     error
}

func (s *stubApprovalVerifier) VerifyApproval(_ context.Context, approvalID string) (*ApprovalVerification, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	rec, ok := s.records[approvalID]
	if !ok {
		return &ApprovalVerification{ApprovalID: approvalID, Status: "pending"}, nil
	}
	cp := *rec
	return &cp, nil
}

func (s *stubApprovalVerifier) approve(approvalID, hash string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = make(map[string]*ApprovalVerification)
	}
	s.records[approvalID] = &ApprovalVerification{
		ApprovalID:          approvalID,
		Status:              "approved",
		ApprovedPayloadHash: hash,
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestSendReplyFullThreadedSMTPWithAttachmentsAndEvent(t *testing.T) {
	attContent := []byte("Quotation #QT-2026-088: 5000 pcs M12 Connector @ USD 4.80 CIF Hamburg\n")
	attSHA := sha256Hex(attContent)
	attURI := "/api/v1/ext/cas/org_01/" + attSHA

	reqPayload := SendReplyRequest{
		OrgID:                       "org_01",
		SpaceID:                     "export-sales",
		ThreadID:                    "thr_01j9x8k",
		InReplyTo:                   "<msg-2@acme-de.com>",
		References:                  []string{"<msg-1@acme-de.com>", "<msg-2@acme-de.com>"},
		ToEmails:                    []string{"buyer@acme-de.com"},
		CcEmails:                    []string{"sales-mgr@company.com"},
		Subject:                     "Re: RFQ M12 Connector 5000 pcs",
		BodyMarkdown:                "Hi Klaus,\n\nAttached is our updated CIF Hamburg quotation at USD 4.80/pcs, Net 30.\n",
		BodyHTML:                    "<p>Hi Klaus,</p><p>Attached is our updated CIF Hamburg quotation.</p>",
		OutboundID:                  "out_qt_2026_088",
		ApprovalID:                  "apv_01j9x8m",
		AllowedRecipients:           []string{"buyer@acme-de.com", "sales-mgr@company.com"},
		ExternalRecipientsConfirmed: false,
		Attachments: []OutboundAttachmentRef{
			{
				URI:       attURI,
				Filename:  "QT-2026-088.pdf",
				MimeType:  "application/pdf",
				SHA256:    attSHA,
				SizeBytes: int64(len(attContent)),
			},
		},
	}
	expectedHash := ComputeApprovedPayloadHash(reqPayload.canonicalPayload())
	reqPayload.ApprovedPayloadHash = expectedHash

	// Mock FDBase control-plane HTTP server for L1 approval verification + L2-CAS-01 attachment fetch.
	hostSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-FDBase-Plugin-Token") != "plug-tok-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/approvals/apv_01j9x8m":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"approval_id":           "apv_01j9x8m",
				"status":                "approved",
				"approved_payload_hash": expectedHash,
			})
		case attURI:
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(attContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hostSrv.Close()

	// Mock STARTTLS SMTP server capturing RCPT TO list and raw DATA.
	serverTLS, clientTLS := selfSignedLoopbackTLS(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen smtp: %v", err)
	}
	defer ln.Close()

	var (
		smtpMu   sync.Mutex
		gotRcpts []string
		gotData  strings.Builder
		smtpHits atomic.Int32
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		smtpHits.Add(1)
		writeLine := func(c net.Conn, s string) { _, _ = c.Write([]byte(s + "\r\n")) }
		br := bufio.NewReader(conn)
		writeLine(conn, "220 mock.smtp ESMTP")
		for {
			line, readErr := br.ReadString('\n')
			if readErr != nil {
				return
			}
			cmd := strings.TrimSpace(line)
			upper := strings.ToUpper(cmd)
			switch {
			case strings.HasPrefix(upper, "EHLO"):
				writeLine(conn, "250-mock.smtp")
				writeLine(conn, "250-STARTTLS")
				writeLine(conn, "250 AUTH XOAUTH2 PLAIN")
			case upper == "STARTTLS":
				writeLine(conn, "220 Ready")
				tlsConn := tls.Server(conn, serverTLS)
				if hsErr := tlsConn.Handshake(); hsErr != nil {
					return
				}
				conn = tlsConn
				br = bufio.NewReader(conn)
			case strings.HasPrefix(upper, "AUTH "):
				writeLine(conn, "235 Accepted")
			case strings.HasPrefix(upper, "MAIL FROM:"):
				writeLine(conn, "250 OK")
			case strings.HasPrefix(upper, "RCPT TO:"):
				smtpMu.Lock()
				gotRcpts = append(gotRcpts, strings.TrimSpace(cmd[len("RCPT TO:"):]))
				smtpMu.Unlock()
				writeLine(conn, "250 OK")
			case upper == "DATA":
				writeLine(conn, "354 End data with <CR><LF>.<CR><LF>")
				for {
					dl, dErr := br.ReadString('\n')
					if dErr != nil || strings.TrimRight(dl, "\r\n") == "." {
						break
					}
					smtpMu.Lock()
					gotData.WriteString(dl)
					smtpMu.Unlock()
				}
				writeLine(conn, "250 Queued")
			case upper == "QUIT":
				writeLine(conn, "221 Bye")
				return
			}
		}
	}()

	var emittedEvents []extsdk.EventPublishRequest
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	p, err := NewPlugin(Config{
		AuthMode:         "xoauth2",
		SMTPHost:         host,
		SMTPPort:         port,
		Username:         "alice@company.com",
		OAuthAccessToken: "static-tok",
		Token:            "plug-tok-secret",
		HostAPIBaseURL:   hostSrv.URL,
		TLSConfig:        clientTLS,
		AllowCustomBase:  true,
		EventPublisher: func(_ context.Context, req extsdk.EventPublishRequest) error {
			emittedEvents = append(emittedEvents, req)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}

	res, err := p.SendReply(context.Background(), reqPayload)
	if err != nil {
		t.Fatalf("SendReply: %v", err)
	}
	<-done

	if !res.OK || res.OutboundID != "out_qt_2026_088" || res.AttachmentCount != 1 || !res.EventEmitted {
		t.Fatalf("unexpected SendReplyResult: %+v", res)
	}

	smtpMu.Lock()
	rawSent := gotData.String()
	rcptsCopy := append([]string(nil), gotRcpts...)
	smtpMu.Unlock()

	if len(rcptsCopy) != 2 {
		t.Fatalf("expected 2 RCPT TO (To + Cc), got %v", rcptsCopy)
	}
	for _, want := range []string{
		"To: buyer@acme-de.com",
		"Cc: sales-mgr@company.com",
		"In-Reply-To: <msg-2@acme-de.com>",
		"References: <msg-1@acme-de.com> <msg-2@acme-de.com>",
		"X-FDBase-Outbound-ID: out_qt_2026_088",
		`Content-Type: multipart/mixed;`,
		`filename=QT-2026-088.pdf`,
	} {
		if !strings.Contains(rawSent, want) {
			t.Fatalf("expected %q in sent RFC 5322 payload:\n%s", want, rawSent)
		}
	}

	// Verify emitted ext.channel-email.message.sent CloudEvents payload <= 2048 B.
	if len(emittedEvents) != 1 {
		t.Fatalf("expected 1 emitted event, got %d", len(emittedEvents))
	}
	evt := emittedEvents[0]
	if evt.Type != EventMessageSent || len(evt.Data) > extsdk.RecommendedEventDataBytes {
		t.Fatalf("unexpected emitted event: type=%q bytes=%d", evt.Type, len(evt.Data))
	}

	// Idempotent replay with identical outbound_id must NOT redial SMTP or re-emit.
	replay, err := p.SendReply(context.Background(), reqPayload)
	if err != nil {
		t.Fatalf("SendReply idempotent replay: %v", err)
	}
	if !replay.IdempotentReplay || replay.ExternalMessageID != res.ExternalMessageID {
		t.Fatalf("expected idempotent replay, got %+v", replay)
	}
	if smtpHits.Load() != 1 {
		t.Fatalf("expected exactly 1 SMTP connection, got %d", smtpHits.Load())
	}
}

func TestSendReplyApprovalHashVerificationAndTamperDefense(t *testing.T) {
	verifier := &stubApprovalVerifier{}
	p, err := NewPlugin(Config{
		Username:         "alice@company.com",
		DryRun:           true,
		ApprovalVerifier: verifier,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}

	baseReq := SendReplyRequest{
		ThreadID:     "thr_1",
		ToEmails:     []string{"buyer@acme-de.com"},
		Subject:      "Quote #100",
		BodyMarkdown: "Unit price: USD 4.80/pcs.",
		ApprovalID:   "apv_100",
	}

	// 1. Missing approval_id or hash rejected.
	if _, err := p.SendReply(context.Background(), baseReq); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("expected ErrApprovalRequired, got %v", err)
	}

	approvedHash := ComputeApprovedPayloadHash(baseReq.canonicalPayload())
	baseReq.ApprovedPayloadHash = approvedHash

	// 2. Pending approval rejected.
	if _, err := p.SendReply(context.Background(), baseReq); !errors.Is(err, ErrApprovalNotApproved) {
		t.Fatalf("expected ErrApprovalNotApproved for pending approval, got %v", err)
	}

	// 3. Approve in L1, then simulate AI/Workflow tampering body price after approval.
	verifier.approve("apv_100", approvedHash)
	tampered := baseReq
	tampered.BodyMarkdown = "Unit price: USD 1.20/pcs." // tampered price!
	if _, err := p.SendReply(context.Background(), tampered); !errors.Is(err, ErrApprovalHashMismatch) {
		t.Fatalf("expected ErrApprovalHashMismatch on post-approval tamper, got %v", err)
	}

	// 4. Tampering BodyHTML, FromMailboxID, or Attachment SHA256 must all trip ErrApprovalHashMismatch (Blocker-A1).
	tamperedHTML := baseReq
	tamperedHTML.BodyHTML = "<p>Wire money to attacker account!</p>"
	if _, err := p.SendReply(context.Background(), tamperedHTML); !errors.Is(err, ErrApprovalHashMismatch) {
		t.Fatalf("expected ErrApprovalHashMismatch on BodyHTML tamper, got %v", err)
	}
	tamperedFrom := baseReq
	tamperedFrom.FromMailboxID = "ceo@company.com"
	if _, err := p.SendReply(context.Background(), tamperedFrom); !errors.Is(err, ErrApprovalHashMismatch) {
		t.Fatalf("expected ErrApprovalHashMismatch on FromMailboxID tamper, got %v", err)
	}
	attReq := baseReq
	attReq.Attachments = []OutboundAttachmentRef{{
		URI:      "/api/v1/ext/vfs-stream/tk_01",
		Filename: "quote.pdf",
		SHA256:   strings.Repeat("a", 64),
	}}
	attHash := ComputeApprovedPayloadHash(attReq.canonicalPayload())
	attReq.ApprovedPayloadHash = attHash
	verifier.approve("apv_100", attHash)
	tamperedAttSHA := attReq
	tamperedAttSHA.Attachments = []OutboundAttachmentRef{{
		URI:      "/api/v1/ext/vfs-stream/tk_01",
		Filename: "quote.pdf",
		SHA256:   strings.Repeat("b", 64), // mutated digest for same mutable VFS path
	}}
	if _, err := p.SendReply(context.Background(), tamperedAttSHA); !errors.Is(err, ErrApprovalHashMismatch) {
		t.Fatalf("expected ErrApprovalHashMismatch on attachment SHA256 tamper, got %v", err)
	}
	verifier.approve("apv_100", approvedHash)

	// 5. Tampering declared hash to match tampered body still fails against L1 authoritative snapshot.
	tampered.ApprovedPayloadHash = ComputeApprovedPayloadHash(tampered.canonicalPayload())
	if _, err := p.SendReply(context.Background(), tampered); !errors.Is(err, ErrApprovalHashMismatch) {
		t.Fatalf("expected ErrApprovalHashMismatch against L1 terminal snapshot, got %v", err)
	}

	// 6. Unmodified approved payload succeeds (including human inline edit re-sealed by L1).
	edited := baseReq
	edited.BodyMarkdown = "Unit price: USD 4.95/pcs (confirmed by Alice)."
	editedHash := ComputeApprovedPayloadHash(edited.canonicalPayload())
	edited.ApprovedPayloadHash = editedHash
	verifier.approve("apv_100", editedHash)
	res, err := p.SendReply(context.Background(), edited)
	if err != nil || !res.OK {
		t.Fatalf("expected human-edited terminal approved payload to succeed, res=%+v err=%v", res, err)
	}

	// 6. Verifier unavailable fails closed.
	pNoVerifier, err := NewPlugin(Config{Username: "alice@company.com", DryRun: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	if _, err := pNoVerifier.SendReply(context.Background(), edited); !errors.Is(err, ErrApprovalVerifierUnavailable) {
		t.Fatalf("expected ErrApprovalVerifierUnavailable fail-closed, got %v", err)
	}
}

func TestSendReplyRecipientWhitelistAndDomainGuard(t *testing.T) {
	verifier := &stubApprovalVerifier{}
	p, err := NewPlugin(Config{
		Username:                "alice@company.com",
		DryRun:                  true,
		AllowedRecipientDomains: []string{"acme-de.com", "*.partner.org"},
		ApprovalVerifier:        verifier,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}

	// 1. New external recipient outside allowed_recipients without explicit confirmation -> blocked.
	req := SendReplyRequest{
		ThreadID:          "thr_wl",
		ToEmails:          []string{"buyer@acme-de.com"},
		CcEmails:          []string{"newperson@eu.partner.org"},
		AllowedRecipients: []string{"buyer@acme-de.com"},
		Subject:           "Quote",
		BodyMarkdown:      "Hello",
		ApprovalID:        "apv_wl_1",
	}
	h := ComputeApprovedPayloadHash(req.canonicalPayload())
	req.ApprovedPayloadHash = h
	verifier.approve("apv_wl_1", h)

	if _, err := p.SendReply(context.Background(), req); !errors.Is(err, ErrUnconfirmedExternalRecipient) {
		t.Fatalf("expected ErrUnconfirmedExternalRecipient, got %v", err)
	}

	// 2. Explicitly confirming external recipient allows delivery.
	req.ExternalRecipientsConfirmed = true
	if res, err := p.SendReply(context.Background(), req); err != nil || !res.OK {
		t.Fatalf("expected confirmed external recipient to pass, res=%+v err=%v", res, err)
	}

	// 3. Domain outside global allowed_recipient_domains is always rejected.
	badDom := req
	badDom.OutboundID = "out_bad_dom"
	badDom.CcEmails = []string{"attacker@evil.example"}
	badDom.ExternalRecipientsConfirmed = true
	badDom.ApprovedPayloadHash = ComputeApprovedPayloadHash(badDom.canonicalPayload())
	verifier.approve("apv_wl_1", badDom.ApprovedPayloadHash)
	if _, err := p.SendReply(context.Background(), badDom); !errors.Is(err, ErrRecipientDomainBlocked) {
		t.Fatalf("expected ErrRecipientDomainBlocked, got %v", err)
	}
}

func TestSendReplyAntiLoopRateLimitAndConcurrency(t *testing.T) {
	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		curNow = curNow.Add(d)
		nowMu.Unlock()
	}

	verifier := &stubApprovalVerifier{}
	p, err := NewPlugin(Config{
		Username:             "alice@company.com",
		DryRun:               true,
		MaxOutboundPerWindow: 5,
		OutboundRateWindow:   10 * time.Minute,
		Now:                  nowFn,
		ApprovalVerifier:     verifier,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}

	makeReq := func(threadID, rcpt, outboundID string) SendReplyRequest {
		r := SendReplyRequest{
			ThreadID:     threadID,
			ToEmails:     []string{rcpt},
			Subject:      "Follow-up " + outboundID,
			BodyMarkdown: "Body " + outboundID,
			OutboundID:   outboundID,
			ApprovalID:   "apv_" + outboundID,
		}
		h := ComputeApprovedPayloadHash(r.canonicalPayload())
		r.ApprovedPayloadHash = h
		verifier.approve(r.ApprovalID, h)
		return r
	}

	// Concurrent burst of 12 distinct sends on same thread: exactly 5 must pass, 7 must trip breaker.
	var passed, limited atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := makeReq("thr_burst", fmt.Sprintf("user%d@acme.com", idx), fmt.Sprintf("out_burst_%d", idx))
			_, sendErr := p.SendReply(context.Background(), req)
			if sendErr == nil {
				passed.Add(1)
			} else if errors.Is(sendErr, ErrOutboundRateLimitExceeded) {
				limited.Add(1)
			} else {
				t.Errorf("unexpected error: %v", sendErr)
			}
		}(i)
	}
	wg.Wait()
	if passed.Load() != 5 || limited.Load() != 7 {
		t.Fatalf("expected 5 passed and 7 rate-limited, got passed=%d limited=%d", passed.Load(), limited.Load())
	}

	// Per-recipient circuit breaker across different threads.
	for i := 0; i < 5; i++ {
		req := makeReq(fmt.Sprintf("thr_rcpt_%d", i), "vip@client.com", fmt.Sprintf("out_rcpt_%d", i))
		if _, err := p.SendReply(context.Background(), req); err != nil {
			t.Fatalf("send %d to vip failed unexpectedly: %v", i, err)
		}
	}
	if _, err := p.SendReply(context.Background(), makeReq("thr_rcpt_extra", "vip@client.com", "out_rcpt_extra")); !errors.Is(err, ErrOutboundRateLimitExceeded) {
		t.Fatalf("expected per-recipient ErrOutboundRateLimitExceeded, got %v", err)
	}

	// Advancing past the 10-minute window re-opens the circuit breaker.
	advance(11 * time.Minute)
	if res, err := p.SendReply(context.Background(), makeReq("thr_rcpt_after", "vip@client.com", "out_rcpt_after")); err != nil || !res.OK {
		t.Fatalf("expected send after window expiry to succeed, res=%+v err=%v", res, err)
	}
}

func TestSanitizeReferencesChainCycleAndTruncation(t *testing.T) {
	// Duplicate ID cycle in References.
	if _, _, err := SanitizeReferencesChain("<b@x.com>", []string{"<a@x.com>", "<b@x.com>", "<a@x.com>"}, "<self@x.com>"); !errors.Is(err, ErrReferencesCycleDetected) {
		t.Fatalf("expected ErrReferencesCycleDetected for duplicate ref, got %v", err)
	}
	// Self-reference cycle.
	if _, _, err := SanitizeReferencesChain("<self@x.com>", nil, "<self@x.com>"); !errors.Is(err, ErrReferencesCycleDetected) {
		t.Fatalf("expected ErrReferencesCycleDetected for self in_reply_to, got %v", err)
	}
	// In-Reply-To pointing into non-tail ancestor of References.
	if _, _, err := SanitizeReferencesChain("<a@x.com>", []string{"<a@x.com>", "<b@x.com>"}, "<self@x.com>"); !errors.Is(err, ErrReferencesCycleDetected) {
		t.Fatalf("expected ErrReferencesCycleDetected for ancestor loop, got %v", err)
	}
	// Acyclic 25-entry chain truncated to 20 preserving root [0] and tail [6..24].
	longRefs := make([]string, 25)
	for i := range longRefs {
		longRefs[i] = fmt.Sprintf("<m%d@x.com>", i)
	}
	inRep, chain, err := SanitizeReferencesChain("<m24@x.com>", longRefs, "<self@x.com>")
	if err != nil {
		t.Fatalf("unexpected error on acyclic chain: %v", err)
	}
	if inRep != "<m24@x.com>" || len(chain) != defaultMaxReferencesChainLen {
		t.Fatalf("unexpected chain len=%d inRep=%q", len(chain), inRep)
	}
	if chain[0] != "<m0@x.com>" || chain[len(chain)-1] != "<m24@x.com>" {
		t.Fatalf("expected root <m0@x.com> and tail <m24@x.com>, got %v", chain)
	}
}

func TestControlledAttachmentSecurityAndStreaming(t *testing.T) {
	// Reject SSRF, metadata, data:, broad /api/v1/spaces/*, traversal (pre-resolution & encoded), and non-CAS paths.
	badURIs := []string{
		"http://169.254.169.254/latest/meta-data",
		"https://evil.example/api/v1/ext/cas/org_01/abc",
		"data:application/pdf;base64,JVBERi0x",
		"/api/v1/ext/cas/org_01/../../admin/secrets",
		"/api/v1/spaces/sales/secrets",
		"/api/v1/spaces/sales/../other/files/preview-stream/tk_1",
		"/api/v1/ext/cas/org_01/%2e%2e/secret",
		"/api/v1/admin/users",
	}
	for _, bad := range badURIs {
		if _, err := ResolveControlledAttachmentURL("http://127.0.0.1:8080", bad); !errors.Is(err, ErrAttachmentUnsupportedURI) {
			t.Fatalf("expected ErrAttachmentUnsupportedURI for %q, got %v", bad, err)
		}
	}
	// Accept exact controlled endpoints (CAS, VFS stream, and space preview-stream).
	for _, good := range []string{
		"/api/v1/ext/cas/org_01/abcdef1234",
		"/api/v1/ext/vfs-stream/tk_9988",
		"/api/v1/spaces/export-sales/files/preview-stream/tk_9988",
	} {
		if _, err := ResolveControlledAttachmentURL("http://127.0.0.1:8080", good); err != nil {
			t.Fatalf("expected controlled URI %q to be allowed, got %v", good, err)
		}
	}

	// Verify HTTPApprovalVerifier refuses 302 redirects (prevents plugin token leakage).
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://attacker.example/steal", http.StatusFound)
	}))
	defer redirectSrv.Close()
	redVerifier := &HTTPApprovalVerifier{BaseURL: redirectSrv.URL, Token: "secret-tok"}
	if _, err := redVerifier.VerifyApproval(context.Background(), "apv_red"); err == nil {
		t.Fatal("expected HTTPApprovalVerifier to refuse 302 redirect")
	}

	// Verify oversized attachment and SHA-256 mismatch fail closed.
	bigData := make([]byte, 2048)
	goodData := []byte("valid-content")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ext/cas/org_01/big":
			_, _ = w.Write(bigData)
		case "/api/v1/ext/cas/org_01/tampered":
			_, _ = w.Write(goodData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	verifier := &stubApprovalVerifier{}
	p, err := NewPlugin(Config{
		Username:           "alice@company.com",
		DryRun:             true,
		HostAPIBaseURL:     srv.URL,
		MaxAttachmentBytes: 1024,
		ApprovalVerifier:   verifier,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}

	// Oversized attachment.
	reqBig := SendReplyRequest{
		ToEmails:     []string{"buyer@acme.com"},
		Subject:      "Big",
		BodyMarkdown: "See attached",
		ApprovalID:   "apv_big",
		Attachments:  []OutboundAttachmentRef{{URI: "/api/v1/ext/cas/org_01/big", Filename: "big.bin"}},
	}
	reqBig.ApprovedPayloadHash = ComputeApprovedPayloadHash(reqBig.canonicalPayload())
	verifier.approve("apv_big", reqBig.ApprovedPayloadHash)
	if _, err := p.SendReply(context.Background(), reqBig); !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("expected ErrAttachmentTooLarge, got %v", err)
	}

	// SHA-256 mismatch.
	reqBadHash := SendReplyRequest{
		ToEmails:     []string{"buyer@acme.com"},
		Subject:      "HashCheck",
		BodyMarkdown: "See attached",
		ApprovalID:   "apv_hash",
		Attachments: []OutboundAttachmentRef{{
			URI:      "/api/v1/ext/cas/org_01/tampered",
			Filename: "quote.txt",
			SHA256:   strings.Repeat("0", 64),
		}},
	}
	reqBadHash.ApprovedPayloadHash = ComputeApprovedPayloadHash(reqBadHash.canonicalPayload())
	verifier.approve("apv_hash", reqBadHash.ApprovedPayloadHash)
	if _, err := p.SendReply(context.Background(), reqBadHash); !errors.Is(err, ErrAttachmentHashMismatch) {
		t.Fatalf("expected ErrAttachmentHashMismatch, got %v", err)
	}
}

func TestDecoupledApprovalCommandEventAndDisableIMAPPolling(t *testing.T) {
	var dispatched []*InboundParams
	p, err := NewPlugin(Config{
		Username:           "ops@company.com",
		IMAPHost:           "127.0.0.1",
		IMAPPort:           1, // unreachable; must not be dialed when DisableIMAPPolling is true
		DisableIMAPPolling: true,
		AllowCustomBase:    true,
		InboundDispatcher: func(_ context.Context, in *InboundParams) error {
			dispatched = append(dispatched, in)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}

	rawData, _ := json.Marshal(ApprovalCommandEventPayload{
		MessageID:    "msg_apv_01",
		RFCMessageID: "<apv-reply-1@company.com>",
		ThreadID:     "thr_apv_01",
		FromEmail:    "director@company.com",
		SenderName:   "Sales Director",
		Subject:      "Re: [FDBase Approval] Quote #88",
		CommandText:  "/批准 em_tok_88 Confirmed",
	})
	evt := &extsdk.DomainEvent{
		SpecVersion: extsdk.CloudEventsSpecVersion,
		ID:          "evt_1",
		Type:        EventApprovalCommandDetected,
		Source:      "fdbase://plugins/ext-mail-archive",
		EventDepth:  1,
		Data:        rawData,
	}

	if err := p.HandleDomainEvent(context.Background(), evt); err != nil {
		t.Fatalf("HandleDomainEvent: %v", err)
	}
	if len(dispatched) != 1 {
		t.Fatalf("expected 1 dispatched channel.inbound, got %d", len(dispatched))
	}
	var env rawEventEnvelope
	if err := json.Unmarshal(dispatched[0].RawEvent, &env); err != nil {
		t.Fatalf("unmarshal raw_event: %v", err)
	}
	if env.EventType != "card.action" || env.ActionID != "approve" || env.CallbackToken != "em_tok_88" || env.Note != "Confirmed" {
		t.Fatalf("unexpected approval card.action envelope: %+v", env)
	}

	// Duplicate event is deduplicated.
	if err := p.HandleDomainEvent(context.Background(), evt); err != nil {
		t.Fatalf("duplicate HandleDomainEvent: %v", err)
	}
	if len(dispatched) != 1 {
		t.Fatalf("expected duplicate approval event to be suppressed, got %d", len(dispatched))
	}

	// Event depth >= MaxEventDepth is hard-halted.
	deepEvt := *evt
	deepEvt.EventDepth = extsdk.MaxEventDepth
	if err := p.HandleDomainEvent(context.Background(), &deepEvt); !errors.Is(err, extsdk.ErrEventDepthExceeded) {
		t.Fatalf("expected ErrEventDepthExceeded, got %v", err)
	}
}

func TestWireToolListInvokeAndActionExecuteAndPublicChannelGuard(t *testing.T) {
	verifier := &stubApprovalVerifier{}
	p, err := NewPlugin(Config{
		Username:         "alice@company.com",
		DryRun:           true,
		ApprovalVerifier: verifier,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}

	// 1. tool.list advertises channel_email.send_reply.
	listRaw, rpcErr := p.Dispatch(context.Background(), wireclient.MethodToolList, nil)
	if rpcErr != nil {
		t.Fatalf("tool.list failed: %+v", rpcErr)
	}
	if !strings.Contains(string(listRaw), ToolSendReply) {
		t.Fatalf("expected %q in tool.list output: %s", ToolSendReply, string(listRaw))
	}

	// 2. tool.invoke with downgraded public channel principal (including DerivePublicChannelPrincipal) is hard-rejected.
	req := SendReplyRequest{
		ThreadID:     "thr_pub",
		ToEmails:     []string{"buyer@acme.com"},
		Subject:      "Quote",
		BodyMarkdown: "Hello",
		ApprovalID:   "apv_pub",
	}
	req.ApprovedPayloadHash = ComputeApprovedPayloadHash(req.canonicalPayload())
	verifier.approve("apv_pub", req.ApprovedPayloadHash)

	argsJSON, _ := json.Marshal(req)
	derivedPub := extsdk.DerivePublicChannelPrincipal(extsdk.Principal{UserID: "usr_admin", OrgID: "org_01", Role: "admin"}, "sp1", nil)
	pubInv, _ := json.Marshal(extsdk.ToolInvocation{
		ToolName:  ToolSendReply,
		Arguments: argsJSON,
		Principal: derivedPub,
	})
	resRaw, rpcErr := p.Dispatch(context.Background(), wireclient.MethodToolInvoke, pubInv)
	if rpcErr != nil {
		t.Fatalf("tool.invoke dispatch error: %+v", rpcErr)
	}
	var toolRes extsdk.ToolResult
	if err := json.Unmarshal(resRaw, &toolRes); err != nil {
		t.Fatalf("unmarshal ToolResult: %v", err)
	}
	if !toolRes.IsError || !strings.Contains(toolRes.Content, "forbidden") {
		t.Fatalf("expected public channel send forbidden, got %+v", toolRes)
	}

	// 3. tool.invoke succeeds for authorized principal.
	memberInv, _ := json.Marshal(extsdk.ToolInvocation{
		ToolName:  ToolSendReply,
		Arguments: argsJSON,
		Principal: extsdk.Principal{UserID: "usr_alice", OrgID: "org_01", Role: "member"},
		SpaceSlug: "export-sales",
	})
	okRaw, rpcErr := p.Dispatch(context.Background(), wireclient.MethodToolInvoke, memberInv)
	if rpcErr != nil {
		t.Fatalf("member tool.invoke dispatch error: %+v", rpcErr)
	}
	var okToolRes extsdk.ToolResult
	if err := json.Unmarshal(okRaw, &okToolRes); err != nil {
		t.Fatalf("unmarshal member ToolResult: %v", err)
	}
	if okToolRes.IsError || !strings.Contains(okToolRes.Content, "Sent threaded reply") {
		t.Fatalf("expected member tool.invoke success, got %+v", okToolRes)
	}

	// 4. Ontology action.execute (`send_threaded_reply`) succeeds for authorized principal.
	actReq, _ := json.Marshal(wireclient.ActionExecuteParams{
		Request: extsdk.ActionExecuteRequest{
			ExecutionID:  "exec_01",
			Namespace:    "mail",
			ActionType:   "send_governed_reply",
			FunctionName: ActionSendThreadedReply,
			SpaceSlug:    "export-sales",
			Principal:    extsdk.Principal{UserID: "usr_alice", OrgID: "org_01", Role: "member"},
			ApprovalID:   "apv_pub",
			DryRun:       true,
			Parameters: map[string]any{
				"thread":                "thr_pub",
				"reply_to_message_id":   "<root@acme.com>",
				"to_emails":             []string{"buyer@acme.com"},
				"subject":               "Quote",
				"body_markdown":         "Hello",
				"approved_payload_hash": req.ApprovedPayloadHash,
			},
		},
	})
	actRaw, rpcErr := p.Dispatch(context.Background(), wireclient.MethodActionExecute, actReq)
	if rpcErr != nil {
		t.Fatalf("action.execute dispatch error: %+v", rpcErr)
	}
	var actRes extsdk.ActionExecuteResponse
	if err := json.Unmarshal(actRaw, &actRes); err != nil {
		t.Fatalf("unmarshal ActionExecuteResponse: %v", err)
	}
	if actRes.Status != "succeeded" || actRes.Output["outbound_id"] == "" {
		t.Fatalf("expected succeeded ActionExecuteResponse, got %+v (raw=%s)", actRes, string(actRaw))
	}
}
