package adapters

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/plugins/ext-tencent-meeting/security"
	"github.com/fdbase/plugins/ext-tencent-meeting/store"
)

const (
	// WebhookAckBody is the EXACT plaintext body required by Tencent Meeting POST callbacks.
	// Must have NO quotes, NO JSON wrapping, and NO trailing newline.
	WebhookAckBody = "successfully received callback"

	// Supported Tencent Meeting webhook events (note: "meeting.end", NOT "meeting.ended").
	EventMeetingEnd         = "meeting.end"
	EventRecordingCompleted = "recording.completed"
	EventSmartTranscripts   = "smart.transcripts"
	EventSmartMinutes       = "smart.minutes"

	maxWebhookBodyBytes = 2 << 20 // 2 MiB
)

// IsSupportedWebhookEvent reports whether event is one of the 4 official events handled by Mode 1.
func IsSupportedWebhookEvent(event string) bool {
	switch strings.TrimSpace(event) {
	case EventMeetingEnd, EventRecordingCompleted, EventSmartTranscripts, EventSmartMinutes:
		return true
	default:
		return false
	}
}

// WebhookConfig configures Mode 1 Enterprise Webhook signature verification & AES decryption.
type WebhookConfig struct {
	Token          string // webhook_token (x-secret)
	EncodingAESKey string // 43-char Base64 encoding_aes_key (x-secret)
	AppID          string // optional receive_id validation suffix
	AsyncTimeout   time.Duration
}

// WebhookEnvelope is the decrypted JSON structure delivered by Tencent Meeting callbacks.
type WebhookEnvelope struct {
	Event   string           `json:"event"`
	TraceID string           `json:"trace_id"`
	Payload []WebhookPayload `json:"payload"`
	Raw     json.RawMessage  `json:"-"`
}

// WebhookPayload describes one event entry inside WebhookEnvelope.Payload.
type WebhookPayload struct {
	OperateTime    int64                  `json:"operate_time,omitempty"`
	MeetingInfo    *WebhookMeetingInfo    `json:"meeting_info,omitempty"`
	RecordingFiles []WebhookRecordingFile `json:"recording_files,omitempty"`
}

// WebhookMeetingInfo holds core meeting metadata inside a webhook payload.
type WebhookMeetingInfo struct {
	MeetingID   string `json:"meeting_id,omitempty"`
	MeetingCode string `json:"meeting_code,omitempty"`
	Subject     string `json:"subject,omitempty"`
	StartTime   int64  `json:"start_time,omitempty"`
	EndTime     int64  `json:"end_time,omitempty"`
}

// WebhookRecordingFile holds recording identifiers delivered in recording/transcript/minutes events.
type WebhookRecordingFile struct {
	RecordFileID    string `json:"record_file_id,omitempty"`
	MeetingRecordID string `json:"meeting_record_id,omitempty"`
	ViewAddress     string `json:"view_address,omitempty"`
	SharingID       string `json:"sharing_id,omitempty"`
	StartTime       int64  `json:"record_start_time,omitempty"`
	EndTime         int64  `json:"record_end_time,omitempty"`
}

// WebhookCallbackFunc handles a verified, decrypted, deduplicated webhook event asynchronously.
type WebhookCallbackFunc func(ctx context.Context, env WebhookEnvelope) error

// WebhookHandler serves Tencent Meeting Enterprise Webhook GET challenge and POST event pushes.
type WebhookHandler struct {
	cfg     WebhookConfig
	store   store.Store
	onEvent WebhookCallbackFunc

	wg sync.WaitGroup
}

// NewWebhookHandler creates a Mode 1 WebhookHandler.
func NewWebhookHandler(cfg WebhookConfig, st store.Store, onEvent WebhookCallbackFunc) *WebhookHandler {
	if cfg.AsyncTimeout <= 0 {
		cfg.AsyncTimeout = 2 * time.Minute
	}
	return &WebhookHandler{
		cfg:     cfg,
		store:   st,
		onEvent: onEvent,
	}
}

// Wait blocks until all in-flight asynchronous webhook callbacks complete (useful for graceful shutdown & tests).
func (h *WebhookHandler) Wait() {
	h.wg.Wait()
}

// ComputeWebhookSignature computes the Tencent Meeting webhook SHA-1 signature over
// lexicographically sorted [token, timestamp, nonce, data].
func ComputeWebhookSignature(token, timestamp, nonce, data string) string {
	parts := []string{token, timestamp, nonce, data}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	return hex.EncodeToString(sum[:])
}

// VerifyWebhookSignature performs a constant-time check of the Tencent Meeting webhook signature.
func VerifyWebhookSignature(token, timestamp, nonce, data, signature string) bool {
	if strings.TrimSpace(token) == "" || strings.TrimSpace(timestamp) == "" ||
		strings.TrimSpace(nonce) == "" || strings.TrimSpace(signature) == "" {
		return false
	}
	expected := ComputeWebhookSignature(token, timestamp, nonce, data)
	actual := strings.ToLower(strings.TrimSpace(signature))
	return subtle.ConstantTimeCompare([]byte(expected), []byte(actual)) == 1
}

func decodeEncodingAESKey(encodingAESKey string) ([]byte, error) {
	k := strings.TrimSpace(encodingAESKey)
	if len(k) == 43 {
		k += "="
	}
	aesKey, err := base64.StdEncoding.DecodeString(k)
	if err != nil {
		return nil, errors.New("invalid encoding_aes_key base64")
	}
	if len(aesKey) != 32 {
		return nil, fmt.Errorf("invalid encoding_aes_key decoded length %d (expected 32)", len(aesKey))
	}
	return aesKey, nil
}

// DecryptWebhookPayload decrypts a Tencent Meeting AES-256-CBC encrypted callback payload:
//   - encoding_aes_key (43-char Base64 + "=") -> 32-byte key, IV = key[:16]
//   - AES-256-CBC decrypt -> PKCS#7 unpad
//   - Strip 16-byte random prefix + 4-byte big-endian msgLen -> return msg bytes
func DecryptWebhookPayload(encodingAESKey, encryptedBase64 string) ([]byte, error) {
	aesKey, err := decodeEncodingAESKey(encodingAESKey)
	if err != nil {
		return nil, err
	}
	ciphertext, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encryptedBase64))
	if err != nil {
		return nil, errors.New("invalid encrypted payload base64")
	}
	if len(ciphertext) < aes.BlockSize || len(ciphertext)%aes.BlockSize != 0 {
		return nil, errors.New("invalid ciphertext block alignment")
	}

	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, err
	}
	iv := aesKey[:aes.BlockSize]
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ciphertext)

	unpadded, err := pkcs7Unpad(plain)
	if err != nil {
		return nil, err
	}
	if len(unpadded) < 20 {
		return nil, errors.New("decrypted webhook payload too short")
	}
	msgLen := int(binary.BigEndian.Uint32(unpadded[16:20]))
	if msgLen < 0 || 20+msgLen > len(unpadded) {
		return nil, errors.New("decrypted webhook message length out of bounds")
	}
	out := make([]byte, msgLen)
	copy(out, unpadded[20:20+msgLen])
	return out, nil
}

// EncryptWebhookPayload encrypts a plaintext webhook message using Tencent Meeting's AES-256-CBC
// envelope format (16-byte random prefix + 4-byte big-endian length + msg + optional appID + PKCS#7).
func EncryptWebhookPayload(encodingAESKey string, plaintext []byte, appID string) (string, error) {
	aesKey, err := decodeEncodingAESKey(encodingAESKey)
	if err != nil {
		return "", err
	}
	prefix := make([]byte, 16)
	if _, err := rand.Read(prefix); err != nil {
		return "", err
	}
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(plaintext)))

	buf := bytes.NewBuffer(make([]byte, 0, 20+len(plaintext)+len(appID)+32))
	buf.Write(prefix)
	buf.Write(lenBuf[:])
	buf.Write(plaintext)
	buf.WriteString(appID)

	padded := pkcs7Pad(buf.Bytes(), 32)
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", err
	}
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, aesKey[:aes.BlockSize]).CryptBlocks(ciphertext, padded)
	return base64.StdEncoding.EncodeToString(ciphertext), nil
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padLen := blockSize - (len(data) % blockSize)
	if padLen == 0 {
		padLen = blockSize
	}
	pad := bytes.Repeat([]byte{byte(padLen)}, padLen)
	return append(data, pad...)
}

func pkcs7Unpad(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("empty plaintext")
	}
	pad := int(data[len(data)-1])
	// Tencent/WeCom callbacks may use either 16-byte AES or 32-byte PKCS#7 padding.
	if pad < 1 || pad > 32 || pad > len(data) {
		return nil, errors.New("invalid pkcs7 padding")
	}
	for i := len(data) - pad; i < len(data); i++ {
		if int(data[i]) != pad {
			return nil, errors.New("corrupted pkcs7 padding")
		}
	}
	return data[:len(data)-pad], nil
}

// ServeHTTP handles both GET verification challenges and POST event pushes.
func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.handleChallenge(w, r)
	case http.MethodPost:
		h.handleEventPush(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *WebhookHandler) extractSigParams(r *http.Request) (timestamp, nonce, signature string) {
	timestamp = strings.TrimSpace(r.Header.Get("timestamp"))
	if timestamp == "" {
		timestamp = strings.TrimSpace(r.URL.Query().Get("timestamp"))
	}
	nonce = strings.TrimSpace(r.Header.Get("nonce"))
	if nonce == "" {
		nonce = strings.TrimSpace(r.URL.Query().Get("nonce"))
	}
	signature = strings.TrimSpace(r.Header.Get("signature"))
	if signature == "" {
		signature = strings.TrimSpace(r.URL.Query().Get("signature"))
	}
	return timestamp, nonce, signature
}

func (h *WebhookHandler) handleChallenge(w http.ResponseWriter, r *http.Request) {
	checkStr := r.URL.Query().Get("check_str")
	if strings.TrimSpace(checkStr) == "" {
		http.Error(w, "missing check_str", http.StatusBadRequest)
		return
	}
	ts, nonce, sig := h.extractSigParams(r)
	if !VerifyWebhookSignature(h.cfg.Token, ts, nonce, checkStr, sig) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	decoded, err := base64.StdEncoding.DecodeString(checkStr)
	if err != nil {
		// Retry with space->'+' restoration (in case proxy unescaped '+') and RawStdEncoding.
		fixed := strings.ReplaceAll(checkStr, " ", "+")
		if d, e2 := base64.StdEncoding.DecodeString(fixed); e2 == nil {
			decoded, err = d, nil
		} else {
			decoded, err = base64.RawStdEncoding.DecodeString(fixed)
		}
		if err != nil {
			http.Error(w, "invalid check_str base64", http.StatusBadRequest)
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(decoded)
}

func (h *WebhookHandler) handleEventPush(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var reqEnv struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(body, &reqEnv); err != nil || strings.TrimSpace(reqEnv.Data) == "" {
		http.Error(w, "invalid webhook json envelope", http.StatusBadRequest)
		return
	}

	ts, nonce, sig := h.extractSigParams(r)
	if !VerifyWebhookSignature(h.cfg.Token, ts, nonce, reqEnv.Data, sig) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	plainBytes, err := DecryptWebhookPayload(h.cfg.EncodingAESKey, reqEnv.Data)
	if err != nil {
		http.Error(w, "failed to decrypt payload", http.StatusBadRequest)
		return
	}

	var env WebhookEnvelope
	if err := json.Unmarshal(plainBytes, &env); err != nil {
		http.Error(w, "invalid decrypted event json", http.StatusBadRequest)
		return
	}
	env.Raw = append(json.RawMessage(nil), plainBytes...)

	shouldDispatch := true
	if h.store != nil && strings.TrimSpace(env.TraceID) != "" {
		inserted, dedupErr := h.store.RecordWebhookEvent(r.Context(), env.TraceID, env.Event)
		if dedupErr != nil {
			http.Error(w, "failed to record webhook event", http.StatusInternalServerError)
			return
		}
		if !inserted {
			shouldDispatch = false
		}
	}

	if shouldDispatch && IsSupportedWebhookEvent(env.Event) && h.onEvent != nil {
		h.wg.Add(1)
		go func(ev WebhookEnvelope) {
			defer h.wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), h.cfg.AsyncTimeout)
			defer cancel()

			var cbErr error
			func() {
				defer func() {
					if rec := recover(); rec != nil {
						cbErr = fmt.Errorf("webhook callback panic: %v", rec)
					}
				}()
				cbErr = h.onEvent(ctx, ev)
			}()

			if h.store != nil && strings.TrimSpace(ev.TraceID) != "" {
				if cbErr != nil {
					scrubbed := security.ScrubSecrets(cbErr.Error(), h.cfg.Token, h.cfg.EncodingAESKey)
					_ = h.store.UpdateWebhookEventStatus(ctx, ev.TraceID, "failed", scrubbed)
				} else {
					_ = h.store.UpdateWebhookEventStatus(ctx, ev.TraceID, "processed", "")
				}
			}
		}(env)
	} else if shouldDispatch && !IsSupportedWebhookEvent(env.Event) && h.store != nil && strings.TrimSpace(env.TraceID) != "" {
		_ = h.store.UpdateWebhookEventStatus(r.Context(), env.TraceID, "processed", "ignored_unsupported_event")
	}

	// Immediately return EXACT plaintext acknowledgment with NO quotes and NO trailing newline.
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, WebhookAckBody)
}
