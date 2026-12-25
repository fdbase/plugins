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

var (
	// ErrWebhookUnauthorized indicates a missing/unconfigured webhook secret or invalid signature.
	ErrWebhookUnauthorized = errors.New("webhook unauthorized")
	// ErrWebhookBadRequest indicates malformed query/body/base64/ciphertext input.
	ErrWebhookBadRequest = errors.New("webhook bad request")
)

// WebhookPushResult summarizes a verified, decrypted, deduplicated POST webhook push.
type WebhookPushResult struct {
	Event     string
	TraceID   string
	Duplicate bool
	Supported bool
	AckBody   string
}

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

func lookupMapCI(m map[string]string, key string) string {
	if len(m) == 0 {
		return ""
	}
	if v, ok := m[key]; ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	for k, v := range m {
		if strings.EqualFold(strings.TrimSpace(k), key) && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func extractSigParamsFromMaps(query, headers map[string]string, fallbackTimestamp string) (timestamp, nonce, signature string) {
	timestamp = lookupMapCI(headers, "timestamp")
	if timestamp == "" {
		timestamp = lookupMapCI(query, "timestamp")
	}
	if timestamp == "" {
		timestamp = strings.TrimSpace(fallbackTimestamp)
	}
	nonce = lookupMapCI(headers, "nonce")
	if nonce == "" {
		nonce = lookupMapCI(query, "nonce")
	}
	signature = lookupMapCI(headers, "signature")
	if signature == "" {
		signature = lookupMapCI(query, "signature")
	}
	return timestamp, nonce, signature
}

func httpMapsFromRequest(r *http.Request) (query, headers map[string]string) {
	rawQuery := r.URL.Query()
	query = make(map[string]string, len(rawQuery))
	for k, vals := range rawQuery {
		if len(vals) > 0 {
			query[k] = vals[0]
		}
	}
	headers = make(map[string]string, len(r.Header))
	for k, vals := range r.Header {
		if len(vals) > 0 {
			headers[k] = vals[0]
		}
	}
	return query, headers
}

// ProcessChallenge verifies a Tencent Meeting GET verification challenge handshake and returns
// the Base64-decoded plaintext string. overrideToken optionally overrides h.cfg.Token per call.
func (h *WebhookHandler) ProcessChallenge(query, headers map[string]string, fallbackTimestamp, overrideToken string) (string, error) {
	token := strings.TrimSpace(overrideToken)
	if token == "" && h != nil {
		token = strings.TrimSpace(h.cfg.Token)
	}
	if token == "" {
		return "", fmt.Errorf("%w: webhook token not configured", ErrWebhookUnauthorized)
	}

	checkStr := lookupMapCI(query, "check_str")
	if checkStr == "" {
		return "", fmt.Errorf("%w: missing check_str", ErrWebhookBadRequest)
	}
	ts, nonce, sig := extractSigParamsFromMaps(query, headers, fallbackTimestamp)
	if !VerifyWebhookSignature(token, ts, nonce, checkStr, sig) {
		return "", fmt.Errorf("%w: invalid signature", ErrWebhookUnauthorized)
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
			return "", fmt.Errorf("%w: invalid check_str base64", ErrWebhookBadRequest)
		}
	}
	return string(decoded), nil
}

// ProcessEventPush verifies signature, AES-256-CBC decrypts the payload, deduplicates trace_id via store,
// and enqueues asynchronous processing for supported Tencent Meeting events.
func (h *WebhookHandler) ProcessEventPush(
	ctx context.Context,
	query, headers map[string]string,
	fallbackTimestamp string,
	rawBody []byte,
	overrideToken, overrideAESKey string,
) (*WebhookPushResult, error) {
	token := strings.TrimSpace(overrideToken)
	aesKey := strings.TrimSpace(overrideAESKey)
	if h != nil {
		if token == "" {
			token = strings.TrimSpace(h.cfg.Token)
		}
		if aesKey == "" {
			aesKey = strings.TrimSpace(h.cfg.EncodingAESKey)
		}
	}
	if token == "" || aesKey == "" {
		return nil, fmt.Errorf("%w: webhook credentials not configured", ErrWebhookUnauthorized)
	}

	var reqEnv struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(rawBody, &reqEnv); err != nil || strings.TrimSpace(reqEnv.Data) == "" {
		return nil, fmt.Errorf("%w: invalid webhook json envelope", ErrWebhookBadRequest)
	}

	ts, nonce, sig := extractSigParamsFromMaps(query, headers, fallbackTimestamp)
	if !VerifyWebhookSignature(token, ts, nonce, reqEnv.Data, sig) {
		return nil, fmt.Errorf("%w: invalid signature", ErrWebhookUnauthorized)
	}

	plainBytes, err := DecryptWebhookPayload(aesKey, reqEnv.Data)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to decrypt payload", ErrWebhookBadRequest)
	}

	var env WebhookEnvelope
	if err := json.Unmarshal(plainBytes, &env); err != nil {
		return nil, fmt.Errorf("%w: invalid decrypted event json", ErrWebhookBadRequest)
	}
	env.Raw = append(json.RawMessage(nil), plainBytes...)

	shouldDispatch := true
	duplicate := false
	if h != nil && h.store != nil && strings.TrimSpace(env.TraceID) != "" {
		inserted, dedupErr := h.store.RecordWebhookEvent(ctx, env.TraceID, env.Event)
		if dedupErr != nil {
			return nil, fmt.Errorf("failed to record webhook event: %w", dedupErr)
		}
		if !inserted {
			shouldDispatch = false
			duplicate = true
		}
	}

	supported := IsSupportedWebhookEvent(env.Event)
	if h != nil && shouldDispatch && supported && h.onEvent != nil {
		asyncTimeout := h.cfg.AsyncTimeout
		if asyncTimeout <= 0 {
			asyncTimeout = 2 * time.Minute
		}
		h.wg.Add(1)
		go func(ev WebhookEnvelope, tok, key string) {
			defer h.wg.Done()
			bgCtx, cancel := context.WithTimeout(context.Background(), asyncTimeout)
			defer cancel()

			var cbErr error
			func() {
				defer func() {
					if rec := recover(); rec != nil {
						cbErr = fmt.Errorf("webhook callback panic: %v", rec)
					}
				}()
				cbErr = h.onEvent(bgCtx, ev)
			}()

			if h.store != nil && strings.TrimSpace(ev.TraceID) != "" {
				if cbErr != nil {
					scrubbed := security.ScrubSecrets(cbErr.Error(), tok, key)
					_ = h.store.UpdateWebhookEventStatus(bgCtx, ev.TraceID, "failed", scrubbed)
				} else {
					_ = h.store.UpdateWebhookEventStatus(bgCtx, ev.TraceID, "processed", "")
				}
			}
		}(env, token, aesKey)
	} else if h != nil && shouldDispatch && !supported && h.store != nil && strings.TrimSpace(env.TraceID) != "" {
		_ = h.store.UpdateWebhookEventStatus(ctx, env.TraceID, "processed", "ignored_unsupported_event")
	}

	return &WebhookPushResult{
		Event:     env.Event,
		TraceID:   env.TraceID,
		Duplicate: duplicate,
		Supported: supported,
		AckBody:   WebhookAckBody,
	}, nil
}

func (h *WebhookHandler) handleChallenge(w http.ResponseWriter, r *http.Request) {
	query, headers := httpMapsFromRequest(r)
	decoded, err := h.ProcessChallenge(query, headers, "", "")
	if err != nil {
		if errors.Is(err, ErrWebhookUnauthorized) {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, decoded)
}

func (h *WebhookHandler) handleEventPush(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	query, headers := httpMapsFromRequest(r)
	res, err := h.ProcessEventPush(r.Context(), query, headers, "", body, "", "")
	if err != nil {
		switch {
		case errors.Is(err, ErrWebhookUnauthorized):
			http.Error(w, "invalid signature", http.StatusUnauthorized)
		case errors.Is(err, ErrWebhookBadRequest):
			http.Error(w, err.Error(), http.StatusBadRequest)
		default:
			http.Error(w, "failed to record webhook event", http.StatusInternalServerError)
		}
		return
	}

	// Immediately return EXACT plaintext acknowledgment with NO quotes and NO trailing newline.
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, res.AckBody)
}
