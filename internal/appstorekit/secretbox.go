package appstorekit

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	// EnvSecretKey configures the dedicated secret-encryption key for L2 plugins that persist credentials in PG17.
	EnvSecretKey = "FDBASE_PLUGIN_SECRET_KEY"
	// SealedPrefix prefixes every AES-256-GCM ciphertext produced by SecretBox.
	SealedPrefix = "enc:v1:"
)

var (
	// ErrEmptySecretKey indicates neither FDBASE_PLUGIN_SECRET_KEY nor fallback key material was provided.
	ErrEmptySecretKey = errors.New("appstorekit: secret encryption key material is empty")
	// ErrInvalidCiphertext indicates malformed, unprefixed, or tampered ciphertext.
	ErrInvalidCiphertext = errors.New("appstorekit: invalid or tampered sealed secret")
)

// SecretBox provides authenticated AES-256-GCM encryption for persisting plugin secrets
// in PostgreSQL 17 without storing any plaintext credentials.
type SecretBox struct {
	aead cipher.AEAD
}

// NewSecretBox derives a domain-separated 32-byte AES-256 key from keyMaterial.
func NewSecretBox(keyMaterial []byte) (*SecretBox, error) {
	if len(keyMaterial) == 0 {
		return nil, ErrEmptySecretKey
	}
	h := sha256.New()
	_, _ = h.Write([]byte("fdbase:appstorekit:secretbox:v1:"))
	_, _ = h.Write(keyMaterial)
	key := h.Sum(nil)

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("appstorekit: init aes-256 cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("appstorekit: init aes-256-gcm: %w", err)
	}
	return &SecretBox{aead: aead}, nil
}

// NewSecretBoxFromEnv constructs a SecretBox from FDBASE_PLUGIN_SECRET_KEY (supporting
// "base64:", "hex:", or raw string) or derives one from fallbackToken (e.g. FDBASE_PLUGIN_TOKEN).
func NewSecretBoxFromEnv(fallbackToken string) (*SecretBox, error) {
	return NewSecretBoxFromEnvLookup(fallbackToken, os.Getenv)
}

// NewSecretBoxFromEnvLookup is the testable form of NewSecretBoxFromEnv.
func NewSecretBoxFromEnvLookup(fallbackToken string, getenv func(string) string) (*SecretBox, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	rawKey := strings.TrimSpace(getenv(EnvSecretKey))
	if rawKey != "" {
		material, err := decodeKeyMaterial(rawKey)
		if err != nil {
			return nil, err
		}
		return NewSecretBox(material)
	}
	tok := strings.TrimSpace(fallbackToken)
	if tok == "" {
		tok = strings.TrimSpace(getenv("FDBASE_PLUGIN_TOKEN"))
	}
	if tok == "" {
		return nil, ErrEmptySecretKey
	}
	return NewSecretBox([]byte("token-derived:" + tok))
}

func decodeKeyMaterial(raw string) ([]byte, error) {
	switch {
	case strings.HasPrefix(raw, "base64:"):
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(raw, "base64:"))
		if err != nil || len(b) == 0 {
			return nil, fmt.Errorf("appstorekit: invalid base64 %s", EnvSecretKey)
		}
		return b, nil
	case strings.HasPrefix(raw, "hex:"):
		b, err := hex.DecodeString(strings.TrimPrefix(raw, "hex:"))
		if err != nil || len(b) == 0 {
			return nil, fmt.Errorf("appstorekit: invalid hex %s", EnvSecretKey)
		}
		return b, nil
	default:
		return []byte(raw), nil
	}
}

// IsSealed reports whether value carries the SecretBox ciphertext prefix.
func IsSealed(value string) bool {
	return strings.HasPrefix(strings.TrimSpace(value), SealedPrefix)
}

// Encrypt seals plaintext using AES-256-GCM with a fresh random 12-byte nonce.
func (b *SecretBox) Encrypt(plaintext string) (string, error) {
	if b == nil || b.aead == nil {
		return "", ErrEmptySecretKey
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("appstorekit: generate gcm nonce: %w", err)
	}
	sealed := b.aead.Seal(nonce, nonce, []byte(plaintext), nil)
	return SealedPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt verifies the authentication tag and recovers plaintext from a SealedPrefix string.
func (b *SecretBox) Decrypt(encoded string) (string, error) {
	if b == nil || b.aead == nil {
		return "", ErrEmptySecretKey
	}
	trimmed := strings.TrimSpace(encoded)
	if !strings.HasPrefix(trimmed, SealedPrefix) {
		return "", ErrInvalidCiphertext
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(trimmed, SealedPrefix))
	if err != nil || len(raw) < b.aead.NonceSize()+b.aead.Overhead() {
		return "", ErrInvalidCiphertext
	}
	nonceSize := b.aead.NonceSize()
	nonce, ciphertext := raw[:nonceSize], raw[nonceSize:]
	plain, err := b.aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", ErrInvalidCiphertext
	}
	return string(plain), nil
}

// EncryptJSON marshals v to JSON and seals it with AES-256-GCM.
func (b *SecretBox) EncryptJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("appstorekit: marshal secret json: %w", err)
	}
	return b.Encrypt(string(raw))
}

// DecryptJSON decrypts a sealed JSON payload into dst.
func (b *SecretBox) DecryptJSON(encoded string, dst any) error {
	plain, err := b.Decrypt(encoded)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(plain), dst); err != nil {
		return fmt.Errorf("appstorekit: unmarshal secret json: %w", err)
	}
	return nil
}
