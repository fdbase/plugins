package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
)

const wecomPKCS7BlockSize = 32

var (
	// ErrWeComSignatureInvalid is returned when WeCom callback msg_signature SHA1 verification fails.
	ErrWeComSignatureInvalid = errors.New("channel-wecom: invalid wecom msg_signature")
	// ErrWeComCryptoInvalid is returned when AES-256-CBC decryption or corp_id binding fails.
	ErrWeComCryptoInvalid = errors.New("channel-wecom: invalid wecom encrypted payload")
)

// ComputeWeComSignature computes the official Enterprise WeChat callback msg_signature:
// hex(SHA1(strings.Join(sorted([token, timestamp, nonce, encrypt]), ""))).
func ComputeWeComSignature(token, timestamp, nonce, encrypt string) string {
	parts := []string{token, timestamp, nonce}
	if encrypt != "" {
		parts = append(parts, encrypt)
	}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	return hex.EncodeToString(sum[:])
}

// VerifyWeComSignature validates WeCom msg_signature in constant time.
func VerifyWeComSignature(token, timestamp, nonce, encrypt, msgSignature string) error {
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("%w: callback token is required", ErrWeComSignatureInvalid)
	}
	sig := strings.ToLower(strings.TrimSpace(msgSignature))
	if sig == "" || strings.TrimSpace(timestamp) == "" || strings.TrimSpace(nonce) == "" {
		return fmt.Errorf("%w: missing timestamp, nonce, or msg_signature", ErrWeComSignatureInvalid)
	}
	expected := ComputeWeComSignature(token, timestamp, nonce, encrypt)
	if subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) != 1 {
		return fmt.Errorf("%w: msg_signature mismatch", ErrWeComSignatureInvalid)
	}
	return nil
}

func decodeWeComAESKey(encodingAESKey string) ([]byte, error) {
	k := strings.TrimSpace(encodingAESKey)
	if len(k) != 43 {
		return nil, fmt.Errorf("%w: encoding_aes_key must be 43 base64 characters", ErrWeComCryptoInvalid)
	}
	aesKey, err := base64.StdEncoding.DecodeString(k + "=")
	if err != nil || len(aesKey) != 32 {
		return nil, fmt.Errorf("%w: invalid encoding_aes_key", ErrWeComCryptoInvalid)
	}
	return aesKey, nil
}

// EncryptWeComPayload encrypts plaintext using the official WeCom AES-256-CBC format:
// AES-CBC(random16 || bigEndianLen4 || plaintext || corpID || PKCS7(32)) with IV = aesKey[:16].
func EncryptWeComPayload(encodingAESKey, corpID string, plaintext []byte) (string, error) {
	aesKey, err := decodeWeComAESKey(encodingAESKey)
	if err != nil {
		return "", err
	}
	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(plaintext)))

	buf := make([]byte, 0, 16+4+len(plaintext)+len(corpID)+wecomPKCS7BlockSize)
	buf = append(buf, rnd[:]...)
	buf = append(buf, lenBuf[:]...)
	buf = append(buf, plaintext...)
	buf = append(buf, []byte(corpID)...)

	padLen := wecomPKCS7BlockSize - (len(buf) % wecomPKCS7BlockSize)
	if padLen == 0 {
		padLen = wecomPKCS7BlockSize
	}
	buf = append(buf, bytes.Repeat([]byte{byte(padLen)}, padLen)...)

	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", err
	}
	ciphertext := make([]byte, len(buf))
	cipher.NewCBCEncrypter(block, aesKey[:aes.BlockSize]).CryptBlocks(ciphertext, buf)
	return base64.StdEncoding.EncodeToString(ciphertext), nil
}

// DecryptWeComPayload decrypts a WeCom AES-256-CBC base64 payload, validates PKCS#7(32) padding
// and verifies the trailing receive_id / corp_id in constant time when expectedCorpID is non-empty.
func DecryptWeComPayload(encodingAESKey, expectedCorpID, cipherB64 string) ([]byte, string, error) {
	aesKey, err := decodeWeComAESKey(encodingAESKey)
	if err != nil {
		return nil, "", err
	}
	ciphertext, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cipherB64))
	if err != nil {
		return nil, "", fmt.Errorf("%w: base64 decode failed", ErrWeComCryptoInvalid)
	}
	if len(ciphertext) < aes.BlockSize*2 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, "", fmt.Errorf("%w: invalid ciphertext block alignment", ErrWeComCryptoInvalid)
	}

	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, "", err
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, aesKey[:aes.BlockSize]).CryptBlocks(plain, ciphertext)

	pad := int(plain[len(plain)-1])
	if pad <= 0 || pad > wecomPKCS7BlockSize || pad > len(plain) {
		return nil, "", fmt.Errorf("%w: invalid PKCS#7 padding", ErrWeComCryptoInvalid)
	}
	for i := len(plain) - pad; i < len(plain); i++ {
		if int(plain[i]) != pad {
			return nil, "", fmt.Errorf("%w: corrupted PKCS#7 padding", ErrWeComCryptoInvalid)
		}
	}
	unpadded := plain[:len(plain)-pad]
	if len(unpadded) < 20 {
		return nil, "", fmt.Errorf("%w: decrypted frame too short", ErrWeComCryptoInvalid)
	}

	msgLen := int(binary.BigEndian.Uint32(unpadded[16:20]))
	if msgLen < 0 || 20+msgLen > len(unpadded) {
		return nil, "", fmt.Errorf("%w: message length out of bounds", ErrWeComCryptoInvalid)
	}
	msg := append([]byte(nil), unpadded[20:20+msgLen]...)
	receiveID := string(unpadded[20+msgLen:])

	if exp := strings.TrimSpace(expectedCorpID); exp != "" {
		if subtle.ConstantTimeCompare([]byte(receiveID), []byte(exp)) != 1 {
			return nil, "", fmt.Errorf("%w: corp_id mismatch", ErrWeComCryptoInvalid)
		}
	}
	return msg, receiveID, nil
}
