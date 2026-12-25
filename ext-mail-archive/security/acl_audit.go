package security

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

// Stable RFC 9457 machine error codes for ext-mail-archive.
const (
	ErrCodeMailNotFound            = "MAIL_NOT_FOUND"
	ErrCodeMailUnderLegalHold      = "MAIL_UNDER_LEGAL_HOLD"
	ErrCodeMailAuditUnavailable    = "MAIL_AUDIT_UNAVAILABLE"
	ErrCodeMailInjectionQuarantine = "MAIL_INJECTION_QUARANTINED"
	ErrCodeMailAuthExpired         = "MAIL_AUTH_EXPIRED"
	ErrCodeMailRateLimited         = "MAIL_PROVIDER_RATE_LIMITED"
	ErrCodeMailApprovalRequired    = "MAIL_APPROVAL_REQUIRED"
	ErrCodeMailSSRFBlocked         = "MAIL_SSRF_BLOCKED"
)

// MailSecurityError carries an RFC 9457-compatible HTTP status and stable machine error code.
type MailSecurityError struct {
	HTTPStatus int
	Code       string
	Detail     string
}

func (e *MailSecurityError) Error() string {
	return fmt.Sprintf("%s (%d): %s", e.Code, e.HTTPStatus, e.Detail)
}

// Sentinel errors for deterministic fail-closed checking.
var (
	ErrMailNotFound     = &MailSecurityError{HTTPStatus: http.StatusNotFound, Code: ErrCodeMailNotFound, Detail: "message not found"}
	ErrUnderLegalHold   = &MailSecurityError{HTTPStatus: http.StatusConflict, Code: ErrCodeMailUnderLegalHold, Detail: "message is protected by an active legal hold"}
	ErrAuditUnavailable = &MailSecurityError{HTTPStatus: http.StatusServiceUnavailable, Code: ErrCodeMailAuditUnavailable, Detail: "audit ledger unavailable; cross-person access denied"}
	ErrSSRFBlocked      = &MailSecurityError{HTTPStatus: http.StatusForbidden, Code: ErrCodeMailSSRFBlocked, Detail: "outbound connection target blocked by SSRF policy"}
)

// MailAccessTarget describes the visibility and scoping metadata of a single archived message.
type MailAccessTarget struct {
	OrgID               string
	MessageID           string
	ThreadID            string
	MailboxOwnerID      string
	VisibilityScope     string   // "private_participants" | "space_shared" | "vault_isolated"
	SharedSpaceID       string   // non-empty only when VisibilityScope == "space_shared"
	DelegationForbidden bool     // true for vault_isolated HR/legal/board records
	ExternalDomains     []string // external counterparty domains on this message
	BoundEntityIDs      []string // linked Ontology Customer/Order/Deal UUIDs
	SentAt              time.Time
}

// ACLEntry mirrors one row in app_ext_mail_archive.mail_acl_principals.
type ACLEntry struct {
	OrgID           string
	MessageID       string
	PrincipalType   string // "user" | "space_shared" | "compliance_role"
	PrincipalID     string
	ParticipantRole ParticipantRole
	GrantID         string
	ExpiresAt       *time.Time
}

// DelegatedGrant mirrors one row in app_ext_mail_archive.mail_delegated_grants.
type DelegatedGrant struct {
	ID              string
	OrgID           string
	GrantKind       string // "manager_scoped" | "offboarding_handover" | "ediscovery_audit"
	SourceUserID    string
	GranteeUserID   string
	ScopeType       string // "bound_customer_domains" | "bound_entities" | "date_window" | "legal_case"
	AllowedDomains  []string
	AllowedEntities []string
	WindowStart     *time.Time
	WindowEnd       *time.Time
	ApprovalID      string
	CaseRef         string
	Status          string // "active" | "expired" | "revoked"
	StartsAt        time.Time
	ExpiresAt       time.Time
}

// AuditRecord is written synchronously to L1 audit_logs BEFORE releasing any cross-person mail content.
type AuditRecord struct {
	OrgID              string
	ActorUserID        string
	TargetMailboxOwner string
	MessageID          string
	GrantID            string
	Action             string
	Reason             string
	Timestamp          time.Time
}

// AuditSink writes immutable cross-person access records to L1 core/ops audit_logs.
type AuditSink interface {
	RecordAccess(ctx context.Context, rec AuditRecord) error
}

// AccessDecision is the authoritative fail-closed access evaluation result.
type AccessDecision struct {
	Allowed       bool
	EffectiveRole ParticipantRole
	GrantID       string
	CrossPerson   bool
	AllowRawBCC   bool
	Audited       bool
}

// IsPublicChannelPrincipal detects L2-06 DerivePublicChannelPrincipal downgrade per DECISIONS #20.
// Matches Role == "channel_public" or UserID prefixed with "space:", and resolves public_space_id.
func IsPublicChannelPrincipal(p extsdk.Principal) (string, bool) {
	isPub := strings.EqualFold(strings.TrimSpace(p.Role), "channel_public") ||
		strings.HasPrefix(strings.TrimSpace(p.UserID), "space:")
	if !isPub {
		return "", false
	}
	if v, ok := p.Attr("public_space_id"); ok {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s), true
		}
	}
	if strings.HasPrefix(strings.TrimSpace(p.UserID), "space:") {
		return strings.TrimPrefix(strings.TrimSpace(p.UserID), "space:"), true
	}
	return "", true
}

// EvaluateMailAccess enforces Fail-Closed single-copy multi-principal ACL:
//   - Any unauthorized request returns ErrMailNotFound (404, zero 403 existence oracle).
//   - Public #channel requests are strictly confined to space_shared messages of that exact space.
//   - Cross-person delegated grants require active status, L1 approval_id, scope match, and synchronous
//     Audit-Before-Read to L1 audit_logs (audit failure fails closed with 503 MAIL_AUDIT_UNAVAILABLE).
func EvaluateMailAccess(
	ctx context.Context,
	p extsdk.Principal,
	msg MailAccessTarget,
	acl []ACLEntry,
	grants []DelegatedGrant,
	auditor AuditSink,
	action string,
	now time.Time,
) (AccessDecision, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if strings.TrimSpace(p.OrgID) == "" || strings.TrimSpace(p.UserID) == "" || p.OrgID != msg.OrgID {
		return AccessDecision{}, ErrMailNotFound
	}

	// 1. Public #channel hard gate (DECISIONS #20 & L2-06).
	if pubSpaceID, isPublic := IsPublicChannelPrincipal(p); isPublic {
		if pubSpaceID != "" && msg.VisibilityScope == "space_shared" && msg.SharedSpaceID == pubSpaceID {
			for _, entry := range acl {
				if entry.OrgID == msg.OrgID &&
					entry.MessageID == msg.MessageID &&
					entry.PrincipalType == "space_shared" &&
					entry.PrincipalID == pubSpaceID &&
					(entry.ExpiresAt == nil || entry.ExpiresAt.After(now)) {
					return AccessDecision{
						Allowed:       true,
						EffectiveRole: RoleTo, // Public readers never see BCC
						AllowRawBCC:   false,
					}, nil
				}
			}
		}
		return AccessDecision{}, ErrMailNotFound
	}

	// 2. Direct participant check (From / To / Cc / Bcc / MailboxOwner).
	bestDirectRole, hasDirect := bestDirectParticipantRole(p, msg, acl, now)
	if hasDirect {
		return AccessDecision{
			Allowed:       true,
			EffectiveRole: bestDirectRole,
			CrossPerson:   false,
			AllowRawBCC:   CanViewFullBCC(bestDirectRole),
		}, nil
	}

	// 3. Vault-isolated messages forbid manager/handover delegation (only explicit compliance audit allowed).
	for _, g := range grants {
		if !grantMatches(g, p, msg, acl, now) {
			continue
		}
		if (msg.DelegationForbidden || msg.VisibilityScope == "vault_isolated") && g.GrantKind != "ediscovery_audit" {
			continue
		}

		// Fail-Closed Audit-Before-Read: MUST persist immutable audit record before granting read access.
		if auditor == nil {
			return AccessDecision{}, ErrAuditUnavailable
		}
		if action == "" {
			action = "mail.read_delegated"
		}
		rec := AuditRecord{
			OrgID:              msg.OrgID,
			ActorUserID:        p.UserID,
			TargetMailboxOwner: msg.MailboxOwnerID,
			MessageID:          msg.MessageID,
			GrantID:            g.ID,
			Action:             action,
			Reason:             g.GrantKind + ":" + g.CaseRef,
			Timestamp:          now,
		}
		if err := auditor.RecordAccess(ctx, rec); err != nil {
			return AccessDecision{}, ErrAuditUnavailable
		}

		role := RoleDelegatedReader
		if g.GrantKind == "ediscovery_audit" && hasScope(p.Scopes, "compliance:audit_mail") {
			role = RoleComplianceAuditor
		}
		return AccessDecision{
			Allowed:       true,
			EffectiveRole: role,
			GrantID:       g.ID,
			CrossPerson:   true,
			AllowRawBCC:   CanViewFullBCC(role),
			Audited:       true,
		}, nil
	}

	return AccessDecision{}, ErrMailNotFound
}

func bestDirectParticipantRole(p extsdk.Principal, msg MailAccessTarget, acl []ACLEntry, now time.Time) (ParticipantRole, bool) {
	rank := func(r ParticipantRole) int {
		switch r {
		case RoleFrom:
			return 5
		case RoleTo:
			return 4
		case RoleCc:
			return 3
		case RoleMailboxOwner:
			return 2
		case RoleBcc:
			return 1
		default:
			return 0
		}
	}

	var best ParticipantRole
	bestRank := 0
	for _, entry := range acl {
		if entry.OrgID != msg.OrgID || entry.MessageID != msg.MessageID {
			continue
		}
		if entry.PrincipalType != "user" || entry.PrincipalID != p.UserID {
			continue
		}
		if entry.ExpiresAt != nil && !entry.ExpiresAt.After(now) {
			continue
		}
		if r := rank(entry.ParticipantRole); r > bestRank {
			bestRank = r
			best = entry.ParticipantRole
		}
	}
	return best, bestRank > 0
}

func grantMatches(g DelegatedGrant, p extsdk.Principal, msg MailAccessTarget, acl []ACLEntry, now time.Time) bool {
	if g.OrgID != msg.OrgID || g.GranteeUserID != p.UserID {
		return false
	}
	if g.Status != "active" || strings.TrimSpace(g.ApprovalID) == "" {
		return false
	}
	if now.Before(g.StartsAt) || !now.Before(g.ExpiresAt) {
		return false
	}
	// Fail-Closed source subject check for non-eDiscovery grants:
	// SourceUserID MUST be non-empty and MUST actually be an active direct participant in this message's ACL
	// (prevents fail-open leaks on single-copy multi-principal or Journal messages where MailboxOwnerID is empty).
	if g.GrantKind != "ediscovery_audit" {
		srcID := strings.TrimSpace(g.SourceUserID)
		if srcID == "" {
			return false
		}
		if !isDirectParticipantInACL(msg.OrgID, msg.MessageID, srcID, acl, now) {
			return false
		}
	} else if srcID := strings.TrimSpace(g.SourceUserID); srcID != "" {
		// If an eDiscovery grant targets a specific custodian, enforce custodian participation.
		if !isDirectParticipantInACL(msg.OrgID, msg.MessageID, srcID, acl, now) {
			return false
		}
	}
	switch g.ScopeType {
	case "bound_customer_domains":
		return slicesIntersectIgnoreCase(g.AllowedDomains, msg.ExternalDomains)
	case "bound_entities":
		return slicesIntersectIgnoreCase(g.AllowedEntities, msg.BoundEntityIDs)
	case "date_window":
		if g.WindowStart != nil && msg.SentAt.Before(*g.WindowStart) {
			return false
		}
		if g.WindowEnd != nil && msg.SentAt.After(*g.WindowEnd) {
			return false
		}
		return g.WindowStart != nil || g.WindowEnd != nil
	case "legal_case":
		return strings.TrimSpace(g.CaseRef) != "" && hasScope(p.Scopes, "compliance:audit_mail")
	default:
		return false
	}
}

func isDirectParticipantInACL(orgID, messageID, userID string, acl []ACLEntry, now time.Time) bool {
	for _, entry := range acl {
		if entry.OrgID != orgID || entry.MessageID != messageID {
			continue
		}
		if entry.PrincipalType != "user" || entry.PrincipalID != userID {
			continue
		}
		if entry.ExpiresAt != nil && !entry.ExpiresAt.After(now) {
			continue
		}
		switch entry.ParticipantRole {
		case RoleFrom, RoleTo, RoleCc, RoleBcc, RoleMailboxOwner:
			return true
		}
	}
	return false
}

func slicesIntersectIgnoreCase(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	set := make(map[string]struct{}, len(a))
	for _, x := range a {
		if s := strings.ToLower(strings.TrimSpace(x)); s != "" {
			set[s] = struct{}{}
		}
	}
	for _, y := range b {
		if _, ok := set[strings.ToLower(strings.TrimSpace(y))]; ok {
			return true
		}
	}
	return false
}

func hasScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if strings.EqualFold(strings.TrimSpace(s), want) {
			return true
		}
	}
	return false
}

// LegalHold mirrors an active hold record in app_ext_mail_archive.mail_legal_holds.
type LegalHold struct {
	ID            string
	OrgID         string
	CaseRef       string
	Active        bool
	ThreadID      string
	MailboxOwner  string
	TargetDomain  string
	EffectiveFrom *time.Time
	EffectiveTo   *time.Time
}

// GuardDeletion enforces highest-priority Legal Hold protection (409 MAIL_UNDER_LEGAL_HOLD).
func GuardDeletion(msg MailAccessTarget, holds []LegalHold) error {
	for _, h := range holds {
		if !h.Active || h.OrgID != msg.OrgID {
			continue
		}
		if h.ThreadID != "" && h.ThreadID == msg.ThreadID {
			return ErrUnderLegalHold
		}
		if h.MailboxOwner != "" && h.MailboxOwner == msg.MailboxOwnerID {
			if inTimeBounds(msg.SentAt, h.EffectiveFrom, h.EffectiveTo) {
				return ErrUnderLegalHold
			}
		}
		if h.TargetDomain != "" && slicesIntersectIgnoreCase([]string{h.TargetDomain}, msg.ExternalDomains) {
			if inTimeBounds(msg.SentAt, h.EffectiveFrom, h.EffectiveTo) {
				return ErrUnderLegalHold
			}
		}
	}
	return nil
}

func inTimeBounds(t time.Time, start, end *time.Time) bool {
	if start != nil && t.Before(*start) {
		return false
	}
	if end != nil && t.After(*end) {
		return false
	}
	return true
}

// ExclusionAction defines what happens when a tenant sensitive exclusion rule matches.
type ExclusionAction string

const (
	ExclusionAllow             ExclusionAction = "allow"
	ExclusionDropBeforeIngest  ExclusionAction = "drop_before_ingest"
	ExclusionIsolateVaultSpace ExclusionAction = "isolate_vault_space"
)

// ExclusionRule defines one tenant-level sensitive mail guard rule (RE2 linear time).
type ExclusionRule struct {
	ID            string
	RuleName      string
	Action        ExclusionAction
	TargetSpaceID string
	MatchType     string // "exact_address" | "domain" | "subject_re2" | "header_re2"
	Pattern       string
	Priority      int
	Enabled       bool
}

// ExclusionOutcome is returned by ExclusionEngine.Evaluate before ingest persistence.
type ExclusionOutcome struct {
	Action              ExclusionAction
	MatchedRuleID       string
	TargetSpaceID       string
	AIForbidden         bool
	DelegationForbidden bool
}

// ExclusionEnvelope holds header metadata evaluated prior to S3/PG storage.
type ExclusionEnvelope struct {
	Addresses []string
	Subject   string
	Headers   map[string][]string
}

type compiledExclusionRule struct {
	rule ExclusionRule
	re   *regexp.Regexp
}

// ExclusionEngine evaluates tenant sensitive exclusion rules deterministically using Go RE2.
type ExclusionEngine struct {
	rules []compiledExclusionRule
}

// NewExclusionEngine compiles and sorts rules by ascending priority.
func NewExclusionEngine(rules []ExclusionRule) (*ExclusionEngine, error) {
	sorted := make([]ExclusionRule, 0, len(rules))
	for _, r := range rules {
		if r.Enabled {
			sorted = append(sorted, r)
		}
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].Priority < sorted[j].Priority
	})

	compiled := make([]compiledExclusionRule, 0, len(sorted))
	for _, r := range sorted {
		if r.Action == ExclusionIsolateVaultSpace && strings.TrimSpace(r.TargetSpaceID) == "" {
			return nil, fmt.Errorf("security: exclusion rule %q isolate_vault_space requires target_space_id", r.RuleName)
		}
		var re *regexp.Regexp
		var err error
		if r.MatchType == "subject_re2" || r.MatchType == "header_re2" {
			re, err = regexp.Compile(r.Pattern)
			if err != nil {
				return nil, fmt.Errorf("security: compile RE2 pattern for rule %q: %w", r.RuleName, err)
			}
		}
		compiled = append(compiled, compiledExclusionRule{rule: r, re: re})
	}
	return &ExclusionEngine{rules: compiled}, nil
}

// DefaultSensitivePresets returns built-in tenant presets for HR/payroll, legal privilege, and OTPs.
func DefaultSensitivePresets(legalVaultSpaceID string) []ExclusionRule {
	rules := []ExclusionRule{
		{
			ID:        "preset-hr-payroll-subj",
			RuleName:  "HR 薪酬与体检邮件不归档",
			Action:    ExclusionDropBeforeIngest,
			MatchType: "subject_re2",
			Pattern:   `(?i)(工资单|薪酬调整|绩效考核|辞退通知|体检报告|\bpayslip\b|\bpayroll\b|\bsalary\s+slip\b)`,
			Priority:  10,
			Enabled:   true,
		},
		{
			ID:        "preset-otp-subj",
			RuleName:  "银行与系统一次性验证码不归档",
			Action:    ExclusionDropBeforeIngest,
			MatchType: "subject_re2",
			Pattern:   `(?i)(验证码|动态口令|\bverification\s+code\b|\bone[- ]time\s+password\b|\bOTP\b)`,
			Priority:  20,
			Enabled:   true,
		},
	}
	if strings.TrimSpace(legalVaultSpaceID) != "" {
		rules = append(rules, ExclusionRule{
			ID:            "preset-legal-privilege",
			RuleName:      "法务特权通信隔离至受限空间",
			Action:        ExclusionIsolateVaultSpace,
			TargetSpaceID: legalVaultSpaceID,
			MatchType:     "subject_re2",
			Pattern:       `(?i)(attorney[- ]client\s+privileged|法务特权|诉讼保全|董事会机密)`,
			Priority:      30,
			Enabled:       true,
		})
	}
	return rules
}

// Evaluate checks an incoming mail envelope against all enabled exclusion rules.
func (e *ExclusionEngine) Evaluate(env ExclusionEnvelope) ExclusionOutcome {
	if e == nil {
		return ExclusionOutcome{Action: ExclusionAllow}
	}
	for _, item := range e.rules {
		if matchesExclusion(item, env) {
			out := ExclusionOutcome{
				Action:        item.rule.Action,
				MatchedRuleID: item.rule.ID,
				TargetSpaceID: item.rule.TargetSpaceID,
			}
			if item.rule.Action == ExclusionIsolateVaultSpace {
				out.AIForbidden = true
				out.DelegationForbidden = true
			}
			return out
		}
	}
	return ExclusionOutcome{Action: ExclusionAllow}
}

func matchesExclusion(item compiledExclusionRule, env ExclusionEnvelope) bool {
	switch item.rule.MatchType {
	case "exact_address":
		want := strings.ToLower(strings.TrimSpace(item.rule.Pattern))
		for _, addr := range env.Addresses {
			if strings.ToLower(strings.TrimSpace(addr)) == want {
				return true
			}
		}
	case "domain":
		want := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(item.rule.Pattern), "@"))
		for _, addr := range env.Addresses {
			if extractEmailDomain(addr) == want {
				return true
			}
		}
	case "subject_re2":
		return item.re != nil && item.re.MatchString(env.Subject)
	case "header_re2":
		if item.re == nil {
			return false
		}
		for k, vals := range env.Headers {
			for _, v := range vals {
				if item.re.MatchString(k + ": " + v) {
					return true
				}
			}
		}
	}
	return false
}

// AllowedInternalEndpoint explicitly allowlists a self-hosted enterprise mail server (L2 config only).
type AllowedInternalEndpoint struct {
	Host       string       // exact hostname or IP
	CIDR       netip.Prefix // optional explicit private CIDR
	RequireTLS bool         // MUST be true for internal self-hosted mail servers
}

var (
	ssrfCGNATPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	ssrfBenchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	ssrfMetadataIPv4    = netip.MustParseAddr("169.254.169.254")
	ssrfMetadataIPv6AWS = netip.MustParseAddr("fd00:ec2::254")
)

// IsBlockedIP reports whether ip falls into loopback, link-local (incl. 169.254.169.254),
// private RFC1918/ULA (incl. fd00:ec2::254), CGNAT 100.64.0.0/10, benchmark 198.18.0.0/15,
// multicast, or unspecified space.
func IsBlockedIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsPrivate() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	return ssrfCGNATPrefix.Contains(ip) || ssrfBenchmarkPrefix.Contains(ip)
}

// ValidateOutboundIP enforces SSRF blocking unless explicitly matched by an admin-configured
// TLS-required internal enterprise mail allowlist entry.
func ValidateOutboundIP(host string, ip netip.Addr, allowlist []AllowedInternalEndpoint) error {
	if !ip.IsValid() {
		return ErrSSRFBlocked
	}
	ip = ip.Unmap()
	// Cloud metadata endpoints (169.254.169.254 & AWS IPv6 fd00:ec2::254), loopback, link-local,
	// benchmark (198.18.0.0/15), and unspecified addresses are ALWAYS blocked, even with allowlists.
	if ip == ssrfMetadataIPv4 || ip == ssrfMetadataIPv6AWS ||
		ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() ||
		ssrfBenchmarkPrefix.Contains(ip) {
		return ErrSSRFBlocked
	}
	if !IsBlockedIP(ip) {
		return nil
	}
	normHost := strings.ToLower(strings.TrimSpace(host))
	for _, ep := range allowlist {
		if !ep.RequireTLS {
			continue
		}
		if ep.Host != "" && strings.ToLower(strings.TrimSpace(ep.Host)) == normHost {
			return nil
		}
		if ep.CIDR.IsValid() && ep.CIDR.Contains(ip) {
			return nil
		}
	}
	return ErrSSRFBlocked
}

// ValidateOutboundURL verifies scheme, egressDomains allowlist, and literal IP SSRF rules.
func ValidateOutboundURL(rawURL string, egressDomains []string, internalAllowlist []AllowedInternalEndpoint) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return ErrSSRFBlocked
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "imaps" && scheme != "smtps" {
		return ErrSSRFBlocked
	}
	host := strings.ToLower(u.Hostname())
	if ip, err := netip.ParseAddr(host); err == nil {
		return ValidateOutboundIP(host, ip, internalAllowlist)
	}
	for _, allowed := range egressDomains {
		if strings.EqualFold(strings.TrimSpace(allowed), host) {
			return nil
		}
	}
	for _, ep := range internalAllowlist {
		if ep.RequireTLS && strings.EqualFold(strings.TrimSpace(ep.Host), host) {
			return nil
		}
	}
	return ErrSSRFBlocked
}

// SafeDialContext returns a dialer that resolves DNS before connecting and validates every resolved IP
// to defeat DNS Rebinding and SSRF against cloud metadata / loopback / unauthorized RFC1918 networks.
func SafeDialContext(resolver *net.Resolver, internalAllowlist []AllowedInternalEndpoint) func(ctx context.Context, network, address string) (net.Conn, error) {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, ErrSSRFBlocked
		}
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
			if err := ValidateOutboundIP(host, ip, internalAllowlist); err != nil {
				return nil, err
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}

		addrs, err := resolver.LookupNetIP(ctx, "ip", host)
		if err != nil || len(addrs) == 0 {
			return nil, ErrSSRFBlocked
		}
		for _, ip := range addrs {
			if err := ValidateOutboundIP(host, ip, internalAllowlist); err != nil {
				return nil, err
			}
		}
		// Connect directly to the already-validated IP to prevent DNS rebinding.
		return dialer.DialContext(ctx, network, net.JoinHostPort(addrs[0].String(), port))
	}
}

var (
	secretBearerPattern = regexp.MustCompile(`(?i)\b(bearer|basic|xoauth2)\s+[A-Za-z0-9._\-+/=]{8,}`)
	secretKVPattern     = regexp.MustCompile(`(?i)\b(password|client_secret|refresh_token|access_token|authorization)\s*[:=]\s*(?:(?:bearer|basic|xoauth2)\s+)?[^\s,;"]+`)
)

// ScrubSecrets redacts known Vault secrets and common credential patterns from logs and diagnostics.
func ScrubSecrets(input string, knownSecrets []string) string {
	out := input
	for _, sec := range knownSecrets {
		if len(sec) >= 4 {
			out = strings.ReplaceAll(out, sec, "[REDACTED]")
		}
	}
	out = secretKVPattern.ReplaceAllString(out, "[REDACTED]")
	out = secretBearerPattern.ReplaceAllString(out, "[REDACTED]")
	return out
}
