package mime

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	stdmime "mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/fdbase/plugins/ext-mail-archive/cas"
	"github.com/fdbase/plugins/ext-mail-archive/storage"
)

const (
	// Hard circuit-breaker ceilings (ADR-0014 §4.3).
	DefaultMaxMessageBytes    int64 = 128 << 20 // 128 MiB per email
	DefaultMaxAttachmentBytes int64 = 50 << 20  // 50 MiB per attachment
	DefaultMaxBodyTextBytes   int64 = 2 << 20   // 2 MiB extracted text cap
	DefaultSpillThreshold     int64 = 512 << 10 // > 512 KiB spills to bounded TMPDIR file (keeps worker RAM <= 4 MiB)
	DefaultMaxNestingDepth          = 16
	DefaultMaxPartCount             = 256
)

var (
	ErrMessageTooLarge = errors.New("mime: message exceeds hard size limit")

	// Headers strictly stripped from headers_safe_json to prevent BCC leakage.
	forbiddenSafeHeaders = map[string]bool{
		"bcc":                             true,
		"x-bcc":                           true,
		"resent-bcc":                      true,
		"x-ms-exchange-organization-bcc":  true,
		"delivered-to":                    true,
		"x-original-to":                   true,
		"envelope-to":                     true,
	}

	reSubjectPrefix = regexp.MustCompile(`(?i)^\s*((re|fwd|fw|回复|答复|转发|转|aw|sv|tr)\s*[:：]\s*)+`)
	reMultiSpace    = regexp.MustCompile(`\s+`)
)

// ParserConfig tunes streaming parser limits and WORM retention behavior.
type ParserConfig struct {
	MaxMessageBytes    int64
	MaxAttachmentBytes int64
	MaxBodyTextBytes   int64
	SpillThreshold     int64
	MaxNestingDepth    int
	MaxPartCount       int
	TempDir            string
	// WORMPolicy: "adaptive_dkim" (default, 2A) | "full_worm" | "cas_stripped"
	WORMPolicy string
}

func (c *ParserConfig) withDefaults() ParserConfig {
	out := *c
	if out.MaxMessageBytes <= 0 {
		out.MaxMessageBytes = DefaultMaxMessageBytes
	}
	if out.MaxAttachmentBytes <= 0 {
		out.MaxAttachmentBytes = DefaultMaxAttachmentBytes
	}
	if out.MaxBodyTextBytes <= 0 {
		out.MaxBodyTextBytes = DefaultMaxBodyTextBytes
	}
	if out.SpillThreshold <= 0 {
		out.SpillThreshold = DefaultSpillThreshold
	}
	if out.MaxNestingDepth <= 0 {
		out.MaxNestingDepth = DefaultMaxNestingDepth
	}
	if out.MaxPartCount <= 0 {
		out.MaxPartCount = DefaultMaxPartCount
	}
	if out.WORMPolicy == "" {
		out.WORMPolicy = "adaptive_dkim"
	}
	return out
}

// ParseOptions carries per-message context from MailSourceDriver into streaming MIME parsing.
type ParseOptions struct {
	OrgID              string
	OriginSpaceID      string
	SourceFolderRole   string // inbox|sent|journal|archive|...
	InternalDate       time.Time
	EnvelopeSender     string
	EnvelopeRecipients []string
	ForcePutBlobs      map[string]bool // sha256 -> true when recovering from concurrent GC 'deleting'
}

// ParsedResult is the structured, zero-Base64 result of single-pass streaming MIME parsing.
type ParsedResult struct {
	Message           storage.MailMessage
	ThreadRootHash    string
	NormalizedSubject string
	Attachments       []storage.MailAttachment
	ExtractedBCC      []storage.MailBCCSecret
	BlobsTracked      []storage.MailBlobLedger
	HasCompleteDKIM   bool
	RawHTML           string
	Truncated         bool
}

// StreamingParser parses arbitrary RFC 5322 email streams with <= 4 MiB peak RAM per worker,
// streaming attachments and WORM .eml archives straight into L2-CAS-01 / LocalCAS.
type StreamingParser struct {
	cfg ParserConfig
	cas cas.Store
}

// NewStreamingParser constructs a streaming MIME-to-CAS parser.
func NewStreamingParser(casStore cas.Store, cfg ParserConfig) *StreamingParser {
	return &StreamingParser{
		cfg: cfg.withDefaults(),
		cas: casStore,
	}
}

// ParseStream ingests rawStream in a bounded-memory streaming pass:
//  1. Tees bytes into a SHA-256 hasher and a small memory buffer (spilling to TMPDIR if > 512 KiB);
//  2. Unwraps Exchange Envelope Journaling (`X-MS-Journal-Report`) if present to preserve true BCC;
//  3. Walks MIME parts with depth/count/size circuit breakers, streaming decoded attachments to CAS;
//  4. Computes StableContentFP (volatile-header-free) and CanonicalDedupKey;
//  5. Stores compressed WORM .eml in CAS per WORMPolicy (adaptive_dkim retains full .eml for DKIM/journal).
func (p *StreamingParser) ParseStream(ctx context.Context, rawStream io.Reader, opts ParseOptions) (*ParsedResult, error) {
	if rawStream == nil {
		return nil, errors.New("mime: raw stream is nil")
	}
	if strings.TrimSpace(opts.OrgID) == "" {
		return nil, errors.New("mime: org_id is required")
	}

	// Spool bounded stream (<= 512 KiB stays in RAM; larger messages spill to TMPDIR file and auto-remove).
	sp, err := spoolStream(rawStream, p.cfg.SpillThreshold, p.cfg.MaxMessageBytes, p.cfg.TempDir)
	if err != nil {
		return nil, err
	}
	defer sp.Close()

	res := &ParsedResult{
		Truncated: sp.truncated,
	}

	// Open stream reader for MIME walk.
	r, err := sp.Reader()
	if err != nil {
		return nil, err
	}
	defer r.Close()

	var unwrappedSpool *spooledStream
	defer func() {
		if unwrappedSpool != nil {
			unwrappedSpool.Close()
		}
	}()

	parseErr := p.parseRFC5322(ctx, r, opts, res, 0, &unwrappedSpool)
	if parseErr != nil {
		// Never drop an email due to corrupt MIME boundary: preserve raw .eml and mark partial!
		res.Message.ParseStatus = "partial"
	} else if res.Message.ParseStatus == "" {
		res.Message.ParseStatus = "ok"
	}

	// Attach envelope recipients from Journaling/SMTP Sink that are NOT in To/Cc as BCC secrets!
	if len(opts.EnvelopeRecipients) > 0 {
		mergeEnvelopeBCC(res, opts.EnvelopeRecipients)
	}

	// Compute StableContentFP & CanonicalDedupKey AFTER full body+attachments extraction.
	attSHAs := make([]string, 0, len(res.Attachments))
	for _, a := range res.Attachments {
		if !a.IsInline {
			attSHAs = append(attSHAs, a.BlobSHA256)
		}
	}
	sort.Strings(attSHAs)
	res.Message.StableContentFP = ComputeStableContentFP(res.Message.FromAddress, res.NormalizedSubject, res.Message.CleanBodyText, attSHAs)
	res.Message.CanonicalDedupKey = ComputeCanonicalDedupKey(res.Message.RFCMessageID, res.Message.FromAddress, res.Message.SentAt, res.Message.StableContentFP)
	res.ThreadRootHash = computeThreadRootHash(res.Message.RFCMessageID, res.Message.InReplyTo, res.Message.ReferencesIDs, res.NormalizedSubject, res.Message.FromAddress)

	// Determine evidence grade: full_dkim > journal_wrapped > sent_only.
	if res.HasCompleteDKIM {
		res.Message.EvidenceGrade = storage.EvidenceFullDKIM
	} else if strings.EqualFold(opts.SourceFolderRole, "journal") {
		res.Message.EvidenceGrade = storage.EvidenceJournalWrapped
	} else {
		res.Message.EvidenceGrade = storage.EvidenceSentOnly
	}

	// Decide whether to retain compressed full .eml in CAS per WORMPolicy (Decision 2A: adaptive_dkim).
	// CRITICAL (Blocker-B1): for Exchange X-MS-Journal-Report wrappers, archive ONLY the unwrapped
	// inner message/rfc822 spool — NEVER the outer journal report containing plaintext BCC!
	archiveSpool := sp
	if unwrappedSpool != nil {
		archiveSpool = unwrappedSpool
	}
	retainFullEML := p.cfg.WORMPolicy == "full_worm" ||
		(p.cfg.WORMPolicy == "adaptive_dkim" && (res.HasCompleteDKIM || strings.EqualFold(opts.SourceFolderRole, "journal") || res.Message.ParseStatus != "ok"))

	if p.cas != nil && retainFullEML {
		if err := p.archiveRawEML(ctx, archiveSpool, opts, res); err != nil {
			return nil, fmt.Errorf("mime: archive raw eml: %w", err)
		}
	}

	res.Message.OrgID = opts.OrgID
	res.Message.OriginSpaceID = opts.OriginSpaceID
	res.Message.HasAttachments = false
	var realAttCount int16
	for _, a := range res.Attachments {
		if !a.IsInline {
			realAttCount++
		}
	}
	res.Message.AttachmentCount = realAttCount
	res.Message.HasAttachments = realAttCount > 0
	res.Message.RawSizeBytes = archiveSpool.size
	if res.Message.Snippet == "" {
		res.Message.Snippet = makeSnippet(res.Message.CleanBodyText, 280)
	}
	return res, nil
}

func (p *StreamingParser) archiveRawEML(ctx context.Context, sp *spooledStream, opts ParseOptions, res *ParsedResult) error {
	src, err := sp.Reader()
	if err != nil {
		return err
	}
	defer src.Close()

	// Compress .eml streaming into a temp spool so we compute exact compressed SHA-256 without buffering in RAM.
	gzSpool, err := compressToSpool(src, p.cfg.SpillThreshold, p.cfg.TempDir)
	if err != nil {
		return err
	}
	defer gzSpool.Close()

	cr, err := gzSpool.Reader()
	if err != nil {
		return err
	}
	defer cr.Close()

	forcePut := opts.ForcePutBlobs[gzSpool.sha256Hex]
	meta, err := cas.PutWithDedup(ctx, p.cas, opts.OrgID, gzSpool.sha256Hex, "message/rfc822+gzip", cr, gzSpool.size, forcePut)
	if err != nil {
		return err
	}
	res.Message.RawEMLSHA256 = gzSpool.sha256Hex
	res.Message.RawEMLBlobKey = meta.BlobKey
	res.Message.RawEMLCompressed = true
	res.BlobsTracked = append(res.BlobsTracked, storage.MailBlobLedger{
		OrgID:      opts.OrgID,
		BlobSHA256: gzSpool.sha256Hex,
		BlobKey:    meta.BlobKey,
		BlobKind:   "raw_eml",
		SizeBytes:  gzSpool.size,
		RefCount:   1,
	})
	return nil
}

func (p *StreamingParser) parseRFC5322(ctx context.Context, r io.Reader, opts ParseOptions, res *ParsedResult, depth int, unwrappedSpool **spooledStream) error {
	if depth > p.cfg.MaxNestingDepth {
		return errors.New("mime: nesting depth limit exceeded")
	}
	br := bufio.NewReaderSize(r, 32<<10)
	msg, err := mail.ReadMessage(br)
	if err != nil {
		return fmt.Errorf("parse RFC5322 header: %w", err)
	}

	// Detect Exchange Envelope Journaling wrapper (X-MS-Journal-Report; value is commonly empty).
	if depth == 0 {
		if _, isJournal := msg.Header["X-Ms-Journal-Report"]; isJournal {
			if unwrapped, unwrapErr := p.unwrapJournalReport(ctx, msg, opts, res, unwrappedSpool); unwrapErr == nil && unwrapped {
				return nil
			}
		}
	}

	// Parse core RFC 5322 headers.
	res.Message.RFCMessageID = normalizeMsgID(msg.Header.Get("Message-ID"))
	res.Message.InReplyTo = normalizeMsgID(msg.Header.Get("In-Reply-To"))
	res.Message.ReferencesIDs = parseMessageIDList(msg.Header.Get("References"))
	res.Message.Subject = DecodeHeader(msg.Header.Get("Subject"))
	res.NormalizedSubject = NormalizeSubject(res.Message.Subject)

	if fromRaw := strings.TrimSpace(msg.Header.Get("From")); fromRaw != "" {
		if addr, err := parseSingleAddress(fromRaw); err == nil {
			res.Message.FromAddress = strings.ToLower(strings.TrimSpace(addr.Address))
			res.Message.FromName = DecodeHeader(addr.Name)
		} else {
			res.Message.FromAddress = strings.ToLower(extractBareEmail(fromRaw))
		}
	}
	res.Message.ToAddresses = parseAddressList(strings.Join(msg.Header[textproto.CanonicalMIMEHeaderKey("To")], ", "))
	res.Message.CcAddresses = parseAddressList(strings.Join(msg.Header[textproto.CanonicalMIMEHeaderKey("Cc")], ", "))

	// Extract ALL BCC header occurrences strictly into isolated ExtractedBCC (NEVER in MailMessage or HeadersSafe!).
	seenBCC := make(map[string]bool)
	for _, bccHeader := range []string{"Bcc", "X-Bcc", "Resent-Bcc", "X-MS-Exchange-Organization-BCC"} {
		for _, rawVal := range msg.Header[textproto.CanonicalMIMEHeaderKey(bccHeader)] {
			for _, addr := range parseAddressEntries(rawVal) {
				normAddr := strings.ToLower(strings.TrimSpace(addr.Address))
				if normAddr == "" || seenBCC[normAddr] {
					continue
				}
				seenBCC[normAddr] = true
				res.ExtractedBCC = append(res.ExtractedBCC, storage.MailBCCSecret{
					OrgID:          opts.OrgID,
					BCCAddress:     normAddr,
					BCCDisplayName: DecodeHeader(addr.Name),
				})
			}
		}
	}

	// Parse Date with sanity guard (fallback to InternalDate if corrupt/extreme clock skew).
	sentAt := opts.InternalDate.UTC()
	if dateStr := strings.TrimSpace(msg.Header.Get("Date")); dateStr != "" {
		if t, err := mail.ParseDate(dateStr); err == nil {
			tu := t.UTC()
			if tu.Year() >= 1975 && tu.Before(time.Now().UTC().Add(48*time.Hour)) {
				sentAt = tu
			}
		}
	}
	if sentAt.IsZero() {
		sentAt = time.Now().UTC()
	}
	res.Message.SentAt = sentAt

	// Populate safe headers (explicitly excluding all BCC/envelope headers) & check DKIM/Received chain.
	safeHeaders := make(map[string]string)
	hasDKIM := false
	hasReceived := false
	for k, vals := range msg.Header {
		lk := strings.ToLower(strings.TrimSpace(k))
		if forbiddenSafeHeaders[lk] || len(vals) == 0 {
			continue
		}
		switch lk {
		case "dkim-signature":
			hasDKIM = true
			safeHeaders[lk] = vals[0]
		case "received":
			hasReceived = true
			safeHeaders["received_hops"] = fmt.Sprintf("%d", len(vals))
		case "authentication-results", "arc-seal", "spf", "list-unsubscribe", "auto-submitted", "precedence", "x-fdbase-outbound-id", "thread-index":
			safeHeaders[lk] = vals[0]
		}
	}
	res.Message.HeadersSafe = safeHeaders
	res.HasCompleteDKIM = hasDKIM && hasReceived
	if authRes := strings.ToLower(safeHeaders["authentication-results"]); strings.Contains(authRes, "dkim=pass") {
		res.Message.DKIMSPFStatus = "pass"
	} else if strings.Contains(authRes, "dkim=fail") || strings.Contains(authRes, "spf=fail") {
		res.Message.DKIMSPFStatus = "fail"
	} else if hasDKIM {
		res.Message.DKIMSPFStatus = "warn"
	} else {
		res.Message.DKIMSPFStatus = "unknown"
	}

	ct := msg.Header.Get("Content-Type")
	if strings.TrimSpace(ct) == "" {
		ct = "text/plain; charset=utf-8"
	}
	partCounter := 0
	return p.walkPart(ctx, ct, msg.Header.Get("Content-Transfer-Encoding"), msg.Header.Get("Content-Disposition"), msg.Header.Get("Content-ID"), msg.Body, opts, res, depth, &partCounter)
}

func (p *StreamingParser) unwrapJournalReport(ctx context.Context, msg *mail.Message, opts ParseOptions, res *ParsedResult, unwrappedSpool **spooledStream) (bool, error) {
	mediaType, params, err := stdmime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") || params["boundary"] == "" {
		return false, err
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	var journalRecips []string
	var unwrapped bool
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return unwrapped, err
		}
		pct := part.Header.Get("Content-Type")
		pMedia, _, _ := stdmime.ParseMediaType(pct)
		if pMedia == "text/plain" && !unwrapped {
			raw, _ := io.ReadAll(io.LimitReader(part, 256<<10))
			journalRecips = append(journalRecips, parseJournalReportRecipients(string(raw))...)
			_ = part.Close()
			continue
		}
		if pMedia == "message/rfc822" {
			// Spool the pure inner message/rfc822 separately so WORM archival stores ONLY the inner
			// message (never the outer X-MS-Journal-Report plaintext BCC wrapper!).
			innerSpool, spErr := spoolStream(part, p.cfg.SpillThreshold, p.cfg.MaxMessageBytes, p.cfg.TempDir)
			_ = part.Close()
			if spErr != nil {
				return false, spErr
			}
			innerReader, rErr := innerSpool.Reader()
			if rErr != nil {
				innerSpool.Close()
				return false, rErr
			}
			innerOpts := opts
			innerOpts.SourceFolderRole = "journal"
			innerOpts.EnvelopeRecipients = append(append([]string(nil), opts.EnvelopeRecipients...), journalRecips...)
			err = p.parseRFC5322(ctx, innerReader, innerOpts, res, 1, nil)
			_ = innerReader.Close()
			if err != nil {
				innerSpool.Close()
				return false, err
			}
			if unwrappedSpool != nil {
				*unwrappedSpool = innerSpool
			} else {
				innerSpool.Close()
			}
			mergeEnvelopeBCC(res, journalRecips)
			unwrapped = true
			continue
		}
		_ = part.Close()
	}
	return unwrapped, nil
}

func parseJournalReportRecipients(reportText string) []string {
	var out []string
	for _, line := range strings.Split(reportText, "\n") {
		l := strings.TrimSpace(line)
		lower := strings.ToLower(l)
		if strings.HasPrefix(lower, "recipient:") || strings.HasPrefix(lower, "bcc:") {
			_, val, _ := strings.Cut(l, ":")
			if email := strings.ToLower(extractBareEmail(val)); email != "" {
				out = append(out, email)
			}
		}
	}
	return out
}

func (p *StreamingParser) walkPart(
	ctx context.Context,
	contentType, transferEnc, contentDisp, contentID string,
	r io.Reader,
	opts ParseOptions,
	res *ParsedResult,
	depth int,
	partCounter *int,
) error {
	if depth > p.cfg.MaxNestingDepth {
		return errors.New("mime: max nesting depth exceeded")
	}
	*partCounter++
	if *partCounter > p.cfg.MaxPartCount {
		return errors.New("mime: max part count exceeded")
	}

	mediaType, params, err := stdmime.ParseMediaType(contentType)
	if err != nil {
		// Graceful fallback: read bounded text body even when Content-Type is malformed.
		mediaType = "text/plain"
		params = map[string]string{}
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))

	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return errors.New("mime: multipart missing boundary")
		}
		mr := multipart.NewReader(r, boundary)
		for {
			part, nextErr := mr.NextPart()
			if errors.Is(nextErr, io.EOF) {
				break
			}
			if nextErr != nil {
				// Partial degradation: keep everything already extracted!
				res.Message.ParseStatus = "partial"
				return nil
			}
			pct := part.Header.Get("Content-Type")
			if strings.TrimSpace(pct) == "" {
				pct = "text/plain"
			}
			walkErr := p.walkPart(
				ctx,
				pct,
				part.Header.Get("Content-Transfer-Encoding"),
				part.Header.Get("Content-Disposition"),
				part.Header.Get("Content-ID"),
				part,
				opts,
				res,
				depth+1,
				partCounter,
			)
			_ = part.Close()
			if walkErr != nil {
				res.Message.ParseStatus = "partial"
				return nil
			}
		}
		return nil
	}

	decodedReader := wrapTransferDecoder(transferEnc, r)
	dispLower := strings.ToLower(strings.TrimSpace(contentDisp))
	fileName := ExtractFilename(contentDisp, contentType)
	cid := strings.Trim(strings.TrimSpace(contentID), "<>")
	isInline := strings.HasPrefix(dispLower, "inline") || (cid != "" && !strings.HasPrefix(dispLower, "attachment"))
	isAttachment := strings.HasPrefix(dispLower, "attachment") ||
		fileName != "" ||
		cid != "" ||
		(mediaType != "text/plain" && mediaType != "text/html")

	if isAttachment {
		if fileName == "" {
			if cid != "" {
				fileName = SanitizeFilename(cid)
			} else {
				fileName = "attachment.bin"
			}
		}
		return p.streamAttachmentToCAS(ctx, decodedReader, fileName, mediaType, cid, isInline, opts, res)
	}

	// Body text/plain or text/html (bounded to MaxBodyTextBytes, decoded with full CJK charset support).
	rawBody, readErr := io.ReadAll(io.LimitReader(decodedReader, p.cfg.MaxBodyTextBytes))
	if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return readErr
	}
	text := strings.TrimSpace(DecodeBytesToUTF8(params["charset"], rawBody))
	if mediaType == "text/plain" {
		if res.Message.CleanBodyText == "" {
			res.Message.CleanBodyText = text
		}
	} else if mediaType == "text/html" {
		if res.RawHTML == "" {
			res.RawHTML = text
		}
		if res.Message.CleanBodyText == "" {
			res.Message.CleanBodyText = stripSimpleHTML(text)
		}
	}
	return nil
}

func (p *StreamingParser) streamAttachmentToCAS(
	ctx context.Context,
	r io.Reader,
	filename, mimeType, cid string,
	isInline bool,
	opts ParseOptions,
	res *ParsedResult,
) error {
	sp, err := spoolStream(r, p.cfg.SpillThreshold, p.cfg.MaxAttachmentBytes, p.cfg.TempDir)
	if err != nil {
		return err
	}
	defer sp.Close()

	blobKey, _ := cas.PluginBlobKey(opts.OrgID, sp.sha256Hex)
	if p.cas != nil {
		sr, err := sp.Reader()
		if err != nil {
			return err
		}
		forcePut := opts.ForcePutBlobs[sp.sha256Hex]
		meta, putErr := cas.PutWithDedup(ctx, p.cas, opts.OrgID, sp.sha256Hex, mimeType, sr, sp.size, forcePut)
		_ = sr.Close()
		if putErr != nil {
			return putErr
		}
		blobKey = meta.BlobKey
	}

	partIdx := int16(len(res.Attachments))
	docRoute := "archive_only"
	if isInline && sp.size < 15*1024 {
		docRoute = "inline_ignored"
	}
	res.Attachments = append(res.Attachments, storage.MailAttachment{
		OrgID:        opts.OrgID,
		PartIndex:    partIdx,
		Filename:     filename,
		MimeType:     mimeType,
		SizeBytes:    sp.size,
		BlobSHA256:   sp.sha256Hex,
		BlobKey:      blobKey,
		ContentID:    cid,
		IsInline:     isInline,
		SecurityFlag: "clean",
		DocRoute:     docRoute,
	})
	res.BlobsTracked = append(res.BlobsTracked, storage.MailBlobLedger{
		OrgID:      opts.OrgID,
		BlobSHA256: sp.sha256Hex,
		BlobKey:    blobKey,
		BlobKind:   "attachment",
		SizeBytes:  sp.size,
		RefCount:   1,
	})
	return nil
}

func wrapTransferDecoder(enc string, r io.Reader) io.Reader {
	switch strings.ToLower(strings.TrimSpace(enc)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, &stripWhitespaceReader{r: r})
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	default:
		return r
	}
}

type stripWhitespaceReader struct {
	r io.Reader
}

func (s *stripWhitespaceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n == 0 {
		return 0, err
	}
	w := 0
	for i := 0; i < n; i++ {
		c := p[i]
		if c == '\r' || c == '\n' || c == ' ' || c == '\t' {
			continue
		}
		p[w] = c
		w++
	}
	return w, err
}

// ComputeStableContentFP computes a transport-invariant content fingerprint across Sent and Inbox copies:
// strips volatile gateway disclaimers/whitespace and hashes (from + normalized_subject + normalized_body + sorted attachment SHAs).
func ComputeStableContentFP(fromAddress, normalizedSubject, cleanBody string, sortedAttachSHAs []string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(fromAddress))))
	_, _ = h.Write([]byte{'\x00'})
	_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(normalizedSubject))))
	_, _ = h.Write([]byte{'\x00'})
	_, _ = h.Write([]byte(canonicalizeBodyForFP(cleanBody)))
	for _, sha := range sortedAttachSHAs {
		_, _ = h.Write([]byte{'\x00'})
		_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(sha))))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func canonicalizeBodyForFP(body string) string {
	// Strip common appended external-gateway confidentiality footers so Sent and Inbox match cleanly.
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		t := strings.TrimSpace(line)
		lower := strings.ToLower(t)
		if strings.HasPrefix(lower, "caution: this email originated from outside") ||
			strings.HasPrefix(lower, "disclaimer:") ||
			strings.HasPrefix(lower, "confidentiality notice:") ||
			strings.HasPrefix(t, "【外部邮件提醒】") ||
			strings.HasPrefix(t, "免责声明：") {
			break
		}
		if t != "" {
			kept = append(kept, t)
		}
	}
	joined := strings.Join(kept, " ")
	return strings.ToLower(strings.TrimSpace(reMultiSpace.ReplaceAllString(joined, " ")))
}

// ComputeCanonicalDedupKey returns sha256(norm_rfc_msg_id | norm_from_address) when Message-ID exists,
// or sha256(norm_from | sent_minute | stable_content_fp) otherwise.
func ComputeCanonicalDedupKey(rfcMsgID, fromAddress string, sentAt time.Time, stableFP string) string {
	h := sha256.New()
	normID := normalizeMsgID(rfcMsgID)
	normFrom := strings.ToLower(strings.TrimSpace(fromAddress))
	if normID != "" {
		_, _ = h.Write([]byte(normID))
		_, _ = h.Write([]byte{'|'})
		_, _ = h.Write([]byte(normFrom))
		return hex.EncodeToString(h.Sum(nil))
	}
	_, _ = h.Write([]byte(normFrom))
	_, _ = h.Write([]byte{'|'})
	_, _ = h.Write([]byte(sentAt.UTC().Truncate(time.Minute).Format(time.RFC3339)))
	_, _ = h.Write([]byte{'|'})
	_, _ = h.Write([]byte(stableFP))
	return hex.EncodeToString(h.Sum(nil))
}

// NormalizeSubject strips multilingual Re:/Fwd:/回复:/转发: prefixes.
func NormalizeSubject(subj string) string {
	s := strings.TrimSpace(subj)
	s = reSubjectPrefix.ReplaceAllString(s, "")
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(s, " "))
}

func computeThreadRootHash(rfcMsgID, inReplyTo string, refs []string, normSubj, fromAddr string) string {
	root := ""
	switch {
	case len(refs) > 0:
		root = refs[0]
	case inReplyTo != "":
		root = inReplyTo
	case rfcMsgID != "":
		root = rfcMsgID
	default:
		root = strings.ToLower(normSubj) + "|" + strings.ToLower(fromAddr)
	}
	sum := sha256.Sum256([]byte(root))
	return hex.EncodeToString(sum[:])
}

func normalizeMsgID(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "<>")
	return strings.ToLower(strings.TrimSpace(s))
}

func parseMessageIDList(raw string) []string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return nil
	}
	out := make([]string, 0, len(fields))
	seen := make(map[string]bool)
	for _, f := range fields {
		id := normalizeMsgID(f)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func parseSingleAddress(raw string) (*mail.Address, error) {
	if addr, err := mail.ParseAddress(raw); err == nil {
		return addr, nil
	}
	// Try decoding RFC 2047 display name first for broken Chinese headers like `=?GBK?B?...?= <a@b.com>`.
	decoded := DecodeHeader(raw)
	if addr, err := mail.ParseAddress(decoded); err == nil {
		return addr, nil
	}
	email := extractBareEmail(decoded)
	if email != "" {
		return &mail.Address{Address: email}, nil
	}
	return nil, errors.New("invalid email address")
}

func parseAddressEntries(raw string) []*mail.Address {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if list, err := mail.ParseAddressList(s); err == nil {
		return list
	}
	decoded := DecodeHeader(s)
	if list, err := mail.ParseAddressList(decoded); err == nil {
		return list
	}
	var out []*mail.Address
	for _, part := range strings.Split(decoded, ",") {
		if email := extractBareEmail(part); email != "" {
			out = append(out, &mail.Address{Address: email})
		}
	}
	return out
}

func parseAddressList(raw string) []string {
	entries := parseAddressEntries(raw)
	if len(entries) == 0 {
		return nil
	}
	out := make([]string, 0, len(entries))
	seen := make(map[string]bool)
	for _, e := range entries {
		a := strings.ToLower(strings.TrimSpace(e.Address))
		if a != "" && !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out
}

func extractBareEmail(s string) string {
	if start := strings.IndexByte(s, '<'); start >= 0 {
		if end := strings.IndexByte(s[start+1:], '>'); end > 0 {
			cand := strings.TrimSpace(s[start+1 : start+1+end])
			if strings.Contains(cand, "@") {
				return cand
			}
		}
	}
	for _, f := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ' ' || r == '\t' || r == ',' || r == ';' || r == '<' || r == '>' || r == '"' || r == '\''
	}) {
		if strings.Contains(f, "@") && strings.Contains(f, ".") {
			return f
		}
	}
	return ""
}

func mergeEnvelopeBCC(res *ParsedResult, envelopeRecipients []string) {
	publicSet := make(map[string]bool)
	for _, a := range res.Message.ToAddresses {
		publicSet[strings.ToLower(strings.TrimSpace(a))] = true
	}
	for _, a := range res.Message.CcAddresses {
		publicSet[strings.ToLower(strings.TrimSpace(a))] = true
	}
	seenBCC := make(map[string]bool)
	for _, b := range res.ExtractedBCC {
		seenBCC[strings.ToLower(strings.TrimSpace(b.BCCAddress))] = true
	}
	for _, rec := range envelopeRecipients {
		addr := strings.ToLower(strings.TrimSpace(rec))
		if addr == "" || publicSet[addr] || seenBCC[addr] {
			continue
		}
		seenBCC[addr] = true
		res.ExtractedBCC = append(res.ExtractedBCC, storage.MailBCCSecret{
			BCCAddress: addr,
		})
	}
}

func stripSimpleHTML(h string) string {
	var b strings.Builder
	inTag := false
	for _, r := range h {
		switch {
		case r == '<':
			inTag = true
			b.WriteByte(' ')
		case r == '>':
			inTag = false
		case !inTag:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(b.String(), " "))
}

func makeSnippet(text string, maxRunes int) string {
	clean := strings.TrimSpace(reMultiSpace.ReplaceAllString(text, " "))
	runes := []rune(clean)
	if len(runes) <= maxRunes {
		return clean
	}
	return string(runes[:maxRunes])
}

// --- Bounded-RAM Spill Spool (<= 512 KiB in RAM, larger spills to TMPDIR) ---

type spooledStream struct {
	mem       []byte
	filePath  string
	size      int64
	sha256Hex string
	truncated bool
}

func spoolStream(r io.Reader, spillThreshold, maxBytes int64, tempDir string) (*spooledStream, error) {
	h := sha256.New()
	var buf bytes.Buffer
	var tmpFile *os.File
	var tmpPath string
	var total int64
	copyBuf := make([]byte, 32<<10)

	cleanup := func() {
		if tmpFile != nil {
			_ = tmpFile.Close()
		}
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}

	lr := io.LimitReader(r, maxBytes+1)
	truncated := false
	for {
		n, readErr := lr.Read(copyBuf)
		if n > 0 {
			if total+int64(n) > maxBytes {
				keep := int(maxBytes - total)
				if keep > 0 {
					chunk := copyBuf[:keep]
					_, _ = h.Write(chunk)
					if err := writeSpoolChunk(&buf, &tmpFile, &tmpPath, spillThreshold, tempDir, chunk); err != nil {
						cleanup()
						return nil, err
					}
					total += int64(keep)
				}
				truncated = true
				break
			}
			chunk := copyBuf[:n]
			_, _ = h.Write(chunk)
			if err := writeSpoolChunk(&buf, &tmpFile, &tmpPath, spillThreshold, tempDir, chunk); err != nil {
				cleanup()
				return nil, err
			}
			total += int64(n)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			cleanup()
			return nil, readErr
		}
	}
	if tmpFile != nil {
		if err := tmpFile.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return nil, err
		}
		return &spooledStream{
			filePath:  tmpPath,
			size:      total,
			sha256Hex: hex.EncodeToString(h.Sum(nil)),
			truncated: truncated,
		}, nil
	}
	return &spooledStream{
		mem:       buf.Bytes(),
		size:      total,
		sha256Hex: hex.EncodeToString(h.Sum(nil)),
		truncated: truncated,
	}, nil
}

func writeSpoolChunk(buf *bytes.Buffer, tmpFile **os.File, tmpPath *string, threshold int64, tempDir string, chunk []byte) error {
	if *tmpFile == nil && int64(buf.Len()+len(chunk)) <= threshold {
		_, err := buf.Write(chunk)
		return err
	}
	if *tmpFile == nil {
		f, err := os.CreateTemp(tempDir, "fdb-mail-spool-*")
		if err != nil {
			return err
		}
		*tmpFile = f
		*tmpPath = f.Name()
		if buf.Len() > 0 {
			if _, err := f.Write(buf.Bytes()); err != nil {
				return err
			}
			buf.Reset()
		}
	}
	_, err := (*tmpFile).Write(chunk)
	return err
}

func (s *spooledStream) Reader() (io.ReadCloser, error) {
	if s.filePath != "" {
		return os.Open(s.filePath)
	}
	return io.NopCloser(bytes.NewReader(s.mem)), nil
}

func (s *spooledStream) Close() {
	if s.filePath != "" {
		_ = os.Remove(s.filePath)
		s.filePath = ""
	}
	s.mem = nil
}

func compressToSpool(src io.Reader, spillThreshold int64, tempDir string) (*spooledStream, error) {
	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		gw, err := gzip.NewWriterLevel(pw, gzip.BestSpeed)
		if err != nil {
			_ = pw.CloseWithError(err)
			errCh <- err
			return
		}
		_, copyErr := io.Copy(gw, src)
		closeErr := gw.Close()
		if copyErr != nil {
			_ = pw.CloseWithError(copyErr)
			errCh <- copyErr
			return
		}
		if closeErr != nil {
			_ = pw.CloseWithError(closeErr)
			errCh <- closeErr
			return
		}
		_ = pw.Close()
		errCh <- nil
	}()

	sp, spErr := spoolStream(pr, spillThreshold, DefaultMaxMessageBytes, tempDir)
	_ = pr.Close()
	wErr := <-errCh
	if spErr != nil {
		return nil, spErr
	}
	if wErr != nil {
		sp.Close()
		return nil, wErr
	}
	return sp, nil
}
