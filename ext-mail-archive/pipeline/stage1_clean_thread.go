package pipeline

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
)

const (
	// MaxSubjectMergeWindow caps subject-only thread merging to prevent stale merges.
	MaxSubjectMergeWindow = 30 * 24 * time.Hour
	// MinNormalizedSubjectRunes guards against short generic subject collisions.
	MinNormalizedSubjectRunes = 6
)

var (
	reSubjectPrefix = regexp.MustCompile(`(?i)^\s*(?:(?:re|fwd?|aw|sv|vs|回复|答复|转发)\s*[:：]|\[(?:external|ext|外部邮件|spam|junk)\])\s*`)
	reMultiSpace    = regexp.MustCompile(`\s+`)

	genericSubjects = map[string]struct{}{
		"inquiry": {}, "enquiry": {}, "quote": {}, "quotation": {}, "rfq": {},
		"hello": {}, "hi": {}, "test": {}, "update": {}, "follow up": {}, "followup": {},
		"invoice": {}, "order": {}, "contract": {}, "price": {}, "pricing": {},
		"报价": {}, "询盘": {}, "询价": {}, "合同": {}, "发票": {}, "资料": {}, "你好": {},
		"无主题": {}, "测试": {}, "请查收": {}, "合作": {}, "订单": {},
	}

	reReplyHeaderEN      = regexp.MustCompile(`(?i)^on\s+.+\s+wrote\s*:\s*$`)
	reReplyHeaderZH      = regexp.MustCompile(`^在\s*20\d{2}[-年/].+写道[：:]\s*$`)
	reOrigMsgDivider     = regexp.MustCompile(`(?i)^[-_]{2,}\s*(original message|forwarded message|begin forwarded message|原始邮件|转发邮件)\s*[-_]{2,}\s*$`)
	reHeaderBlockFromEN  = regexp.MustCompile(`(?i)^from\s*:\s*.+`)
	reHeaderBlockSentEN  = regexp.MustCompile(`(?i)^(sent|date)\s*:\s*.+`)
	reHeaderBlockFromZH  = regexp.MustCompile(`^发件人[：:]\s*.+`)
	reHeaderBlockSentZH  = regexp.MustCompile(`^(发送时间|日期)[：:]\s*.+`)
	reSignOffLine        = regexp.MustCompile(`(?i)^(best\s+regards?|kind\s+regards?|warm\s+regards?|thanks?\s*(&|and)\s*regards?|sincerely|regards|cheers|yours\s+(truly|sincerely|faithfully)|顺颂商祺|此致敬礼|祝商祺|商祺|谨启)[,，!！.。]*\s*$`)
	reDisclaimerTrigger  = regexp.MustCompile(`(?i)(this email and any attachments? are confidential|confidentiality notice|privileged and confidential|if you are not the intended recipient|免责声明|本邮件及附件包含保密信息)`)
	rePhoneHint          = regexp.MustCompile(`(?i)(tel|phone|mobile|mob|whatsapp|wechat|fax|电话|手机|微信|座机)\s*[:：]?\s*([+\d][\d\s\-()]{6,20})`)
	reTitleHint          = regexp.MustCompile(`(?i)\b(sales\s+(manager|director|rep|engineer)|account\s+(manager|executive)|procurement|purchasing|buyer|ceo|vp|director|manager|销售经理|业务经理|采购经理|外贸经理|总经理)\b`)
	reHiddenStylePattern = regexp.MustCompile(`(?i)(display\s*:\s*none|visibility\s*:\s*hidden|opacity\s*:\s*0(?:\.0+)?(?:\s|;|$)|font-size\s*:\s*0(?:px|pt|em|rem|%)?(?:\s|;|$))`)
	reColorDecl          = regexp.MustCompile(`(?i)(?:^|;)\s*color\s*:\s*([^;]+)`)
	reBgColorDecl        = regexp.MustCompile(`(?i)(?:^|;)\s*background(?:-color)?\s*:\s*([^;]+)`)
	reZeroWidthOrBidi    = regexp.MustCompile("[\u200B-\u200F\u202A-\u202E\u2060-\u2069\uFEFF]")
)

// NormalizeSubject recursively strips multilingual Re:/Fwd:/回复:/[External] prefixes.
func NormalizeSubject(raw string) string {
	s := strings.TrimSpace(raw)
	for i := 0; i < 16; i++ {
		next := reSubjectPrefix.ReplaceAllString(s, "")
		if next == s {
			break
		}
		s = strings.TrimSpace(next)
	}
	s = reMultiSpace.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

// DecodeThreadIndexRoot decodes an Exchange/M365 Base64 Thread-Index header and returns
// the canonical 22-byte conversation root GUID as a lowercase hex key.
func DecodeThreadIndexRoot(rawHeader string) (string, bool) {
	cleaned := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(rawHeader), "\r", ""), "\n", "")
	cleaned = strings.ReplaceAll(cleaned, " ", "")
	if cleaned == "" {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(cleaned)
		if err != nil {
			return "", false
		}
	}
	// RFC / MS-OXOMSG: 22-byte header (6-byte FILETIME + 16-byte GUID), optional 5-byte child deltas.
	if len(raw) < 22 || (len(raw)-22)%5 != 0 {
		return "", false
	}
	return "thread_index_root:" + hex.EncodeToString(raw[:22]), true
}

// ThreadInput carries the headers and participants of a single message for thread resolution.
type ThreadInput struct {
	MessageID            string
	InReplyTo            string
	References           []string
	ThreadIndexHeader    string
	Subject              string
	FromEmail            string
	ToEmails             []string
	CcEmails             []string
	SentAt               time.Time
	ExternalDomains      []string // non-internal, non-freemail corporate domains present in this message
	ExternalParticipants []string // non-internal normalized external email addresses
}

// ThreadSummary represents an existing thread candidate in the org index.
type ThreadSummary struct {
	ThreadID             string
	RootMessageID        string
	NormalizedSubject    string
	ThreadIndexRoot      string
	LastMessageAt        time.Time
	MessageIDs           map[string]struct{}
	ExternalDomains      map[string]struct{}
	ExternalParticipants map[string]struct{}
}

// ThreadResolution is the deterministic output of JWZ + Thread-Index + guarded subject resolution.
type ThreadResolution struct {
	ThreadID               string
	RootMessageID          string
	NormalizedSubject      string
	ThreadIndexRoot        string
	MatchedBy              string // "references_jwz" | "in_reply_to" | "thread_index" | "subject_guarded" | "new_thread" | "split_hijacked"
	PossibleHijackedThread bool
}

// ThreadResolver performs deterministic multi-signal thread reconstruction without LLM calls.
type ThreadResolver struct {
	mu           sync.RWMutex
	byMsgID      map[string]*ThreadSummary
	byIndexRoot  map[string]*ThreadSummary
	byNormSubj   map[string][]*ThreadSummary
	byThreadID   map[string]*ThreadSummary
	nextThreadNo int64
}

// NewThreadResolver constructs an in-memory JWZ + Thread-Index thread index.
func NewThreadResolver() *ThreadResolver {
	return &ThreadResolver{
		byMsgID:     make(map[string]*ThreadSummary),
		byIndexRoot: make(map[string]*ThreadSummary),
		byNormSubj:  make(map[string][]*ThreadSummary),
		byThreadID:  make(map[string]*ThreadSummary),
	}
}

// Resolve assigns a message to an existing thread or creates a new thread while preventing
// cross-customer subject collisions and detecting hijacked reply chains.
func (r *ThreadResolver) Resolve(in ThreadInput) ThreadResolution {
	r.mu.Lock()
	defer r.mu.Unlock()

	msgID := normalizeMsgID(in.MessageID)
	inReplyTo := normalizeMsgID(in.InReplyTo)
	refs := normalizeUniqueMsgIDs(in.References, msgID)
	normSubj := NormalizeSubject(in.Subject)
	normSubjKey := strings.ToLower(normSubj)
	idxRoot, hasIdxRoot := DecodeThreadIndexRoot(in.ThreadIndexHeader)
	sentAt := in.SentAt
	if sentAt.IsZero() {
		sentAt = time.Now().UTC()
	}

	// 1. JWZ References lookup (walk from newest ancestor backwards, guarding against hijacked reuse).
	var candidate *ThreadSummary
	matchedBy := ""
	for i := len(refs) - 1; i >= 0; i-- {
		if t, ok := r.byMsgID[refs[i]]; ok {
			candidate = t
			matchedBy = "references_jwz"
			break
		}
	}
	if candidate == nil && inReplyTo != "" {
		if t, ok := r.byMsgID[inReplyTo]; ok {
			candidate = t
			matchedBy = "in_reply_to"
		}
	}

	// Check hijacked thread split: same References chain reused for a totally different external customer domain + unrelated subject.
	if candidate != nil && isHijackedThreadReuse(candidate, normSubjKey, in.ExternalDomains, in.ExternalParticipants) {
		newT := r.createThreadLocked(msgID, normSubj, idxRoot, sentAt, in.ExternalDomains, in.ExternalParticipants)
		return ThreadResolution{
			ThreadID:               newT.ThreadID,
			RootMessageID:          newT.RootMessageID,
			NormalizedSubject:      normSubj,
			ThreadIndexRoot:        idxRoot,
			MatchedBy:              "split_hijacked",
			PossibleHijackedThread: true,
		}
	}

	// 2. Microsoft Exchange / M365 Thread-Index fallback.
	if candidate == nil && hasIdxRoot {
		if t, ok := r.byIndexRoot[idxRoot]; ok {
			candidate = t
			matchedBy = "thread_index"
		}
	}

	// 3. Guarded subject normalization fallback (ALL 3 guards required).
	if candidate == nil && isSafeSubjectForMerge(normSubjKey) {
		for _, t := range r.byNormSubj[normSubjKey] {
			delta := sentAt.Sub(t.LastMessageAt)
			if delta < 0 {
				delta = -delta
			}
			if delta > MaxSubjectMergeWindow {
				continue
			}
			if hasExternalOverlap(t, in.ExternalDomains, in.ExternalParticipants) {
				candidate = t
				matchedBy = "subject_guarded"
				break
			}
		}
	}

	if candidate == nil {
		rootID := msgID
		if len(refs) > 0 {
			rootID = refs[0]
		} else if inReplyTo != "" {
			rootID = inReplyTo
		}
		candidate = r.createThreadLocked(rootID, normSubj, idxRoot, sentAt, in.ExternalDomains, in.ExternalParticipants)
		matchedBy = "new_thread"
	}

	// Record all known message IDs into the resolved thread index.
	if msgID != "" {
		candidate.MessageIDs[msgID] = struct{}{}
		r.byMsgID[msgID] = candidate
	}
	for _, ref := range refs {
		candidate.MessageIDs[ref] = struct{}{}
		if _, exists := r.byMsgID[ref]; !exists {
			r.byMsgID[ref] = candidate
		}
	}
	if inReplyTo != "" {
		candidate.MessageIDs[inReplyTo] = struct{}{}
		if _, exists := r.byMsgID[inReplyTo]; !exists {
			r.byMsgID[inReplyTo] = candidate
		}
	}
	if hasIdxRoot && candidate.ThreadIndexRoot == "" {
		candidate.ThreadIndexRoot = idxRoot
		r.byIndexRoot[idxRoot] = candidate
	}
	if sentAt.After(candidate.LastMessageAt) {
		candidate.LastMessageAt = sentAt
	}
	for _, d := range in.ExternalDomains {
		if dn := strings.ToLower(strings.TrimSpace(d)); dn != "" {
			candidate.ExternalDomains[dn] = struct{}{}
		}
	}
	for _, p := range in.ExternalParticipants {
		if pn := strings.ToLower(strings.TrimSpace(p)); pn != "" {
			candidate.ExternalParticipants[pn] = struct{}{}
		}
	}

	return ThreadResolution{
		ThreadID:          candidate.ThreadID,
		RootMessageID:     candidate.RootMessageID,
		NormalizedSubject: candidate.NormalizedSubject,
		ThreadIndexRoot:   candidate.ThreadIndexRoot,
		MatchedBy:         matchedBy,
	}
}

func (r *ThreadResolver) createThreadLocked(rootMsgID, normSubj, idxRoot string, sentAt time.Time, extDoms, extParts []string) *ThreadSummary {
	r.nextThreadNo++
	tid := fmt.Sprintf("thr_%08d", r.nextThreadNo)
	if rootMsgID == "" {
		rootMsgID = tid
	}
	t := &ThreadSummary{
		ThreadID:             tid,
		RootMessageID:        rootMsgID,
		NormalizedSubject:    normSubj,
		ThreadIndexRoot:      idxRoot,
		LastMessageAt:        sentAt,
		MessageIDs:           make(map[string]struct{}),
		ExternalDomains:      make(map[string]struct{}),
		ExternalParticipants: make(map[string]struct{}),
	}
	for _, d := range extDoms {
		if dn := strings.ToLower(strings.TrimSpace(d)); dn != "" {
			t.ExternalDomains[dn] = struct{}{}
		}
	}
	for _, p := range extParts {
		if pn := strings.ToLower(strings.TrimSpace(p)); pn != "" {
			t.ExternalParticipants[pn] = struct{}{}
		}
	}
	r.byThreadID[tid] = t
	if idxRoot != "" {
		r.byIndexRoot[idxRoot] = t
	}
	if key := strings.ToLower(normSubj); key != "" {
		r.byNormSubj[key] = append(r.byNormSubj[key], t)
	}
	return t
}

func isSafeSubjectForMerge(normSubjLower string) bool {
	if utf8.RuneCountInString(normSubjLower) < MinNormalizedSubjectRunes {
		return false
	}
	_, isGeneric := genericSubjects[normSubjLower]
	return !isGeneric
}

func hasExternalOverlap(t *ThreadSummary, extDoms, extParts []string) bool {
	for _, p := range extParts {
		if _, ok := t.ExternalParticipants[strings.ToLower(strings.TrimSpace(p))]; ok {
			return true
		}
	}
	for _, d := range extDoms {
		if _, ok := t.ExternalDomains[strings.ToLower(strings.TrimSpace(d))]; ok {
			return true
		}
	}
	return false
}

func isHijackedThreadReuse(t *ThreadSummary, normSubjLower string, extDoms, extParts []string) bool {
	if len(t.ExternalDomains) == 0 || len(extDoms) == 0 {
		return false
	}
	// If there is ANY external participant or domain overlap, it is legitimate continuation.
	if hasExternalOverlap(t, extDoms, extParts) {
		return false
	}
	// Completely disjoint external corporate domains AND unrelated subject -> hijacked reply template.
	prevSubj := strings.ToLower(t.NormalizedSubject)
	if prevSubj != "" && normSubjLower != "" && prevSubj != normSubjLower {
		return true
	}
	return false
}

func normalizeMsgID(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "<>")
	return strings.ToLower(strings.TrimSpace(s))
}

func normalizeUniqueMsgIDs(refs []string, selfID string) []string {
	seen := make(map[string]struct{}, len(refs))
	out := make([]string, 0, len(refs))
	for _, raw := range refs {
		for _, tok := range strings.Fields(raw) {
			id := normalizeMsgID(tok)
			if id == "" || id == selfID {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out
}

// --- Stage 1 Incremental Delta Body Extraction & Signature Clustering ---

// SignatureMeta captures lightweight contact metadata salvaged from stripped signatures.
type SignatureMeta struct {
	Phone       string
	JobTitle    string
	CompanyHint string
	RawLines    []string
}

// CleanBodyResult is the Stage 1 deterministic purified incremental body with 1-based line anchors.
type CleanBodyResult struct {
	CleanBodyText    string
	CleanLines       []string
	OriginalLen      int
	CleanLen         int
	CompressionRatio float64
	StrippedHidden   bool
	HadInlineReplies bool
	Signature        SignatureMeta
}

// FormatLineAnchor formats a canonical ADR-0014 fdb:// line anchor URI for an email message.
func FormatLineAnchor(spaceSlug, messageID string, startLine, endLine int) string {
	space := strings.TrimSpace(spaceSlug)
	if space == "" {
		space = "default"
	}
	if startLine <= 0 {
		startLine = 1
	}
	if endLine < startLine {
		endLine = startLine
	}
	if startLine == endLine {
		return fmt.Sprintf("fdb://%s/ext:ext-mail-archive/message/%s#L%d", space, messageID, startLine)
	}
	return fmt.Sprintf("fdb://%s/ext:ext-mail-archive/message/%s#L%d-L%d", space, messageID, startLine, endLine)
}

// SignatureClusterCache tracks trailing line hashes per sender across their recent 5 emails.
// Trailing lines repeating in >= 3 messages are deterministically stripped as signature/disclaimer.
type SignatureClusterCache struct {
	mu      sync.Mutex
	history map[string][][]string // sender -> up to 5 recent tail hash sequences
}

// NewSignatureClusterCache constructs a sender tail-line signature cluster cache.
func NewSignatureClusterCache() *SignatureClusterCache {
	return &SignatureClusterCache{history: make(map[string][][]string)}
}

// ObserveAndDetectClusterTail records the trailing <=12 non-empty lines of senderEmail and
// returns how many trailing lines match a recurring cluster (>= 3 occurrences in recent 5 emails).
func (c *SignatureClusterCache) ObserveAndDetectClusterTail(senderEmail string, lines []string) int {
	if c == nil || len(lines) == 0 {
		return 0
	}
	sender := strings.ToLower(strings.TrimSpace(senderEmail))
	if sender == "" {
		return 0
	}
	tailCount := 12
	if len(lines) < tailCount {
		tailCount = len(lines)
	}
	tail := lines[len(lines)-tailCount:]
	hashes := make([]string, len(tail))
	for i, ln := range tail {
		sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(ln))))
		hashes[i] = hex.EncodeToString(sum[:8])
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.history[sender]
	prev = append(prev, hashes)
	if len(prev) > 5 {
		prev = prev[len(prev)-5:]
	}
	c.history[sender] = prev

	if len(prev) < 3 {
		return 0
	}

	// Count longest common suffix across >= 3 of the recent messages.
	matched := 0
	for offset := 1; offset <= len(hashes); offset++ {
		targetHash := hashes[len(hashes)-offset]
		hits := 0
		for _, seq := range prev {
			if len(seq) >= offset && seq[len(seq)-offset] == targetHash {
				hits++
			}
		}
		if hits >= 3 {
			matched = offset
		} else {
			break
		}
	}
	return matched
}

// ExtractDeltaBody deterministically purifies HTML/plain text into an incremental delta body:
// strips hidden CSS/zero-width injection payloads, trims multilingual quoted reply history while
// preserving inline replies, strips signatures/disclaimers, and produces 1-based line anchors.
func ExtractDeltaBody(senderEmail, plainBody, htmlBody string, sigCache *SignatureClusterCache) CleanBodyResult {
	var source string
	strippedHidden := false

	if strings.TrimSpace(htmlBody) != "" && (strings.TrimSpace(plainBody) == "" || strings.Contains(strings.ToLower(htmlBody), "<table")) {
		htmlText, hadHidden := extractSafeTextFromHTML(htmlBody)
		strippedHidden = hadHidden
		if strings.TrimSpace(htmlText) != "" {
			source = htmlText
		}
	}
	if strings.TrimSpace(source) == "" {
		source = plainBody
	}
	if reZeroWidthOrBidi.MatchString(source) {
		strippedHidden = true
		source = reZeroWidthOrBidi.ReplaceAllString(source, "")
	}

	origLen := len(source)
	source = strings.ReplaceAll(source, "\r\n", "\n")
	source = strings.ReplaceAll(source, "\r", "\n")
	rawLines := strings.Split(source, "\n")

	// Step 1: Truncate trailing quoted history headers (EN/ZH) while keeping inline replies.
	trimmedLines := truncateHistoryHeaders(rawLines)
	deltaLines, hadInline := collapseInlineQuotes(trimmedLines)

	// Step 2: Strip legal disclaimers & signatures (RFC 3676 "-- ", sign-offs, and cluster cache).
	deltaLines, sigMeta := stripSignatureAndDisclaimer(senderEmail, deltaLines, sigCache)

	// Step 3: Compact blank lines and build canonical 1-based clean line array.
	cleanLines := make([]string, 0, len(deltaLines))
	for _, ln := range deltaLines {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		cleanLines = append(cleanLines, t)
	}
	cleanText := strings.Join(cleanLines, "\n")
	ratio := 0.0
	if origLen > 0 {
		ratio = 1.0 - float64(len(cleanText))/float64(origLen)
		if ratio < 0 {
			ratio = 0
		}
	}
	return CleanBodyResult{
		CleanBodyText:    cleanText,
		CleanLines:       cleanLines,
		OriginalLen:      origLen,
		CleanLen:         len(cleanText),
		CompressionRatio: ratio,
		StrippedHidden:   strippedHidden,
		HadInlineReplies: hadInline,
		Signature:        sigMeta,
	}
}

func extractSafeTextFromHTML(rawHTML string) (string, bool) {
	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		return rawHTML, false
	}
	var b strings.Builder
	strippedHidden := false

	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.CommentNode {
			strippedHidden = true
			return
		}
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if tag == "script" || tag == "style" || tag == "noscript" || tag == "template" || tag == "head" {
				strippedHidden = true
				return
			}
			if isHiddenElement(n) {
				strippedHidden = true
				return
			}
			if tag == "br" {
				b.WriteByte('\n')
				return
			}
			if tag == "table" {
				writeMarkdownTable(&b, n)
				return
			}
			if tag == "p" || tag == "div" || tag == "li" || tag == "tr" || strings.HasPrefix(tag, "h") {
				b.WriteByte('\n')
			}
		}
		if n.Type == html.TextNode {
			text := reZeroWidthOrBidi.ReplaceAllString(n.Data, "")
			if text != n.Data {
				strippedHidden = true
			}
			b.WriteString(text)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if tag == "p" || tag == "div" || tag == "li" || strings.HasPrefix(tag, "h") {
				b.WriteByte('\n')
			}
		}
	}
	walk(doc)
	return b.String(), strippedHidden
}

func isHiddenElement(n *html.Node) bool {
	for _, attr := range n.Attr {
		k := strings.ToLower(strings.TrimSpace(attr.Key))
		v := strings.TrimSpace(attr.Val)
		if k == "hidden" || (k == "aria-hidden" && strings.EqualFold(v, "true")) {
			return true
		}
		if k == "style" {
			if reHiddenStylePattern.MatchString(v) {
				return true
			}
			// Detect white-on-white or matching foreground/background hidden text.
			cm := reColorDecl.FindStringSubmatch(v)
			bm := reBgColorDecl.FindStringSubmatch(v)
			if len(cm) == 2 {
				fg := normalizeCSSColor(cm[1])
				if fg == "transparent" || fg == "#ffffff" || fg == "white" {
					if len(bm) == 0 || normalizeCSSColor(bm[1]) == fg || normalizeCSSColor(bm[1]) == "#ffffff" {
						return true
					}
				}
				if len(bm) == 2 && fg != "" && fg == normalizeCSSColor(bm[1]) {
					return true
				}
			}
		}
	}
	return false
}

func normalizeCSSColor(s string) string {
	c := strings.ToLower(strings.TrimSpace(s))
	c = strings.TrimSuffix(c, "!important")
	c = strings.TrimSpace(c)
	switch c {
	case "#fff", "rgb(255,255,255)", "rgb(255, 255, 255)":
		return "#ffffff"
	}
	return c
}

func writeMarkdownTable(b *strings.Builder, tableNode *html.Node) {
	b.WriteByte('\n')
	var rows [][]string
	var walkRows func(n *html.Node)
	walkRows = func(n *html.Node) {
		if n.Type == html.ElementNode && strings.ToLower(n.Data) == "tr" {
			var cells []string
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.ElementNode {
					t := strings.ToLower(c.Data)
					if t == "td" || t == "th" {
						cells = append(cells, strings.TrimSpace(extractNodeText(c)))
					}
				}
			}
			if len(cells) > 0 {
				rows = append(rows, cells)
			}
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walkRows(c)
		}
	}
	walkRows(tableNode)
	for i, r := range rows {
		b.WriteString("| " + strings.Join(r, " | ") + " |\n")
		if i == 0 {
			seps := make([]string, len(r))
			for j := range seps {
				seps[j] = "---"
			}
			b.WriteString("| " + strings.Join(seps, " | ") + " |\n")
		}
	}
}

func extractNodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(cur *html.Node)
	walk = func(cur *html.Node) {
		if cur.Type == html.ElementNode && isHiddenElement(cur) {
			return
		}
		if cur.Type == html.TextNode {
			b.WriteString(reZeroWidthOrBidi.ReplaceAllString(cur.Data, ""))
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return reMultiSpace.ReplaceAllString(strings.TrimSpace(b.String()), " ")
}

func truncateHistoryHeaders(lines []string) []string {
	for i, raw := range lines {
		ln := strings.TrimSpace(raw)
		if reOrigMsgDivider.MatchString(ln) || reReplyHeaderEN.MatchString(ln) || reReplyHeaderZH.MatchString(ln) {
			return lines[:i]
		}
		// Outlook / Foxmail / QQ Mail From: + Sent: block.
		if i+1 < len(lines) {
			next := strings.TrimSpace(lines[i+1])
			if (reHeaderBlockFromEN.MatchString(ln) && reHeaderBlockSentEN.MatchString(next)) ||
				(reHeaderBlockFromZH.MatchString(ln) && reHeaderBlockSentZH.MatchString(next)) {
				return lines[:i]
			}
		}
	}
	return lines
}

func collapseInlineQuotes(lines []string) ([]string, bool) {
	// Check if there is any non-quote content AFTER a quote block (inline-reply).
	out := make([]string, 0, len(lines))
	hadInline := false
	i := 0
	for i < len(lines) {
		ln := strings.TrimSpace(lines[i])
		if strings.HasPrefix(ln, ">") {
			// Consume contiguous quote block.
			j := i
			for j < len(lines) && (strings.HasPrefix(strings.TrimSpace(lines[j]), ">") || strings.TrimSpace(lines[j]) == "") {
				j++
			}
			// Look ahead: is there real new non-quoted reply content after this quote block?
			hasMoreNew := false
			for k := j; k < len(lines); k++ {
				t := strings.TrimSpace(lines[k])
				if t != "" && !strings.HasPrefix(t, ">") {
					hasMoreNew = true
					break
				}
			}
			if hasMoreNew {
				hadInline = true
				out = append(out, "[引用段落已折叠]")
				i = j
				continue
			}
			// Trailing quote block at end of email -> drop completely.
			break
		}
		out = append(out, lines[i])
		i++
	}
	return out, hadInline
}

func stripSignatureAndDisclaimer(senderEmail string, lines []string, sigCache *SignatureClusterCache) ([]string, SignatureMeta) {
	meta := SignatureMeta{}
	cutIdx := len(lines)

	// 1. Legal disclaimer cut.
	for i := 0; i < len(lines); i++ {
		if reDisclaimerTrigger.MatchString(lines[i]) {
			cutIdx = i
			break
		}
	}
	body := lines[:cutIdx]

	// 2. RFC 3676 standard signature delimiter "-- " or "--".
	sigCut := len(body)
	for i := len(body) - 1; i >= 0; i-- {
		raw := body[i]
		trimmed := strings.TrimSpace(raw)
		if raw == "-- " || trimmed == "--" || trimmed == "---" {
			// Only treat as signature if near tail (<= 14 lines from end).
			if len(body)-i <= 14 {
				sigCut = i
				break
			}
		}
		if reSignOffLine.MatchString(trimmed) && len(body)-i <= 12 {
			sigCut = i
			break
		}
	}

	if sigCut < len(body) {
		meta = parseSignatureMeta(body[sigCut:])
		body = body[:sigCut]
	}

	// 3. Sender trailing-line cluster subtraction (across recent 5 emails, >= 3 hits).
	nonEmpty := make([]string, 0, len(body))
	for _, ln := range body {
		if t := strings.TrimSpace(ln); t != "" {
			nonEmpty = append(nonEmpty, t)
		}
	}
	if clusterDrop := sigCache.ObserveAndDetectClusterTail(senderEmail, nonEmpty); clusterDrop > 0 && clusterDrop < len(nonEmpty) {
		tailMeta := parseSignatureMeta(nonEmpty[len(nonEmpty)-clusterDrop:])
		if meta.Phone == "" {
			meta.Phone = tailMeta.Phone
		}
		if meta.JobTitle == "" {
			meta.JobTitle = tailMeta.JobTitle
		}
		if meta.CompanyHint == "" {
			meta.CompanyHint = tailMeta.CompanyHint
		}
		nonEmpty = nonEmpty[:len(nonEmpty)-clusterDrop]
	}
	return nonEmpty, meta
}

func parseSignatureMeta(sigLines []string) SignatureMeta {
	meta := SignatureMeta{}
	for _, raw := range sigLines {
		ln := strings.TrimSpace(raw)
		if ln == "" || ln == "--" || ln == "---" || reSignOffLine.MatchString(ln) {
			continue
		}
		meta.RawLines = append(meta.RawLines, ln)
		if meta.Phone == "" {
			if m := rePhoneHint.FindStringSubmatch(ln); len(m) >= 3 {
				meta.Phone = strings.TrimSpace(m[2])
			}
		}
		if meta.JobTitle == "" {
			if m := reTitleHint.FindString(ln); m != "" {
				meta.JobTitle = strings.TrimSpace(m)
			}
		}
		if meta.CompanyHint == "" && looksLikeCompanyName(ln) {
			meta.CompanyHint = ln
		}
	}
	return meta
}

func looksLikeCompanyName(line string) bool {
	lower := strings.ToLower(line)
	for _, suffix := range []string{
		"co., ltd", "co.,ltd", "ltd.", "limited", "gmbh", "inc.", "corp.", "corporation",
		"llc", "s.a.", "b.v.", "trading", "industrial", "precision", "technology",
		"有限公司", "股份有限公司", "贸易公司", "科技", "实业", "集团",
	} {
		if strings.Contains(lower, suffix) {
			return true
		}
	}
	return false
}
