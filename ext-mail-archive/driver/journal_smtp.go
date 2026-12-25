package driver

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/plugins/ext-mail-archive/storage"
)

const (
	defaultSMTPMaxMessageBytes int64 = 128 << 20 // 128 MiB hard cap
	defaultSMTPMaxRecipients         = 500
	defaultSMTPMaxConnections        = 64
	defaultSMTPMaxConnsPerIP         = 8
	defaultSMTPReadTimeout           = 30 * time.Second
	defaultSMTPWriteTimeout          = 30 * time.Second
	defaultSMTPSessionTimeout        = 5 * time.Minute
	maxSMTPCommandLineBytes          = 4096
)

var (
	// ErrSMTPTLSRequired is returned when SMTPSink is started without TLSConfig in production mode.
	ErrSMTPTLSRequired = errors.New("smtp_journal: TLSConfig is required unless AllowPlaintextForTest is explicitly set")
	// ErrSMTPMessageTooLarge is returned when an inbound DATA stream exceeds MaxMessageBytes.
	ErrSMTPMessageTooLarge = errors.New("smtp_journal: message exceeds maximum size")
)

// --- Mode 1: Dedicated Compliance Journaling Mailbox Wrapper ---

// JournalMailboxDriver wraps an underlying IMAP or M365 Graph driver for dedicated
// compliance journaling mailboxes (e.g., Exchange Online Journaling / Coremail 归档抄送箱).
// Every emitted envelope is marked IsJournalWrapper=true so the streaming MIME parser
// unwraps outer X-MS-Journal-Report envelopes and isolates BCC recipients.
type JournalMailboxDriver struct {
	inner MailSourceDriver
}

// NewJournalMailboxDriver wraps inner (defaults to IMAPDriver if nil).
func NewJournalMailboxDriver(inner MailSourceDriver) *JournalMailboxDriver {
	if inner == nil {
		inner = NewIMAPDriver(DialerOptions{}, nil)
	}
	return &JournalMailboxDriver{inner: inner}
}

func (d *JournalMailboxDriver) Name() string { return "smtp_journal" }

func (d *JournalMailboxDriver) Probe(ctx context.Context, acc storage.MailAccount, creds *TransientCreds) (*ProbeResult, error) {
	return d.inner.Probe(ctx, acc, creds)
}

func (d *JournalMailboxDriver) DiscoverFolders(ctx context.Context, acc storage.MailAccount, creds *TransientCreds) ([]RemoteFolder, error) {
	folders, err := d.inner.DiscoverFolders(ctx, acc, creds)
	if err != nil {
		return nil, err
	}
	for i := range folders {
		if folders[i].SpecialUse == "inbox" {
			folders[i].SpecialUse = "journal"
			folders[i].SyncPolicy = "sync"
		}
	}
	return folders, nil
}

func (d *JournalMailboxDriver) SyncWindow(
	ctx context.Context,
	req SyncWindowRequest,
	creds *TransientCreds,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
) (*SyncWindowResult, error) {
	wrapped := func(cbCtx context.Context, env RawMessageEnvelope, rawStream io.Reader) error {
		env.IsJournalWrapper = true
		env.RemoteFolderID = "journal"
		if onMessage != nil {
			return onMessage(cbCtx, env, rawStream)
		}
		return nil
	}
	return d.inner.SyncWindow(ctx, req, creds, wrapped)
}

// --- Mode 2: Pure-Go Receive-Only Passive TLS SMTP Journal Sink ---

// SMTPSinkConfig configures the receive-only passive SMTP journal sink.
// Security invariants:
//   - Receive-only: never dials outbound SMTP or relays mail.
//   - Fail-closed CIDR allowlist: empty AllowedCIDRs rejects ALL peers.
//   - Mandatory TLS (STARTTLS or ImplicitTLS) unless AllowPlaintextForTest is set.
//   - Streams DATA via io.Pipe into OnMessage with <= MaxMessageBytes hard cap (returns 552 on overflow).
//   - Returns 250 OK ONLY after OnMessage succeeds; returns 451 on transient failure so MTA retries.
type SMTPSinkConfig struct {
	ListenAddr            string
	Hostname              string
	AllowedCIDRs          []string // Required; empty list fails closed and rejects all connections
	TLSConfig             *tls.Config
	ImplicitTLS           bool
	AllowPlaintextForTest bool
	MaxMessageBytes       int64
	MaxRecipients         int
	MaxConnections        int
	MaxConnsPerIP         int
	ReadTimeout           time.Duration
	WriteTimeout          time.Duration
	SessionTimeout        time.Duration
	OnMessage             func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error
	Now                   func() time.Time
}

// SMTPSink is a pure-Go CGO_ENABLED=0 receive-only passive SMTP journaling server.
type SMTPSink struct {
	cfg             SMTPSinkConfig
	allowedPrefixes []netip.Prefix
	tlsConfig       *tls.Config
	globalSem       chan struct{}

	ipMu       sync.Mutex
	perIPCount map[netip.Addr]int

	mu       sync.Mutex
	ln       net.Listener
	cancel   context.CancelFunc
	closed   bool
	wg       sync.WaitGroup
	now      func() time.Time
}

// NewSMTPSink validates configuration and creates a hardened receive-only SMTPSink.
func NewSMTPSink(cfg SMTPSinkConfig) (*SMTPSink, error) {
	if strings.TrimSpace(cfg.ListenAddr) == "" {
		cfg.ListenAddr = "127.0.0.1:0"
	}
	if strings.TrimSpace(cfg.Hostname) == "" {
		cfg.Hostname = "journal.fdbase.local"
	}
	if cfg.MaxMessageBytes <= 0 {
		cfg.MaxMessageBytes = defaultSMTPMaxMessageBytes
	}
	if cfg.MaxRecipients <= 0 {
		cfg.MaxRecipients = defaultSMTPMaxRecipients
	}
	if cfg.MaxConnections <= 0 {
		cfg.MaxConnections = defaultSMTPMaxConnections
	}
	if cfg.MaxConnsPerIP <= 0 {
		cfg.MaxConnsPerIP = defaultSMTPMaxConnsPerIP
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = defaultSMTPReadTimeout
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = defaultSMTPWriteTimeout
	}
	if cfg.SessionTimeout <= 0 {
		cfg.SessionTimeout = defaultSMTPSessionTimeout
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}

	prefixes := make([]netip.Prefix, 0, len(cfg.AllowedCIDRs))
	for _, raw := range cfg.AllowedCIDRs {
		p, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil {
			// Also allow bare single IP addresses by normalizing to /32 or /128.
			addr, aErr := netip.ParseAddr(strings.TrimSpace(raw))
			if aErr != nil {
				return nil, fmt.Errorf("smtp_journal: invalid allowed CIDR %q: %w", raw, err)
			}
			addr = addr.Unmap()
			bits := 32
			if addr.Is6() {
				bits = 128
			}
			p = netip.PrefixFrom(addr, bits)
		}
		prefixes = append(prefixes, p)
	}

	var tlsCfg *tls.Config
	if cfg.TLSConfig != nil {
		tlsCfg = cfg.TLSConfig.Clone()
		if tlsCfg.MinVersion == 0 || tlsCfg.MinVersion < tls.VersionTLS12 {
			tlsCfg.MinVersion = tls.VersionTLS12
		}
	} else if !cfg.AllowPlaintextForTest {
		return nil, ErrSMTPTLSRequired
	}

	return &SMTPSink{
		cfg:             cfg,
		allowedPrefixes: prefixes,
		tlsConfig:       tlsCfg,
		globalSem:       make(chan struct{}, cfg.MaxConnections),
		perIPCount:      make(map[netip.Addr]int),
		now:             cfg.Now,
	}, nil
}

// Start binds the TCP listener and begins accepting passive SMTP journal connections.
func (s *SMTPSink) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("smtp_journal listen %s: %w", s.cfg.ListenAddr, err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		cancel()
		_ = ln.Close()
		return errors.New("smtp_journal: sink already closed")
	}
	s.ln = ln
	s.cancel = cancel
	s.mu.Unlock()

	s.wg.Add(1)
	go s.acceptLoop(runCtx, ln)

	// Automatically shut down when parent ctx cancels.
	go func() {
		<-runCtx.Done()
		_ = ln.Close()
	}()
	return nil
}

// Addr returns the bound listener address after Start.
func (s *SMTPSink) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// Close stops accepting new connections and waits for active sessions to exit cleanly.
func (s *SMTPSink) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	cancel := s.cancel
	ln := s.ln
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	var err error
	if ln != nil {
		err = ln.Close()
	}
	s.wg.Wait()
	return err
}

func (s *SMTPSink) isPeerAllowed(remoteAddr net.Addr) (netip.Addr, bool) {
	if len(s.allowedPrefixes) == 0 {
		// Fail-Closed: empty CIDR allowlist rejects ALL peers.
		return netip.Addr{}, false
	}
	var ipStr string
	switch a := remoteAddr.(type) {
	case *net.TCPAddr:
		if a != nil && a.IP != nil {
			ipStr = a.IP.String()
		}
	default:
		host, _, err := net.SplitHostPort(remoteAddr.String())
		if err == nil {
			ipStr = host
		}
	}
	addr, err := netip.ParseAddr(ipStr)
	if err != nil {
		return netip.Addr{}, false
	}
	addr = addr.Unmap()
	for _, p := range s.allowedPrefixes {
		if p.Contains(addr) {
			return addr, true
		}
	}
	return addr, false
}

func (s *SMTPSink) acquireSlot(peerIP netip.Addr) bool {
	select {
	case s.globalSem <- struct{}{}:
	default:
		return false
	}
	s.ipMu.Lock()
	if s.perIPCount[peerIP] >= s.cfg.MaxConnsPerIP {
		s.ipMu.Unlock()
		<-s.globalSem
		return false
	}
	s.perIPCount[peerIP]++
	s.ipMu.Unlock()
	return true
}

func (s *SMTPSink) releaseSlot(peerIP netip.Addr) {
	s.ipMu.Lock()
	if c := s.perIPCount[peerIP]; c <= 1 {
		delete(s.perIPCount, peerIP)
	} else {
		s.perIPCount[peerIP] = c - 1
	}
	s.ipMu.Unlock()
	<-s.globalSem
}

func (s *SMTPSink) acceptLoop(ctx context.Context, ln net.Listener) {
	defer s.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		peerIP, allowed := s.isPeerAllowed(conn.RemoteAddr())
		if !allowed {
			_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_, _ = io.WriteString(conn, "554 5.7.1 Access denied\r\n")
			_ = conn.Close()
			continue
		}
		if !s.acquireSlot(peerIP) {
			_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_, _ = io.WriteString(conn, "421 4.7.0 Too many connections\r\n")
			_ = conn.Close()
			continue
		}
		s.wg.Add(1)
		go func(c net.Conn, ip netip.Addr) {
			defer s.wg.Done()
			defer s.releaseSlot(ip)
			s.handleConn(ctx, c)
		}(conn, peerIP)
	}
}

func (s *SMTPSink) handleConn(parentCtx context.Context, rawConn net.Conn) {
	sessCtx, cancel := context.WithTimeout(parentCtx, s.cfg.SessionTimeout)
	defer cancel()

	var conn net.Conn = rawConn
	defer func() { _ = conn.Close() }()

	// Ensure context cancellation interrupts blocked reads without racing on TLS conn swap.
	doneCh := make(chan struct{})
	defer close(doneCh)
	go func() {
		select {
		case <-sessCtx.Done():
			_ = rawConn.SetDeadline(time.Now())
		case <-doneCh:
		}
	}()

	tlsActive := false
	if s.cfg.ImplicitTLS {
		if s.tlsConfig == nil {
			return
		}
		tc := tls.Server(conn, s.tlsConfig)
		if err := tc.HandshakeContext(sessCtx); err != nil {
			return
		}
		conn = tc
		tlsActive = true
	}

	br := bufio.NewReaderSize(conn, 32<<10)
	writeLine := func(line string) error {
		_ = conn.SetWriteDeadline(time.Now().Add(s.cfg.WriteTimeout))
		_, err := io.WriteString(conn, line+"\r\n")
		return err
	}

	if err := writeLine(fmt.Sprintf("220 %s ESMTP FDBase Mail Archive Journal Sink", s.cfg.Hostname)); err != nil {
		return
	}

	var (
		hasMailFrom bool
		mailFrom    string
		rcpts       []string
		rcptSeen    = make(map[string]struct{})
		msgSeq      int
	)
	resetTx := func() {
		hasMailFrom = false
		mailFrom = ""
		rcpts = nil
		rcptSeen = make(map[string]struct{})
	}

	for {
		_ = conn.SetReadDeadline(time.Now().Add(s.cfg.ReadTimeout))
		line, err := readBoundedSMTPLine(br, maxSMTPCommandLineBytes)
		if err != nil {
			return
		}
		verb, arg := splitSMTPCommand(line)
		switch verb {
		case "EHLO":
			resetTx()
			if err := writeLine(fmt.Sprintf("250-%s", s.cfg.Hostname)); err != nil {
				return
			}
			if err := writeLine(fmt.Sprintf("250-SIZE %d", s.cfg.MaxMessageBytes)); err != nil {
				return
			}
			if !tlsActive && s.tlsConfig != nil {
				if err := writeLine("250-STARTTLS"); err != nil {
					return
				}
			}
			if err := writeLine("250 8BITMIME"); err != nil {
				return
			}

		case "HELO":
			resetTx()
			if err := writeLine(fmt.Sprintf("250 %s", s.cfg.Hostname)); err != nil {
				return
			}

		case "STARTTLS":
			if tlsActive {
				if err := writeLine("503 5.5.1 TLS already active"); err != nil {
					return
				}
				continue
			}
			if s.tlsConfig == nil {
				if err := writeLine("454 4.7.0 TLS not available"); err != nil {
					return
				}
				continue
			}
			// Guard against RFC 3207 / CVE-2011-0411 plaintext command pipelining injection.
			if br.Buffered() > 0 {
				_ = writeLine("501 5.5.4 Pipelining not permitted with STARTTLS")
				return
			}
			if err := writeLine("220 2.0.0 Ready to start TLS"); err != nil {
				return
			}
			tc := tls.Server(conn, s.tlsConfig)
			if err := tc.HandshakeContext(sessCtx); err != nil {
				return
			}
			conn = tc
			br = bufio.NewReaderSize(conn, 32<<10)
			tlsActive = true
			resetTx()

		case "MAIL":
			if !tlsActive && !s.cfg.AllowPlaintextForTest {
				if err := writeLine("530 5.7.0 Must issue a STARTTLS command first"); err != nil {
					return
				}
				continue
			}
			sender, declaredSize, ok := parseMailFromArg(arg)
			if !ok {
				if err := writeLine("501 5.5.4 Syntax: MAIL FROM:<address>"); err != nil {
					return
				}
				continue
			}
			if declaredSize > s.cfg.MaxMessageBytes {
				if err := writeLine("552 5.3.4 Message size exceeds fixed maximum"); err != nil {
					return
				}
				continue
			}
			resetTx()
			hasMailFrom = true
			mailFrom = sender
			if err := writeLine("250 2.1.0 OK"); err != nil {
				return
			}

		case "RCPT":
			if !tlsActive && !s.cfg.AllowPlaintextForTest {
				if err := writeLine("530 5.7.0 Must issue a STARTTLS command first"); err != nil {
					return
				}
				continue
			}
			if !hasMailFrom {
				if err := writeLine("503 5.5.1 Need MAIL command"); err != nil {
					return
				}
				continue
			}
			if len(rcpts) >= s.cfg.MaxRecipients {
				if err := writeLine("452 4.5.3 Too many recipients"); err != nil {
					return
				}
				continue
			}
			rcpt, valid := parseRcptToArg(arg)
			if !valid {
				if err := writeLine("550 5.7.1 Relaying denied"); err != nil {
					return
				}
				continue
			}
			if _, dup := rcptSeen[rcpt]; !dup {
				rcptSeen[rcpt] = struct{}{}
				rcpts = append(rcpts, rcpt)
			}
			if err := writeLine("250 2.1.5 OK"); err != nil {
				return
			}

		case "DATA":
			if !tlsActive && !s.cfg.AllowPlaintextForTest {
				if err := writeLine("530 5.7.0 Must issue a STARTTLS command first"); err != nil {
					return
				}
				continue
			}
			if !hasMailFrom || len(rcpts) == 0 {
				if err := writeLine("503 5.5.1 Need MAIL and RCPT commands"); err != nil {
					return
				}
				continue
			}
			if err := writeLine("354 Start mail input; end with <CRLF>.<CRLF>"); err != nil {
				return
			}
			msgSeq++
			env := RawMessageEnvelope{
				RemoteFolderID:     "smtp_journal",
				RemoteMsgID:        fmt.Sprintf("smtp-journal-%d-%d", s.now().UnixNano(), msgSeq),
				InternalDate:       s.now().UTC(),
				EnvelopeSender:     mailFrom,
				EnvelopeRecipients: append([]string(nil), rcpts...),
				IsJournalWrapper:   true,
			}
			statusCode, statusLine, fatal := s.streamDataIntoHandler(sessCtx, conn, br, env)
			resetTx()
			_ = writeLine(fmt.Sprintf("%d %s", statusCode, statusLine))
			if fatal {
				return
			}

		case "RSET":
			resetTx()
			if err := writeLine("250 2.0.0 OK"); err != nil {
				return
			}

		case "NOOP":
			if err := writeLine("250 2.0.0 OK"); err != nil {
				return
			}

		case "VRFY", "EXPN":
			if err := writeLine("502 5.5.1 Command disabled"); err != nil {
				return
			}

		case "QUIT":
			_ = writeLine("221 2.0.0 Bye")
			return

		default:
			if err := writeLine("500 5.5.1 Command unrecognized"); err != nil {
				return
			}
		}
	}
}

func (s *SMTPSink) streamDataIntoHandler(
	ctx context.Context,
	conn net.Conn,
	br *bufio.Reader,
	env RawMessageEnvelope,
) (int, string, bool) {
	pr, pw := io.Pipe()
	cbErrCh := make(chan error, 1)
	go func() {
		if s.cfg.OnMessage == nil {
			_, _ = io.Copy(io.Discard, pr)
			_ = pr.Close()
			cbErrCh <- nil
			return
		}
		err := s.cfg.OnMessage(ctx, env, pr)
		// Drain or close reader so writer never deadlocks if handler exited early.
		_ = pr.CloseWithError(err)
		cbErrCh <- err
	}()

	var total int64
	tooLarge := false
	sawTerminator := false
	var readErr error
	atLineStart := true

	for {
		_ = conn.SetReadDeadline(time.Now().Add(s.cfg.ReadTimeout))
		line, err := br.ReadSlice('\n')
		isPrefix := errors.Is(err, bufio.ErrBufferFull)
		if err != nil && !isPrefix {
			readErr = err
			break
		}
		if atLineStart && !isPrefix && isSMTPDataTerminator(line) {
			sawTerminator = true
			break
		}
		// RFC 5321 §4.5.2 dot-unstuffing: leading ".." at the start of a line becomes ".".
		out := line
		if atLineStart && len(out) >= 2 && out[0] == '.' && out[1] == '.' {
			out = out[1:]
		}
		atLineStart = !isPrefix
		total += int64(len(out))
		if total > s.cfg.MaxMessageBytes {
			tooLarge = true
			_ = pw.CloseWithError(ErrSMTPMessageTooLarge)
			break
		}
		if _, wErr := pw.Write(out); wErr != nil {
			// Handler stopped reading early before <CRLF>.<CRLF>; must close connection to prevent SMTP desync.
			break
		}
	}

	if tooLarge {
		<-cbErrCh
		return 552, "5.3.4 Message size exceeds fixed maximum", true
	}
	if readErr != nil {
		_ = pw.CloseWithError(readErr)
		<-cbErrCh
		return 451, "4.3.0 Stream read interrupted", true
	}
	if !sawTerminator {
		_ = pw.CloseWithError(errors.New("smtp_journal: DATA terminated early before end-of-data marker"))
		cbErr := <-cbErrCh
		if errors.Is(cbErr, ErrSMTPMessageTooLarge) {
			return 552, "5.3.4 Message size exceeds fixed maximum", true
		}
		return 451, "4.3.0 Temporary local archival error; closing desynchronized stream", true
	}
	_ = pw.Close()
	cbErr := <-cbErrCh
	if cbErr != nil {
		if errors.Is(cbErr, ErrSMTPMessageTooLarge) {
			return 552, "5.3.4 Message size exceeds fixed maximum", false
		}
		return 451, "4.3.0 Temporary local archival error; please retry", false
	}
	return 250, "2.0.0 OK archived", false
}

func isSMTPDataTerminator(line []byte) bool {
	if len(line) == 3 && line[0] == '.' && line[1] == '\r' && line[2] == '\n' {
		return true
	}
	if len(line) == 2 && line[0] == '.' && line[1] == '\n' {
		return true
	}
	return false
}

func readBoundedSMTPLine(br *bufio.Reader, maxLen int) (string, error) {
	var b strings.Builder
	for {
		frag, err := br.ReadSlice('\n')
		b.Write(frag)
		if b.Len() > maxLen {
			return "", errors.New("smtp command line too long")
		}
		if err == nil {
			return strings.TrimRight(b.String(), "\r\n"), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return "", err
	}
}

func splitSMTPCommand(line string) (verb, arg string) {
	s := strings.TrimSpace(line)
	if idx := strings.IndexAny(s, " \t"); idx >= 0 {
		return strings.ToUpper(s[:idx]), strings.TrimSpace(s[idx+1:])
	}
	return strings.ToUpper(s), ""
}

func parseMailFromArg(arg string) (sender string, declaredSize int64, ok bool) {
	if len(arg) < 5 || !strings.EqualFold(arg[:5], "FROM:") {
		return "", 0, false
	}
	rest := strings.TrimSpace(arg[5:])
	if rest == "" {
		return "", 0, false
	}
	var addrPart, paramsPart string
	if rest[0] == '<' {
		end := strings.IndexByte(rest, '>')
		if end < 0 {
			return "", 0, false
		}
		addrPart = strings.TrimSpace(rest[1:end])
		paramsPart = strings.TrimSpace(rest[end+1:])
	} else {
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return "", 0, false
		}
		addrPart = fields[0]
		if len(fields) > 1 {
			paramsPart = strings.Join(fields[1:], " ")
		}
	}
	if strings.ContainsAny(addrPart, "\r\n\x00") {
		return "", 0, false
	}
	for _, tok := range strings.Fields(paramsPart) {
		if len(tok) > 5 && strings.EqualFold(tok[:5], "SIZE=") {
			if n, err := strconv.ParseInt(tok[5:], 10, 64); err == nil && n >= 0 {
				declaredSize = n
			}
		}
	}
	return strings.ToLower(addrPart), declaredSize, true
}

func parseRcptToArg(arg string) (string, bool) {
	if len(arg) < 3 || !strings.EqualFold(arg[:3], "TO:") {
		return "", false
	}
	rest := strings.TrimSpace(arg[3:])
	if rest == "" {
		return "", false
	}
	var addr string
	if rest[0] == '<' {
		end := strings.IndexByte(rest, '>')
		if end < 0 {
			return "", false
		}
		addr = strings.TrimSpace(rest[1:end])
	} else {
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return "", false
		}
		addr = fields[0]
	}
	// Reject relay/source-routing tricks (% hack, bang path, multiple @, whitespace/CRLF).
	if addr == "" || strings.ContainsAny(addr, " \t\r\n\x00%!,:") {
		return "", false
	}
	atIdx := strings.IndexByte(addr, '@')
	if atIdx <= 0 || atIdx != strings.LastIndexByte(addr, '@') || atIdx == len(addr)-1 {
		return "", false
	}
	return strings.ToLower(addr), true
}
