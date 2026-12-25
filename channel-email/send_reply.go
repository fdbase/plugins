package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/mail"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	// ToolSendReply is the canonical Wire v2 / MCP tool name for governed threaded replies.
	ToolSendReply = "channel_email.send_reply"
	// ActionSendThreadedReply is the canonical Ontology ActionType wire_function name.
	ActionSendThreadedReply = "send_threaded_reply"

	// EventMessageSent is emitted after a governed outbound email is successfully dispatched.
	EventMessageSent = "ext.channel-email.message.sent"
	// EventApprovalCommandDetected is consumed from ext-mail-archive when IMAP polling is delegated.
	EventApprovalCommandDetected = "ext.ext-mail-archive.approval_command.detected"

	// HeaderOutboundID is stamped on every governed outbound email to prevent Sent-sync echo loops.
	HeaderOutboundID = "X-FDBase-Outbound-ID"

	defaultMaxOutboundPerWindow   = 5
	defaultOutboundRateWindow     = 10 * time.Minute
	defaultMaxAttachmentBytes     = 25 << 20 // 25 MiB per attachment
	defaultMaxTotalAttachBytes    = 50 << 20 // 50 MiB total per message
	defaultMaxRecipientsPerEmail  = 50
	defaultMaxReferencesChainLen  = 20
	defaultMaxAttachmentsPerEmail = 20
	maxSentCacheEntries           = 4096
	maxRateLimiterBuckets         = 8192
)

// Sentinel errors for governed outbound delivery guards.
var (
	ErrApprovalRequired             = errors.New("channel-email: approval_id and approved_payload_hash are required")
	ErrApprovalNotApproved          = errors.New("channel-email: approval is not in approved state")
	ErrApprovalHashMismatch         = errors.New("channel-email: payload hash does not match L1 approved_payload_hash")
	ErrApprovalVerifierUnavailable  = errors.New("channel-email: L1 approval verifier is not configured or unavailable")
	ErrUnconfirmedExternalRecipient = errors.New("channel-email: new external recipient outside allowed_recipients requires explicit confirmation")
	ErrRecipientDomainBlocked       = errors.New("channel-email: recipient domain is outside allowed_recipient_domains")
	ErrReferencesCycleDetected      = errors.New("channel-email: cycle detected in In-Reply-To / References header chain")
	ErrOutboundRateLimitExceeded    = errors.New("channel-email: outbound anti-loop rate limit exceeded")
	ErrAttachmentUnsupportedURI     = errors.New("channel-email: attachment uri must reference a controlled FDBase CAS or scoped-ticket endpoint")
	ErrAttachmentTooLarge           = errors.New("channel-email: attachment exceeds maximum allowed size")
	ErrAttachmentHashMismatch       = errors.New("channel-email: fetched attachment SHA-256 does not match declared digest")
	ErrPublicChannelSendForbidden   = errors.New("channel-email: outbound send is forbidden from downgraded public channel principal")
)

// OutboundAttachmentRef references an attachment stored in FDBase CAS / VFS (never inline Base64).
type OutboundAttachmentRef struct {
	URI       string `json:"uri"`
	Filename  string `json:"filename"`
	MimeType  string `json:"mime_type,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
}

// fetchedAttachment holds a verified, bounded attachment stream payload ready for MIME encoding.
type fetchedAttachment struct {
	Filename string
	MimeType string
	Data     []byte
	SHA256   string
}

// SendReplyRequest is the input contract for `channel_email.send_reply` and Ontology `send_threaded_reply`.
type SendReplyRequest struct {
	OrgID                       string                  `json:"org_id,omitempty"`
	SpaceID                     string                  `json:"space_id,omitempty"`
	ThreadID                    string                  `json:"thread_id,omitempty"`
	InReplyTo                   string                  `json:"in_reply_to,omitempty"`
	References                  []string                `json:"references,omitempty"`
	ToEmails                    []string                `json:"to_emails"`
	CcEmails                    []string                `json:"cc_emails,omitempty"`
	FromMailboxID               string                  `json:"from_mailbox_id,omitempty"`
	Subject                     string                  `json:"subject"`
	BodyMarkdown                string                  `json:"body_markdown,omitempty"`
	BodyText                    string                  `json:"body_text,omitempty"`
	BodyHTML                    string                  `json:"body_html,omitempty"`
	Attachments                 []OutboundAttachmentRef `json:"attachments,omitempty"`
	OutboundID                  string                  `json:"outbound_id,omitempty"`
	ApprovalID                  string                  `json:"approval_id"`
	ApprovedPayloadHash         string                  `json:"approved_payload_hash"`
	AllowedRecipients           []string                `json:"allowed_recipients,omitempty"`
	ExternalRecipientsConfirmed bool                    `json:"external_recipients_confirmed,omitempty"`
	EventDepth                  int                     `json:"event_depth,omitempty"`
	DryRun                      *bool                   `json:"dry_run,omitempty"`
}

// SendReplyResult is returned by `channel_email.send_reply`.
type SendReplyResult struct {
	OK                  bool      `json:"ok"`
	OutboundID          string    `json:"outbound_id"`
	ExternalMessageID   string    `json:"external_message_id"`
	ThreadID            string    `json:"thread_id,omitempty"`
	InReplyTo           string    `json:"in_reply_to,omitempty"`
	References          []string  `json:"references,omitempty"`
	ToEmails            []string  `json:"to_emails"`
	CcEmails            []string  `json:"cc_emails,omitempty"`
	Subject             string    `json:"subject"`
	ApprovalID          string    `json:"approval_id"`
	ApprovedPayloadHash string    `json:"approved_payload_hash"`
	AttachmentCount     int       `json:"attachment_count"`
	SentAt              time.Time `json:"sent_at"`
	DryRun              bool      `json:"dry_run,omitempty"`
	IdempotentReplay    bool      `json:"idempotent_replay,omitempty"`
	EventEmitted        bool      `json:"event_emitted,omitempty"`
}

// CanonicalOutboundPayload is the deterministic subset locked by L1 `approved_payload_hash`.
// Covers sender mailbox, recipients, subject, both markdown/text and HTML bodies, and attachment URI+SHA256 bindings.
type CanonicalOutboundPayload struct {
	FromMailboxID  string   `json:"from_mailbox_id"`
	ToEmails       []string `json:"to_emails"`
	CcEmails       []string `json:"cc_emails"`
	Subject        string   `json:"subject"`
	BodyMarkdown   string   `json:"body_markdown"`
	BodyHTML       string   `json:"body_html"`
	AttachmentURIs []string `json:"attachment_uris"`
}

// ComputeApprovedPayloadHash computes the canonical lowercase hex SHA-256 hash of a governed reply payload.
// Both L1 core/approvals (upon human inline edit + confirm) and channel-email execute this exact algorithm.
func ComputeApprovedPayloadHash(p CanonicalOutboundPayload) string {
	fromNorm := strings.ToLower(strings.TrimSpace(p.FromMailboxID))
	if parsed, err := mail.ParseAddress(fromNorm); err == nil {
		fromNorm = strings.ToLower(strings.TrimSpace(parsed.Address))
	}
	norm := CanonicalOutboundPayload{
		FromMailboxID:  fromNorm,
		ToEmails:       normalizeSortedEmails(p.ToEmails),
		CcEmails:       normalizeSortedEmails(p.CcEmails),
		Subject:        strings.TrimSpace(p.Subject),
		BodyMarkdown:   normalizeLineEndings(p.BodyMarkdown),
		BodyHTML:       normalizeLineEndings(p.BodyHTML),
		AttachmentURIs: normalizeSortedStrings(p.AttachmentURIs),
	}
	raw, _ := json.Marshal(norm)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (r SendReplyRequest) canonicalPayload() CanonicalOutboundPayload {
	body := r.BodyMarkdown
	if strings.TrimSpace(body) == "" {
		body = r.BodyText
	}
	attSpecs := make([]string, 0, len(r.Attachments))
	for _, a := range r.Attachments {
		u := strings.TrimSpace(a.URI)
		if u == "" {
			continue
		}
		if digest := strings.ToLower(strings.TrimSpace(a.SHA256)); digest != "" {
			attSpecs = append(attSpecs, u+"#"+digest)
		} else {
			attSpecs = append(attSpecs, u)
		}
	}
	return CanonicalOutboundPayload{
		FromMailboxID:  r.FromMailboxID,
		ToEmails:       r.ToEmails,
		CcEmails:       r.CcEmails,
		Subject:        r.Subject,
		BodyMarkdown:   body,
		BodyHTML:       r.BodyHTML,
		AttachmentURIs: attSpecs,
	}
}

// ApprovalVerification captures the authoritative L1 approval state for an outbound email.
type ApprovalVerification struct {
	ApprovalID          string `json:"approval_id"`
	Status              string `json:"status"` // "approved" required
	ApprovedPayloadHash string `json:"approved_payload_hash"`
}

// ApprovalVerifier verifies that an approval_id is finalized as `approved` in L1 core/approvals
// and returns the authoritative terminal `approved_payload_hash`.
type ApprovalVerifier interface {
	VerifyApproval(ctx context.Context, approvalID string) (*ApprovalVerification, error)
}

// HTTPApprovalVerifier queries the FDBase host control-plane approval endpoint over authenticated HTTP.
type HTTPApprovalVerifier struct {
	BaseURL string
	Token   string
	Client  *http.Client
}

// VerifyApproval fetches GET <BaseURL>/api/v1/approvals/<approvalID> and fails closed on any error.
func (v *HTTPApprovalVerifier) VerifyApproval(ctx context.Context, approvalID string) (*ApprovalVerification, error) {
	if v == nil || strings.TrimSpace(v.BaseURL) == "" {
		return nil, ErrApprovalVerifierUnavailable
	}
	id := strings.TrimSpace(approvalID)
	if id == "" || strings.ContainsAny(id, "/\\?#@\r\n ") {
		return nil, fmt.Errorf("%w: invalid approval_id", ErrApprovalRequired)
	}
	endpoint := strings.TrimRight(strings.TrimSpace(v.BaseURL), "/") + "/api/v1/approvals/" + url.PathEscape(id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: build approval check request", ErrApprovalVerifierUnavailable)
	}
	if strings.TrimSpace(v.Token) != "" {
		req.Header.Set("X-FDBase-Plugin-Token", strings.TrimSpace(v.Token))
	}
	req.Header.Set("Accept", "application/json")

	hc := v.Client
	if hc == nil {
		hc = &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return errors.New("redirects disabled for L1 approval verification")
			},
		}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrApprovalVerifierUnavailable, scrubSecrets(err.Error(), v.Token))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: host returned HTTP %d", ErrApprovalNotApproved, resp.StatusCode)
	}
	body, err := readBoundedBody(resp.Body, 256<<10)
	if err != nil {
		return nil, fmt.Errorf("%w: read approval response", ErrApprovalVerifierUnavailable)
	}
	var raw struct {
		ID                  string `json:"id"`
		ApprovalID          string `json:"approval_id"`
		Status              string `json:"status"`
		ApprovedPayloadHash string `json:"approved_payload_hash"`
		Metadata            struct {
			ApprovedPayloadHash string `json:"approved_payload_hash"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%w: decode approval response", ErrApprovalVerifierUnavailable)
	}
	hash := firstNonEmpty(raw.ApprovedPayloadHash, raw.Metadata.ApprovedPayloadHash)
	return &ApprovalVerification{
		ApprovalID:          firstNonEmpty(raw.ApprovalID, raw.ID, id),
		Status:              strings.ToLower(strings.TrimSpace(raw.Status)),
		ApprovedPayloadHash: strings.ToLower(strings.TrimSpace(hash)),
	}, nil
}

// AttachmentFetcher streams an attachment from a controlled FDBase CAS / scoped-ticket endpoint.
type AttachmentFetcher interface {
	FetchAttachment(ctx context.Context, ref OutboundAttachmentRef, maxBytes int64) (io.ReadCloser, error)
}

// HTTPAttachmentFetcher streams attachments strictly from the configured FDBase host controlled data plane.
type HTTPAttachmentFetcher struct {
	BaseURL string
	Token   string
	Client  *http.Client
}

var (
	reControlledCASPath           = regexp.MustCompile(`^/api/v1/ext/cas/[a-zA-Z0-9._-]+/[a-zA-Z0-9._-]+$`)
	reControlledVFSStreamPath     = regexp.MustCompile(`^/api/v1/ext/vfs-stream/[a-zA-Z0-9._-]+$`)
	reControlledPreviewStreamPath = regexp.MustCompile(`^/api/v1/spaces/[a-zA-Z0-9_-]+/files/preview-stream/[a-zA-Z0-9._-]+$`)
)

// ResolveControlledAttachmentURL validates that rawURI points strictly to a controlled FDBase
// CAS, VFS stream, or space preview-stream endpoint under baseURL, blocking arbitrary external/SSRF
// URLs, traversal sequences (pre-normalization), and broad /api/v1/spaces/* endpoints.
func ResolveControlledAttachmentURL(baseURL, rawURI string) (string, error) {
	uStr := strings.TrimSpace(rawURI)
	if uStr == "" || strings.ContainsAny(uStr, "\r\n\x00\\") {
		return "", ErrAttachmentUnsupportedURI
	}
	lower := strings.ToLower(uStr)
	if strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "file:") || strings.HasPrefix(lower, "javascript:") {
		return "", ErrAttachmentUnsupportedURI
	}
	// Reject path traversal and encoded separators BEFORE url.Parse / ResolveReference can fold them.
	if strings.Contains(lower, "..") || strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return "", fmt.Errorf("%w: path traversal rejected", ErrAttachmentUnsupportedURI)
	}
	base, err := parseHostAPIBaseURL(baseURL)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrAttachmentUnsupportedURI, err)
	}

	var target *url.URL
	if strings.HasPrefix(uStr, "/") {
		rel, parseErr := url.Parse(uStr)
		if parseErr != nil || rel.Host != "" || rel.Scheme != "" || rel.User != nil {
			return "", ErrAttachmentUnsupportedURI
		}
		target = base.ResolveReference(rel)
	} else {
		parsed, parseErr := url.Parse(uStr)
		if parseErr != nil || parsed.User != nil {
			return "", ErrAttachmentUnsupportedURI
		}
		if !strings.EqualFold(parsed.Scheme, base.Scheme) || !strings.EqualFold(parsed.Host, base.Host) {
			return "", fmt.Errorf("%w: attachment origin %q does not match host_api_base_url", ErrAttachmentUnsupportedURI, parsed.Host)
		}
		target = parsed
	}

	cleanPath := path.Clean(target.Path)
	if !isControlledAttachmentPath(cleanPath) {
		return "", fmt.Errorf("%w: path %q outside controlled CAS/VFS/preview-stream endpoints", ErrAttachmentUnsupportedURI, cleanPath)
	}
	return target.String(), nil
}

func isControlledAttachmentPath(cleanPath string) bool {
	return reControlledCASPath.MatchString(cleanPath) ||
		reControlledVFSStreamPath.MatchString(cleanPath) ||
		reControlledPreviewStreamPath.MatchString(cleanPath)
}

// FetchAttachment performs an authenticated streaming GET against the validated host endpoint.
func (f *HTTPAttachmentFetcher) FetchAttachment(ctx context.Context, ref OutboundAttachmentRef, maxBytes int64) (io.ReadCloser, error) {
	if f == nil || strings.TrimSpace(f.BaseURL) == "" {
		return nil, fmt.Errorf("%w: host_api_base_url not configured", ErrAttachmentUnsupportedURI)
	}
	targetURL, err := ResolveControlledAttachmentURL(f.BaseURL, ref.URI)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: build attachment request", ErrAttachmentUnsupportedURI)
	}
	if strings.TrimSpace(f.Token) != "" {
		req.Header.Set("X-FDBase-Plugin-Token", strings.TrimSpace(f.Token))
	}
	hc := f.Client
	if hc == nil {
		hc = &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return errors.New("redirects disabled for controlled attachment fetch")
			},
		}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch attachment %q: %s", ref.Filename, scrubSecrets(err.Error(), f.Token))
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("fetch attachment %q: host returned HTTP %d", ref.Filename, resp.StatusCode)
	}
	if resp.ContentLength > 0 && maxBytes > 0 && resp.ContentLength > maxBytes {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w: declared %d bytes > limit %d", ErrAttachmentTooLarge, resp.ContentLength, maxBytes)
	}
	return resp.Body, nil
}

func parseHostAPIBaseURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("host_api_base_url is empty")
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return nil, errors.New("invalid host_api_base_url")
	}
	if u.User != nil {
		return nil, errors.New("host_api_base_url must not embed credentials")
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return nil, errors.New("host_api_base_url must use http or https")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "169.254.169.254" || host == "metadata.google.internal" || host == "metadata.goog" || host == "instance-data" {
		return nil, errors.New("host_api_base_url must not target cloud metadata")
	}
	return u, nil
}

// OutboundRateLimiter enforces per-thread and per-recipient sliding-window anti-loop circuit breaking.
type OutboundRateLimiter struct {
	mu           sync.Mutex
	maxPerWindow int
	window       time.Duration
	nowFn        func() time.Time
	buckets      map[string][]time.Time
}

// NewOutboundRateLimiter constructs a sliding-window outbound circuit breaker.
func NewOutboundRateLimiter(maxPerWindow int, window time.Duration, nowFn func() time.Time) *OutboundRateLimiter {
	if maxPerWindow <= 0 {
		maxPerWindow = defaultMaxOutboundPerWindow
	}
	if window <= 0 {
		window = defaultOutboundRateWindow
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &OutboundRateLimiter{
		maxPerWindow: maxPerWindow,
		window:       window,
		nowFn:        nowFn,
		buckets:      make(map[string][]time.Time),
	}
}

type rateReservation struct {
	keys []string
	ts   time.Time
}

// Reserve atomically checks and reserves one slot across all thread and recipient keys.
// Callers must invoke Release(res) if downstream delivery fails before sending.
func (l *OutboundRateLimiter) Reserve(threadKey string, recipients []string) (*rateReservation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.nowFn().UTC()
	cutoff := now.Add(-l.window)

	keys := make([]string, 0, 1+len(recipients))
	if tk := strings.ToLower(strings.TrimSpace(threadKey)); tk != "" {
		keys = append(keys, "thread:"+tk)
	}
	seenRcpt := make(map[string]struct{}, len(recipients))
	for _, r := range recipients {
		addr := strings.ToLower(strings.TrimSpace(r))
		if addr == "" {
			continue
		}
		if _, dup := seenRcpt[addr]; dup {
			continue
		}
		seenRcpt[addr] = struct{}{}
		keys = append(keys, "rcpt:"+addr)
	}

	// Prune and verify every key before committing any reservation.
	for _, k := range keys {
		pruned := pruneTimestamps(l.buckets[k], cutoff)
		if len(pruned) == 0 {
			delete(l.buckets, k)
		} else {
			l.buckets[k] = pruned
		}
		if len(pruned) >= l.maxPerWindow {
			return nil, fmt.Errorf("%w: key %s reached %d/%s", ErrOutboundRateLimitExceeded, k, l.maxPerWindow, l.window)
		}
	}

	// Evict expired buckets if map grows large.
	if len(l.buckets) > maxRateLimiterBuckets {
		for k, times := range l.buckets {
			pruned := pruneTimestamps(times, cutoff)
			if len(pruned) == 0 {
				delete(l.buckets, k)
			} else {
				l.buckets[k] = pruned
			}
		}
	}

	for _, k := range keys {
		l.buckets[k] = append(l.buckets[k], now)
	}
	return &rateReservation{keys: keys, ts: now}, nil
}

// Release rolls back a previously reserved rate-limit slot when delivery fails prior to SMTP commit.
func (l *OutboundRateLimiter) Release(res *rateReservation) {
	if l == nil || res == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range res.keys {
		times := l.buckets[k]
		for i := len(times) - 1; i >= 0; i-- {
			if times[i].Equal(res.ts) {
				times = append(times[:i], times[i+1:]...)
				break
			}
		}
		if len(times) == 0 {
			delete(l.buckets, k)
		} else {
			l.buckets[k] = times
		}
	}
}

func pruneTimestamps(in []time.Time, cutoff time.Time) []time.Time {
	if len(in) == 0 {
		return nil
	}
	keep := in[:0]
	for _, ts := range in {
		if ts.After(cutoff) {
			keep = append(keep, ts)
		}
	}
	return keep
}

// SanitizeReferencesChain validates and normalizes In-Reply-To and References headers,
// detects explicit reference cycles (duplicate IDs or self-references), and truncates
// acyclic oversized chains per RFC 5322 (retaining root + latest tail entries).
func SanitizeReferencesChain(inReplyTo string, references []string, selfMessageID string) (string, []string, error) {
	normID := func(raw string) (string, error) {
		s, err := sanitizeHeaderValue(raw)
		if err != nil {
			return "", err
		}
		if s == "" {
			return "", nil
		}
		if strings.ContainsAny(s, " \t") {
			return "", fmt.Errorf("invalid Message-ID %q: contains whitespace", s)
		}
		s = strings.Trim(s, "<>")
		if s == "" || !strings.Contains(s, "@") {
			return "", fmt.Errorf("invalid Message-ID %q", raw)
		}
		return "<" + s + ">", nil
	}

	selfNorm := ""
	if strings.TrimSpace(selfMessageID) != "" {
		var err error
		selfNorm, err = normID(selfMessageID)
		if err != nil {
			return "", nil, err
		}
	}

	cleanInReplyTo, err := normID(inReplyTo)
	if err != nil {
		return "", nil, fmt.Errorf("invalid in_reply_to: %w", err)
	}
	if cleanInReplyTo != "" && selfNorm != "" && strings.EqualFold(cleanInReplyTo, selfNorm) {
		return "", nil, fmt.Errorf("%w: in_reply_to matches outbound message id", ErrReferencesCycleDetected)
	}

	seen := make(map[string]int, len(references)+1)
	chain := make([]string, 0, len(references)+1)
	for _, rawRef := range references {
		// Support space-delimited reference strings as well as discrete array elements.
		for _, token := range strings.Fields(rawRef) {
			ref, refErr := normID(token)
			if refErr != nil {
				return "", nil, fmt.Errorf("invalid reference: %w", refErr)
			}
			if ref == "" {
				continue
			}
			key := strings.ToLower(ref)
			if selfNorm != "" && key == strings.ToLower(selfNorm) {
				return "", nil, fmt.Errorf("%w: references contains self message id %s", ErrReferencesCycleDetected, ref)
			}
			if _, exists := seen[key]; exists {
				return "", nil, fmt.Errorf("%w: duplicate message id %s in references chain", ErrReferencesCycleDetected, ref)
			}
			seen[key] = len(chain)
			chain = append(chain, ref)
		}
	}

	if cleanInReplyTo != "" {
		inKey := strings.ToLower(cleanInReplyTo)
		if idx, exists := seen[inKey]; exists {
			// If in_reply_to appears earlier than the tail of References, the parent graph has a cycle.
			if idx != len(chain)-1 {
				return "", nil, fmt.Errorf("%w: in_reply_to %s points into ancestor of references chain", ErrReferencesCycleDetected, cleanInReplyTo)
			}
		} else {
			chain = append(chain, cleanInReplyTo)
		}
	}

	if len(chain) > defaultMaxReferencesChainLen {
		// Preserve thread root (index 0) and the most recent tail entries.
		truncated := make([]string, 0, defaultMaxReferencesChainLen)
		truncated = append(truncated, chain[0])
		truncated = append(truncated, chain[len(chain)-(defaultMaxReferencesChainLen-1):]...)
		chain = truncated
	}
	return cleanInReplyTo, chain, nil
}

// validateRecipients parses, deduplicates, checks CRLF safety, enforces global domain allowlists,
// and ensures any recipient outside allowedRecipients has explicit confirmation.
func (p *Plugin) validateRecipients(toRaw, ccRaw, allowedRaw []string, externalConfirmed bool) (toAddrs, ccAddrs []string, err error) {
	parseList := func(raw []string) ([]string, error) {
		out := make([]string, 0, len(raw))
		seen := make(map[string]struct{}, len(raw))
		for _, item := range raw {
			s, sErr := sanitizeHeaderValue(item)
			if sErr != nil {
				return nil, sErr
			}
			if s == "" {
				continue
			}
			parsed, pErr := mail.ParseAddress(s)
			if pErr != nil || !strings.Contains(parsed.Address, "@") {
				return nil, fmt.Errorf("invalid email address %q", item)
			}
			addr := strings.ToLower(strings.TrimSpace(parsed.Address))
			if _, dup := seen[addr]; dup {
				continue
			}
			seen[addr] = struct{}{}
			out = append(out, addr)
		}
		return out, nil
	}

	toAddrs, err = parseList(toRaw)
	if err != nil {
		return nil, nil, fmt.Errorf("channel-email: invalid to_emails: %w", err)
	}
	if len(toAddrs) == 0 {
		return nil, nil, errors.New("channel-email: at least one recipient in to_emails is required")
	}
	ccAddrs, err = parseList(ccRaw)
	if err != nil {
		return nil, nil, fmt.Errorf("channel-email: invalid cc_emails: %w", err)
	}
	// Remove addresses already present in To from Cc.
	toSet := make(map[string]struct{}, len(toAddrs))
	for _, a := range toAddrs {
		toSet[a] = struct{}{}
	}
	filteredCC := ccAddrs[:0]
	for _, a := range ccAddrs {
		if _, inTo := toSet[a]; !inTo {
			filteredCC = append(filteredCC, a)
		}
	}
	ccAddrs = filteredCC

	allRcpts := make([]string, 0, len(toAddrs)+len(ccAddrs))
	allRcpts = append(allRcpts, toAddrs...)
	allRcpts = append(allRcpts, ccAddrs...)
	if len(allRcpts) > defaultMaxRecipientsPerEmail {
		return nil, nil, fmt.Errorf("channel-email: recipient count %d exceeds maximum %d", len(allRcpts), defaultMaxRecipientsPerEmail)
	}

	// Enforce tenant-configured global allowed_recipient_domains when present.
	if len(p.cfg.AllowedRecipientDomains) > 0 {
		for _, addr := range allRcpts {
			_, dom, _ := strings.Cut(addr, "@")
			if !matchRecipientDomain(dom, p.cfg.AllowedRecipientDomains) {
				return nil, nil, fmt.Errorf("%w: %s", ErrRecipientDomainBlocked, addr)
			}
		}
	}

	// Enforce per-thread allowed_recipients whitelist unless external recipients were explicitly confirmed.
	if len(allowedRaw) > 0 {
		allowedList, aErr := parseList(allowedRaw)
		if aErr != nil {
			return nil, nil, fmt.Errorf("channel-email: invalid allowed_recipients: %w", aErr)
		}
		allowedSet := make(map[string]struct{}, len(allowedList))
		for _, a := range allowedList {
			allowedSet[a] = struct{}{}
		}
		var unconfirmed []string
		for _, addr := range allRcpts {
			if _, ok := allowedSet[addr]; !ok {
				unconfirmed = append(unconfirmed, addr)
			}
		}
		if len(unconfirmed) > 0 && !externalConfirmed {
			return nil, nil, fmt.Errorf("%w: %s", ErrUnconfirmedExternalRecipient, strings.Join(unconfirmed, ", "))
		}
	}

	return toAddrs, ccAddrs, nil
}

func matchRecipientDomain(domain string, patterns []string) bool {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	if d == "" {
		return false
	}
	for _, raw := range patterns {
		pat := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
		if pat == "" {
			continue
		}
		if strings.HasPrefix(pat, "*.") {
			suffix := pat[1:] // ".example.com"
			if strings.HasSuffix(d, suffix) && len(d) > len(suffix) {
				return true
			}
		} else if d == pat {
			return true
		}
	}
	return false
}

// SendReplyToolSpec returns the canonical ToolSpec for `channel_email.send_reply`.
func SendReplyToolSpec() extsdk.ToolSpec {
	return extsdk.ToolSpec{
		Name:           ToolSendReply,
		Title:          "Send Governed Email Reply",
		Description:    "Send an approval-verified, threaded outbound email reply with In-Reply-To, References, Cc, X-FDBase-Outbound-ID, anti-loop circuit breaking, and streaming CAS/VFS attachments.",
		PluginSlug:     defaultEmailSlug,
		RiskLevel:      extsdk.RiskL1,
		ReadOnly:       false,
		RequiredScopes: []string{"channel:send"},
		InputSchema: map[string]any{
			"type": "object",
			"required": []string{
				"to_emails",
				"subject",
				"approval_id",
				"approved_payload_hash",
			},
			"properties": map[string]any{
				"org_id":                        map[string]any{"type": "string"},
				"space_id":                      map[string]any{"type": "string"},
				"thread_id":                     map[string]any{"type": "string"},
				"in_reply_to":                   map[string]any{"type": "string"},
				"references":                    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"to_emails":                     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"cc_emails":                     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"from_mailbox_id":               map[string]any{"type": "string"},
				"subject":                       map[string]any{"type": "string"},
				"body_markdown":                 map[string]any{"type": "string"},
				"body_text":                     map[string]any{"type": "string"},
				"body_html":                     map[string]any{"type": "string"},
				"outbound_id":                   map[string]any{"type": "string"},
				"approval_id":                   map[string]any{"type": "string"},
				"approved_payload_hash":         map[string]any{"type": "string"},
				"allowed_recipients":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"external_recipients_confirmed": map[string]any{"type": "boolean"},
				"attachments": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type":     "object",
						"required": []string{"uri", "filename"},
						"properties": map[string]any{
							"uri":        map[string]any{"type": "string"},
							"filename":   map[string]any{"type": "string"},
							"mime_type":  map[string]any{"type": "string"},
							"sha256":     map[string]any{"type": "string"},
							"size_bytes": map[string]any{"type": "integer"},
						},
					},
				},
			},
		},
	}
}

// SendReply enforces terminal L1 approval hash verification, recipient whitelist checks,
// References cycle detection, anti-loop rate limiting, and streaming attachment validation
// before delivering an RFC 5322 threaded reply and emitting `ext.channel-email.message.sent`.
func (p *Plugin) SendReply(ctx context.Context, req SendReplyRequest) (*SendReplyResult, error) {
	if req.EventDepth >= extsdk.MaxEventDepth {
		return nil, extsdk.ErrEventDepthExceeded
	}
	approvalID := strings.TrimSpace(req.ApprovalID)
	declaredHash := strings.ToLower(strings.TrimSpace(req.ApprovedPayloadHash))
	if approvalID == "" || declaredHash == "" {
		return nil, ErrApprovalRequired
	}

	subject, err := sanitizeHeaderValue(req.Subject)
	if err != nil {
		return nil, fmt.Errorf("channel-email: invalid subject: %w", err)
	}
	if subject == "" {
		return nil, errors.New("channel-email: subject is required")
	}

	plainBody := req.BodyText
	if strings.TrimSpace(plainBody) == "" {
		plainBody = req.BodyMarkdown
	}
	if strings.TrimSpace(plainBody) == "" && strings.TrimSpace(req.BodyHTML) == "" {
		return nil, errors.New("channel-email: reply body cannot be empty")
	}

	toAddrs, ccAddrs, err := p.validateRecipients(req.ToEmails, req.CcEmails, req.AllowedRecipients, req.ExternalRecipientsConfirmed)
	if err != nil {
		return nil, err
	}

	// Normalize canonical payload and verify against declared hash + authoritative L1 approval record.
	req.ToEmails = toAddrs
	req.CcEmails = ccAddrs
	req.Subject = subject
	actualHash := ComputeApprovedPayloadHash(req.canonicalPayload())
	if subtle.ConstantTimeCompare([]byte(actualHash), []byte(declaredHash)) != 1 {
		return nil, fmt.Errorf("%w: computed hash does not match declared approved_payload_hash", ErrApprovalHashMismatch)
	}
	if p.approvalVerifier == nil {
		return nil, ErrApprovalVerifierUnavailable
	}
	ver, err := p.approvalVerifier.VerifyApproval(ctx, approvalID)
	if err != nil {
		return nil, err
	}
	if ver == nil || !strings.EqualFold(ver.Status, "approved") {
		return nil, fmt.Errorf("%w: status=%q", ErrApprovalNotApproved, func() string {
			if ver == nil {
				return "nil"
			}
			return ver.Status
		}())
	}
	if ver.ApprovedPayloadHash == "" || subtle.ConstantTimeCompare([]byte(actualHash), []byte(strings.ToLower(strings.TrimSpace(ver.ApprovedPayloadHash)))) != 1 {
		return nil, fmt.Errorf("%w: computed hash does not match L1 terminal approval snapshot", ErrApprovalHashMismatch)
	}

	// Validate from address & optional mailbox override.
	fromCandidate := firstNonEmpty(req.FromMailboxID, p.cfg.FromAddress, p.cfg.Username)
	from, err := sanitizeHeaderValue(fromCandidate)
	if err != nil {
		return nil, fmt.Errorf("channel-email: invalid from address: %w", err)
	}
	if parsedFrom, parseErr := mail.ParseAddress(from); parseErr == nil {
		from = parsedFrom.Address
	}
	if from == "" || !strings.Contains(from, "@") {
		return nil, errors.New("channel-email: valid from_address is required")
	}

	// Determine deterministic or random X-FDBase-Outbound-ID.
	outboundID, err := sanitizeHeaderValue(req.OutboundID)
	if err != nil {
		return nil, fmt.Errorf("channel-email: invalid outbound_id: %w", err)
	}
	if outboundID == "" {
		outboundID = generateOutboundID()
	}

	// Idempotent replay check before consuming rate-limit quota or sending duplicate email.
	if cached := p.lookupSentCache(outboundID); cached != nil {
		replay := *cached
		replay.IdempotentReplay = true
		return &replay, nil
	}

	// Generate message ID and verify References chain has no cycles.
	msgID := generateEmailMessageID(from)
	cleanInReplyTo, cleanRefs, err := SanitizeReferencesChain(req.InReplyTo, req.References, msgID)
	if err != nil {
		return nil, err
	}

	// Validate attachment count and fetch streams with bounded memory & SHA-256 verification.
	if len(req.Attachments) > defaultMaxAttachmentsPerEmail {
		return nil, fmt.Errorf("channel-email: attachment count %d exceeds maximum %d", len(req.Attachments), defaultMaxAttachmentsPerEmail)
	}
	fetchedAtts, err := p.fetchAndVerifyAttachments(ctx, req.Attachments)
	if err != nil {
		return nil, err
	}

	// Anti-loop rate-limit reservation (atomic across thread + every recipient).
	threadKey := firstNonEmpty(req.ThreadID, func() string {
		if len(cleanRefs) > 0 {
			return cleanRefs[0]
		}
		return cleanInReplyTo
	}())
	allRcpts := make([]string, 0, len(toAddrs)+len(ccAddrs))
	allRcpts = append(allRcpts, toAddrs...)
	allRcpts = append(allRcpts, ccAddrs...)
	res, err := p.rateLimiter.Reserve(threadKey, allRcpts)
	if err != nil {
		return nil, err
	}

	dryRun := p.cfg.DryRun
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}

	sentAt := p.nowFn().UTC()
	if dryRun {
		msgID = "<dryrun-" + outboundID + "@fdbase.local>"
	} else {
		env := outboundMailEnvelope{
			From:        from,
			To:          toAddrs,
			Cc:          ccAddrs,
			Subject:     subject,
			MessageID:   msgID,
			InReplyTo:   cleanInReplyTo,
			References:  cleanRefs,
			OutboundID:  outboundID,
			PlainBody:   plainBody,
			HTMLBody:    req.BodyHTML,
			Attachments: fetchedAtts,
			Now:         sentAt,
		}
		if sendErr := p.sendMailEnvelope(ctx, env); sendErr != nil {
			p.rateLimiter.Release(res)
			return nil, sendErr
		}
	}

	result := &SendReplyResult{
		OK:                  true,
		OutboundID:          outboundID,
		ExternalMessageID:   msgID,
		ThreadID:            strings.TrimSpace(req.ThreadID),
		InReplyTo:           cleanInReplyTo,
		References:          cleanRefs,
		ToEmails:            toAddrs,
		CcEmails:            ccAddrs,
		Subject:             subject,
		ApprovalID:          approvalID,
		ApprovedPayloadHash: actualHash,
		AttachmentCount:     len(fetchedAtts),
		SentAt:              sentAt,
		DryRun:              dryRun,
	}

	// Emit compact CloudEvents v1.0 `ext.channel-email.message.sent` (<= 2 KiB) for archive write-back.
	if p.emitMessageSentEvent(ctx, req, result) {
		result.EventEmitted = true
	}

	p.storeSentCache(outboundID, result)
	return result, nil
}

func (p *Plugin) fetchAndVerifyAttachments(ctx context.Context, refs []OutboundAttachmentRef) ([]fetchedAttachment, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if p.attachmentFetcher == nil {
		return nil, fmt.Errorf("%w: attachment fetcher not configured", ErrAttachmentUnsupportedURI)
	}
	maxSingle := p.cfg.MaxAttachmentBytes
	if maxSingle <= 0 {
		maxSingle = defaultMaxAttachmentBytes
	}
	var totalBytes int64
	out := make([]fetchedAttachment, 0, len(refs))

	for _, ref := range refs {
		fname, err := sanitizeHeaderValue(ref.Filename)
		if err != nil || fname == "" {
			return nil, fmt.Errorf("channel-email: invalid attachment filename %q", ref.Filename)
		}
		fname = path.Base(strings.ReplaceAll(fname, "\\", "/"))
		if fname == "." || fname == "/" || fname == "" {
			return nil, fmt.Errorf("channel-email: invalid attachment filename %q", ref.Filename)
		}
		mimeType := strings.TrimSpace(ref.MimeType)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		if _, _, parseErr := mime.ParseMediaType(mimeType); parseErr != nil {
			return nil, fmt.Errorf("channel-email: invalid attachment mime_type %q", ref.MimeType)
		}
		if ref.SizeBytes > maxSingle {
			return nil, fmt.Errorf("%w: attachment %q size %d > %d", ErrAttachmentTooLarge, fname, ref.SizeBytes, maxSingle)
		}

		rc, err := p.attachmentFetcher.FetchAttachment(ctx, ref, maxSingle)
		if err != nil {
			return nil, err
		}
		hasher := sha256.New()
		data, readErr := readBoundedBody(io.TeeReader(rc, hasher), maxSingle)
		_ = rc.Close()
		if readErr != nil {
			if strings.Contains(readErr.Error(), "exceeded") {
				return nil, fmt.Errorf("%w: attachment %q exceeds %d bytes", ErrAttachmentTooLarge, fname, maxSingle)
			}
			return nil, fmt.Errorf("channel-email: read attachment %q: %w", fname, readErr)
		}
		totalBytes += int64(len(data))
		if totalBytes > defaultMaxTotalAttachBytes {
			return nil, fmt.Errorf("%w: total attachments exceed %d bytes", ErrAttachmentTooLarge, defaultMaxTotalAttachBytes)
		}
		actualSHA := hex.EncodeToString(hasher.Sum(nil))
		if expected := strings.ToLower(strings.TrimSpace(ref.SHA256)); expected != "" {
			if subtle.ConstantTimeCompare([]byte(actualSHA), []byte(expected)) != 1 {
				return nil, fmt.Errorf("%w: attachment %q", ErrAttachmentHashMismatch, fname)
			}
		}
		out = append(out, fetchedAttachment{
			Filename: fname,
			MimeType: mimeType,
			Data:     data,
			SHA256:   actualSHA,
		})
	}
	return out, nil
}

func (p *Plugin) emitMessageSentEvent(ctx context.Context, req SendReplyRequest, res *SendReplyResult) bool {
	subj := res.Subject
	if len(subj) > 256 {
		subj = subj[:256]
	}
	payload := map[string]any{
		"org_id":           strings.TrimSpace(req.OrgID),
		"space_id":         strings.TrimSpace(req.SpaceID),
		"outbound_id":      res.OutboundID,
		"rfc_message_id":   res.ExternalMessageID,
		"thread_id":        res.ThreadID,
		"in_reply_to":      res.InReplyTo,
		"to_emails":        res.ToEmails,
		"cc_emails":        res.CcEmails,
		"subject":          subj,
		"approval_id":      res.ApprovalID,
		"attachment_count": res.AttachmentCount,
		"sent_at":          res.SentAt.Format(time.RFC3339),
		"dedupe_key":       "mail:sent:" + firstNonEmpty(strings.TrimSpace(req.OrgID), "default") + ":" + res.OutboundID,
		"event_depth":      req.EventDepth + 1,
	}
	raw, err := json.Marshal(payload)
	if err != nil || len(raw) >= extsdk.MaxEventDataBytes {
		return false
	}
	evtReq := extsdk.EventPublishRequest{
		ID:         "evt-sent-" + res.OutboundID,
		Type:       EventMessageSent,
		OrgID:      strings.TrimSpace(req.OrgID),
		SpaceID:    strings.TrimSpace(req.SpaceID),
		SubjectURI: firstNonEmpty(res.ThreadID, res.ExternalMessageID),
		Data:       raw,
	}
	if p.cfg.EventPublisher != nil {
		return p.cfg.EventPublisher(ctx, evtReq) == nil
	}
	if p.client != nil {
		_, pubErr := p.client.PublishEvent(ctx, evtReq)
		return pubErr == nil
	}
	return false
}

func (p *Plugin) lookupSentCache(outboundID string) *SendReplyResult {
	p.sentMu.Lock()
	defer p.sentMu.Unlock()
	if res, ok := p.sentCache[outboundID]; ok {
		cp := *res
		return &cp
	}
	return nil
}

func (p *Plugin) storeSentCache(outboundID string, res *SendReplyResult) {
	p.sentMu.Lock()
	defer p.sentMu.Unlock()
	if p.sentCache == nil {
		p.sentCache = make(map[string]*SendReplyResult)
	}
	if len(p.sentCache) >= maxSentCacheEntries && len(p.sentOrder) > 0 {
		evict := p.sentOrder[0]
		p.sentOrder = p.sentOrder[1:]
		delete(p.sentCache, evict)
	}
	cp := *res
	p.sentCache[outboundID] = &cp
	p.sentOrder = append(p.sentOrder, outboundID)
}

func isPublicChannelActor(p extsdk.Principal) bool {
	return p.IsPublicChannelPrincipal() || strings.EqualFold(strings.TrimSpace(p.Role), "channel_public")
}

func (p *Plugin) handleSendReplyTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	if isPublicChannelActor(inv.Principal) {
		return &extsdk.ToolResult{
			Content: ErrPublicChannelSendForbidden.Error(),
			IsError: true,
		}, nil
	}
	var req SendReplyRequest
	if err := json.Unmarshal(inv.Arguments, &req); err != nil {
		return &extsdk.ToolResult{
			Content: "invalid channel_email.send_reply arguments: " + scrubSecrets(err.Error(), p.secrets()...),
			IsError: true,
		}, nil
	}
	if req.OrgID == "" {
		req.OrgID = strings.TrimSpace(inv.Principal.OrgID)
	}
	if req.SpaceID == "" {
		req.SpaceID = strings.TrimSpace(inv.SpaceSlug)
	}
	res, err := p.SendReply(ctx, req)
	if err != nil {
		return &extsdk.ToolResult{
			Content: scrubSecrets(err.Error(), p.secrets()...),
			IsError: true,
		}, nil
	}
	data, _ := json.Marshal(res)
	return &extsdk.ToolResult{
		Content: fmt.Sprintf("Sent threaded reply %s to %s (outbound_id=%s)", res.ExternalMessageID, strings.Join(res.ToEmails, ", "), res.OutboundID),
		Data:    data,
	}, nil
}

func (p *Plugin) handleActionExecute(ctx context.Context, req extsdk.ActionExecuteRequest) (*extsdk.ActionExecuteResponse, error) {
	if isPublicChannelActor(req.Principal) {
		return &extsdk.ActionExecuteResponse{
			ExecutionID: req.ExecutionID,
			Status:      "rejected",
			Error:       ErrPublicChannelSendForbidden.Error(),
		}, nil
	}
	fn := strings.TrimSpace(req.FunctionName)
	if fn != "" && fn != ActionSendThreadedReply && fn != ToolSendReply {
		return &extsdk.ActionExecuteResponse{
			ExecutionID: req.ExecutionID,
			Status:      "failed",
			Error:       fmt.Sprintf("unsupported channel-email action function %q", fn),
		}, nil
	}
	rawParams, err := json.Marshal(req.Parameters)
	if err != nil {
		return &extsdk.ActionExecuteResponse{
			ExecutionID: req.ExecutionID,
			Status:      "failed",
			Error:       "failed to encode action parameters",
		}, nil
	}
	var sendReq SendReplyRequest
	if err := json.Unmarshal(rawParams, &sendReq); err != nil {
		return &extsdk.ActionExecuteResponse{
			ExecutionID: req.ExecutionID,
			Status:      "failed",
			Error:       "invalid action parameters: " + scrubSecrets(err.Error(), p.secrets()...),
		}, nil
	}
	// Map Ontology parameter aliases when provided via `send_governed_reply`.
	if sendReq.InReplyTo == "" {
		if v, ok := req.Parameters["reply_to_message_id"].(string); ok {
			sendReq.InReplyTo = v
		}
	}
	if sendReq.ThreadID == "" {
		if v, ok := req.Parameters["thread"].(string); ok {
			sendReq.ThreadID = v
		}
	}
	if sendReq.ApprovalID == "" {
		sendReq.ApprovalID = strings.TrimSpace(req.ApprovalID)
	}
	if sendReq.OrgID == "" {
		sendReq.OrgID = strings.TrimSpace(req.Principal.OrgID)
	}
	if sendReq.SpaceID == "" {
		sendReq.SpaceID = strings.TrimSpace(req.SpaceSlug)
	}
	if req.DryRun {
		t := true
		sendReq.DryRun = &t
	}

	res, err := p.SendReply(ctx, sendReq)
	if err != nil {
		return &extsdk.ActionExecuteResponse{
			ExecutionID: req.ExecutionID,
			Status:      "rejected",
			Error:       scrubSecrets(err.Error(), p.secrets()...),
		}, nil
	}
	return &extsdk.ActionExecuteResponse{
		ExecutionID: req.ExecutionID,
		Status:      "succeeded",
		Output: map[string]any{
			"outbound_id":           res.OutboundID,
			"external_message_id":   res.ExternalMessageID,
			"thread_id":             res.ThreadID,
			"in_reply_to":           res.InReplyTo,
			"references":            res.References,
			"approved_payload_hash": res.ApprovedPayloadHash,
			"attachment_count":      res.AttachmentCount,
			"idempotent_replay":     res.IdempotentReplay,
		},
	}, nil
}

// ApprovalCommandEventPayload is the CloudEvents data contract emitted by ext-mail-archive
// (`ext.ext-mail-archive.approval_command.detected`) when IMAP polling is delegated.
type ApprovalCommandEventPayload struct {
	MessageID     string `json:"message_id"`
	RFCMessageID  string `json:"rfc_message_id,omitempty"`
	ThreadID      string `json:"thread_id,omitempty"`
	FromEmail     string `json:"from_email"`
	SenderName    string `json:"sender_name,omitempty"`
	Subject       string `json:"subject,omitempty"`
	ActionID      string `json:"action_id,omitempty"`      // "approve" | "reject"
	CallbackToken string `json:"callback_token,omitempty"` // <= 32 bytes
	Note          string `json:"note,omitempty"`
	CommandText   string `json:"command_text,omitempty"` // optional raw line e.g. "/批准 tok LGTM"
}

// HandleDomainEvent handles host-delivered CloudEvents (e.g. delegated approval commands from ext-mail-archive).
func (p *Plugin) HandleDomainEvent(ctx context.Context, evt *extsdk.DomainEvent) error {
	if evt == nil {
		return nil
	}
	if evt.EventDepth >= extsdk.MaxEventDepth {
		return extsdk.ErrEventDepthExceeded
	}
	if evt.Type != EventApprovalCommandDetected {
		return nil
	}
	in, fresh, err := p.NormalizeApprovalCommandEvent(evt.Data)
	if err != nil {
		return err
	}
	if !fresh || in == nil {
		return nil
	}
	if p.cfg.InboundDispatcher != nil {
		return p.cfg.InboundDispatcher(ctx, in)
	}
	if p.client != nil {
		_, err = p.client.Call(ctx, MethodChannelInbound, in)
		return err
	}
	return nil
}

// NormalizeApprovalCommandEvent validates and converts an `ext.ext-mail-archive.approval_command.detected`
// payload into a deduplicated `InboundParams` card.action envelope.
func (p *Plugin) NormalizeApprovalCommandEvent(raw json.RawMessage) (*InboundParams, bool, error) {
	var payload ApprovalCommandEventPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, false, fmt.Errorf("channel-email: invalid approval command event: %w", err)
	}

	actionID := strings.ToLower(strings.TrimSpace(payload.ActionID))
	cbToken := strings.TrimSpace(payload.CallbackToken)
	note := strings.TrimSpace(payload.Note)

	if (actionID == "" || cbToken == "") && strings.TrimSpace(payload.CommandText) != "" {
		parsedAct, parsedTok, parsedNote, ok := ParseApprovalReplyCommand(payload.CommandText)
		if !ok {
			return nil, false, errors.New("channel-email: approval command event contains no valid approval command")
		}
		actionID = parsedAct
		cbToken = parsedTok
		if note == "" {
			note = parsedNote
		}
	}

	if actionID != "approve" && actionID != "reject" {
		return nil, false, fmt.Errorf("channel-email: unsupported approval action_id %q", actionID)
	}
	if len(cbToken) == 0 || len(cbToken) > extsdk.MaxCallbackTokenBytes {
		return nil, false, fmt.Errorf("channel-email: callback_token length %d out of range [1..%d]", len(cbToken), extsdk.MaxCallbackTokenBytes)
	}
	fromEmail := strings.ToLower(strings.TrimSpace(payload.FromEmail))
	if fromEmail == "" || !strings.Contains(fromEmail, "@") {
		return nil, false, errors.New("channel-email: approval command event missing valid from_email")
	}

	dedupKey := firstNonEmpty(payload.RFCMessageID, payload.MessageID, fromEmail+":"+cbToken+":"+actionID)
	if !p.markSeen(dedupKey) {
		return nil, false, nil
	}

	ev := rawEventEnvelope{
		EventType:         "card.action",
		Adapter:           "email",
		CallbackToken:     cbToken,
		ActionID:          actionID,
		Note:              note,
		DeliveryID:        dedupKey,
		ExternalMessageID: firstNonEmpty(payload.RFCMessageID, payload.MessageID),
		Subject:           strings.TrimSpace(payload.Subject),
	}
	rawEv, _ := json.Marshal(ev)

	text := strings.TrimSpace(payload.CommandText)
	if text == "" {
		text = fmt.Sprintf("/%s %s %s", actionID, cbToken, note)
		text = strings.TrimSpace(text)
	}
	return &InboundParams{
		ChannelID:        p.cfg.Slug,
		ExternalThreadID: firstNonEmpty(payload.ThreadID, fromEmail),
		ExternalUserID:   fromEmail,
		SenderName:       strings.TrimSpace(payload.SenderName),
		Text:             text,
		RawEvent:         rawEv,
	}, true, nil
}

func (p *Plugin) markSeen(dedupKey string) bool {
	if dedupKey == "" {
		return true
	}
	p.seenMu.Lock()
	defer p.seenMu.Unlock()
	if _, exists := p.seenKeys[dedupKey]; exists {
		return false
	}
	if len(p.seenKeys) >= 4096 && len(p.seenOrder) > 0 {
		evict := p.seenOrder[0]
		p.seenOrder = p.seenOrder[1:]
		delete(p.seenKeys, evict)
	}
	p.seenKeys[dedupKey] = struct{}{}
	p.seenOrder = append(p.seenOrder, dedupKey)
	return true
}

func generateOutboundID() string {
	var rnd [12]byte
	_, _ = rand.Read(rnd[:])
	return "out_" + hex.EncodeToString(rnd[:])
}

func normalizeSortedEmails(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		s := strings.ToLower(strings.TrimSpace(raw))
		if parsed, err := mail.ParseAddress(s); err == nil {
			s = strings.ToLower(strings.TrimSpace(parsed.Address))
		}
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

func normalizeSortedStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out
}

func normalizeLineEndings(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.TrimSpace(s)
}

// lineWrapWriter inserts CRLF every maxLine bytes while streaming base64 output without full-buffer copies.
type lineWrapWriter struct {
	w       io.Writer
	maxLine int
	col     int
}

func (lw *lineWrapWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		rem := lw.maxLine - lw.col
		if rem <= 0 {
			if _, err := lw.w.Write([]byte("\r\n")); err != nil {
				return written, err
			}
			lw.col = 0
			rem = lw.maxLine
		}
		chunk := p
		if len(chunk) > rem {
			chunk = p[:rem]
		}
		n, err := lw.w.Write(chunk)
		written += n
		lw.col += n
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}

func streamBase64Wrapped(w io.Writer, data []byte) error {
	lw := &lineWrapWriter{w: w, maxLine: 76}
	enc := base64.NewEncoder(base64.StdEncoding, lw)
	if _, err := enc.Write(data); err != nil {
		_ = enc.Close()
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	if lw.col > 0 {
		if _, err := w.Write([]byte("\r\n")); err != nil {
			return err
		}
	}
	return nil
}
