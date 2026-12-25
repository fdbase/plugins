package driver

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/plugins/ext-mail-archive/cas"
	mailmime "github.com/fdbase/plugins/ext-mail-archive/mime"
	"github.com/fdbase/plugins/ext-mail-archive/storage"
)

func generateTestTLSConfig(t *testing.T) *tls.Config {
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
		DNSNames:     []string{"localhost", "journal.fdbase.local"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create self-signed cert: %v", err)
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  priv,
		}},
	}
}

func smtpExpect(t *testing.T, br *bufio.Reader, wantPrefix string) string {
	t.Helper()
	var lines []string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read smtp reply (wanted %q): %v", wantPrefix, err)
		}
		trimmed := strings.TrimRight(line, "\r\n")
		lines = append(lines, trimmed)
		if len(trimmed) < 4 || trimmed[3] != '-' {
			break
		}
	}
	joined := strings.Join(lines, "\n")
	if !strings.HasPrefix(lines[len(lines)-1], wantPrefix) {
		t.Fatalf("expected SMTP reply starting with %q, got %q", wantPrefix, joined)
	}
	return joined
}

func smtpCmd(t *testing.T, w io.Writer, br *bufio.Reader, cmd, wantPrefix string) string {
	t.Helper()
	if _, err := io.WriteString(w, cmd+"\r\n"); err != nil {
		t.Fatalf("write smtp cmd %q: %v", cmd, err)
	}
	return smtpExpect(t, br, wantPrefix)
}

func TestSMTPSink_SecurityFailClosedCIDRAndTLS(t *testing.T) {
	// 1. Without TLSConfig in production mode -> fail closed
	if _, err := NewSMTPSink(SMTPSinkConfig{AllowedCIDRs: []string{"127.0.0.1/32"}}); !errors.Is(err, ErrSMTPTLSRequired) {
		t.Fatalf("expected ErrSMTPTLSRequired, got %v", err)
	}

	tlsCfg := generateTestTLSConfig(t)

	// 2. Empty AllowedCIDRs -> fail closed (rejects 127.0.0.1 with 554)
	sinkClosed, err := NewSMTPSink(SMTPSinkConfig{
		ListenAddr:   "127.0.0.1:0",
		AllowedCIDRs: nil,
		TLSConfig:    tlsCfg,
	})
	if err != nil {
		t.Fatalf("NewSMTPSink failed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sinkClosed.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer sinkClosed.Close()

	conn, err := net.DialTimeout("tcp", sinkClosed.Addr(), 3*time.Second)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	smtpExpect(t, bufio.NewReader(conn), "554")
	_ = conn.Close()
}

func TestSMTPSink_STARTTLS_BCCCaptureAndMIMEIsolation(t *testing.T) {
	tlsCfg := generateTestTLSConfig(t)
	casStore, err := cas.NewLocalCASStore(t.TempDir(), 0)
	if err != nil {
		t.Fatalf("NewLocalCASStore: %v", err)
	}
	defer casStore.Close()
	parser := mailmime.NewStreamingParser(casStore, mailmime.ParserConfig{WORMPolicy: "adaptive_dkim"})
	memStore := storage.NewMemStore()

	var (
		mu             sync.Mutex
		capturedEnv    RawMessageEnvelope
		ingestedMsgID  string
		capturedBody   string
	)
	sink, err := NewSMTPSink(SMTPSinkConfig{
		ListenAddr:      "127.0.0.1:0",
		AllowedCIDRs:    []string{"127.0.0.1/32"},
		TLSConfig:       tlsCfg,
		MaxMessageBytes: 1 << 20,
		OnMessage: func(cbCtx context.Context, env RawMessageEnvelope, rawStream io.Reader) error {
			parsed, pErr := parser.ParseStream(cbCtx, rawStream, mailmime.ParseOptions{
				OrgID:              "org-journal",
				SourceFolderRole:   "journal",
				InternalDate:       env.InternalDate,
				EnvelopeSender:     env.EnvelopeSender,
				EnvelopeRecipients: env.EnvelopeRecipients,
			})
			if pErr != nil {
				return pErr
			}
			res, iErr := memStore.IngestMessage(cbCtx, storage.IngestInput{
				Message:           parsed.Message,
				ThreadRootHash:    parsed.ThreadRootHash,
				NormalizedSubject: parsed.NormalizedSubject,
				Ref: storage.MailMessageRef{
					OrgID:       "org-journal",
					AccountID:   "acct-journal",
					FolderID:    "fld-journal",
					RemoteMsgID: env.RemoteMsgID,
				},
				Attachments:      parsed.Attachments,
				BCCSecrets:       parsed.ExtractedBCC,
				SourceFolderRole: "journal",
				HasCompleteDKIM:  parsed.HasCompleteDKIM,
				BlobsToTrack:     parsed.BlobsTracked,
			})
			if iErr != nil {
				return iErr
			}
			mu.Lock()
			capturedEnv = env
			ingestedMsgID = res.MessageID
			capturedBody = parsed.Message.CleanBodyText
			mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewSMTPSink failed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sink.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer sink.Close()

	rawConn, err := net.DialTimeout("tcp", sink.Addr(), 3*time.Second)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer rawConn.Close()
	br := bufio.NewReader(rawConn)
	smtpExpect(t, br, "220")

	ehloResp := smtpCmd(t, rawConn, br, "EHLO mta.acme.com", "250")
	if !strings.Contains(ehloResp, "STARTTLS") {
		t.Fatalf("expected STARTTLS advertisement, got %q", ehloResp)
	}
	// Must reject MAIL FROM before STARTTLS
	smtpCmd(t, rawConn, br, "MAIL FROM:<sales@acme.com>", "530")

	// Upgrade to TLS via STARTTLS
	smtpCmd(t, rawConn, br, "STARTTLS", "220")
	tlsConn := tls.Client(rawConn, &tls.Config{InsecureSkipVerify: true, ServerName: "127.0.0.1"})
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("client STARTTLS handshake failed: %v", err)
	}
	br = bufio.NewReader(tlsConn)

	smtpCmd(t, tlsConn, br, "EHLO mta.acme.com", "250")
	// Reject relay/source-route trick
	smtpCmd(t, tlsConn, br, "MAIL FROM:<sales@acme.com>", "250")
	smtpCmd(t, tlsConn, br, "RCPT TO:<victim%external@evil.com>", "550")
	// Valid To + hidden BCC envelope recipients
	smtpCmd(t, tlsConn, br, "RCPT TO:<buyer@client.com>", "250")
	smtpCmd(t, tlsConn, br, "RCPT TO:<boss-bcc@acme.com>", "250")
	smtpCmd(t, tlsConn, br, "DATA", "354")

	// Notice: raw RFC 5322 headers do NOT mention boss-bcc@acme.com; also test dot-stuffing ("..leading")
	rawMsg := "From: sales@acme.com\r\n" +
		"To: buyer@client.com\r\n" +
		"Subject: Confidential Quote\r\n" +
		"Message-ID: <journal-bcc-1@acme.com>\r\n" +
		"Date: Fri, 10 Apr 2026 10:00:00 +0000\r\n" +
		"\r\n" +
		"Price is $120/unit.\r\n" +
		"..leading dot line\r\n" +
		".\r\n"
	if _, err := io.WriteString(tlsConn, rawMsg); err != nil {
		t.Fatalf("write DATA: %v", err)
	}
	smtpExpect(t, br, "250")
	smtpCmd(t, tlsConn, br, "QUIT", "221")

	mu.Lock()
	defer mu.Unlock()
	if !capturedEnv.IsJournalWrapper || len(capturedEnv.EnvelopeRecipients) != 2 {
		t.Fatalf("unexpected captured envelope: %+v", capturedEnv)
	}
	if !strings.Contains(capturedBody, ".leading dot line") || strings.Contains(capturedBody, "..leading dot line") {
		t.Fatalf("expected dot-unstuffed body, got %q", capturedBody)
	}

	// Verify boss-bcc@acme.com is strictly isolated in mail_message_bcc_secrets and ZERO leak in HeadersSafe/ToAddresses.
	bccs, err := memStore.ListBCCSecrets(context.Background(), "org-journal", ingestedMsgID)
	if err != nil || len(bccs) != 1 || bccs[0].BCCAddress != "boss-bcc@acme.com" {
		t.Fatalf("expected isolated BCC secret boss-bcc@acme.com, got err=%v bccs=%+v", err, bccs)
	}
	msg, err := memStore.GetMessage(context.Background(), "org-journal", ingestedMsgID)
	if err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	for k, v := range msg.HeadersSafe {
		if strings.Contains(strings.ToLower(v), "boss-bcc") {
			t.Fatalf("BCC leaked into HeadersSafe[%q]=%q", k, v)
		}
	}
	for _, to := range msg.ToAddresses {
		if strings.Contains(strings.ToLower(to), "boss-bcc") {
			t.Fatalf("BCC leaked into ToAddresses: %v", msg.ToAddresses)
		}
	}
}

func TestSMTPSink_SizeCapTransient451AndConnLimit(t *testing.T) {
	tlsCfg := generateTestTLSConfig(t)
	failHandler := errors.New("temporary storage outage")

	sink, err := NewSMTPSink(SMTPSinkConfig{
		ListenAddr:      "127.0.0.1:0",
		AllowedCIDRs:    []string{"127.0.0.1/32"},
		TLSConfig:       tlsCfg,
		ImplicitTLS:     true,
		MaxMessageBytes: 128,
		MaxConnsPerIP:   1,
		OnMessage: func(_ context.Context, _ RawMessageEnvelope, r io.Reader) error {
			_, _ = io.Copy(io.Discard, r)
			return failHandler
		},
	})
	if err != nil {
		t.Fatalf("NewSMTPSink: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sink.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sink.Close()

	// 1. Implicit TLS connection + concurrent 2nd connection rejected with 421
	c1, err := tls.Dial("tcp", sink.Addr(), &tls.Config{InsecureSkipVerify: true, ServerName: "127.0.0.1"})
	if err != nil {
		t.Fatalf("tls dial c1: %v", err)
	}
	defer c1.Close()
	br1 := bufio.NewReader(c1)
	smtpExpect(t, br1, "220")

	c2, err := net.DialTimeout("tcp", sink.Addr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	smtpExpect(t, bufio.NewReader(c2), "421")
	_ = c2.Close()

	// 2. Declared SIZE > 128 rejected immediately with 552
	smtpCmd(t, c1, br1, "EHLO mta.acme.com", "250")
	smtpCmd(t, c1, br1, "MAIL FROM:<a@acme.com> SIZE=1024", "552")

	// 3. Handler error returns 451 (MTA retries; never 250 OK)
	smtpCmd(t, c1, br1, "MAIL FROM:<a@acme.com>", "250")
	smtpCmd(t, c1, br1, "RCPT TO:<b@acme.com>", "250")
	smtpCmd(t, c1, br1, "DATA", "354")
	_, _ = io.WriteString(c1, "Subject: small\r\n\r\nhi\r\n.\r\n")
	smtpExpect(t, br1, "451")

	// 4. Streaming DATA exceeding MaxMessageBytes returns 552
	smtpCmd(t, c1, br1, "MAIL FROM:<a@acme.com>", "250")
	smtpCmd(t, c1, br1, "RCPT TO:<b@acme.com>", "250")
	smtpCmd(t, c1, br1, "DATA", "354")
	_, _ = io.WriteString(c1, "Subject: huge\r\n\r\n"+strings.Repeat("X", 300)+"\r\n.\r\n")
	smtpExpect(t, br1, "552")
}

type stubInnerDriver struct{}

func (s *stubInnerDriver) Name() string { return "imap" }
func (s *stubInnerDriver) Probe(_ context.Context, _ storage.MailAccount, _ *TransientCreds) (*ProbeResult, error) {
	return &ProbeResult{OK: true}, nil
}
func (s *stubInnerDriver) DiscoverFolders(_ context.Context, _ storage.MailAccount, _ *TransientCreds) ([]RemoteFolder, error) {
	return []RemoteFolder{{RemoteName: "INBOX", SpecialUse: "inbox", SyncPolicy: "sync"}}, nil
}
func (s *stubInnerDriver) SyncWindow(_ context.Context, _ SyncWindowRequest, _ *TransientCreds, onMessage func(context.Context, RawMessageEnvelope, io.Reader) error) (*SyncWindowResult, error) {
	if err := onMessage(context.Background(), RawMessageEnvelope{RemoteMsgID: "j1"}, strings.NewReader("From: a@b.com\r\n\r\nhi")); err != nil {
		return nil, err
	}
	return &SyncWindowResult{FetchedCount: 1}, nil
}

func TestJournalMailboxDriver_TagsJournalWrapper(t *testing.T) {
	jd := NewJournalMailboxDriver(&stubInnerDriver{})
	if jd.Name() != "smtp_journal" {
		t.Fatalf("expected smtp_journal, got %s", jd.Name())
	}
	folders, err := jd.DiscoverFolders(context.Background(), storage.MailAccount{}, nil)
	if err != nil || len(folders) != 1 || folders[0].SpecialUse != "journal" {
		t.Fatalf("expected inbox remapped to journal, got %+v %v", folders, err)
	}
	var gotEnv RawMessageEnvelope
	_, err = jd.SyncWindow(context.Background(), SyncWindowRequest{}, nil, func(_ context.Context, env RawMessageEnvelope, _ io.Reader) error {
		gotEnv = env
		return nil
	})
	if err != nil || !gotEnv.IsJournalWrapper || gotEnv.RemoteFolderID != "journal" {
		t.Fatalf("expected IsJournalWrapper=true, got err=%v env=%+v", err, gotEnv)
	}
}

func TestSMTPSink_EarlyHandlerExitClosesConnAndBlocksSTARTTLSPipelining(t *testing.T) {
	tlsCfg := generateTestTLSConfig(t)

	// Part A: OnMessage fails immediately WITHOUT reading rawStream -> sink must return 451 AND close conn
	// so trailing body lines can NEVER be interpreted as SMTP commands.
	sink, err := NewSMTPSink(SMTPSinkConfig{
		ListenAddr:      "127.0.0.1:0",
		AllowedCIDRs:    []string{"127.0.0.1/32"},
		TLSConfig:       tlsCfg,
		MaxMessageBytes: 1 << 20,
		OnMessage: func(_ context.Context, _ RawMessageEnvelope, _ io.Reader) error {
			// Return immediately without draining r.
			return errors.New("early reject")
		},
	})
	if err != nil {
		t.Fatalf("NewSMTPSink: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sink.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sink.Close()

	// Test STARTTLS plaintext pipelining injection guard (RFC 3207 / CVE-2011-0411)
	pipeConn, err := net.DialTimeout("tcp", sink.Addr(), 3*time.Second)
	if err != nil {
		t.Fatalf("dial pipeConn: %v", err)
	}
	pipeBR := bufio.NewReader(pipeConn)
	smtpExpect(t, pipeBR, "220")
	smtpCmd(t, pipeConn, pipeBR, "EHLO attacker.local", "250")
	// Send STARTTLS + injected plaintext command in a single write
	if _, err := io.WriteString(pipeConn, "STARTTLS\r\nMAIL FROM:<injected@evil.com>\r\n"); err != nil {
		t.Fatalf("write pipelined STARTTLS: %v", err)
	}
	smtpExpect(t, pipeBR, "501")
	_ = pipeConn.Close()

	// Now test normal STARTTLS followed by early-exiting OnMessage during DATA
	rawConn, err := net.DialTimeout("tcp", sink.Addr(), 3*time.Second)
	if err != nil {
		t.Fatalf("dial rawConn: %v", err)
	}
	defer rawConn.Close()
	br := bufio.NewReader(rawConn)
	smtpExpect(t, br, "220")
	smtpCmd(t, rawConn, br, "EHLO mta.acme.com", "250")
	smtpCmd(t, rawConn, br, "STARTTLS", "220")
	tlsConn := tls.Client(rawConn, &tls.Config{InsecureSkipVerify: true, ServerName: "127.0.0.1"})
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("STARTTLS handshake: %v", err)
	}
	br = bufio.NewReader(tlsConn)
	smtpCmd(t, tlsConn, br, "EHLO mta.acme.com", "250")
	smtpCmd(t, tlsConn, br, "MAIL FROM:<a@acme.com>", "250")
	smtpCmd(t, tlsConn, br, "RCPT TO:<b@acme.com>", "250")
	smtpCmd(t, tlsConn, br, "DATA", "354")
	// Write a multi-line body with a fake SMTP command inside (no terminator yet or large body)
	_, _ = io.WriteString(tlsConn, "Subject: desync\r\n\r\n"+strings.Repeat("line\r\n", 100)+"NOOP\r\n.\r\n")
	smtpExpect(t, br, "451")

	// Connection MUST be closed immediately after 451 (no further SMTP commands accepted).
	_ = tlsConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(tlsConn, "NOOP\r\n"); err == nil {
		if line, rErr := br.ReadString('\n'); rErr == nil {
			t.Fatalf("expected closed connection after early DATA abort, got reply %q", line)
		}
	}
}
