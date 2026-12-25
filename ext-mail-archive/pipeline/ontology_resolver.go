package pipeline

import (
	"math"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/net/publicsuffix"
)

// DomainDirectory governs the 3-tier corporate/internal/freemail domain classification
// to guarantee personal邮箱 (`qq.com`, `gmail.com`, etc.) are NEVER merged into one Customer.
type DomainDirectory struct {
	FreemailDenylist       map[string]struct{}
	InternalDomains        map[string]struct{}
	CorporateDomainAliases map[string]string // alias eTLD+1 -> canonical eTLD+1
}

// DefaultFreemailDomains covers major global and Chinese personal/ISP email providers.
var DefaultFreemailDomains = []string{
	"gmail.com", "googlemail.com", "outlook.com", "hotmail.com", "live.com", "msn.com",
	"yahoo.com", "yahoo.co.jp", "yahoo.co.uk", "ymail.com", "aol.com", "icloud.com",
	"me.com", "mac.com", "proton.me", "protonmail.com", "tutanota.com", "zoho.com",
	"qq.com", "vip.qq.com", "foxmail.com", "163.com", "126.com", "yeah.net", "188.com",
	"sina.com", "sina.cn", "sohu.com", "aliyun.com", "139.com", "189.cn", "wo.cn",
	"21cn.com", "tom.com", "naver.com", "daum.net", "hanmail.net", "mail.ru", "bk.ru",
	"list.ru", "inbox.ru", "yandex.ru", "yandex.com", "gmx.de", "gmx.net", "web.de",
	"t-online.de", "orange.fr", "free.fr", "laposte.net", "libero.it", "virgilio.it",
	"rediffmail.com", "mail.com", "fastmail.com", "hey.com", "pm.me",
}

// NewDomainDirectory creates a DomainDirectory preloaded with the built-in freemail denylist.
func NewDomainDirectory(internalDomains []string, aliases map[string]string, extraFreemail ...string) *DomainDirectory {
	d := &DomainDirectory{
		FreemailDenylist:       make(map[string]struct{}, len(DefaultFreemailDomains)+len(extraFreemail)),
		InternalDomains:        make(map[string]struct{}, len(internalDomains)),
		CorporateDomainAliases: make(map[string]string, len(aliases)),
	}
	for _, dom := range DefaultFreemailDomains {
		d.FreemailDenylist[strings.ToLower(dom)] = struct{}{}
	}
	for _, dom := range extraFreemail {
		if s := strings.ToLower(strings.TrimSpace(dom)); s != "" {
			d.FreemailDenylist[s] = struct{}{}
		}
	}
	for _, dom := range internalDomains {
		if s := canonicalETLDPlusOne(dom); s != "" {
			d.InternalDomains[s] = struct{}{}
		}
	}
	for k, v := range aliases {
		kn := canonicalETLDPlusOne(k)
		vn := canonicalETLDPlusOne(v)
		if kn != "" && vn != "" {
			d.CorporateDomainAliases[kn] = vn
		}
	}
	return d
}

// CanonicalCorporateDomain extracts eTLD+1 via Mozilla PSL and resolves group aliases.
// Returns ("", false) for freemail or internal domains.
func (d *DomainDirectory) CanonicalCorporateDomain(email string) (string, bool) {
	_, dom := splitEmailAddress(email)
	if dom == "" {
		return "", false
	}
	if _, isFree := d.FreemailDenylist[dom]; isFree {
		return "", false
	}
	root := canonicalETLDPlusOne(dom)
	if root == "" {
		return "", false
	}
	if _, isFree := d.FreemailDenylist[root]; isFree {
		return "", false
	}
	if _, isInt := d.InternalDomains[root]; isInt {
		return "", false
	}
	if mapped, ok := d.CorporateDomainAliases[root]; ok {
		return mapped, true
	}
	return root, true
}

// IsInternalEmail reports whether email belongs to the tenant's own internal domain(s).
func (d *DomainDirectory) IsInternalEmail(email string) bool {
	_, dom := splitEmailAddress(email)
	root := canonicalETLDPlusOne(dom)
	_, ok := d.InternalDomains[root]
	return ok
}

// IsFreemail reports whether email uses a personal/ISP freemail provider.
func (d *DomainDirectory) IsFreemail(email string) bool {
	_, dom := splitEmailAddress(email)
	if dom == "" {
		return false
	}
	if _, ok := d.FreemailDenylist[dom]; ok {
		return true
	}
	root := canonicalETLDPlusOne(dom)
	_, ok := d.FreemailDenylist[root]
	return ok
}

func canonicalETLDPlusOne(domain string) string {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	if d == "" {
		return ""
	}
	root, err := publicsuffix.EffectiveTLDPlusOne(d)
	if err != nil {
		return d
	}
	return strings.ToLower(root)
}

// NormalizeEmailCanonical folds case and strips Gmail `+tag` suffixes for P2 exact matching.
func NormalizeEmailCanonical(raw string) string {
	local, dom := splitEmailAddress(raw)
	if dom == "" {
		return strings.ToLower(strings.TrimSpace(raw))
	}
	if dom == "googlemail.com" {
		dom = "gmail.com"
	}
	if plusIdx := strings.IndexByte(local, '+'); plusIdx > 0 {
		local = local[:plusIdx]
	}
	if dom == "gmail.com" {
		local = strings.ReplaceAll(local, ".", "")
	}
	return local + "@" + dom
}

// --- 4-Priority Deterministic Entity Resolution Engine ---

// EntityLink represents a resolved or suggested link from an email thread to an Ontology entity.
type EntityLink struct {
	EntityType string  `json:"entity_type"` // customer | contact | order | deal
	EntityID   string  `json:"entity_id"`
	Priority   string  `json:"priority"`   // P1_doc_code | P2_exact_email | P3_corp_domain | P4_thread_inherit | P4_signature_fuzzy
	Confidence float64 `json:"confidence"` // 0.65..0.98
	Status     string  `json:"status"`     // confirmed | suggested
	MatchedBy  string  `json:"matched_by"`
}

// CustomerRecord is the lightweight cached Ontology Customer view used for entity resolution.
type CustomerRecord struct {
	CustomerID  string
	CompanyName string
	Domains     []string
	Tier        string
}

// ContactRecord is the lightweight cached Ontology Contact view.
type ContactRecord struct {
	ContactID  string
	CustomerID string
	Email      string
}

// BusinessDocRef maps a business document number (PO/QT/INV/SO) to Order/Deal and Customer.
type BusinessDocRef struct {
	Code       string // e.g. "QT-2026-088", "PO-2026-088"
	EntityType string // "order" | "deal"
	EntityID   string
	CustomerID string
}

// EntityCatalog holds the indexed Ontology cache for sub-millisecond in-memory entity resolution.
type EntityCatalog struct {
	ByDocCode  map[string]BusinessDocRef // upper(code) -> ref
	ByEmail    map[string]ContactRecord  // canonical(email) -> contact
	ByDomain   map[string]CustomerRecord // canonical eTLD+1 -> customer
	Customers  []CustomerRecord
	DocCodeREs []*regexp.Regexp
}

var defaultDocCodeRegexes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(?:PO|QT|PI|CI|INV|SO|DEAL)[-_]20\d{2}[-_]\d{2,8}\b`),
}

// ResolveInput contains signals from a Stage 1 purified email for 4-priority entity linking.
type ResolveInput struct {
	Participants            []string
	Subject                 string
	CleanBodyText           string
	SignatureCompanyHint    string
	ExistingThreadCustomers []string // high-confidence customer IDs already bound to the thread
}

// ResolveEntities runs P1 (business code 0.98) -> P2 (exact email 0.95) -> P3 (non-freemail corp domain 0.85)
// -> P4 (thread inheritance / pure-Go Jaro-Winkler+Dice signature fuzzy >=0.78 -> suggested).
func ResolveEntities(dir *DomainDirectory, cat *EntityCatalog, in ResolveInput) []EntityLink {
	if dir == nil {
		dir = NewDomainDirectory(nil, nil)
	}
	if cat == nil {
		return nil
	}
	var links []EntityLink
	seen := make(map[string]struct{})
	add := func(l EntityLink) {
		key := l.EntityType + ":" + l.EntityID
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		links = append(links, l)
	}

	// P1: Exact business document code regex match (0.98) — works safely even for qq.com/gmail.com senders.
	docREs := cat.DocCodeREs
	if len(docREs) == 0 {
		docREs = defaultDocCodeRegexes
	}
	combined := in.Subject + "\n" + in.CleanBodyText
	for _, re := range docREs {
		for _, match := range re.FindAllString(combined, -1) {
			code := strings.ToUpper(strings.TrimSpace(match))
			if ref, ok := cat.ByDocCode[code]; ok {
				add(EntityLink{
					EntityType: ref.EntityType,
					EntityID:   ref.EntityID,
					Priority:   "P1_doc_code",
					Confidence: 0.98,
					Status:     "confirmed",
					MatchedBy:  code,
				})
				if ref.CustomerID != "" {
					add(EntityLink{
						EntityType: "customer",
						EntityID:   ref.CustomerID,
						Priority:   "P1_doc_code",
						Confidence: 0.98,
						Status:     "confirmed",
						MatchedBy:  code,
					})
				}
			}
		}
	}

	// P2: Exact canonical email match against Contact (0.95) — safe for freemail addresses.
	for _, rawEmail := range in.Participants {
		if dir.IsInternalEmail(rawEmail) {
			continue
		}
		canon := NormalizeEmailCanonical(rawEmail)
		if contact, ok := cat.ByEmail[canon]; ok {
			add(EntityLink{
				EntityType: "contact",
				EntityID:   contact.ContactID,
				Priority:   "P2_exact_email",
				Confidence: 0.95,
				Status:     "confirmed",
				MatchedBy:  canon,
			})
			if contact.CustomerID != "" {
				add(EntityLink{
					EntityType: "customer",
					EntityID:   contact.CustomerID,
					Priority:   "P2_exact_email",
					Confidence: 0.95,
					Status:     "confirmed",
					MatchedBy:  canon,
				})
			}
		}
	}

	// P3: Non-freemail, non-internal corporate domain (eTLD+1) match (0.85).
	// Freemail domains (qq.com, gmail.com, etc.) are physically skipped here.
	for _, rawEmail := range in.Participants {
		corpDom, ok := dir.CanonicalCorporateDomain(rawEmail)
		if !ok {
			continue
		}
		if cust, found := cat.ByDomain[corpDom]; found {
			add(EntityLink{
				EntityType: "customer",
				EntityID:   cust.CustomerID,
				Priority:   "P3_corp_domain",
				Confidence: 0.85,
				Status:     "confirmed",
				MatchedBy:  corpDom,
			})
		}
	}

	// Check if any confirmed customer link already exists before running P4 soft fallbacks.
	hasConfirmedCustomer := false
	for _, l := range links {
		if l.EntityType == "customer" && l.Status == "confirmed" {
			hasConfirmedCustomer = true
			break
		}
	}

	// P4a: Inherit existing thread customer binding as suggested/contextual.
	if !hasConfirmedCustomer {
		for _, cid := range in.ExistingThreadCustomers {
			if s := strings.TrimSpace(cid); s != "" {
				add(EntityLink{
					EntityType: "customer",
					EntityID:   s,
					Priority:   "P4_thread_inherit",
					Confidence: 0.78,
					Status:     "suggested",
					MatchedBy:  "thread_context",
				})
			}
		}
	}

	// P4b: Pure-Go in-memory Jaro-Winkler + Dice similarity on signature company hint (zero pg_trgm dependency).
	if !hasConfirmedCustomer && strings.TrimSpace(in.SignatureCompanyHint) != "" {
		bestScore := 0.0
		var bestCust CustomerRecord
		for _, cust := range cat.Customers {
			score := CompanyNameSimilarity(in.SignatureCompanyHint, cust.CompanyName)
			if score > bestScore {
				bestScore = score
				bestCust = cust
			}
		}
		if bestScore >= 0.78 && bestCust.CustomerID != "" {
			conf := math.Min(0.79, math.Max(0.65, bestScore*0.79))
			add(EntityLink{
				EntityType: "customer",
				EntityID:   bestCust.CustomerID,
				Priority:   "P4_signature_fuzzy",
				Confidence: math.Round(conf*100) / 100,
				Status:     "suggested",
				MatchedBy:  in.SignatureCompanyHint,
			})
		}
	}

	sort.SliceStable(links, func(i, j int) bool {
		return links[i].Confidence > links[j].Confidence
	})
	return links
}

// CompanyNameSimilarity blends Jaro-Winkler (0.6) and Bigram Dice (0.4) purely in Go memory (zero pg_trgm).
func CompanyNameSimilarity(a, b string) float64 {
	na := normalizeCompanyToken(a)
	nb := normalizeCompanyToken(b)
	if na == "" || nb == "" {
		return 0
	}
	if na == nb {
		return 1.0
	}
	return 0.6*jaroWinkler(na, nb) + 0.4*bigramDice(na, nb)
}

func normalizeCompanyToken(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	replacer := strings.NewReplacer(",", " ", ".", " ", "-", " ", "_", " ", "(", " ", ")", " ")
	s = replacer.Replace(s)
	return reMultiSpace.ReplaceAllString(strings.TrimSpace(s), " ")
}

func jaroWinkler(s1, s2 string) float64 {
	r1 := []rune(s1)
	r2 := []rune(s2)
	len1, len2 := len(r1), len(r2)
	if len1 == 0 || len2 == 0 {
		return 0
	}
	matchDist := max(len1, len2)/2 - 1
	if matchDist < 0 {
		matchDist = 0
	}
	m1 := make([]bool, len1)
	m2 := make([]bool, len2)
	matches := 0
	for i := 0; i < len1; i++ {
		start := max(0, i-matchDist)
		end := min(len2, i+matchDist+1)
		for j := start; j < end; j++ {
			if m2[j] || r1[i] != r2[j] {
				continue
			}
			m1[i] = true
			m2[j] = true
			matches++
			break
		}
	}
	if matches == 0 {
		return 0
	}
	transpositions := 0
	k := 0
	for i := 0; i < len1; i++ {
		if !m1[i] {
			continue
		}
		for !m2[k] {
			k++
		}
		if r1[i] != r2[k] {
			transpositions++
		}
		k++
	}
	mf := float64(matches)
	jaro := (mf/float64(len1) + mf/float64(len2) + (mf-float64(transpositions)/2.0)/mf) / 3.0
	prefix := 0
	maxPrefix := min(4, min(len1, len2))
	for prefix < maxPrefix && r1[prefix] == r2[prefix] {
		prefix++
	}
	return jaro + float64(prefix)*0.1*(1.0-jaro)
}

func bigramDice(s1, s2 string) float64 {
	r1 := []rune(strings.ReplaceAll(s1, " ", ""))
	r2 := []rune(strings.ReplaceAll(s2, " ", ""))
	if len(r1) < 2 || len(r2) < 2 {
		if string(r1) == string(r2) {
			return 1
		}
		return 0
	}
	b1 := make(map[string]int, len(r1)-1)
	for i := 0; i < len(r1)-1; i++ {
		b1[string(r1[i:i+2])]++
	}
	overlap := 0
	for i := 0; i < len(r2)-1; i++ {
		bg := string(r2[i : i+2])
		if b1[bg] > 0 {
			overlap++
			b1[bg]--
		}
	}
	return 2.0 * float64(overlap) / float64((len(r1)-1)+(len(r2)-1))
}
