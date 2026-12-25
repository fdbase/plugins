package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func selfSignedLoopbackTLS(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	pool := x509.NewCertPool()
	parsed, _ := x509.ParseCertificate(der)
	pool.AddCert(parsed)
	return &tls.Config{Certificates: []tls.Certificate{cert}}, &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"}
}

func TestEmailXOAUTH2EncodeDecodeAndTLSRefusal(t *testing.T) {
	enc := EncodeXOAUTH2InitialResponse("bot@acme.com", "ya29.token")
	em, tok, err := DecodeXOAUTH2InitialResponse(enc)
	if err != nil || em != "bot@acme.com" || tok != "ya29.token" {
		t.Fatalf("DecodeXOAUTH2InitialResponse failed: em=%q tok=%q err=%v", em, tok, err)
	}
	if _, _, err := DecodeXOAUTH2InitialResponse("not-valid-base64!!!"); err == nil {
		t.Fatal("expected error for invalid base64")
	}

	auth := NewXOAUTH2SMTPAuth("bot@acme.com", "ya29.token", false)
	if _, _, err := auth.Start(&smtp.ServerInfo{TLS: false}); err == nil {
		t.Fatal("expected refusal of XOAUTH2 over plaintext SMTP")
	}
}

func TestEmailOAuth2RefreshAndSTARTTLSSMTPDelivery(t *testing.T) {
	var tokenCalls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := tokenCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": fmt.Sprintf("ya29.refreshed.%d", n),
			"expires_in":   3600,
			"token_type":   "Bearer",
		})
	}))
	defer oauthSrv.Close()

	serverTLS, clientTLS := selfSignedLoopbackTLS(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen smtp: %v", err)
	}
	defer ln.Close()

	var gotXOAUTH2 string
	var gotData strings.Builder
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		writeLine := func(c net.Conn, s string) { _, _ = c.Write([]byte(s + "\r\n")) }
		br := bufio.NewReader(conn)
		writeLine(conn, "220 mock.smtp ESMTP")
		for {
			line, err := br.ReadString('\n')
			if err != nil {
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
				writeLine(conn, "220 Ready to start TLS")
				tlsConn := tls.Server(conn, serverTLS)
				if err := tlsConn.Handshake(); err != nil {
					return
				}
				conn = tlsConn
				br = bufio.NewReader(conn)
			case strings.HasPrefix(upper, "AUTH XOAUTH2 "):
				gotXOAUTH2 = strings.TrimSpace(cmd[len("AUTH XOAUTH2 "):])
				writeLine(conn, "235 2.7.0 Accepted")
			case strings.HasPrefix(upper, "MAIL FROM:"):
				writeLine(conn, "250 OK")
			case strings.HasPrefix(upper, "RCPT TO:"):
				writeLine(conn, "250 OK")
			case upper == "DATA":
				writeLine(conn, "354 End data with <CR><LF>.<CR><LF>")
				for {
					dl, err := br.ReadString('\n')
					if err != nil || strings.TrimRight(dl, "\r\n") == "." {
						break
					}
					gotData.WriteString(dl)
				}
				writeLine(conn, "250 Queued")
			case upper == "QUIT":
				writeLine(conn, "221 Bye")
				return
			}
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	p, err := NewPlugin(Config{
		ProviderPreset:    "gmail",
		AuthMode:          "xoauth2",
		SMTPHost:          host,
		SMTPPort:          port,
		IMAPHost:          host,
		IMAPPort:          993,
		Username:          "ops@acme.com",
		OAuthEndpointURL:  oauthSrv.URL,
		OAuthClientID:     "client-1",
		OAuthClientSecret: "oauth-secret-xyz",
		OAuthRefreshToken: "refresh-token-xyz",
		PWABaseURL:        "https://app.fdbase.com",
		PWASignSecret:     "pwa-hmac-secret",
		TLSConfig:         clientTLS,
		AllowCustomBase:   true,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}

	res, err := p.Send(context.Background(), OutboundParams{
		Target:  "approver@acme.com",
		ReplyTo: "root-msg-1@acme.com",
		Card: &extsdk.AbstractCardIR{
			CardID:       "apv_77",
			Title:        "PO Approval",
			Summary:      "Approve Purchase Order #77",
			FallbackText: "Approve PO #77",
			Sections:     []extsdk.CardSection{{Heading: "Summary", Fields: map[string]string{"Total": "$12,000"}}},
			Actions: []extsdk.CardAction{
				{ID: "approve", Label: "Approve", Style: "primary", CallbackToken: "em_tok_77"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Send email: %v", err)
	}
	<-done
	if !res.OK || res.ExternalMessageID == "" {
		t.Fatalf("unexpected send result: %+v", res)
	}
	em, tok, err := DecodeXOAUTH2InitialResponse(gotXOAUTH2)
	if err != nil || em != "ops@acme.com" || tok != "ya29.refreshed.1" {
		t.Fatalf("unexpected SMTP XOAUTH2 payload: em=%q tok=%q err=%v", em, tok, err)
	}
	rawSent := gotData.String()
	if !strings.Contains(rawSent, "In-Reply-To: <root-msg-1@acme.com>") || !strings.Contains(rawSent, "/批准 em_tok_77") || !strings.Contains(rawSent, "sig=") {
		t.Fatalf("expected reply headers, approval command, and signed PWA link in sent message:\n%s", rawSent)
	}
}

func TestEmailIMAPPollingMultipartAndApprovalReply(t *testing.T) {
	serverTLS, clientTLS := selfSignedLoopbackTLS(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("listen imaps: %v", err)
	}
	defer ln.Close()

	rawEmail := strings.Join([]string{
		"From: Alice <alice@acme.com>",
		"To: ops@acme.com",
		"Subject: Re: [FDBase Approval] PO Approval",
		"Message-ID: <reply-77@acme.com>",
		"In-Reply-To: <root-77@acme.com>",
		"References: <root-77@acme.com>",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="b1"`,
		"",
		"--b1",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"/批准 em_tok_77 LGTM",
		"--b1",
		"Content-Type: text/plain; name=\"invoice.txt\"",
		"Content-Disposition: attachment; filename=\"invoice.txt\"",
		"Content-Transfer-Encoding: base64",
		"",
		"SW52b2ljZSAjNzc=",
		"--b1--",
		"",
	}, "\r\n")

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		_, _ = conn.Write([]byte("* OK Mock IMAPS Ready\r\n"))
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			fields := strings.Fields(strings.TrimSpace(line))
			if len(fields) < 2 {
				continue
			}
			tag := fields[0]
			rest := strings.ToUpper(strings.Join(fields[1:], " "))
			switch {
			case strings.HasPrefix(rest, "AUTHENTICATE XOAUTH2 "):
				_, _ = fmt.Fprintf(conn, "%s OK Authenticated\r\n", tag)
			case strings.HasPrefix(rest, "SELECT INBOX"):
				_, _ = fmt.Fprintf(conn, "* 1 EXISTS\r\n%s OK [READ-WRITE] SELECT completed\r\n", tag)
			case strings.HasPrefix(rest, "UID SEARCH UNSEEN"):
				_, _ = fmt.Fprintf(conn, "* SEARCH 101\r\n%s OK SEARCH completed\r\n", tag)
			case strings.HasPrefix(rest, "UID FETCH 101"):
				_, _ = fmt.Fprintf(conn, "* 1 FETCH (UID 101 BODY[] {%d}\r\n%s)\r\n%s OK FETCH completed\r\n", len(rawEmail), rawEmail, tag)
			case strings.HasPrefix(rest, "LOGOUT"):
				_, _ = fmt.Fprintf(conn, "* BYE\r\n%s OK LOGOUT\r\n", tag)
				return
			}
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	p, err := NewPlugin(Config{
		AuthMode:         "xoauth2",
		IMAPHost:         host,
		IMAPPort:         port,
		SMTPHost:         host,
		SMTPPort:         587,
		Username:         "ops@acme.com",
		OAuthAccessToken: "static-xoauth2-tok",
		TLSConfig:        clientTLS,
		AllowCustomBase:  true,
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}

	emails, err := p.PollIMAPUnseen(context.Background())
	if err != nil {
		t.Fatalf("PollIMAPUnseen: %v", err)
	}
	if len(emails) != 1 {
		t.Fatalf("expected 1 email, got %d", len(emails))
	}
	em := emails[0]
	if em.ThreadKey != "root-77@acme.com" || len(em.Attachments) != 1 || em.Attachments[0].FileName != "invoice.txt" {
		t.Fatalf("unexpected parsed email: %+v", em)
	}

	in, fresh := p.NormalizeInboundEmail(em)
	if !fresh || in == nil {
		t.Fatal("expected fresh inbound email")
	}
	var env rawEventEnvelope
	if err := json.Unmarshal(in.RawEvent, &env); err != nil {
		t.Fatalf("unmarshal raw_event: %v", err)
	}
	if env.EventType != "card.action" || env.ActionID != "approve" || env.CallbackToken != "em_tok_77" || env.Note != "LGTM" {
		t.Fatalf("unexpected approval event: %+v", env)
	}
	// Duplicate email is deduplicated.
	if _, fresh2 := p.NormalizeInboundEmail(em); fresh2 {
		t.Fatal("expected duplicate email to be skipped")
	}
}

func TestEmailSSRFCRLFAndSecretScrubbing(t *testing.T) {
	// SSRF on OAuth token URL (metadata IP) rejected.
	if _, err := NewPlugin(Config{
		AuthMode:          "xoauth2",
		Username:          "ops@acme.com",
		OAuthEndpointURL:  "http://169.254.169.254/latest/meta-data",
		OAuthClientID:     "cid",
		OAuthRefreshToken: "rtok",
	}); err == nil {
		t.Fatal("expected SSRF rejection for metadata oauth endpoint")
	}

	// CRLF header injection rejected.
	p, err := NewPlugin(Config{
		AuthMode: "password",
		SMTPHost: "smtp.gmail.com",
		Username: "ops@acme.com",
		Password: "app-password-secret",
	})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	if _, err := p.SendMail(context.Background(), "victim@acme.com\r\nBcc: evil@attacker.com", "hi", "body", "", ""); err == nil {
		t.Fatal("expected CRLF header injection rejection")
	}

	// Secret scrubbing.
	scrubbed := scrubSecrets("AUTH XOAUTH2 abc123 password=app-password-secret", "app-password-secret")
	if strings.Contains(scrubbed, "app-password-secret") || strings.Contains(scrubbed, "abc123") {
		t.Fatalf("secret leaked after scrub: %q", scrubbed)
	}

	// IMAP quote rejects CR/LF/NUL to prevent IMAP command injection.
	for _, bad := range []string{"user\r\nLOGOUT", "pass\nNOOP", "a\x00b"} {
		if _, err := imapQuote(bad); err == nil {
			t.Fatalf("expected imapQuote to reject %q", bad)
		}
	}
	if q, err := imapQuote(`a"b\c`); err != nil || q != `"a\"b\\c"` {
		t.Fatalf("unexpected imapQuote output: %q err=%v", q, err)
	}
}

func TestManifestV2_And_NoLegacyChannelHealth(t *testing.T) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		t.Fatalf("ParseManifestV2: %v", err)
	}
	if m.SchemaVersion != extsdk.SchemaVersionV2 || m.Runtime.Endpoint != "ws://127.0.0.1:8080/api/v1/ext/wire/ws" {
		t.Fatalf("unexpected manifest v2: schema=%q endpoint=%q", m.SchemaVersion, m.Runtime.Endpoint)
	}
	p, err := NewPlugin(Config{DryRun: true})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	if _, rpcErr := p.Dispatch(context.Background(), wireclient.MethodPluginHealth, nil); rpcErr != nil {
		t.Fatalf("plugin.health failed: %v", rpcErr)
	}
	if _, rpcErr := p.Dispatch(context.Background(), "channel.health", nil); rpcErr == nil || rpcErr.Code != wireclient.CodeMethodNotFound {
		t.Fatalf("expected legacy channel.health to fail with -32601, got %+v", rpcErr)
	}
}
