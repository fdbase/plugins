package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var (
	// defaultConfidentialFields are always stripped from partner-facing documents and nested line items.
	defaultConfidentialFields = []string{
		"cost_price",
		"unit_cost",
		"margin",
		"profit",
		"internal_notes",
		"bottom_price",
	}

	reSecretQueryParam = regexp.MustCompile(`(?i)([?&](?:access_token|token|secret|signature|sig|auth|password)=)[^&\s"'<>]+`)
	reBearerHeader     = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	reURLCredentials   = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`)
)

// PortalTokenSigner mints and verifies HMAC-SHA256 guest portal tokens and signoff proof signatures.
type PortalTokenSigner struct {
	secret []byte
	now    func() time.Time
}

// NewPortalTokenSigner builds a signer from secret (or a random 32-byte ephemeral key when empty).
// Non-empty secrets shorter than 16 bytes are strictly rejected.
func NewPortalTokenSigner(secret string, now func() time.Time) (*PortalTokenSigner, error) {
	if now == nil {
		now = time.Now
	}
	var key []byte
	if secret == "" {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("generate ephemeral signing key: %w", err)
		}
	} else {
		if len(secret) < minSigningSecretBytes {
			return nil, ErrWeakSigningSecret
		}
		key = []byte(secret)
	}
	return &PortalTokenSigner{
		secret: key,
		now:    now,
	}, nil
}

// Sign encodes claims as base64url(json).base64url(hmac-sha256) with explicit expiry and tenant binding.
func (s *PortalTokenSigner) Sign(claims PortalTokenClaims, ttl time.Duration) (string, PortalTokenClaims, error) {
	claims.PortalID = strings.TrimSpace(claims.PortalID)
	claims.TokenID = strings.TrimSpace(claims.TokenID)
	claims.OrgID = strings.TrimSpace(claims.OrgID)
	claims.SpaceID = strings.TrimSpace(claims.SpaceID)
	if claims.PortalID == "" || claims.TokenID == "" {
		return "", PortalTokenClaims{}, fmt.Errorf("%w: portal_id and token_id are required", ErrInvalidInput)
	}
	if claims.OrgID == "" || claims.SpaceID == "" {
		return "", PortalTokenClaims{}, fmt.Errorf("%w: org_id and space_id are required in portal token claims", ErrInvalidInput)
	}
	if ttl <= 0 {
		ttl = time.Duration(defaultTTLHours) * time.Hour
	}
	maxTTL := time.Duration(maxTTLHours) * time.Hour
	if ttl > maxTTL {
		ttl = maxTTL
	}
	now := s.now().UTC()
	claims.IssuedAt = now.Unix()
	claims.ExpiresAt = now.Add(ttl).Unix()

	raw, err := json.Marshal(claims)
	if err != nil {
		return "", PortalTokenClaims{}, fmt.Errorf("marshal portal claims: %w", err)
	}
	encodedPayload := base64.RawURLEncoding.EncodeToString(raw)
	sig := s.computeMAC(encodedPayload)
	encodedSig := base64.RawURLEncoding.EncodeToString(sig)
	return encodedPayload + "." + encodedSig, claims, nil
}

// Verify checks token structure, constant-time HMAC-SHA256 signature, and expiration.
func (s *PortalTokenSigner) Verify(tokenStr string) (PortalTokenClaims, error) {
	tokenStr = strings.TrimSpace(tokenStr)
	if tokenStr == "" {
		return PortalTokenClaims{}, ErrTokenMissing
	}
	dot := strings.IndexByte(tokenStr, '.')
	if dot <= 0 || dot == len(tokenStr)-1 || strings.IndexByte(tokenStr[dot+1:], '.') >= 0 {
		return PortalTokenClaims{}, ErrTokenMalformed
	}
	encodedPayload := tokenStr[:dot]
	encodedSig := tokenStr[dot+1:]

	gotSig, err := base64.RawURLEncoding.DecodeString(encodedSig)
	if err != nil || len(gotSig) != sha256.Size {
		return PortalTokenClaims{}, ErrTokenMalformed
	}
	wantSig := s.computeMAC(encodedPayload)
	if !hmac.Equal(gotSig, wantSig) {
		return PortalTokenClaims{}, ErrTokenSignature
	}

	rawPayload, err := base64.RawURLEncoding.DecodeString(encodedPayload)
	if err != nil {
		return PortalTokenClaims{}, ErrTokenMalformed
	}
	var claims PortalTokenClaims
	if err := json.Unmarshal(rawPayload, &claims); err != nil {
		return PortalTokenClaims{}, ErrTokenMalformed
	}
	if strings.TrimSpace(claims.PortalID) == "" || strings.TrimSpace(claims.TokenID) == "" ||
		strings.TrimSpace(claims.OrgID) == "" || strings.TrimSpace(claims.SpaceID) == "" {
		return PortalTokenClaims{}, ErrTokenMalformed
	}
	if claims.ExpiresAt <= s.now().UTC().Unix() {
		return PortalTokenClaims{}, ErrTokenExpired
	}
	return claims, nil
}

// SignProof produces a hex-encoded HMAC-SHA256 signature for an immutable signoff proof digest.
func (s *PortalTokenSigner) SignProof(proofSHA256 string) string {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte("fdbase-portal-proof-v1:"))
	mac.Write([]byte(proofSHA256))
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyProof validates a hex-encoded HMAC-SHA256 proof signature in constant time.
func (s *PortalTokenSigner) VerifyProof(proofSHA256, sigHex string) bool {
	got, err := hex.DecodeString(strings.TrimSpace(sigHex))
	if err != nil || len(got) != sha256.Size {
		return false
	}
	wantHex := s.SignProof(proofSHA256)
	want, _ := hex.DecodeString(wantHex)
	return hmac.Equal(got, want)
}

func (s *PortalTokenSigner) computeMAC(encodedPayload string) []byte {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(encodedPayload))
	return mac.Sum(nil)
}

// normalizeFieldKey normalizes field names so camelCase, kebab-case, snake_case, and case variants match reliably.
func normalizeFieldKey(k string) string {
	k = strings.ToLower(strings.TrimSpace(k))
	var sb strings.Builder
	sb.Grow(len(k))
	for _, r := range k {
		if r == '_' || r == '-' || r == ' ' {
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

// buildConfidentialBlacklist merges default confidential fields with optional custom fields.
func buildConfidentialBlacklist(extra ...[]string) (map[string]struct{}, []string) {
	normSet := make(map[string]struct{}, len(defaultConfidentialFields)+8)
	rawSet := make(map[string]struct{}, len(defaultConfidentialFields)+8)
	var list []string

	add := func(name string) {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			return
		}
		norm := normalizeFieldKey(trimmed)
		if norm == "" {
			return
		}
		normSet[norm] = struct{}{}
		lower := strings.ToLower(trimmed)
		if _, exists := rawSet[lower]; !exists {
			rawSet[lower] = struct{}{}
			list = append(list, lower)
		}
	}

	for _, f := range defaultConfidentialFields {
		add(f)
	}
	for _, group := range extra {
		for _, f := range group {
			add(f)
		}
	}
	sort.Strings(list)
	return normSet, list
}

// StripConfidentialDocument recursively clones and physically removes confidential fields
// from both top-level document maps and line-item slices (including arbitrarily nested maps/arrays).
func StripConfidentialDocument(doc map[string]any, lines []map[string]any, extraBlacklist ...[]string) (map[string]any, []map[string]any, []string, []string) {
	blacklist, list := buildConfidentialBlacklist(extraBlacklist...)
	strippedSet := make(map[string]struct{})

	cleanDoc := stripMapRecursive(doc, "", blacklist, strippedSet)
	cleanLines := make([]map[string]any, 0, len(lines))
	for i, line := range lines {
		prefix := fmt.Sprintf("line_items[%d]", i)
		cleaned := stripMapRecursive(line, prefix, blacklist, strippedSet)
		if cleaned == nil {
			cleaned = map[string]any{}
		}
		cleanLines = append(cleanLines, cleaned)
	}

	stripped := make([]string, 0, len(strippedSet))
	for path := range strippedSet {
		stripped = append(stripped, path)
	}
	sort.Strings(stripped)
	return cleanDoc, cleanLines, stripped, list
}

func stripMapRecursive(src map[string]any, prefix string, blacklist map[string]struct{}, stripped map[string]struct{}) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		fieldPath := k
		if prefix != "" {
			fieldPath = prefix + "." + k
		}
		if _, blocked := blacklist[normalizeFieldKey(k)]; blocked {
			stripped[fieldPath] = struct{}{}
			continue
		}
		out[k] = stripAnyRecursive(v, fieldPath, blacklist, stripped)
	}
	return out
}

func stripAnyRecursive(v any, prefix string, blacklist map[string]struct{}, stripped map[string]struct{}) any {
	switch x := v.(type) {
	case map[string]any:
		return stripMapRecursive(x, prefix, blacklist, stripped)
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			elemPrefix := fmt.Sprintf("%s[%d]", prefix, i)
			out[i] = stripAnyRecursive(elem, elemPrefix, blacklist, stripped)
		}
		return out
	case []map[string]any:
		out := make([]any, len(x))
		for i, elem := range x {
			elemPrefix := fmt.Sprintf("%s[%d]", prefix, i)
			out[i] = stripMapRecursive(elem, elemPrefix, blacklist, stripped)
		}
		return out
	default:
		return v
	}
}

// CanonicalDocumentHash computes a deterministic SHA-256 hex digest over the sanitized document payload.
func CanonicalDocumentHash(payload CanonicalDocumentPayload) (string, error) {
	// Go's encoding/json deterministically sorts all map keys lexicographically.
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal canonical document: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// ComputeProofSHA256 hashes the immutable signoff attestation fields into a canonical SHA-256 digest.
func ComputeProofSHA256(portalID, docNo, docSHA256, signerName, sourceIP, statement string, signedAt time.Time) string {
	proof := struct {
		PortalID       string `json:"portal_id"`
		DocNo          string `json:"doc_no"`
		DocumentSHA256 string `json:"document_sha256"`
		SignerName     string `json:"signer_name"`
		SourceIP       string `json:"source_ip"`
		Statement      string `json:"statement"`
		SignedAt       string `json:"signed_at"`
	}{
		PortalID:       portalID,
		DocNo:          docNo,
		DocumentSHA256: docSHA256,
		SignerName:     signerName,
		SourceIP:       sourceIP,
		Statement:      statement,
		SignedAt:       signedAt.UTC().Format(time.RFC3339Nano),
	}
	raw, _ := json.Marshal(proof)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func generateRandomID(prefix string, numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate random id: %w", err)
	}
	if prefix == "" {
		return hex.EncodeToString(b), nil
	}
	return prefix + "_" + hex.EncodeToString(b), nil
}

// validateDataDir rejects null bytes and explicit parent-directory traversal segments.
func validateDataDir(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsRune(trimmed, '\x00') || strings.ContainsAny(trimmed, "\r\n") {
		return "", fmt.Errorf("%w: contains forbidden control characters", ErrInvalidDataDir)
	}
	slashed := filepath.ToSlash(trimmed)
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: path traversal segment \"..\" is forbidden", ErrInvalidDataDir)
		}
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned == "." || cleaned == "/" {
		return "", fmt.Errorf("%w: refusing root or empty directory %q", ErrInvalidDataDir, cleaned)
	}
	return cleaned, nil
}

// writeFileAtomic persists data via os.CreateTemp + Sync + Close + Chmod(0600) + Rename.
func writeFileAtomic(targetPath string, data []byte) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create persistence directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".portal-state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp state file: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("chmod temp state file: %w", err)
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		return fmt.Errorf("atomic rename state file: %w", err)
	}
	cleanup = false
	return nil
}

// scrubSecrets removes sensitive query params, bearer headers, and explicit secret literals from logs/errors.
func scrubSecrets(msg string, literals ...string) string {
	out := reSecretQueryParam.ReplaceAllString(msg, "${1}[REDACTED]")
	out = reBearerHeader.ReplaceAllString(out, "${1}${2} [REDACTED]")
	out = reURLCredentials.ReplaceAllString(out, "${1}[REDACTED]@")
	for _, lit := range literals {
		lit = strings.TrimSpace(lit)
		if len(lit) >= 6 {
			out = strings.ReplaceAll(out, lit, "[REDACTED]")
		}
	}
	if len(out) > 512 {
		out = out[:512] + "...(truncated)"
	}
	return out
}

func isValidPortalID(id string) bool {
	if id == "" || len(id) > 80 {
		return false
	}
	if strings.Contains(id, "..") || strings.ContainsAny(id, "/\\\x00\r\n") {
		return false
	}
	return true
}

func normalizeDocType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "monthly_statement", "statement", "reconciliation":
		return DocTypeMonthlyStatement
	case "quotation", "quote":
		return DocTypeQuotation
	case "purchase_order", "po":
		return DocTypePurchaseOrder
	case "delivery_note", "delivery", "shipment":
		return DocTypeDeliveryNote
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func normalizePartnerRole(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "supplier", "vendor":
		return PartnerRoleSupplier
	default:
		return PartnerRoleCustomer
	}
}

func anyToString(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return x.String()
	default:
		return strings.TrimSpace(fmt.Sprint(x))
	}
}

func safeTruncate(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if maxLen <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen])
}

// ensureErrNotExist helper for readability.
func isNotExist(err error) bool {
	return errors.Is(err, os.ErrNotExist)
}
