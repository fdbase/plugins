package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	SourceTypeOmiBLE  = "omi_ble"
	SourceTypeWebhook = "webhook"

	maxSessionTrackEntries = 2048
)

// OmiSegment represents a transcript segment sent by Omi open-source hardware/apps.
type OmiSegment struct {
	Text      string  `json:"text"`
	Speaker   string  `json:"speaker,omitempty"`
	SpeakerID int     `json:"speaker_id,omitempty"`
	Start     float64 `json:"start"`
	End       float64 `json:"end"`
	IsUser    bool    `json:"is_user,omitempty"`
}

// OmiActionItem represents an optional action item inside Omi structured memory payloads.
type OmiActionItem struct {
	Description string `json:"description"`
	Completed   bool   `json:"completed,omitempty"`
}

// OmiStructured represents Omi's structured memory summary metadata.
type OmiStructured struct {
	Title       string          `json:"title,omitempty"`
	Overview    string          `json:"overview,omitempty"`
	Category    string          `json:"category,omitempty"`
	Emoji       string          `json:"emoji,omitempty"`
	ActionItems []OmiActionItem `json:"action_items,omitempty"`
}

// OmiMemoryPayload matches Omi memory/conversation creation webhooks (POST /webhooks/omi/memory).
type OmiMemoryPayload struct {
	ID                 string         `json:"id,omitempty"`
	DeliveryID         string         `json:"delivery_id,omitempty"`
	SessionID          string         `json:"session_id,omitempty"`
	SpaceID            string         `json:"space_id,omitempty"`
	SpaceSlug          string         `json:"space_slug,omitempty"`
	DeviceID           string         `json:"device_id,omitempty"`
	CreatedAt          string         `json:"created_at,omitempty"`
	StartedAt          string         `json:"started_at,omitempty"`
	FinishedAt         string         `json:"finished_at,omitempty"`
	EndedAt            string         `json:"ended_at,omitempty"`
	Source             string         `json:"source,omitempty"`
	Language           string         `json:"language,omitempty"`
	AudioURL           string         `json:"audio_url,omitempty"`
	CallbackURL        string         `json:"callback_url,omitempty"`
	Structured         *OmiStructured `json:"structured,omitempty"`
	TranscriptSegments []OmiSegment   `json:"transcript_segments,omitempty"`
	Segments           []OmiSegment   `json:"segments,omitempty"`
	Metadata           map[string]any `json:"metadata,omitempty"`
}

// OmiTranscriptPayload matches Omi real-time transcript webhooks (POST /webhooks/omi/transcript).
type OmiTranscriptPayload struct {
	DeliveryID  string         `json:"delivery_id,omitempty"`
	SessionID   string         `json:"session_id,omitempty"`
	SpaceID     string         `json:"space_id,omitempty"`
	SpaceSlug   string         `json:"space_slug,omitempty"`
	DeviceID    string         `json:"device_id,omitempty"`
	StartedAt   string         `json:"started_at,omitempty"`
	EndedAt     string         `json:"ended_at,omitempty"`
	Language    string         `json:"language,omitempty"`
	AudioURL    string         `json:"audio_url,omitempty"`
	CallbackURL string         `json:"callback_url,omitempty"`
	Finalize    bool           `json:"finalize,omitempty"`
	Segments    []OmiSegment   `json:"segments,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

// GenericTranscriptSegment represents one transcript segment from a generic third-party recorder or relay.
type GenericTranscriptSegment struct {
	SeqNo   int     `json:"seq_no,omitempty"`
	Text    string  `json:"text"`
	Speaker string  `json:"speaker,omitempty"`
	StartMS int64   `json:"start_ms,omitempty"`
	EndMS   int64   `json:"end_ms,omitempty"`
	Start   float64 `json:"start,omitempty"`
	End     float64 `json:"end,omitempty"`
	SHA256  string  `json:"sha256,omitempty"`
}

// GenericTranscriptPayload matches POST /webhooks/generic/transcript.
type GenericTranscriptPayload struct {
	DeliveryID    string                     `json:"delivery_id,omitempty"`
	SessionID     string                     `json:"session_id,omitempty"`
	SpaceID       string                     `json:"space_id,omitempty"`
	SpaceSlug     string                     `json:"space_slug,omitempty"`
	DeviceID      string                     `json:"device_id,omitempty"`
	SourceType    string                     `json:"source_type,omitempty"`
	ChannelLayout string                     `json:"channel_layout,omitempty"`
	Title         string                     `json:"title,omitempty"`
	Summary       string                     `json:"summary,omitempty"`
	StartedAt     string                     `json:"started_at,omitempty"`
	EndedAt       string                     `json:"ended_at,omitempty"`
	AudioURL      string                     `json:"audio_url,omitempty"`
	CallbackURL   string                     `json:"callback_url,omitempty"`
	Finalize      *bool                      `json:"finalize,omitempty"`
	Segments      []GenericTranscriptSegment `json:"segments"`
	Metadata      map[string]any             `json:"metadata,omitempty"`
}

// IngestReceipt is the standardized JSON receipt returned by webhook handlers and test tool.
type IngestReceipt struct {
	OK               bool     `json:"ok"`
	Route            string   `json:"route"`
	SourceType       string   `json:"source_type"`
	ExternalSession  string   `json:"external_session_id,omitempty"`
	CaptureSessionID string   `json:"capture_session_id,omitempty"`
	MeetingID        string   `json:"meeting_id,omitempty"`
	DeliveryID       string   `json:"delivery_id,omitempty"`
	PayloadSHA256    string   `json:"payload_sha256"`
	AudioFormat      string   `json:"audio_format,omitempty"`
	AudioFingerprint string   `json:"audio_fingerprint,omitempty"`
	SegmentsAccepted int      `json:"segments_accepted"`
	SegmentIDs       []string `json:"segment_ids,omitempty"`
	Finalized        bool     `json:"finalized"`
	Deduplicated     bool     `json:"deduplicated"`
	DryRun           bool     `json:"dry_run,omitempty"`
	DedupDecision    string   `json:"dedup_decision,omitempty"`
}

// IngestStats holds non-secret atomic runtime counters.
type IngestStats struct {
	ReceivedTotal     int64 `json:"received_total"`
	DeduplicatedTotal int64 `json:"deduplicated_total"`
	DeliveredSessions int64 `json:"delivered_sessions"`
	DeliveredSegments int64 `json:"delivered_segments"`
	AuthRejectedTotal int64 `json:"auth_rejected_total"`
	SSRFBlockedTotal  int64 `json:"ssrf_blocked_total"`
	InvalidTotal      int64 `json:"invalid_total"`
}

type trackedSession struct {
	captureSessionID string
	nextSeqNo        int
}

// IngestServiceConfig configures the webhook ingestion service.
type IngestServiceConfig struct {
	PluginSlug          string
	Version             string
	Auth                AuthConfig
	AllowedEgressDomain []string
	DefaultSpaceID      string
	DefaultSpaceSlug    string
	MaxJSONBytes        int64
	MaxAudioBytes       int64
	DedupCacheSize      int
	ControlPlane        ControlPlaneClient
	Cards               *DeviceCardRegistry
	Now                 func() time.Time
	SecretsToScrub      []string
}

// IngestService implements inbound webhook parsing, validation, deduplication, and Step 2 delivery.
type IngestService struct {
	cfg   IngestServiceConfig
	dedup *DedupCache
	now   func() time.Time

	sessMu       sync.Mutex
	sessions     map[string]*trackedSession
	sessionOrder []string

	receivedTotal     atomic.Int64
	deduplicatedTotal atomic.Int64
	deliveredSessions atomic.Int64
	deliveredSegments atomic.Int64
	authRejectedTotal atomic.Int64
	ssrfBlockedTotal  atomic.Int64
	invalidTotal      atomic.Int64
}

// NewIngestService constructs an IngestService with enforced hard payload caps.
func NewIngestService(cfg IngestServiceConfig) *IngestService {
	if cfg.MaxJSONBytes <= 0 || cfg.MaxJSONBytes > hardMaxJSONBytes {
		cfg.MaxJSONBytes = defaultMaxJSONBytes
	}
	if cfg.MaxAudioBytes <= 0 || cfg.MaxAudioBytes > hardMaxAudioBytes {
		cfg.MaxAudioBytes = defaultMaxAudioBytes
	}
	if cfg.DedupCacheSize <= 0 {
		cfg.DedupCacheSize = defaultDedupCacheSize
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &IngestService{
		cfg:      cfg,
		dedup:    NewDedupCache(cfg.DedupCacheSize, defaultDedupTTL, cfg.Now),
		now:      cfg.Now,
		sessions: make(map[string]*trackedSession),
	}
}

// Stats returns a snapshot of ingestion counters.
func (s *IngestService) Stats() IngestStats {
	return IngestStats{
		ReceivedTotal:     s.receivedTotal.Load(),
		DeduplicatedTotal: s.deduplicatedTotal.Load(),
		DeliveredSessions: s.deliveredSessions.Load(),
		DeliveredSegments: s.deliveredSegments.Load(),
		AuthRejectedTotal: s.authRejectedTotal.Load(),
		SSRFBlockedTotal:  s.ssrfBlockedTotal.Load(),
		InvalidTotal:      s.invalidTotal.Load(),
	}
}

// Handler returns the standalone HTTP router for inbound webhooks and health probes.
func (s *IngestService) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/webhooks/omi/memory", s.handleOmiMemory)
	mux.HandleFunc("/webhooks/omi/transcript", s.handleOmiTranscript)
	mux.HandleFunc("/webhooks/generic/audio", s.handleGenericAudio)
	mux.HandleFunc("/webhooks/generic/transcript", s.handleGenericTranscript)
	return mux
}

func (s *IngestService) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	cardCount := 0
	if s.cfg.Cards != nil {
		cardCount = s.cfg.Cards.Count()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"healthy":      true,
		"status":       "ok",
		"plugin":       s.cfg.PluginSlug,
		"version":      s.cfg.Version,
		"device_cards": cardCount,
		"require_auth": s.cfg.Auth.RequireAuth,
		"stats":        s.Stats(),
	})
}

// readAndAuthenticate enforces fail-closed pre-checks (to drop unauthenticated large uploads early),
// hard byte limits via http.MaxBytesReader, and constant-time HMAC/Bearer authentication.
func (s *IngestService) readAndAuthenticate(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, bool) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return nil, false
	}

	// Fast fail-closed pre-check BEFORE reading body to protect against unauthenticated bandwidth floods.
	if s.cfg.Auth.RequireAuth {
		hasSig := strings.TrimSpace(r.Header.Get("X-FDBase-Signature")) != "" ||
			strings.TrimSpace(r.Header.Get("X-Omi-Signature")) != ""
		authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
		hasBearer := len(authHdr) > 7 && strings.EqualFold(authHdr[:7], "Bearer ")
		if !hasSig && !hasBearer {
			s.authRejectedTotal.Add(1)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing webhook authentication"})
			return nil, false
		}
		if hasSig {
			tsRaw := strings.TrimSpace(r.Header.Get("X-FDBase-Timestamp"))
			if tsRaw == "" {
				tsRaw = strings.TrimSpace(r.Header.Get("X-Omi-Timestamp"))
			}
			windowSec := s.cfg.Auth.ReplayWindowSeconds
			if windowSec <= 0 {
				windowSec = defaultReplayWindowSeconds
			}
			if err := validateReplayTimestamp(tsRaw, s.now().UTC(), int64(windowSec)); err != nil {
				s.authRejectedTotal.Add(1)
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
				return nil, false
			}
		} else if hasBearer {
			// Verify Bearer token before buffering large audio payloads.
			if _, err := VerifyWebhookAuth(r, nil, s.cfg.Auth, s.now().UTC()); err != nil {
				s.authRejectedTotal.Add(1)
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "webhook authentication failed"})
				return nil, false
			}
		}
	}

	if r.ContentLength > maxBytes {
		s.invalidTotal.Add(1)
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
			"error": fmt.Sprintf("payload exceeds maximum allowed size (%d bytes)", maxBytes),
		})
		return nil, false
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) || strings.Contains(err.Error(), "request body too large") {
			s.invalidTotal.Add(1)
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
				"error": fmt.Sprintf("payload exceeds maximum allowed size (%d bytes)", maxBytes),
			})
			return nil, false
		}
		s.invalidTotal.Add(1)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
		return nil, false
	}
	if int64(len(body)) > maxBytes {
		s.invalidTotal.Add(1)
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
			"error": fmt.Sprintf("payload exceeds maximum allowed size (%d bytes)", maxBytes),
		})
		return nil, false
	}

	if _, err := VerifyWebhookAuth(r, body, s.cfg.Auth, s.now().UTC()); err != nil {
		s.authRejectedTotal.Add(1)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": ScrubSecrets(err.Error(), s.cfg.SecretsToScrub...)})
		return nil, false
	}

	s.receivedTotal.Add(1)
	return body, true
}

func extractHeaderDeliveryID(r *http.Request) string {
	for _, h := range []string{"X-FDBase-Delivery-ID", "X-Delivery-ID", "Idempotency-Key"} {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			return v
		}
	}
	return ""
}

func (s *IngestService) checkDedup(route, deliveryID, payloadSHA string) (*IngestReceipt, bool) {
	keys := make([]string, 0, 2)
	if deliveryID != "" {
		keys = append(keys, "delivery:"+route+":"+deliveryID)
	}
	if payloadSHA != "" {
		keys = append(keys, "sha256:"+route+":"+payloadSHA)
	}
	raw, hit := s.dedup.Get(keys...)
	if !hit {
		return nil, false
	}
	var cached IngestReceipt
	if err := json.Unmarshal(raw, &cached); err != nil {
		return nil, false
	}
	cached.Deduplicated = true
	s.deduplicatedTotal.Add(1)
	return &cached, true
}

func (s *IngestService) saveDedup(route, deliveryID, payloadSHA string, receipt IngestReceipt) {
	raw, err := json.Marshal(receipt)
	if err != nil {
		return
	}
	keys := make([]string, 0, 2)
	if deliveryID != "" {
		keys = append(keys, "delivery:"+route+":"+deliveryID)
	}
	if payloadSHA != "" {
		keys = append(keys, "sha256:"+route+":"+payloadSHA)
	}
	s.dedup.Put(raw, keys...)
}

func (s *IngestService) validateUntrustedURLs(urls ...string) error {
	for _, raw := range urls {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if err := ValidateUntrustedPayloadURL(raw, s.cfg.AllowedEgressDomain); err != nil {
			s.ssrfBlockedTotal.Add(1)
			return err
		}
	}
	return nil
}

func (s *IngestService) handleOmiMemory(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readAndAuthenticate(w, r, s.cfg.MaxJSONBytes)
	if !ok {
		return
	}
	var payload OmiMemoryPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		s.invalidTotal.Add(1)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid Omi memory JSON payload"})
		return
	}
	if payload.SessionID == "" {
		payload.SessionID = strings.TrimSpace(r.URL.Query().Get("session_id"))
	}
	deliveryID := firstNonEmptyStr(extractHeaderDeliveryID(r), payload.DeliveryID, payload.ID)
	payloadSHA := ComputeSHA256Hex(body)
	if cached, hit := s.checkDedup("/webhooks/omi/memory", deliveryID, payloadSHA); hit {
		writeJSON(w, http.StatusOK, cached)
		return
	}

	receipt, status, err := s.IngestOmiMemory(r.Context(), payload, deliveryID, payloadSHA, false)
	if err != nil {
		writeJSON(w, status, map[string]string{"error": ScrubSecrets(err.Error(), s.cfg.SecretsToScrub...)})
		return
	}
	s.saveDedup("/webhooks/omi/memory", deliveryID, payloadSHA, *receipt)
	writeJSON(w, status, receipt)
}

func (s *IngestService) handleOmiTranscript(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readAndAuthenticate(w, r, s.cfg.MaxJSONBytes)
	if !ok {
		return
	}
	var payload OmiTranscriptPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		s.invalidTotal.Add(1)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid Omi transcript JSON payload"})
		return
	}
	if payload.SessionID == "" {
		payload.SessionID = strings.TrimSpace(r.URL.Query().Get("session_id"))
	}
	deliveryID := firstNonEmptyStr(extractHeaderDeliveryID(r), payload.DeliveryID)
	payloadSHA := ComputeSHA256Hex(body)
	if cached, hit := s.checkDedup("/webhooks/omi/transcript", deliveryID, payloadSHA); hit {
		writeJSON(w, http.StatusOK, cached)
		return
	}

	receipt, status, err := s.IngestOmiTranscript(r.Context(), payload, deliveryID, payloadSHA, false)
	if err != nil {
		writeJSON(w, status, map[string]string{"error": ScrubSecrets(err.Error(), s.cfg.SecretsToScrub...)})
		return
	}
	s.saveDedup("/webhooks/omi/transcript", deliveryID, payloadSHA, *receipt)
	writeJSON(w, status, receipt)
}

func (s *IngestService) handleGenericTranscript(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readAndAuthenticate(w, r, s.cfg.MaxJSONBytes)
	if !ok {
		return
	}
	var payload GenericTranscriptPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		s.invalidTotal.Add(1)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid generic transcript JSON payload"})
		return
	}
	deliveryID := firstNonEmptyStr(extractHeaderDeliveryID(r), payload.DeliveryID)
	payloadSHA := ComputeSHA256Hex(body)
	if cached, hit := s.checkDedup("/webhooks/generic/transcript", deliveryID, payloadSHA); hit {
		writeJSON(w, http.StatusOK, cached)
		return
	}

	receipt, status, err := s.IngestGenericTranscript(r.Context(), payload, deliveryID, payloadSHA, false)
	if err != nil {
		writeJSON(w, status, map[string]string{"error": ScrubSecrets(err.Error(), s.cfg.SecretsToScrub...)})
		return
	}
	s.saveDedup("/webhooks/generic/transcript", deliveryID, payloadSHA, *receipt)
	writeJSON(w, status, receipt)
}

// GenericAudioInput holds parsed parameters for audio webhook ingestion.
type GenericAudioInput struct {
	DeliveryID    string
	SessionID     string
	SpaceID       string
	SpaceSlug     string
	DeviceID      string
	SourceType    string
	ChannelLayout string
	Title         string
	SeqNo         int
	StartMS       int64
	EndMS         int64
	Finalize      bool
	Filename      string
	AudioBytes    []byte
}

func (s *IngestService) handleGenericAudio(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readAndAuthenticate(w, r, s.cfg.MaxAudioBytes)
	if !ok {
		return
	}

	in, err := parseGenericAudioRequest(r, body)
	if err != nil {
		s.invalidTotal.Add(1)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(in.AudioBytes) == 0 {
		s.invalidTotal.Add(1)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty audio payload"})
		return
	}

	audioSHA := ComputeSHA256Hex(in.AudioBytes)
	deliveryID := firstNonEmptyStr(extractHeaderDeliveryID(r), in.DeliveryID)
	if cached, hit := s.checkDedup("/webhooks/generic/audio", deliveryID, audioSHA); hit {
		writeJSON(w, http.StatusOK, cached)
		return
	}

	receipt, status, ingestErr := s.IngestGenericAudio(r.Context(), in, deliveryID, audioSHA, false)
	if ingestErr != nil {
		writeJSON(w, status, map[string]string{"error": ScrubSecrets(ingestErr.Error(), s.cfg.SecretsToScrub...)})
		return
	}
	s.saveDedup("/webhooks/generic/audio", deliveryID, audioSHA, *receipt)
	writeJSON(w, status, receipt)
}

func parseGenericAudioRequest(r *http.Request, rawBody []byte) (GenericAudioInput, error) {
	in := GenericAudioInput{
		DeliveryID:    extractHeaderDeliveryID(r),
		SessionID:     strings.TrimSpace(r.Header.Get("X-Session-ID")),
		SpaceID:       strings.TrimSpace(r.Header.Get("X-Space-ID")),
		SpaceSlug:     strings.TrimSpace(r.Header.Get("X-Space-Slug")),
		DeviceID:      strings.TrimSpace(r.Header.Get("X-Device-ID")),
		SourceType:    strings.TrimSpace(r.Header.Get("X-Source-Type")),
		ChannelLayout: strings.TrimSpace(r.Header.Get("X-Channel-Layout")),
		Title:         strings.TrimSpace(r.Header.Get("X-Meeting-Title")),
		Finalize:      true,
	}
	if v := strings.TrimSpace(r.Header.Get("X-Finalize")); v != "" {
		if parsed, err := strconv.ParseBool(v); err == nil {
			in.Finalize = parsed
		}
	}
	if v, err := strconv.Atoi(strings.TrimSpace(r.Header.Get("X-Seq-No"))); err == nil && v > 0 {
		in.SeqNo = v
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(r.Header.Get("X-Start-Ms")), 10, 64); err == nil && v >= 0 {
		in.StartMS = v
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(r.Header.Get("X-End-Ms")), 10, 64); err == nil && v >= 0 {
		in.EndMS = v
	}

	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	mediaType, params, parseErr := mime.ParseMediaType(ct)
	if parseErr == nil && strings.HasPrefix(strings.ToLower(mediaType), "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return in, errors.New("multipart request missing boundary")
		}
		mr := multipart.NewReader(bytes.NewReader(rawBody), boundary)
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return in, fmt.Errorf("parse multipart payload: %w", err)
			}
			fieldName := strings.TrimSpace(part.FormName())
			data, readErr := io.ReadAll(part)
			_ = part.Close()
			if readErr != nil {
				return in, fmt.Errorf("read multipart field %q: %w", fieldName, readErr)
			}
			switch fieldName {
			case "audio", "file":
				in.AudioBytes = data
				in.Filename = part.FileName()
			case "delivery_id":
				in.DeliveryID = strings.TrimSpace(string(data))
			case "session_id":
				in.SessionID = strings.TrimSpace(string(data))
			case "space_id":
				in.SpaceID = strings.TrimSpace(string(data))
			case "space_slug":
				in.SpaceSlug = strings.TrimSpace(string(data))
			case "device_id":
				in.DeviceID = strings.TrimSpace(string(data))
			case "source_type":
				in.SourceType = strings.TrimSpace(string(data))
			case "channel_layout":
				in.ChannelLayout = strings.TrimSpace(string(data))
			case "title":
				in.Title = strings.TrimSpace(string(data))
			case "seq_no":
				if v, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil && v > 0 {
					in.SeqNo = v
				}
			case "start_ms":
				if v, convErr := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); convErr == nil && v >= 0 {
					in.StartMS = v
				}
			case "end_ms":
				if v, convErr := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); convErr == nil && v >= 0 {
					in.EndMS = v
				}
			case "finalize":
				if v, convErr := strconv.ParseBool(strings.TrimSpace(string(data))); convErr == nil {
					in.Finalize = v
				}
			}
		}
		return in, nil
	}

	// Raw audio body upload.
	in.AudioBytes = rawBody
	return in, nil
}

// IngestOmiMemory normalizes and delivers an Omi memory webhook to Step 2 FDBase control plane.
func (s *IngestService) IngestOmiMemory(ctx context.Context, payload OmiMemoryPayload, deliveryID, payloadSHA string, dryRun bool) (*IngestReceipt, int, error) {
	if err := s.validateUntrustedURLs(payload.AudioURL, payload.CallbackURL); err != nil {
		return nil, http.StatusBadRequest, err
	}
	rawSegs := payload.TranscriptSegments
	if len(rawSegs) == 0 {
		rawSegs = payload.Segments
	}
	if len(rawSegs) == 0 && (payload.Structured == nil || (strings.TrimSpace(payload.Structured.Title) == "" && strings.TrimSpace(payload.Structured.Overview) == "")) {
		s.invalidTotal.Add(1)
		return nil, http.StatusBadRequest, errors.New("Omi memory payload must include transcript_segments/segments or structured summary")
	}

	extSessionID := firstNonEmptyStr(payload.SessionID, payload.ID, "omi-mem-"+payloadSHA[:12])
	spaceID, spaceSlug := s.resolveSpace(payload.SpaceID, payload.SpaceSlug)
	deviceID := firstNonEmptyStr(payload.DeviceID, "omi-ble-device")
	startedAt := firstNonEmptyStr(payload.StartedAt, payload.CreatedAt, s.now().UTC().Format(time.RFC3339))
	endedAt := firstNonEmptyStr(payload.FinishedAt, payload.EndedAt, s.now().UTC().Format(time.RFC3339))

	title := ""
	summary := ""
	if payload.Structured != nil {
		title = strings.TrimSpace(payload.Structured.Title)
		summary = strings.TrimSpace(payload.Structured.Overview)
	}

	meta := cloneMap(payload.Metadata)
	meta["provider"] = "omi"
	meta["webhook_route"] = "/webhooks/omi/memory"
	if payload.ID != "" {
		meta["omi_memory_id"] = payload.ID
	}
	if payload.Language != "" {
		meta["language"] = payload.Language
	}
	if payload.Structured != nil {
		meta["structured"] = payload.Structured
	}

	receipt := &IngestReceipt{
		OK:              true,
		Route:           "/webhooks/omi/memory",
		SourceType:      SourceTypeOmiBLE,
		ExternalSession: extSessionID,
		DeliveryID:      deliveryID,
		PayloadSHA256:   payloadSHA,
		Finalized:       true,
		DryRun:          dryRun,
	}

	segReqs, transcriptRaw, totalDurationMS := normalizeOmiSegments(rawSegs, extSessionID, 1)
	receipt.SegmentsAccepted = len(segReqs)
	if dryRun || s.cfg.ControlPlane == nil {
		receipt.CaptureSessionID = "dryrun-" + payloadSHA[:12]
		return receipt, http.StatusOK, nil
	}

	sessResp, err := s.cfg.ControlPlane.CreateCaptureSession(ctx, CreateCaptureSessionRequest{
		SpaceID:       spaceID,
		SpaceSlug:     spaceSlug,
		DeviceID:      deviceID,
		SourceType:    SourceTypeOmiBLE,
		ChannelLayout: "mono",
		StartedAt:     startedAt,
		Title:         title,
		Metadata:      meta,
	})
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	s.deliveredSessions.Add(1)
	receipt.CaptureSessionID = sessResp.ID

	for _, segReq := range segReqs {
		segResp, segErr := s.cfg.ControlPlane.AppendSegment(ctx, sessResp.ID, segReq)
		if segErr != nil {
			return nil, http.StatusBadGateway, segErr
		}
		s.deliveredSegments.Add(1)
		if segResp.ID != "" {
			receipt.SegmentIDs = append(receipt.SegmentIDs, segResp.ID)
		}
	}

	finResp, err := s.cfg.ControlPlane.FinalizeCaptureSession(ctx, sessResp.ID, FinalizeCaptureSessionRequest{
		EndedAt:         endedAt,
		TotalSegments:   len(segReqs),
		TotalDurationMS: totalDurationMS,
		Title:           title,
		Summary:         summary,
		TranscriptRaw:   transcriptRaw,
		Metadata:        meta,
	})
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	receipt.MeetingID = finResp.MeetingID
	receipt.DedupDecision = finResp.DedupDecision
	return receipt, http.StatusOK, nil
}

// IngestOmiTranscript normalizes and delivers real-time Omi transcript segments.
func (s *IngestService) IngestOmiTranscript(ctx context.Context, payload OmiTranscriptPayload, deliveryID, payloadSHA string, dryRun bool) (*IngestReceipt, int, error) {
	if err := s.validateUntrustedURLs(payload.AudioURL, payload.CallbackURL); err != nil {
		return nil, http.StatusBadRequest, err
	}
	if len(payload.Segments) == 0 && !payload.Finalize {
		s.invalidTotal.Add(1)
		return nil, http.StatusBadRequest, errors.New("Omi transcript payload must include at least one segment or finalize=true")
	}

	extSessionID := firstNonEmptyStr(payload.SessionID, "omi-live-"+payloadSHA[:12])
	spaceID, spaceSlug := s.resolveSpace(payload.SpaceID, payload.SpaceSlug)
	deviceID := firstNonEmptyStr(payload.DeviceID, "omi-ble-device")
	startedAt := firstNonEmptyStr(payload.StartedAt, s.now().UTC().Format(time.RFC3339))

	meta := cloneMap(payload.Metadata)
	meta["provider"] = "omi"
	meta["webhook_route"] = "/webhooks/omi/transcript"
	if payload.Language != "" {
		meta["language"] = payload.Language
	}

	receipt := &IngestReceipt{
		OK:              true,
		Route:           "/webhooks/omi/transcript",
		SourceType:      SourceTypeOmiBLE,
		ExternalSession: extSessionID,
		DeliveryID:      deliveryID,
		PayloadSHA256:   payloadSHA,
		Finalized:       payload.Finalize,
		DryRun:          dryRun,
	}

	startSeq := s.peekNextSeq(extSessionID)
	segReqs, transcriptRaw, totalDurationMS := normalizeOmiSegments(payload.Segments, extSessionID, startSeq)
	receipt.SegmentsAccepted = len(segReqs)
	if dryRun || s.cfg.ControlPlane == nil {
		receipt.CaptureSessionID = "dryrun-" + payloadSHA[:12]
		return receipt, http.StatusOK, nil
	}

	captureSessionID, nextSeq, err := s.getOrCreateSession(ctx, extSessionID, CreateCaptureSessionRequest{
		SpaceID:       spaceID,
		SpaceSlug:     spaceSlug,
		DeviceID:      deviceID,
		SourceType:    SourceTypeOmiBLE,
		ChannelLayout: "mono",
		StartedAt:     startedAt,
		Metadata:      meta,
	})
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	receipt.CaptureSessionID = captureSessionID

	if nextSeq != startSeq {
		segReqs, transcriptRaw, totalDurationMS = normalizeOmiSegments(payload.Segments, extSessionID, nextSeq)
	}
	for _, segReq := range segReqs {
		segResp, segErr := s.cfg.ControlPlane.AppendSegment(ctx, captureSessionID, segReq)
		if segErr != nil {
			return nil, http.StatusBadGateway, segErr
		}
		s.deliveredSegments.Add(1)
		s.advanceSeq(extSessionID, segReq.SeqNo+1)
		if segResp.ID != "" {
			receipt.SegmentIDs = append(receipt.SegmentIDs, segResp.ID)
		}
	}

	if payload.Finalize {
		endedAt := firstNonEmptyStr(payload.EndedAt, s.now().UTC().Format(time.RFC3339))
		finResp, finErr := s.cfg.ControlPlane.FinalizeCaptureSession(ctx, captureSessionID, FinalizeCaptureSessionRequest{
			EndedAt:         endedAt,
			TotalSegments:   len(segReqs),
			TotalDurationMS: totalDurationMS,
			TranscriptRaw:   transcriptRaw,
			Metadata:        meta,
		})
		if finErr != nil {
			return nil, http.StatusBadGateway, finErr
		}
		s.forgetSession(extSessionID)
		receipt.MeetingID = finResp.MeetingID
		receipt.DedupDecision = finResp.DedupDecision
	}

	return receipt, http.StatusOK, nil
}

// IngestGenericTranscript normalizes and delivers a generic JSON transcript webhook.
func (s *IngestService) IngestGenericTranscript(ctx context.Context, payload GenericTranscriptPayload, deliveryID, payloadSHA string, dryRun bool) (*IngestReceipt, int, error) {
	if err := s.validateUntrustedURLs(payload.AudioURL, payload.CallbackURL); err != nil {
		return nil, http.StatusBadRequest, err
	}
	if len(payload.Segments) == 0 {
		s.invalidTotal.Add(1)
		return nil, http.StatusBadRequest, errors.New("generic transcript payload must include at least one segment")
	}

	sourceType := normalizeSourceType(payload.SourceType, SourceTypeWebhook)
	channelLayout := normalizeChannelLayout(payload.ChannelLayout)
	extSessionID := firstNonEmptyStr(payload.SessionID, "webhook-tr-"+payloadSHA[:12])
	spaceID, spaceSlug := s.resolveSpace(payload.SpaceID, payload.SpaceSlug)
	deviceID := firstNonEmptyStr(payload.DeviceID, "generic-webhook-bridge")
	startedAt := firstNonEmptyStr(payload.StartedAt, s.now().UTC().Format(time.RFC3339))
	shouldFinalize := true
	if payload.Finalize != nil {
		shouldFinalize = *payload.Finalize
	}

	meta := cloneMap(payload.Metadata)
	meta["provider"] = "generic_webhook"
	meta["webhook_route"] = "/webhooks/generic/transcript"

	receipt := &IngestReceipt{
		OK:              true,
		Route:           "/webhooks/generic/transcript",
		SourceType:      sourceType,
		ExternalSession: extSessionID,
		DeliveryID:      deliveryID,
		PayloadSHA256:   payloadSHA,
		Finalized:       shouldFinalize,
		DryRun:          dryRun,
	}

	startSeq := s.peekNextSeq(extSessionID)
	segReqs, transcriptRaw, totalDurationMS := normalizeGenericSegments(payload.Segments, extSessionID, startSeq)
	receipt.SegmentsAccepted = len(segReqs)
	if dryRun || s.cfg.ControlPlane == nil {
		receipt.CaptureSessionID = "dryrun-" + payloadSHA[:12]
		return receipt, http.StatusOK, nil
	}

	captureSessionID, nextSeq, err := s.getOrCreateSession(ctx, extSessionID, CreateCaptureSessionRequest{
		SpaceID:       spaceID,
		SpaceSlug:     spaceSlug,
		DeviceID:      deviceID,
		SourceType:    sourceType,
		ChannelLayout: channelLayout,
		StartedAt:     startedAt,
		Title:         strings.TrimSpace(payload.Title),
		Metadata:      meta,
	})
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	receipt.CaptureSessionID = captureSessionID

	if nextSeq != startSeq {
		segReqs, transcriptRaw, totalDurationMS = normalizeGenericSegments(payload.Segments, extSessionID, nextSeq)
	}
	for _, segReq := range segReqs {
		segResp, segErr := s.cfg.ControlPlane.AppendSegment(ctx, captureSessionID, segReq)
		if segErr != nil {
			return nil, http.StatusBadGateway, segErr
		}
		s.deliveredSegments.Add(1)
		s.advanceSeq(extSessionID, segReq.SeqNo+1)
		if segResp.ID != "" {
			receipt.SegmentIDs = append(receipt.SegmentIDs, segResp.ID)
		}
	}

	if shouldFinalize {
		endedAt := firstNonEmptyStr(payload.EndedAt, s.now().UTC().Format(time.RFC3339))
		finResp, finErr := s.cfg.ControlPlane.FinalizeCaptureSession(ctx, captureSessionID, FinalizeCaptureSessionRequest{
			EndedAt:         endedAt,
			TotalSegments:   len(segReqs),
			TotalDurationMS: totalDurationMS,
			Title:           strings.TrimSpace(payload.Title),
			Summary:         strings.TrimSpace(payload.Summary),
			TranscriptRaw:   transcriptRaw,
			Metadata:        meta,
		})
		if finErr != nil {
			return nil, http.StatusBadGateway, finErr
		}
		s.forgetSession(extSessionID)
		receipt.MeetingID = finResp.MeetingID
		receipt.DedupDecision = finResp.DedupDecision
	}

	return receipt, http.StatusOK, nil
}

// IngestGenericAudio validates audio magic bytes, computes SHA-256 and pure-Go env32:v1 fingerprint
// (for WAV/PCM audio), and delivers to Step 2 FDBase control plane.
func (s *IngestService) IngestGenericAudio(ctx context.Context, in GenericAudioInput, deliveryID, audioSHA string, dryRun bool) (*IngestReceipt, int, error) {
	format, err := DetectAudioFormat(in.AudioBytes)
	if err != nil {
		s.invalidTotal.Add(1)
		return nil, http.StatusUnsupportedMediaType, err
	}

	var (
		fingerprint string
		durationMS  int64
		sampleRate  int
		channels    int
	)
	if format == AudioFormatWAV {
		wavInfo, wavErr := DecodeWAVToMonoFloat64(in.AudioBytes)
		if wavErr != nil {
			s.invalidTotal.Add(1)
			return nil, http.StatusBadRequest, wavErr
		}
		fingerprint = ComputeEnv32V1Float64(wavInfo.Samples)
		durationMS = wavInfo.DurationMS
		sampleRate = wavInfo.SampleRate
		channels = wavInfo.Channels
	}

	startMS := in.StartMS
	endMS := in.EndMS
	if endMS <= startMS && durationMS > 0 {
		endMS = startMS + durationMS
	}
	if durationMS == 0 && endMS > startMS {
		durationMS = endMS - startMS
	}

	sourceType := normalizeSourceType(in.SourceType, SourceTypeWebhook)
	channelLayout := normalizeChannelLayout(in.ChannelLayout)
	if in.ChannelLayout == "" && channels == 2 {
		channelLayout = "stereo"
	}
	extSessionID := firstNonEmptyStr(in.SessionID, "webhook-audio-"+audioSHA[:12])
	spaceID, spaceSlug := s.resolveSpace(in.SpaceID, in.SpaceSlug)
	deviceID := firstNonEmptyStr(in.DeviceID, "generic-audio-webhook")
	startedAt := s.now().UTC().Format(time.RFC3339)

	meta := map[string]any{
		"provider":      "generic_webhook",
		"webhook_route": "/webhooks/generic/audio",
		"audio_format":  string(format),
	}
	if in.Filename != "" {
		meta["filename"] = in.Filename
	}
	if sampleRate > 0 {
		meta["sample_rate_hz"] = sampleRate
		meta["channels"] = channels
	}

	receipt := &IngestReceipt{
		OK:               true,
		Route:            "/webhooks/generic/audio",
		SourceType:       sourceType,
		ExternalSession:  extSessionID,
		DeliveryID:       deliveryID,
		PayloadSHA256:    audioSHA,
		AudioFormat:      string(format),
		AudioFingerprint: fingerprint,
		SegmentsAccepted: 1,
		Finalized:        in.Finalize,
		DryRun:           dryRun,
	}

	if dryRun || s.cfg.ControlPlane == nil {
		receipt.CaptureSessionID = "dryrun-" + audioSHA[:12]
		return receipt, http.StatusOK, nil
	}

	captureSessionID, nextSeq, err := s.getOrCreateSession(ctx, extSessionID, CreateCaptureSessionRequest{
		SpaceID:       spaceID,
		SpaceSlug:     spaceSlug,
		DeviceID:      deviceID,
		SourceType:    sourceType,
		ChannelLayout: channelLayout,
		StartedAt:     startedAt,
		Title:         strings.TrimSpace(in.Title),
		Metadata:      meta,
	})
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	receipt.CaptureSessionID = captureSessionID

	seqNo := in.SeqNo
	if seqNo <= 0 {
		seqNo = nextSeq
	}

	segResp, err := s.cfg.ControlPlane.AppendSegment(ctx, captureSessionID, AppendSegmentRequest{
		SeqNo:            seqNo,
		StartMS:          startMS,
		EndMS:            endMS,
		SHA256:           audioSHA,
		AudioFingerprint: fingerprint,
		DurationMS:       durationMS,
		SizeBytes:        int64(len(in.AudioBytes)),
		Metadata:         meta,
	})
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	s.deliveredSegments.Add(1)
	s.advanceSeq(extSessionID, seqNo+1)
	if segResp.ID != "" {
		receipt.SegmentIDs = []string{segResp.ID}
	}

	if in.Finalize {
		finResp, finErr := s.cfg.ControlPlane.FinalizeCaptureSession(ctx, captureSessionID, FinalizeCaptureSessionRequest{
			EndedAt:          s.now().UTC().Format(time.RFC3339),
			AudioFingerprint: fingerprint,
			TotalSegments:    1,
			TotalDurationMS:  durationMS,
			Title:            strings.TrimSpace(in.Title),
			Metadata:         meta,
		})
		if finErr != nil {
			return nil, http.StatusBadGateway, finErr
		}
		s.forgetSession(extSessionID)
		receipt.MeetingID = finResp.MeetingID
		receipt.DedupDecision = finResp.DedupDecision
	}

	return receipt, http.StatusOK, nil
}

func (s *IngestService) resolveSpace(spaceID, spaceSlug string) (string, string) {
	sid := strings.TrimSpace(spaceID)
	slug := strings.TrimSpace(spaceSlug)
	if sid == "" && slug == "" {
		sid = strings.TrimSpace(s.cfg.DefaultSpaceID)
		slug = strings.TrimSpace(s.cfg.DefaultSpaceSlug)
	}
	return sid, slug
}

func (s *IngestService) peekNextSeq(extSessionID string) int {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	if tr, ok := s.sessions[extSessionID]; ok && tr.nextSeqNo > 0 {
		return tr.nextSeqNo
	}
	return 1
}

func (s *IngestService) getOrCreateSession(ctx context.Context, extSessionID string, req CreateCaptureSessionRequest) (string, int, error) {
	s.sessMu.Lock()
	if tr, ok := s.sessions[extSessionID]; ok {
		sid, seq := tr.captureSessionID, tr.nextSeqNo
		s.sessMu.Unlock()
		return sid, seq, nil
	}
	s.sessMu.Unlock()

	resp, err := s.cfg.ControlPlane.CreateCaptureSession(ctx, req)
	if err != nil {
		return "", 0, err
	}
	s.deliveredSessions.Add(1)

	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	if tr, ok := s.sessions[extSessionID]; ok {
		return tr.captureSessionID, tr.nextSeqNo, nil
	}
	for len(s.sessions) >= maxSessionTrackEntries && len(s.sessionOrder) > 0 {
		oldest := s.sessionOrder[0]
		s.sessionOrder = s.sessionOrder[1:]
		delete(s.sessions, oldest)
	}
	s.sessions[extSessionID] = &trackedSession{
		captureSessionID: resp.ID,
		nextSeqNo:        1,
	}
	s.sessionOrder = append(s.sessionOrder, extSessionID)
	return resp.ID, 1, nil
}

func (s *IngestService) advanceSeq(extSessionID string, nextSeq int) {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	if tr, ok := s.sessions[extSessionID]; ok && nextSeq > tr.nextSeqNo {
		tr.nextSeqNo = nextSeq
	}
}

func (s *IngestService) forgetSession(extSessionID string) {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	delete(s.sessions, extSessionID)
	if len(s.sessionOrder) > maxSessionTrackEntries {
		compacted := s.sessionOrder[:0]
		for _, id := range s.sessionOrder {
			if _, ok := s.sessions[id]; ok {
				compacted = append(compacted, id)
			}
		}
		s.sessionOrder = compacted
	}
}

func normalizeOmiSegments(segs []OmiSegment, extSessionID string, startSeq int) ([]AppendSegmentRequest, string, int64) {
	out := make([]AppendSegmentRequest, 0, len(segs))
	var lines []string
	var maxEnd int64
	seq := startSeq
	for _, seg := range segs {
		text := strings.TrimSpace(seg.Text)
		if text == "" {
			continue
		}
		startMS := int64(math.Round(seg.Start * 1000.0))
		endMS := int64(math.Round(seg.End * 1000.0))
		if startMS < 0 {
			startMS = 0
		}
		if endMS < startMS {
			endMS = startMS
		}
		if endMS > maxEnd {
			maxEnd = endMS
		}
		speaker := strings.TrimSpace(seg.Speaker)
		if speaker == "" {
			if seg.IsUser {
				speaker = "user"
			} else {
				speaker = fmt.Sprintf("SPEAKER_%02d", seg.SpeakerID)
			}
		}
		segDigest := ComputeSHA256Hex([]byte(fmt.Sprintf("%s|%d|%d|%d|%s|%s", extSessionID, seq, startMS, endMS, speaker, text)))
		out = append(out, AppendSegmentRequest{
			SeqNo:          seq,
			StartMS:        startMS,
			EndMS:          endMS,
			DurationMS:     endMS - startMS,
			SizeBytes:      int64(len(text)),
			SHA256:         segDigest,
			TranscriptText: text,
			Speaker:        speaker,
			Metadata: map[string]any{
				"is_user":    seg.IsUser,
				"speaker_id": seg.SpeakerID,
			},
		})
		lines = append(lines, fmt.Sprintf("[%s] %s", speaker, text))
		seq++
	}
	return out, strings.Join(lines, "\n"), maxEnd
}

func normalizeGenericSegments(segs []GenericTranscriptSegment, extSessionID string, startSeq int) ([]AppendSegmentRequest, string, int64) {
	out := make([]AppendSegmentRequest, 0, len(segs))
	var lines []string
	var maxEnd int64
	seq := startSeq
	for _, seg := range segs {
		text := strings.TrimSpace(seg.Text)
		if text == "" {
			continue
		}
		curSeq := seg.SeqNo
		if curSeq <= 0 {
			curSeq = seq
		}
		startMS := seg.StartMS
		endMS := seg.EndMS
		if startMS == 0 && seg.Start > 0 {
			startMS = int64(math.Round(seg.Start * 1000.0))
		}
		if endMS == 0 && seg.End > 0 {
			endMS = int64(math.Round(seg.End * 1000.0))
		}
		if startMS < 0 {
			startMS = 0
		}
		if endMS < startMS {
			endMS = startMS
		}
		if endMS > maxEnd {
			maxEnd = endMS
		}
		speaker := strings.TrimSpace(seg.Speaker)
		if speaker == "" {
			speaker = "SPEAKER_00"
		}
		segDigest := strings.ToLower(strings.TrimSpace(seg.SHA256))
		if len(segDigest) != 64 {
			segDigest = ComputeSHA256Hex([]byte(fmt.Sprintf("%s|%d|%d|%d|%s|%s", extSessionID, curSeq, startMS, endMS, speaker, text)))
		}
		out = append(out, AppendSegmentRequest{
			SeqNo:          curSeq,
			StartMS:        startMS,
			EndMS:          endMS,
			DurationMS:     endMS - startMS,
			SizeBytes:      int64(len(text)),
			SHA256:         segDigest,
			TranscriptText: text,
			Speaker:        speaker,
		})
		lines = append(lines, fmt.Sprintf("[%s] %s", speaker, text))
		seq = curSeq + 1
	}
	return out, strings.Join(lines, "\n"), maxEnd
}

func normalizeSourceType(raw, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case SourceTypeOmiBLE:
		return SourceTypeOmiBLE
	case SourceTypeWebhook:
		return SourceTypeWebhook
	default:
		return fallback
	}
}

func normalizeChannelLayout(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "mono", "stereo", "dual_track", "dual_track_lr":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "mono"
	}
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in)+4)
	for k, v := range in {
		out[k] = v
	}
	return out
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
