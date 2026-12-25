package pipeline

import (
	"regexp"
	"strings"
)

// TriageClass identifies the deterministic Stage 0 classification of an email.
type TriageClass string

const (
	TriageBusinessCandidate   TriageClass = "business_candidate"
	TriageTransactionalSystem TriageClass = "transactional_system"
	TriageArchiveOnlyNoise    TriageClass = "archive_only_noise"
	TriageSecurityQuarantine  TriageClass = "security_quarantine"
)

// WhitelistRule allows tenants to override Stage 0 noise filtering for specific senders/subjects
// (e.g. bank advices, shipping lines, B2B platform inquiry relays).
type WhitelistRule struct {
	SenderDomainSuffix string
	SubjectKeyword     string
}

// TriageInput contains header and envelope signals for zero-LLM Stage 0 triage.
type TriageInput struct {
	FromAddress           string
	ReturnPath            string
	Subject               string
	Headers               map[string]string // case-insensitive lookup supported
	AttachmentNames       []string
	IsBoundCustomerDomain bool
	TenantWhitelist       []WhitelistRule
}

// TriageResult describes the deterministic Stage 0 routing decision.
type TriageResult struct {
	Class            TriageClass `json:"class"`
	Reason           string      `json:"reason"`
	SkipFullText     bool        `json:"skip_full_text"`
	SkipAI           bool        `json:"skip_ai"`
	RouteAttachments bool        `json:"route_attachments"`
	IsBounce         bool        `json:"is_bounce"`
	IsAutoReply      bool        `json:"is_auto_reply"`
	ForbidAutoReply  bool        `json:"forbid_auto_reply"`
}

var (
	defaultBankDomains = map[string]struct{}{
		"hsbc.com": {}, "citibank.com": {}, "citi.com": {}, "boc.cn": {},
		"cmbchina.com": {}, "icbc.com.cn": {}, "ccb.com": {}, "abchina.com": {},
		"bankofamerica.com": {}, "jpmorgan.com": {}, "dbs.com": {}, "sc.com": {},
		"pingan.com": {}, "paypal.com": {}, "stripe.com": {}, "wise.com": {},
	}
	defaultLogisticsDomains = map[string]struct{}{
		"dhl.com": {}, "fedex.com": {}, "ups.com": {}, "maersk.com": {},
		"coscoshipping.com": {}, "msc.com": {}, "hapag-lloyd.com": {},
		"cma-cgm.com": {}, "evergreen-marine.com": {}, "sf-express.com": {},
	}
	defaultB2BPlatformDomains = map[string]struct{}{
		"service.alibaba.com": {}, "alibaba.com": {}, "made-in-china.com": {},
		"globalsources.com": {}, "dhgate.com": {},
	}
	defaultBankSubjectHints = []string{
		"remittance", "payment advice", "credit advice", "wire transfer", "swift",
		"receipt", "statement", "水单", "回单", "汇款", "入账", "收款通知",
	}
	reCommercialAttachment = regexp.MustCompile(`(?i)(^|[\s_\-\(\[])(po|pi|ci|rfq|quote|quotation|proforma|invoice|packing[\s_\-]?list|b[/_-]?l|bill[\s_\-]?of[\s_\-]?lading|remittance|receipt|水单|回单|报价单|采购单|装箱单|提单|形式发票|商业发票)([\s_\-\.\)\]]|$)`)
	reAutoReplySubject     = regexp.MustCompile(`(?i)^(automatic\s+reply|auto[\s\-]?reply|out\s+of\s+(the\s+)?office|ooo|自动回复)\s*[:：\-]`)
	reBounceSender         = regexp.MustCompile(`(?i)^(mailer-daemon|postmaster|mail-delivery|bounce|returned[\s\-]?mail)@`)
	reNoReplySender        = regexp.MustCompile(`(?i)^(no[\-_.]?reply|do[\-_.]?not[\-_.]?reply|notifications?|alerts?|daemon|newsletter|marketing|promo|edm|updates?)@`)
)

// TriageEmail executes deterministic zero-LLM Stage 0 classification (<0.2ms per email).
// Priority 1 (commercial whitelist) runs BEFORE bounce/EDM/noreply checks so bank advices,
// logistics notices, and B2B inquiry alerts are never silently dropped.
func TriageEmail(in TriageInput) TriageResult {
	from := strings.ToLower(strings.TrimSpace(in.FromAddress))
	_, fromDomain := splitEmailAddress(from)
	subj := strings.TrimSpace(in.Subject)
	subjLower := strings.ToLower(subj)
	hdr := normalizeHeaderMap(in.Headers)

	// Priority 1: Commercial document / bank / logistics / B2B platform whitelist shield.
	if reason, ok := matchCommercialWhitelist(fromDomain, subjLower, in.AttachmentNames, in.TenantWhitelist); ok {
		return TriageResult{
			Class:            TriageTransactionalSystem,
			Reason:           reason,
			SkipFullText:     false,
			SkipAI:           false,
			RouteAttachments: true,
			ForbidAutoReply:  true,
		}
	}

	// Priority 2: Bounce / Delivery Status Notification (DSN / NDR).
	ct := strings.ToLower(hdr["content-type"])
	retPath := strings.TrimSpace(in.ReturnPath)
	if retPath == "" {
		retPath = strings.TrimSpace(hdr["return-path"])
	}
	if (strings.Contains(ct, "multipart/report") &&
		(strings.Contains(ct, "delivery-status") || strings.Contains(ct, "disposition-notification"))) ||
		retPath == "<>" || reBounceSender.MatchString(from) {
		return TriageResult{
			Class:           TriageArchiveOnlyNoise,
			Reason:          "dsn_bounce_report",
			SkipFullText:    true,
			SkipAI:          true,
			IsBounce:        true,
			ForbidAutoReply: true,
		}
	}

	// Priority 3: Auto-replies / Out-of-Office (RFC 3834) — strictly forbids auto-reply loops.
	autoSubmitted := strings.ToLower(strings.TrimSpace(hdr["auto-submitted"]))
	autoSuppress := strings.ToLower(strings.TrimSpace(hdr["x-auto-response-suppress"]))
	autoReplyHdr := strings.ToLower(strings.TrimSpace(hdr["x-autoreply"]))
	precedence := strings.ToLower(strings.TrimSpace(hdr["precedence"]))
	if (autoSubmitted != "" && autoSubmitted != "no") ||
		strings.Contains(autoSuppress, "all") || strings.Contains(autoSuppress, "oof") ||
		autoReplyHdr == "yes" || precedence == "auto_reply" ||
		reAutoReplySubject.MatchString(subj) {
		return TriageResult{
			Class:           TriageArchiveOnlyNoise,
			Reason:          "auto_reply_ooo",
			SkipFullText:    true,
			SkipAI:          true,
			IsAutoReply:     true,
			ForbidAutoReply: true,
		}
	}

	// Priority 4: Mailing lists / marketing EDM (unless from an already bound corporate customer).
	hasListHeaders := hdr["list-unsubscribe"] != "" || hdr["list-unsubscribe-post"] != "" || hdr["list-id"] != ""
	isBulkPrecedence := precedence == "bulk" || precedence == "list" || precedence == "junk"
	hasCampaignHeaders := hdr["x-campaign-id"] != "" || hdr["feedback-id"] != "" || hdr["x-mailgun-variables"] != ""
	if !in.IsBoundCustomerDomain && (hasListHeaders || isBulkPrecedence || hasCampaignHeaders) {
		return TriageResult{
			Class:           TriageArchiveOnlyNoise,
			Reason:          "mailing_list_or_edm",
			SkipFullText:    true,
			SkipAI:          true,
			ForbidAutoReply: true,
		}
	}

	// Priority 5: System monitoring & non-whitelisted noreply notifications.
	if !in.IsBoundCustomerDomain && reNoReplySender.MatchString(from) {
		return TriageResult{
			Class:           TriageArchiveOnlyNoise,
			Reason:          "system_noreply_notification",
			SkipFullText:    true,
			SkipAI:          true,
			ForbidAutoReply: true,
		}
	}

	// Priority 6: Default genuine human/business communication.
	return TriageResult{
		Class:            TriageBusinessCandidate,
		Reason:           "business_candidate",
		SkipFullText:     false,
		SkipAI:           false,
		RouteAttachments: true,
	}
}

func matchCommercialWhitelist(fromDomain, subjLower string, attachments []string, tenantRules []WhitelistRule) (string, bool) {
	// Tenant custom whitelist rules first.
	for _, r := range tenantRules {
		dom := strings.ToLower(strings.TrimSpace(r.SenderDomainSuffix))
		kw := strings.ToLower(strings.TrimSpace(r.SubjectKeyword))
		domOK := dom == "" || domainMatchesSuffix(fromDomain, dom)
		kwOK := kw == "" || strings.Contains(subjLower, kw)
		if (dom != "" || kw != "") && domOK && kwOK {
			return "tenant_whitelist", true
		}
	}

	// Bank payment advices / remittance notices.
	if domainInSet(fromDomain, defaultBankDomains) {
		for _, hint := range defaultBankSubjectHints {
			if strings.Contains(subjLower, hint) {
				return "bank_remittance_whitelist", true
			}
		}
	}

	// International logistics & shipping lines.
	if domainInSet(fromDomain, defaultLogisticsDomains) {
		return "logistics_shipping_whitelist", true
	}

	// B2B trade platform inquiry relays.
	if domainInSet(fromDomain, defaultB2BPlatformDomains) {
		return "b2b_platform_inquiry_whitelist", true
	}

	// Commercial document attachment names (PO/PI/CI/Quote/Packing List/B/L/水单).
	for _, name := range attachments {
		if reCommercialAttachment.MatchString(name) {
			return "commercial_attachment_whitelist", true
		}
	}
	return "", false
}

func normalizeHeaderMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return out
}

func splitEmailAddress(addr string) (local, domain string) {
	addr = strings.ToLower(strings.TrimSpace(addr))
	local, domain, ok := strings.Cut(addr, "@")
	if !ok {
		return addr, ""
	}
	return local, strings.TrimSuffix(domain, ".")
}

func domainInSet(domain string, set map[string]struct{}) bool {
	if domain == "" {
		return false
	}
	if _, ok := set[domain]; ok {
		return true
	}
	for k := range set {
		if strings.HasSuffix(domain, "."+k) {
			return true
		}
	}
	return false
}

func domainMatchesSuffix(domain, suffix string) bool {
	suffix = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(suffix)), ".")
	if domain == "" || suffix == "" {
		return false
	}
	return domain == suffix || strings.HasSuffix(domain, "."+suffix)
}
