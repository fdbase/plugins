package adapters

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
	"github.com/fdbase/plugins/ext-tencent-meeting/security"
)

const (
	// DefaultMaxBrowserIngestBytes matches the FDBase http.invoke 4 MiB request payload ceiling.
	DefaultMaxBrowserIngestBytes = 4 << 20
)

// IngestError is a structured error returned by Mode 3 browser companion ingestion
// carrying an HTTP status code (e.g., 400 or 403) and machine-readable code.
type IngestError struct {
	StatusCode int    `json:"status_code"`
	Code       string `json:"code"`
	Message    string `json:"message"`
	Field      string `json:"field,omitempty"`
}

func (e *IngestError) Error() string {
	if e == nil {
		return ""
	}
	if e.Field != "" {
		return fmt.Sprintf("[%s] %s (field=%s)", e.Code, e.Message, e.Field)
	}
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

// BrowserIngestOptions controls tenant policy and validation for Mode 3 browser companion payloads.
type BrowserIngestOptions struct {
	SpaceSlug                      string
	AllowDownloadDisabledCompanion bool
	MaxPayloadBytes                int
}

// forbiddenBrowserKeys enumerates cookie, session, CSRF, and auth fields that MUST NEVER
// be transmitted by the Mode 3 browser companion (zero Tencent cookie exfiltration redline).
var forbiddenBrowserKeys = map[string]struct{}{
	"cookie":           {},
	"cookies":          {},
	"set_cookie":       {},
	"document_cookie":  {},
	"tencent_cookie":   {},
	"wemeet_cookie":    {},
	"authorization":    {},
	"auth_header":      {},
	"auth_token":       {},
	"bearer":           {},
	"bearer_token":     {},
	"csrf":             {},
	"csrf_token":       {},
	"x_csrf_token":     {},
	"xsrf":             {},
	"xsrf_token":       {},
	"session":          {},
	"session_id":       {},
	"session_token":    {},
	"sid":              {},
	"skey":             {},
	"p_skey":           {},
	"pt4_token":        {},
	"wemeet_token":     {},
	"access_token":     {},
	"refresh_token":    {},
	"id_token":         {},
	"sts_token":        {},
	"secret_id":        {},
	"secret_key":       {},
	"encoding_aes_key": {},
}

// browserIngestWirePayload mirrors CanonicalMeetingPayload while also accepting companion aliases
// (e.g., external_ids.share_url, participants[].speaker_id, action_items[].text/owner, media_refs[].url).
type browserIngestWirePayload struct {
	SchemaVersion string `json:"schema_version"`
	SpaceSlug     string `json:"space_slug"`
	DedupeKey     string `json:"dedupe_key"`
	SourceChannel string `json:"source_channel"`
	ExternalIDs   struct {
		MeetingID    string `json:"meeting_id"`
		MeetingCode  string `json:"meeting_code"`
		RecordFileID string `json:"record_file_id"`
		SharingID    string `json:"sharing_id"`
		ShareURL     string `json:"share_url"`
	} `json:"external_ids"`
	Title        string `json:"title"`
	StartedAt    string `json:"started_at"`
	EndedAt      string `json:"ended_at"`
	DurationMS   int64  `json:"duration_ms"`
	Participants []struct {
		UserID    string     `json:"user_id"`
		SpeakerID string     `json:"speaker_id"`
		Name      string     `json:"name"`
		Role      string     `json:"role"`
		JoinTime  *time.Time `json:"join_time,omitempty"`
		LeaveTime *time.Time `json:"leave_time,omitempty"`
	} `json:"participants"`
	AISummary *struct {
		Overview         string                      `json:"overview"`
		Keywords         []string                    `json:"keywords"`
		SpeakerSummaries []normalizer.SpeakerSummary `json:"speaker_summaries"`
		ActionItems      []struct {
			Title    string `json:"title"`
			Text     string `json:"text"`
			Assignee string `json:"assignee"`
			Owner    string `json:"owner"`
			DueDate  string `json:"due_date"`
			Status   string `json:"status"`
		} `json:"action_items"`
	} `json:"ai_summary"`
	Chapters  []normalizer.Chapter       `json:"chapters"`
	Segments  []normalizer.TranscriptSeg `json:"segments"`
	MediaRefs []struct {
		Kind      string `json:"kind"`
		Name      string `json:"name"`
		URI       string `json:"uri"`
		URL       string `json:"url"`
		StreamURL string `json:"stream_url"`
		MIMEType  string `json:"mime_type"`
		SizeBytes int64  `json:"size_bytes"`
	} `json:"media_refs"`
	ConsentMeta normalizer.ConsentMeta `json:"consent_meta"`
	SourcePerms *struct {
		DownloadAllowed *bool  `json:"download_allowed"`
		AccessLevel     string `json:"access_level"`
	} `json:"source_permissions"`
}

// ParseAndValidateBrowserIngest parses and validates an incoming Mode 3 browser companion JSON
// payload into a canonical, sanitized CanonicalMeetingPayload.
//
// Hard security & compliance checks enforced:
//  1. Rejects any payload containing forbidden cookie/auth/CSRF/session fields at any JSON depth.
//  2. Enforces tenant toggle allow_download_disabled_companion when source_permissions.download_allowed == false (HTTP 403).
//  3. Enforces consent_ack == true and valid consent_mode / retention_policy (HTTP 400).
//  4. Forces SourceChannel="browser_companion" and QualityRank=QualityBrowserCapture (40).
func ParseAndValidateBrowserIngest(rawJSON []byte, opts BrowserIngestOptions) (*normalizer.CanonicalMeetingPayload, error) {
	maxBytes := opts.MaxPayloadBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBrowserIngestBytes
	}
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) == 0 {
		return nil, &IngestError{
			StatusCode: http.StatusBadRequest,
			Code:       "EMPTY_PAYLOAD",
			Message:    "browser companion payload must not be empty",
		}
	}
	if len(trimmed) > maxBytes {
		return nil, &IngestError{
			StatusCode: http.StatusRequestEntityTooLarge,
			Code:       "PAYLOAD_TOO_LARGE",
			Message:    fmt.Sprintf("browser companion payload exceeds max %d bytes", maxBytes),
		}
	}

	// Step 1: Parse raw JSON tree to reject any forbidden cookie/auth/CSRF keys at any depth.
	var rawTree any
	if err := json.Unmarshal(trimmed, &rawTree); err != nil {
		return nil, &IngestError{
			StatusCode: http.StatusBadRequest,
			Code:       "INVALID_JSON",
			Message:    security.ScrubSecrets("invalid browser companion JSON: " + err.Error()),
		}
	}
	if _, isObj := rawTree.(map[string]any); !isObj {
		return nil, &IngestError{
			StatusCode: http.StatusBadRequest,
			Code:       "INVALID_JSON",
			Message:    "browser companion payload must be a JSON object",
		}
	}
	if badField := findForbiddenBrowserField(rawTree, ""); badField != "" {
		return nil, &IngestError{
			StatusCode: http.StatusBadRequest,
			Code:       "FORBIDDEN_AUTH_FIELD",
			Field:      badField,
			Message:    "payload rejected: cookies, authorization, CSRF, and session fields are strictly prohibited",
		}
	}

	// Step 2: Unmarshal typed wire DTO.
	var wire browserIngestWirePayload
	if err := json.Unmarshal(trimmed, &wire); err != nil {
		return nil, &IngestError{
			StatusCode: http.StatusBadRequest,
			Code:       "INVALID_PAYLOAD_SCHEMA",
			Message:    security.ScrubSecrets("failed to decode browser companion payload: " + err.Error()),
		}
	}

	// Step 3: Enforce download_allowed tenant policy (fail-closed when omitted or false).
	downloadAllowed := false
	accessLevel := "view_only"
	if wire.SourcePerms != nil {
		if wire.SourcePerms.DownloadAllowed != nil {
			downloadAllowed = *wire.SourcePerms.DownloadAllowed
		}
		if lvl := strings.TrimSpace(wire.SourcePerms.AccessLevel); lvl != "" {
			accessLevel = lvl
		} else if downloadAllowed {
			accessLevel = "downloadable"
		}
	}
	if !downloadAllowed && !opts.AllowDownloadDisabledCompanion {
		return nil, &IngestError{
			StatusCode: http.StatusForbidden,
			Code:       "DOWNLOAD_DISABLED_BLOCKED",
			Field:      "source_permissions.download_allowed",
			Message:    "importing download-disabled pages via browser companion is disabled by tenant policy (enable allow_download_disabled_companion to allow)",
		}
	}

	// Step 4: Enforce PIPL consent_ack == true and valid consent_mode / retention_policy.
	if err := normalizer.ValidateConsent(wire.ConsentMeta, false); err != nil {
		return nil, &IngestError{
			StatusCode: http.StatusBadRequest,
			Code:       "CONSENT_INVALID",
			Field:      "consent_meta",
			Message:    err.Error(),
		}
	}

	// Step 5: Convert wire DTO into CanonicalMeetingPayload.
	// Prefer explicit space_slug sent by the browser companion, falling back to opts.SpaceSlug.
	spaceSlug := strings.TrimSpace(wire.SpaceSlug)
	if spaceSlug == "" {
		spaceSlug = strings.TrimSpace(opts.SpaceSlug)
	}

	payload := &normalizer.CanonicalMeetingPayload{
		SchemaVersion: normalizer.SchemaVersionV1,
		SpaceSlug:     spaceSlug,
		// Always leave DedupeKey empty before NormalizePayload so ComputeCanonicalKey
		// computes the unified 3-tier canonical key ("rec:" > "share:" > "fuzzy:").
		DedupeKey:     "",
		SourceChannel: normalizer.ChannelBrowserCompanion,
		QualityRank:   normalizer.QualityBrowserCapture,
		ExternalIDs: normalizer.ExternalIDSet{
			MeetingID:    strings.TrimSpace(wire.ExternalIDs.MeetingID),
			MeetingCode:  normalizer.NormalizeMeetingCode(wire.ExternalIDs.MeetingCode),
			RecordFileID: strings.TrimSpace(wire.ExternalIDs.RecordFileID),
			SharingID:    strings.TrimSpace(wire.ExternalIDs.SharingID),
		},
		Title:       wire.Title,
		DurationMS:  wire.DurationMS,
		Chapters:    wire.Chapters,
		Segments:    wire.Segments,
		ConsentMeta: wire.ConsentMeta,
		SourcePerms: normalizer.SourcePermissions{
			DownloadAllowed: downloadAllowed,
			AccessLevel:     accessLevel,
		},
	}

	if wire.StartedAt != "" {
		if t, ok := parseFlexibleTime(wire.StartedAt); ok {
			payload.StartedAt = t
		}
	}
	if wire.EndedAt != "" {
		if t, ok := parseFlexibleTime(wire.EndedAt); ok {
			end := t
			payload.EndedAt = &end
		}
	}

	for _, pt := range wire.Participants {
		uid := strings.TrimSpace(pt.UserID)
		if uid == "" {
			uid = strings.TrimSpace(pt.SpeakerID)
		}
		if strings.TrimSpace(pt.Name) == "" && uid == "" {
			continue
		}
		payload.Participants = append(payload.Participants, normalizer.Participant{
			UserID:    uid,
			Name:      pt.Name,
			Role:      pt.Role,
			JoinTime:  pt.JoinTime,
			LeaveTime: pt.LeaveTime,
		})
	}

	if wire.AISummary != nil {
		ai := &normalizer.AISummary{
			Overview:         wire.AISummary.Overview,
			Keywords:         wire.AISummary.Keywords,
			SpeakerSummaries: wire.AISummary.SpeakerSummaries,
		}
		for _, item := range wire.AISummary.ActionItems {
			title := strings.TrimSpace(item.Title)
			if title == "" {
				title = strings.TrimSpace(item.Text)
			}
			assignee := strings.TrimSpace(item.Assignee)
			if assignee == "" {
				assignee = strings.TrimSpace(item.Owner)
			}
			if title == "" {
				continue
			}
			ai.ActionItems = append(ai.ActionItems, normalizer.ActionItem{
				Title:    title,
				Assignee: assignee,
				DueDate:  item.DueDate,
				Status:   item.Status,
			})
		}
		if strings.TrimSpace(ai.Overview) != "" || len(ai.Keywords) > 0 || len(ai.SpeakerSummaries) > 0 || len(ai.ActionItems) > 0 {
			payload.AISummary = ai
		}
	}

	seenURI := make(map[string]struct{})
	for _, mr := range wire.MediaRefs {
		uri := strings.TrimSpace(mr.URI)
		if uri == "" {
			uri = strings.TrimSpace(mr.URL)
		}
		kind := strings.TrimSpace(mr.Kind)
		if kind == "" || kind == "cloud_recording_page" {
			kind = "playback_url"
		}
		if uri != "" {
			seenURI[uri] = struct{}{}
		}
		payload.MediaRefs = append(payload.MediaRefs, normalizer.MediaRef{
			Kind:      kind,
			Name:      mr.Name,
			URI:       uri,
			StreamURL: mr.StreamURL,
			MIMEType:  mr.MIMEType,
			SizeBytes: mr.SizeBytes,
		})
	}
	if shareURL := strings.TrimSpace(wire.ExternalIDs.ShareURL); shareURL != "" {
		if _, exists := seenURI[shareURL]; !exists {
			payload.MediaRefs = append(payload.MediaRefs, normalizer.MediaRef{
				Kind: "playback_url",
				Name: "Tencent Meeting Cloud Recording",
				URI:  shareURL,
			})
		}
	}

	// Step 6: Require meaningful meeting content (segments, AI summary, or chapters).
	hasContent := len(payload.Segments) > 0 || len(payload.Chapters) > 0 ||
		(payload.AISummary != nil && (strings.TrimSpace(payload.AISummary.Overview) != "" || len(payload.AISummary.ActionItems) > 0))
	if !hasContent {
		return nil, &IngestError{
			StatusCode: http.StatusBadRequest,
			Code:       "EMPTY_MEETING_CONTENT",
			Message:    "browser companion payload contains no transcript segments, AI summary, or chapters",
		}
	}

	// Step 7: Normalize & sanitize all untrusted text fields via normalizer.
	if err := normalizer.NormalizePayload(payload, spaceSlug); err != nil {
		return nil, &IngestError{
			StatusCode: http.StatusBadRequest,
			Code:       "NORMALIZATION_FAILED",
			Message:    security.ScrubSecrets(err.Error()),
		}
	}
	return payload, nil
}

// findForbiddenBrowserField recursively inspects a decoded JSON tree and returns the dotted
// path of the first forbidden cookie/auth/CSRF/session key encountered.
func findForbiddenBrowserField(node any, prefix string) string {
	switch v := node.(type) {
	case map[string]any:
		for k, child := range v {
			path := k
			if prefix != "" {
				path = prefix + "." + k
			}
			if isForbiddenBrowserKey(k) {
				return path
			}
			if hit := findForbiddenBrowserField(child, path); hit != "" {
				return hit
			}
		}
	case []any:
		for i, child := range v {
			path := fmt.Sprintf("%s[%d]", prefix, i)
			if hit := findForbiddenBrowserField(child, path); hit != "" {
				return hit
			}
		}
	}
	return ""
}

func isForbiddenBrowserKey(key string) bool {
	norm := strings.ToLower(strings.TrimSpace(key))
	norm = strings.ReplaceAll(norm, "-", "_")
	if _, forbidden := forbiddenBrowserKeys[norm]; forbidden {
		return true
	}
	if strings.Contains(norm, "cookie") || strings.Contains(norm, "csrf") || strings.Contains(norm, "xsrf") {
		return true
	}
	return false
}
