package driver

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/fdbase/plugins/ext-mail-archive/storage"
)

var (
	reUIDValidity  = regexp.MustCompile(`(?i)\[UIDVALIDITY\s+(\d+)\]`)
	reHighestMod   = regexp.MustCompile(`(?i)\[HIGHESTMODSEQ\s+(\d+)\]`)
	reFetchUID     = regexp.MustCompile(`(?i)\bUID\s+(\d+)`)
	reFetchSize    = regexp.MustCompile(`(?i)\bRFC822\.SIZE\s+(\d+)`)
	reFetchDate    = regexp.MustCompile(`(?i)\bINTERNALDATE\s+"([^"]+)"`)
	reLiteralTail  = regexp.MustCompile(`\{(\d+)\}\s*$`)
	reMsgIDHeader  = regexp.MustCompile(`(?im)^Message-ID:\s*<?([^>\r\n]+)>?`)
)

// IMAPDriver implements a pure-Go CGO_ENABLED=0 streaming IMAP4rev1/rev2 MailSourceDriver.
// Invariants:
//   - NEVER uses UID SEARCH UNSEEN or sequence numbers (MSN).
//   - ALWAYS fetches via BODY.PEEK[] so employee unread (\Seen) state is never mutated.
//   - Streams `{N}` literals directly into onMessage via io.LimitReader (zero full-message []byte allocation).
//   - Automatically sends RFC 2971 ID before SELECT for NetEase / 163 / 126.
//   - Auto-detects multilingual folders via SPECIAL-USE (RFC 6154) + IMAP Modified UTF-7 decoding.
type IMAPDriver struct {
	dialOpts DialerOptions
	limiter  *DomainLimiter
}

// NewIMAPDriver constructs an IMAPDriver with optional custom dialer and shared DomainLimiter.
func NewIMAPDriver(dialOpts DialerOptions, limiter *DomainLimiter) *IMAPDriver {
	if limiter == nil {
		limiter = NewDomainLimiter()
	}
	return &IMAPDriver{dialOpts: dialOpts, limiter: limiter}
}

func (d *IMAPDriver) Name() string { return "imap" }

type imapConn struct {
	conn   net.Conn
	br     *bufio.Reader
	bw     *bufio.Writer
	tagSeq int
	caps   map[string]bool
}

func (d *IMAPDriver) dialAndAuth(ctx context.Context, acc storage.MailAccount, creds *TransientCreds) (*imapConn, ProviderProfile, error) {
	prof := LookupProviderProfile(acc.ProviderPreset)
	host, _ := acc.Config["imap_host"].(string)
	if strings.TrimSpace(host) == "" {
		host = prof.DefaultIMAPHost
	}
	port := prof.DefaultIMAPPort
	switch v := acc.Config["imap_port"].(type) {
	case int:
		if v > 0 {
			port = v
		}
	case float64:
		if v > 0 {
			port = int(v)
		}
	}
	if strings.TrimSpace(host) == "" {
		return nil, prof, errors.New("imap: imap_host is required")
	}

	addr := net.JoinHostPort(strings.TrimSpace(host), strconv.Itoa(port))
	dialFn := d.dialOpts.DialContext
	if dialFn == nil {
		dialer := &net.Dialer{Timeout: 15 * time.Second}
		if d.dialOpts.UsePlainTCP {
			dialFn = dialer.DialContext
		} else {
			dialFn = safeIMAPDialContext(dialer)
		}
	}
	rawConn, err := dialFn(ctx, "tcp", addr)
	if err != nil {
		return nil, prof, fmt.Errorf("imap dial %s: %w", addr, err)
	}
	var conn net.Conn = rawConn
	if !d.dialOpts.UsePlainTCP {
		tlsCfg := d.dialOpts.TLSConfig
		if tlsCfg == nil {
			tlsCfg = &tls.Config{ServerName: strings.TrimSpace(host), MinVersion: tls.VersionTLS12}
		} else {
			tlsCfg = tlsCfg.Clone()
			if tlsCfg.ServerName == "" {
				tlsCfg.ServerName = strings.TrimSpace(host)
			}
		}
		tc := tls.Client(rawConn, tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, prof, fmt.Errorf("imap TLS handshake: %w", err)
		}
		conn = tc
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	ic := &imapConn{
		conn: conn,
		br:   bufio.NewReaderSize(conn, 32<<10),
		bw:   bufio.NewWriterSize(conn, 8<<10),
		caps: make(map[string]bool),
	}

	// Read server greeting.
	greeting, err := ic.br.ReadString('\n')
	if err != nil || !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(greeting)), "* OK") {
		ic.Close()
		return nil, prof, fmt.Errorf("imap unexpected greeting %q: %v", strings.TrimSpace(greeting), err)
	}
	ic.parseCapLine(greeting)

	// Query CAPABILITY.
	if lines, err := ic.cmdLines("CAPABILITY"); err == nil {
		for _, l := range lines {
			ic.parseCapLine(l)
		}
	}

	// Authenticate (XOAUTH2 or LOGIN).
	if creds == nil {
		ic.Close()
		return nil, prof, errors.New("imap: transient credentials are required")
	}
	user := strings.TrimSpace(creds.Username)
	if user == "" {
		user = strings.TrimSpace(acc.EmailAddress)
	}
	if strings.EqualFold(creds.AuthMode, "xoauth2") && strings.TrimSpace(creds.AccessToken) != "" {
		raw := fmt.Sprintf("user=%s\x01auth=Bearer %s\x01\x01", user, strings.TrimSpace(creds.AccessToken))
		b64 := base64.StdEncoding.EncodeToString([]byte(raw))
		if _, err := ic.cmdLines("AUTHENTICATE XOAUTH2 " + b64); err != nil {
			ic.Close()
			return nil, prof, fmt.Errorf("imap AUTHENTICATE XOAUTH2 failed: %s", scrubCreds(err.Error(), creds))
		}
	} else {
		qu, err := imapQuote(user)
		if err != nil {
			ic.Close()
			return nil, prof, err
		}
		qp, err := imapQuote(creds.Password)
		if err != nil {
			ic.Close()
			return nil, prof, err
		}
		if _, err := ic.cmdLines(fmt.Sprintf("LOGIN %s %s", qu, qp)); err != nil {
			ic.Close()
			return nil, prof, fmt.Errorf("imap LOGIN failed: %s", scrubCreds(err.Error(), creds))
		}
	}

	// Refresh post-auth capabilities.
	if lines, err := ic.cmdLines("CAPABILITY"); err == nil {
		for _, l := range lines {
			ic.parseCapLine(l)
		}
	}

	// NetEase / 163 / 126 / RFC 2971 ID command BEFORE SELECT!
	if prof.SendIDBeforeSelect || ic.caps["ID"] {
		_, _ = ic.cmdLines(`ID ("name" "FDBase-MailArchive" "version" "0.1.0" "vendor" "FDBase")`)
	}

	return ic, prof, nil
}

func (ic *imapConn) Close() {
	if ic == nil || ic.conn == nil {
		return
	}
	_, _ = ic.cmdLines("LOGOUT")
	_ = ic.conn.Close()
}

func (ic *imapConn) parseCapLine(line string) {
	upper := strings.ToUpper(line)
	idx := strings.Index(upper, "CAPABILITY")
	if idx < 0 {
		return
	}
	rest := upper[idx+len("CAPABILITY"):]
	rest = strings.TrimRight(rest, "]\r\n ")
	for _, tok := range strings.Fields(rest) {
		tok = strings.Trim(tok, "[]()")
		if tok != "" {
			ic.caps[tok] = true
		}
	}
}

func (ic *imapConn) nextTag() string {
	ic.tagSeq++
	return fmt.Sprintf("F%04d", ic.tagSeq)
}

func (ic *imapConn) cmdLines(cmd string) ([]string, error) {
	tag := ic.nextTag()
	if _, err := fmt.Fprintf(ic.bw, "%s %s\r\n", tag, cmd); err != nil {
		return nil, err
	}
	if err := ic.bw.Flush(); err != nil {
		return nil, err
	}
	var lines []string
	for {
		line, err := ic.br.ReadString('\n')
		if err != nil {
			return lines, err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if m := reLiteralTail.FindStringSubmatch(trimmed); len(m) == 2 {
			n, _ := strconv.ParseInt(m[1], 10, 64)
			if n > 0 {
				buf := make([]byte, min(n, 256<<10))
				if n <= int64(len(buf)) {
					if _, err := io.ReadFull(ic.br, buf[:n]); err != nil {
						return lines, err
					}
					lines = append(lines, trimmed+"\n"+string(buf[:n]))
				} else {
					if _, err := io.CopyN(io.Discard, ic.br, n); err != nil {
						return lines, err
					}
					lines = append(lines, trimmed)
				}
			}
			continue
		}
		if strings.HasPrefix(trimmed, tag+" ") {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, tag+" "))
			if !strings.HasPrefix(strings.ToUpper(rest), "OK") {
				return lines, fmt.Errorf("imap %s failed: %s", strings.Fields(cmd)[0], rest)
			}
			lines = append(lines, rest)
			return lines, nil
		}
		lines = append(lines, trimmed)
	}
}

// Probe connects, negotiates capabilities, and returns server extensions.
func (d *IMAPDriver) Probe(ctx context.Context, acc storage.MailAccount, creds *TransientCreds) (*ProbeResult, error) {
	ic, _, err := d.dialAndAuth(ctx, acc, creds)
	if err != nil {
		return &ProbeResult{OK: false, Message: err.Error()}, err
	}
	defer ic.Close()
	caps := make([]string, 0, len(ic.caps))
	for k := range ic.caps {
		caps = append(caps, k)
	}
	sort.Strings(caps)
	return &ProbeResult{
		OK:           true,
		Capabilities: caps,
		HasCONDSTORE: ic.caps["CONDSTORE"],
		HasQRESYNC:   ic.caps["QRESYNC"],
		HasID:        ic.caps["ID"],
		HasSpecial:   ic.caps["SPECIAL-USE"],
		Message:      "imap probe ok",
	}, nil
}

// DiscoverFolders lists all folders via SPECIAL-USE (RFC 6154) and Modified UTF-7 multilingual matching.
func (d *IMAPDriver) DiscoverFolders(ctx context.Context, acc storage.MailAccount, creds *TransientCreds) ([]RemoteFolder, error) {
	ic, _, err := d.dialAndAuth(ctx, acc, creds)
	if err != nil {
		return nil, err
	}
	defer ic.Close()

	listCmd := `LIST "" "*"`
	if ic.caps["SPECIAL-USE"] {
		listCmd = `LIST "" "*" RETURN (SPECIAL-USE)`
	}
	lines, err := ic.cmdLines(listCmd)
	if err != nil {
		lines, err = ic.cmdLines(`LIST "" "*"`)
		if err != nil {
			return nil, err
		}
	}

	var folders []RemoteFolder
	hasAllMail := false
	for _, line := range lines {
		rf, ok := parseIMAPListLine(line)
		if !ok {
			continue
		}
		if rf.SpecialUse == "archive" && strings.Contains(strings.ToLower(rf.RemoteName), "all mail") {
			hasAllMail = true
		}
		folders = append(folders, rf)
	}
	// If Gmail [Gmail]/All Mail virtual aggregate folder is present, skip redundant single-label sync.
	if hasAllMail {
		for i := range folders {
			if folders[i].SpecialUse == "custom" {
				folders[i].SyncPolicy = "skip"
			}
		}
	}
	return folders, nil
}

// SyncWindow executes incremental, hot-window, chained cold-slice, or UIDVALIDITY reconciliation sync
// using strictly BODY.PEEK[] and streaming literal reads (zero full-message []byte allocation).
func (d *IMAPDriver) SyncWindow(
	ctx context.Context,
	req SyncWindowRequest,
	creds *TransientCreds,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
) (*SyncWindowResult, error) {
	prof := LookupProviderProfile(req.Account.ProviderPreset)
	bucket := req.Account.ProviderBucket
	if bucket == "" {
		bucket = prof.Preset
	}
	relDomain, err := d.limiter.Acquire(ctx, "dom:"+bucket, prof.MaxConnPerDomain)
	if err != nil {
		return nil, err
	}
	defer relDomain()
	relAcc, err := d.limiter.Acquire(ctx, "acc:"+req.Account.ID, prof.MaxConnPerAccount)
	if err != nil {
		return nil, err
	}
	defer relAcc()

	ic, _, err := d.dialAndAuth(ctx, req.Account, creds)
	if err != nil {
		return nil, err
	}
	defer ic.Close()

	qFolder, err := imapQuote(req.Folder.RemoteName)
	if err != nil {
		return nil, err
	}
	// EXAMINE opens read-only so server flags (like \Seen) are physically guaranteed immutable!
	selLines, err := ic.cmdLines("EXAMINE " + qFolder)
	if err != nil {
		return nil, fmt.Errorf("imap EXAMINE %s: %w", req.Folder.RemoteName, err)
	}

	res := &SyncWindowResult{
		UIDValidity:       req.Folder.UIDValidity,
		LastUID:           req.Folder.LastUID,
		HighestModSeq:     req.Folder.HighestModSeq,
		BackfillOldestUID: req.Folder.BackfillOldestUID,
	}
	for _, l := range selLines {
		if m := reUIDValidity.FindStringSubmatch(l); len(m) == 2 {
			res.UIDValidity, _ = strconv.ParseInt(m[1], 10, 64)
		}
		if m := reHighestMod.FindStringSubmatch(l); len(m) == 2 {
			res.HighestModSeq, _ = strconv.ParseInt(m[1], 10, 64)
		}
	}

	// Detect UIDVALIDITY reset -> zero-body lightweight metadata reconciliation!
	if req.Folder.UIDValidity > 0 && res.UIDValidity > 0 && res.UIDValidity != req.Folder.UIDValidity {
		if err := d.reconcileUIDValidity(ctx, ic, req, res, onMessage); err != nil {
			return res, err
		}
		return res, nil
	}

	// Determine target UIDs to fetch based on mode (NEVER UID SEARCH UNSEEN!).
	var uids []uint64
	switch req.Mode {
	case "hot_window":
		since := req.HotSince
		if since.IsZero() {
			since = time.Now().UTC().AddDate(0, 0, -30)
		}
		searchCmd := fmt.Sprintf("UID SEARCH SINCE %s", since.UTC().Format("02-Jan-2006"))
		uids, err = ic.uidSearch(searchCmd)
		if err != nil {
			return res, err
		}
		sort.Slice(uids, func(i, j int) bool { return uids[i] > uids[j] }) // newest first
		maxMsgs := req.MaxMessages
		if maxMsgs <= 0 {
			maxMsgs = 2000
		}
		if len(uids) > maxMsgs {
			uids = uids[:maxMsgs]
		}
		sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
		if len(uids) > 0 {
			res.BackfillOldestUID = int64(uids[0])
		}
	case "cold_slice":
		lo := req.SliceMinUID
		hi := req.SliceMaxUID
		if lo == 0 {
			lo = 1
		}
		if hi == 0 || hi < lo {
			res.BackfillDone = true
			return res, nil
		}
		uids, err = ic.uidSearch(fmt.Sprintf("UID SEARCH UID %d:%d", lo, hi))
		if err != nil {
			return res, err
		}
		res.BackfillOldestUID = int64(lo)
		if lo <= 1 {
			res.BackfillDone = true
		}
	default: // "incremental"
		startUID := uint64(req.Folder.LastUID) + 1
		uids, err = ic.uidSearch(fmt.Sprintf("UID SEARCH UID %d:*", startUID))
		if err != nil {
			return res, err
		}
		// Filter out UIDs <= LastUID (RFC 3501 returns the highest UID when startUID > maxUID).
		filtered := uids[:0]
		for _, u := range uids {
			if int64(u) > req.Folder.LastUID {
				filtered = append(filtered, u)
			}
		}
		uids = filtered
	}

	maxBatch := prof.MaxFetchBatch
	if req.MaxMessages > 0 && req.MaxMessages < maxBatch {
		maxBatch = req.MaxMessages
	}
	for i := 0; i < len(uids); i += maxBatch {
		end := min(i+maxBatch, len(uids))
		batch := uids[i:end]
		if err := ic.streamFetchBatch(ctx, req.Folder.RemoteName, res.UIDValidity, batch, onMessage, res); err != nil {
			return res, err
		}
	}
	return res, nil
}

// reconcileUIDValidity fetches lightweight (UID INTERNALDATE RFC822.SIZE BODY.PEEK[HEADER.FIELDS (MESSAGE-ID)])
// to re-bind existing messages with ZERO body download, downloading only genuinely unseen messages.
func (d *IMAPDriver) reconcileUIDValidity(
	ctx context.Context,
	ic *imapConn,
	req SyncWindowRequest,
	res *SyncWindowResult,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
) error {
	lines, err := ic.cmdLines(`UID FETCH 1:* (UID INTERNALDATE RFC822.SIZE BODY.PEEK[HEADER.FIELDS (MESSAGE-ID)])`)
	if err != nil {
		return err
	}
	var missingUIDs []uint64
	for _, line := range lines {
		mUID := reFetchUID.FindStringSubmatch(line)
		if len(mUID) != 2 {
			continue
		}
		uid, _ := strconv.ParseUint(mUID[1], 10, 64)
		if int64(uid) > res.LastUID {
			res.LastUID = int64(uid)
		}
		var rfcID string
		if mID := reMsgIDHeader.FindStringSubmatch(line); len(mID) == 2 {
			rfcID = strings.ToLower(strings.TrimSpace(mID[1]))
		}
		if rfcID != "" && req.KnownMessageIDLookup != nil {
			if existingID, ok := req.KnownMessageIDLookup(ctx, rfcID); ok {
				res.ReconciledUIDs = append(res.ReconciledUIDs, ReconciledUID{
					MessageID: existingID,
					NewUID:    uid,
				})
				continue
			}
		}
		missingUIDs = append(missingUIDs, uid)
	}
	if len(missingUIDs) > 0 {
		return ic.streamFetchBatch(ctx, req.Folder.RemoteName, res.UIDValidity, missingUIDs, onMessage, res)
	}
	return nil
}

func (ic *imapConn) uidSearch(cmd string) ([]uint64, error) {
	lines, err := ic.cmdLines(cmd)
	if err != nil {
		return nil, err
	}
	var uids []uint64
	for _, l := range lines {
		if !strings.HasPrefix(strings.ToUpper(l), "* SEARCH") {
			continue
		}
		fields := strings.Fields(l)
		for _, f := range fields[2:] {
			if u, err := strconv.ParseUint(f, 10, 64); err == nil && u > 0 {
				uids = append(uids, u)
			}
		}
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	return uids, nil
}

func (ic *imapConn) streamFetchBatch(
	ctx context.Context,
	folderName string,
	uidValidity int64,
	uids []uint64,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
	res *SyncWindowResult,
) error {
	if len(uids) == 0 {
		return nil
	}
	parts := make([]string, len(uids))
	for i, u := range uids {
		parts[i] = strconv.FormatUint(u, 10)
	}
	tag := ic.nextTag()
	// Strictly BODY.PEEK[] to guarantee \Seen flag is NEVER altered!
	cmd := fmt.Sprintf("%s UID FETCH %s (UID INTERNALDATE RFC822.SIZE BODY.PEEK[])\r\n", tag, strings.Join(parts, ","))
	if _, err := ic.bw.WriteString(cmd); err != nil {
		return err
	}
	if err := ic.bw.Flush(); err != nil {
		return err
	}

	for {
		line, err := ic.br.ReadString('\n')
		if err != nil {
			return err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(trimmed, tag+" ") {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, tag+" "))
			if !strings.HasPrefix(strings.ToUpper(rest), "OK") {
				return fmt.Errorf("imap UID FETCH failed: %s", rest)
			}
			return nil
		}

		mLit := reLiteralTail.FindStringSubmatch(trimmed)
		if len(mLit) != 2 {
			continue
		}
		litSize, convErr := strconv.ParseInt(mLit[1], 10, 64)
		const maxIMAPLiteralBytes int64 = 128 << 20
		if convErr != nil || litSize < 0 || litSize > maxIMAPLiteralBytes {
			return fmt.Errorf("imap literal size %q exceeds ceiling %d", mLit[1], maxIMAPLiteralBytes)
		}

		var uid uint64
		if m := reFetchUID.FindStringSubmatch(trimmed); len(m) == 2 {
			uid, _ = strconv.ParseUint(m[1], 10, 64)
		}
		var msgSize int64 = litSize
		if m := reFetchSize.FindStringSubmatch(trimmed); len(m) == 2 {
			msgSize, _ = strconv.ParseInt(m[1], 10, 64)
		}
		internalDate := time.Now().UTC()
		if m := reFetchDate.FindStringSubmatch(trimmed); len(m) == 2 {
			if t, tErr := time.Parse("02-Jan-2006 15:04:05 -0700", m[1]); tErr == nil {
				internalDate = t.UTC()
			} else if t, tErr := time.Parse("2-Jan-2006 15:04:05 -0700", m[1]); tErr == nil {
				internalDate = t.UTC()
			}
		}

		env := RawMessageEnvelope{
			RemoteFolderID: folderName,
			RemoteUID:      uid,
			RemoteMsgID:    fmt.Sprintf("%d:%d", uidValidity, uid),
			InternalDate:   internalDate,
			SizeBytes:      msgSize,
		}

		// Stream literal directly from bufio.Reader via LimitReader (zero full-email []byte allocation!).
		lr := &io.LimitedReader{R: ic.br, N: litSize}
		var cbErr error
		if onMessage != nil {
			cbErr = onMessage(ctx, env, lr)
		}
		// Always drain any unread literal bytes to keep IMAP framing intact.
		if lr.N > 0 {
			if _, dErr := io.Copy(io.Discard, lr); dErr != nil {
				return dErr
			}
		}
		if cbErr != nil {
			return cbErr
		}
		res.FetchedCount++
		if int64(uid) > res.LastUID {
			res.LastUID = int64(uid)
		}
	}
}

func imapQuote(s string) (string, error) {
	if strings.ContainsAny(s, "\r\n\x00") {
		return "", errors.New("imap: forbidden CR, LF, or NUL in quoted string")
	}
	esc := strings.ReplaceAll(s, `\`, `\\`)
	esc = strings.ReplaceAll(esc, `"`, `\"`)
	return `"` + esc + `"`, nil
}

func scrubCreds(msg string, creds *TransientCreds) string {
	if creds == nil || msg == "" {
		return msg
	}
	out := msg
	for _, sec := range []string{creds.Password, creds.AccessToken} {
		if s := strings.TrimSpace(sec); s != "" {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	return out
}

var (
	imapCGNAT     = netip.MustParsePrefix("100.64.0.0/10")
	imapBenchmark = netip.MustParsePrefix("198.18.0.0/15")
	imapAWSMetaV6 = netip.MustParseAddr("fd00:ec2::254")
)

func isBlockedIMAPAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() || !addr.IsGlobalUnicast() {
		return true
	}
	return imapCGNAT.Contains(addr) || imapBenchmark.Contains(addr) || addr == imapAWSMetaV6
}

func safeIMAPDialContext(dialer *net.Dialer) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("imap: invalid address %q", address)
		}
		h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
		if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") ||
			h == "metadata.google.internal" || h == "metadata.goog" {
			return nil, fmt.Errorf("imap: forbidden outbound host %q", host)
		}
		if ip, err := netip.ParseAddr(h); err == nil {
			if isBlockedIMAPAddr(ip) {
				return nil, fmt.Errorf("imap: blocked non-public IP %s", ip.String())
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, h)
		if err != nil || len(addrs) == 0 {
			return nil, fmt.Errorf("imap: dns lookup failed for %q", host)
		}
		for _, r := range addrs {
			ip, ok := netip.AddrFromSlice(r.IP)
			if !ok || isBlockedIMAPAddr(ip) {
				return nil, fmt.Errorf("imap: resolved private/metadata IP blocked for %q", host)
			}
		}
		first, _ := netip.AddrFromSlice(addrs[0].IP)
		return dialer.DialContext(ctx, network, net.JoinHostPort(first.Unmap().String(), port))
	}
}

// parseIMAPListLine parses `* LIST (\Sent \HasNoChildren) "/" "&XfJT0ZAB-"` into RemoteFolder.
func parseIMAPListLine(line string) (RemoteFolder, bool) {
	if !strings.HasPrefix(strings.ToUpper(line), "* LIST ") {
		return RemoteFolder{}, false
	}
	rest := line[len("* LIST "):]
	if !strings.HasPrefix(rest, "(") {
		return RemoteFolder{}, false
	}
	closeParen := strings.IndexByte(rest, ')')
	if closeParen < 0 {
		return RemoteFolder{}, false
	}
	attrStr := rest[1:closeParen]
	attrs := strings.Fields(attrStr)
	after := strings.TrimSpace(rest[closeParen+1:])

	// Parse delimiter (quoted char or NIL).
	var delim string
	if strings.HasPrefix(strings.ToUpper(after), "NIL") {
		after = strings.TrimSpace(after[3:])
	} else if strings.HasPrefix(after, `"`) {
		endQ := strings.IndexByte(after[1:], '"')
		if endQ < 0 {
			return RemoteFolder{}, false
		}
		delim = after[1 : 1+endQ]
		after = strings.TrimSpace(after[2+endQ:])
	}

	remoteName := strings.Trim(after, `"`)
	if remoteName == "" {
		return RemoteFolder{}, false
	}
	displayName := DecodeModifiedUTF7(remoteName)
	role, policy := ClassifyFolder(attrs, displayName, remoteName)
	return RemoteFolder{
		RemoteName:  remoteName,
		DisplayName: displayName,
		Delimiter:   delim,
		SpecialUse:  role,
		SyncPolicy:  policy,
		Attributes:  attrs,
	}, true
}

// ClassifyFolder determines canonical SpecialUse role and default SyncPolicy using
// RFC 6154 SPECIAL-USE attributes first, falling back to multilingual folder name matching.
func ClassifyFolder(attrs []string, displayName, remoteName string) (role string, policy string) {
	for _, a := range attrs {
		switch strings.ToLower(a) {
		case `\noselect`:
			return "custom", "skip"
		case `\inbox`:
			return "inbox", "sync"
		case `\sent`:
			return "sent", "sync"
		case `\all`, `\archive`:
			return "archive", "sync"
		case `\drafts`:
			return "drafts", "skip"
		case `\trash`:
			return "trash", "skip"
		case `\junk`:
			return "junk", "skip"
		}
	}

	// Fallback: multilingual display name / remote name classification.
	leaf := displayName
	if idx := strings.LastIndexAny(leaf, "/."); idx >= 0 {
		leaf = leaf[idx+1:]
	}
	low := strings.ToLower(strings.TrimSpace(leaf))
	fullLow := strings.ToLower(strings.TrimSpace(displayName))
	if low == "" {
		low = strings.ToLower(strings.TrimSpace(remoteName))
	}

	switch {
	case low == "inbox" || low == "收件箱" || low == "受信トレイ":
		return "inbox", "sync"
	case low == "sent" || low == "sent items" || low == "sent messages" || low == "sent mail" ||
		low == "已发送" || low == "发件箱" || low == "已发邮件" || low == "寄件備份" ||
		low == "送信済み" || low == "보낸편지함" || low == "gesendet" || low == "envoyés" ||
		strings.Contains(fullLow, "sent mail"):
		return "sent", "sync"
	case low == "archive" || low == "all mail" || low == "归档" || low == "所有邮件" || strings.Contains(fullLow, "all mail"):
		return "archive", "sync"
	case low == "drafts" || low == "草稿箱" || low == "草稿":
		return "drafts", "skip"
	case low == "trash" || low == "deleted items" || low == "deleted messages" || low == "已删除" || low == "废纸篓":
		return "trash", "skip"
	case low == "junk" || low == "spam" || low == "垃圾邮件" || low == "广告邮件":
		return "junk", "skip"
	default:
		return "custom", "sync"
	}
}

// DecodeModifiedUTF7 decodes RFC 3501 §5.1.3 IMAP Modified UTF-7 folder names (e.g. `&XfJT0ZAB-` -> `已发送`).
func DecodeModifiedUTF7(s string) string {
	if !strings.ContainsRune(s, '&') {
		return s
	}
	var out strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '&' {
			out.WriteByte(s[i])
			i++
			continue
		}
		dash := strings.IndexByte(s[i+1:], '-')
		if dash < 0 {
			out.WriteString(s[i:])
			break
		}
		if dash == 0 {
			out.WriteByte('&')
			i += 2
			continue
		}
		encoded := strings.ReplaceAll(s[i+1:i+1+dash], ",", "/")
		raw, err := base64.RawStdEncoding.DecodeString(encoded)
		if err != nil || len(raw)%2 != 0 {
			out.WriteString(s[i : i+2+dash])
			i += 2 + dash
			continue
		}
		u16 := make([]uint16, len(raw)/2)
		for j := 0; j < len(u16); j++ {
			u16[j] = uint16(raw[2*j])<<8 | uint16(raw[2*j+1])
		}
		for _, r := range utf16.Decode(u16) {
			out.WriteRune(r)
		}
		i += 2 + dash
	}
	return out.String()
}
