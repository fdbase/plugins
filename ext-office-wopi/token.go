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
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	minWOPISecretLen      = 16
	defaultSessionTTL     = 30 * time.Minute
	maxSessionTTL         = 2 * time.Hour
	minSessionTTL         = 60 * time.Second
	maxSessionStoreSize   = 4096
)

var (
	ErrTokenMissing      = errors.New("wopi access_token is missing")
	ErrTokenMalformed    = errors.New("wopi access_token is malformed")
	ErrTokenSignature    = errors.New("wopi access_token signature invalid")
	ErrTokenExpired      = errors.New("wopi access_token expired")
	ErrTokenFileMismatch = errors.New("wopi access_token does not match target file_id")
	ErrWeakTokenSecret   = errors.New("wopi_token_secret must be at least 16 bytes")

	reSecretQueryParam = regexp.MustCompile(`(?i)([?&](?:access_token|token|secret|signature|sig|auth)=)[^&\s"'<>]+`)
	reBearerHeader     = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
)

// WOPITokenClaims carries HMAC-signed, non-secret WOPI session metadata.
// Sensitive server-side credentials (such as FDBase plugin_token and internal
// vfs_stream_url) are NEVER placed in the client-visible token payload; they
// live strictly in the server-side SessionStore keyed by SessionID.
type WOPITokenClaims struct {
	SessionID string `json:"sid"`
	FileID    string `json:"file_id"`
	FileName  string `json:"file_name,omitempty"`
	Size      int64  `json:"size,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Version   string `json:"version,omitempty"`
	UserID    string `json:"user_id"`
	UserName  string `json:"user_name,omitempty"`
	CanWrite  bool   `json:"can_write"`
	VFSTicket string `json:"vfs_ticket"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
}

// ServerSession holds sensitive server-side FDBase stream credentials bound to a SessionID.
type ServerSession struct {
	VFSStreamURL string
	PluginToken  string
	ExpiresAt    time.Time
}

// SessionStore stores server-side stream credentials with TTL expiry.
type SessionStore struct {
	mu      sync.RWMutex
	entries map[string]ServerSession
	now     func() time.Time
}

func NewSessionStore(now func() time.Time) *SessionStore {
	if now == nil {
		now = time.Now
	}
	return &SessionStore{
		entries: make(map[string]ServerSession),
		now:     now,
	}
}

func (s *SessionStore) Put(sid string, sess ServerSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if len(s.entries) >= maxSessionStoreSize {
		for k, v := range s.entries {
			if !v.ExpiresAt.After(now) {
				delete(s.entries, k)
			}
		}
		if len(s.entries) >= maxSessionStoreSize {
			// Evict oldest entry if still full.
			var oldestKey string
			var oldestTime time.Time
			for k, v := range s.entries {
				if oldestKey == "" || v.ExpiresAt.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.ExpiresAt
				}
			}
			if oldestKey != "" {
				delete(s.entries, oldestKey)
			}
		}
	}
	s.entries[sid] = sess
}

func (s *SessionStore) Get(sid string) (ServerSession, bool) {
	s.mu.RLock()
	sess, ok := s.entries[sid]
	s.mu.RUnlock()
	if !ok {
		return ServerSession{}, false
	}
	if !sess.ExpiresAt.After(s.now()) {
		s.mu.Lock()
		delete(s.entries, sid)
		s.mu.Unlock()
		return ServerSession{}, false
	}
	return sess, true
}

// TokenSigner signs and verifies short-lived HMAC-SHA256 WOPI access tokens.
type TokenSigner struct {
	secret []byte
	now    func() time.Time
}

func NewTokenSigner(secret string, now func() time.Time) (*TokenSigner, error) {
	if len(secret) < minWOPISecretLen {
		return nil, ErrWeakTokenSecret
	}
	if now == nil {
		now = time.Now
	}
	return &TokenSigner{
		secret: []byte(secret),
		now:    now,
	}, nil
}

// Sign issues a signed base64url(payload).base64url(hmac-sha256) WOPI token.
func (s *TokenSigner) Sign(claims WOPITokenClaims, ttl time.Duration) (string, WOPITokenClaims, error) {
	if strings.TrimSpace(claims.FileID) == "" {
		return "", WOPITokenClaims{}, errors.New("file_id is required to sign wopi token")
	}
	if strings.TrimSpace(claims.UserID) == "" {
		return "", WOPITokenClaims{}, errors.New("user_id is required to sign wopi token")
	}
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	if ttl < minSessionTTL {
		ttl = minSessionTTL
	}
	if ttl > maxSessionTTL {
		ttl = maxSessionTTL
	}
	now := s.now().UTC()
	if claims.SessionID == "" {
		sid, err := generateRandomID(16)
		if err != nil {
			return "", WOPITokenClaims{}, err
		}
		claims.SessionID = sid
	}
	claims.IssuedAt = now.Unix()
	claims.ExpiresAt = now.Add(ttl).Unix()
	if claims.Version == "" {
		if claims.SHA256 != "" {
			claims.Version = claims.SHA256
		} else {
			claims.Version = "1"
		}
	}

	raw, err := json.Marshal(claims)
	if err != nil {
		return "", WOPITokenClaims{}, fmt.Errorf("marshal wopi claims: %w", err)
	}
	encodedPayload := base64.RawURLEncoding.EncodeToString(raw)
	sig := s.computeMAC(encodedPayload)
	encodedSig := base64.RawURLEncoding.EncodeToString(sig)
	return encodedPayload + "." + encodedSig, claims, nil
}

// Verify checks HMAC-SHA256 signature in constant time, enforces expiration,
// and verifies exact file_id binding.
func (s *TokenSigner) Verify(tokenStr, expectedFileID string) (WOPITokenClaims, error) {
	tokenStr = strings.TrimSpace(tokenStr)
	if tokenStr == "" {
		return WOPITokenClaims{}, ErrTokenMissing
	}
	dot := strings.IndexByte(tokenStr, '.')
	if dot <= 0 || dot == len(tokenStr)-1 || strings.IndexByte(tokenStr[dot+1:], '.') >= 0 {
		return WOPITokenClaims{}, ErrTokenMalformed
	}
	encodedPayload := tokenStr[:dot]
	encodedSig := tokenStr[dot+1:]

	gotSig, err := base64.RawURLEncoding.DecodeString(encodedSig)
	if err != nil || len(gotSig) != sha256.Size {
		return WOPITokenClaims{}, ErrTokenMalformed
	}
	wantSig := s.computeMAC(encodedPayload)
	if !hmac.Equal(gotSig, wantSig) {
		return WOPITokenClaims{}, ErrTokenSignature
	}

	rawPayload, err := base64.RawURLEncoding.DecodeString(encodedPayload)
	if err != nil {
		return WOPITokenClaims{}, ErrTokenMalformed
	}
	var claims WOPITokenClaims
	if err := json.Unmarshal(rawPayload, &claims); err != nil {
		return WOPITokenClaims{}, ErrTokenMalformed
	}
	nowUnix := s.now().UTC().Unix()
	if claims.ExpiresAt <= nowUnix {
		return WOPITokenClaims{}, ErrTokenExpired
	}
	if strings.TrimSpace(claims.FileID) == "" || strings.TrimSpace(claims.UserID) == "" {
		return WOPITokenClaims{}, ErrTokenMalformed
	}
	if expectedFileID != "" && claims.FileID != expectedFileID {
		return WOPITokenClaims{}, ErrTokenFileMismatch
	}
	return claims, nil
}

func (s *TokenSigner) computeMAC(encodedPayload string) []byte {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(encodedPayload))
	return mac.Sum(nil)
}

// extractWOPIToken reads access_token from Authorization: Bearer or query param per MS-WOPI spec.
func extractWOPIToken(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			if tok := strings.TrimSpace(auth[7:]); tok != "" {
				return tok
			}
		}
	}
	return strings.TrimSpace(r.URL.Query().Get("access_token"))
}

func generateRandomID(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate random id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// scrubSecrets removes sensitive query params, bearer headers, and explicit secret literals from logs/errors.
func scrubSecrets(msg string, literals ...string) string {
	out := reSecretQueryParam.ReplaceAllString(msg, "${1}[REDACTED]")
	out = reBearerHeader.ReplaceAllString(out, "${1}${2} [REDACTED]")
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
