package sink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
	"github.com/fdbase/plugins/ext-tencent-meeting/security"
)

const (
	// MeetingSourceTencentMeeting is the native FDBase Meetings source for Tencent Meeting imports (fdbase PR #238+).
	MeetingSourceTencentMeeting = "tencent_meeting"
	// MeetingSourceIMImport is the legacy/fallback FDBase Meetings source for older FDBase hosts.
	MeetingSourceIMImport = "im_import"
	// MeetingSourceUpload is the canonical FDBase Meetings source for local file uploads.
	MeetingSourceUpload = "upload"

	// MaxMeetingAttachmentBytes enforces FDBase mod-meetings 32 MiB attachment cap.
	MaxMeetingAttachmentBytes int64 = 32 << 20
	// MaxMeetingAudioBytes enforces FDBase mod-meetings 64 MiB audio upload cap.
	MaxMeetingAudioBytes int64 = 64 << 20

	maxMeetingsRespBytes  = 4 << 20
	maxMeetingsErrorBytes = 8 << 10
)

// MeetingsSinkConfig configures Sink B (FDBase built-in Meetings Center REST sink).
type MeetingsSinkConfig struct {
	APIBaseURL         string
	HTTPClient         *http.Client
	AllowInternalHosts []string
}

// MeetingsSink ingests normalized Tencent Meetings into FDBase Meetings Center via
// POST {apiBase}/api/v1/spaces/{slug}/meetings and optional /enhance, /attachments, /audio calls.
type MeetingsSink struct {
	apiBase    string
	httpClient *http.Client
}

// MeetingAttachmentUpload represents a single attachment to upload to POST /api/v1/meetings/{id}/attachments.
type MeetingAttachmentUpload struct {
	Filename string
	MIMEType string
	Kind     string // document | transcript | slides | notes
	Data     []byte
}

// MeetingAudioUpload represents an audio file to upload to POST /api/v1/meetings/{id}/audio (<= 64 MiB).
type MeetingAudioUpload struct {
	Filename string
	MIMEType string
	Data     []byte
}

// MeetingsIngestOptions controls a single Meetings Center ingestion call.
type MeetingsIngestOptions struct {
	Enabled          bool
	SpaceSlug        string
	FDBasePAT        string
	Source           string // Optional override; must be "tencent_meeting", "im_import", or "upload".
	TemplateKey      string // general | sales | review | interview | weekly
	ProjectID        string
	TranscriptMDPath string
	IsAudioCapture   bool
	AutoEnhance      bool
	Attachments      []MeetingAttachmentUpload
	Audio            *MeetingAudioUpload
}

// EnhanceMeetingRequest configures POST /api/v1/meetings/{id}/enhance.
type EnhanceMeetingRequest struct {
	TemplateKey        string `json:"template_key,omitempty"`
	TemplateID         string `json:"template_id,omitempty"`
	RuleID             string `json:"rule_id,omitempty"`
	IncludeAttachments *bool  `json:"include_attachments,omitempty"`
}

// MeetingResponse captures key fields returned by FDBase Meetings Center endpoints.
type MeetingResponse struct {
	ID        string    `json:"id"`
	SpaceID   string    `json:"space_id,omitempty"`
	SpaceSlug string    `json:"space_slug,omitempty"`
	Title     string    `json:"title,omitempty"`
	Source    string    `json:"source,omitempty"`
	Status    string    `json:"status,omitempty"`
	CreatedAt time.Time `json:"created_at,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// MeetingAttachmentResponse captures key fields returned by POST /api/v1/meetings/{id}/attachments.
type MeetingAttachmentResponse struct {
	ID          string `json:"id"`
	MeetingID   string `json:"meeting_id,omitempty"`
	Filename    string `json:"filename,omitempty"`
	MimeType    string `json:"mime_type,omitempty"`
	SizeBytes   int64  `json:"size_bytes,omitempty"`
	Kind        string `json:"kind,omitempty"`
	ParseStatus string `json:"parse_status,omitempty"`
}

// MeetingsIngestResult summarizes the full Meetings Center ingestion workflow.
type MeetingsIngestResult struct {
	Skipped     bool                        `json:"skipped"`
	Meeting     *MeetingResponse            `json:"meeting,omitempty"`
	Enhanced    bool                        `json:"enhanced,omitempty"`
	Attachments []MeetingAttachmentResponse `json:"attachments,omitempty"`
	AudioSynced bool                        `json:"audio_synced,omitempty"`
}

type createMeetingRequest struct {
	Title                        string `json:"title"`
	Source                       string `json:"source"`
	TranscriptMDPath             string `json:"transcript_md_path,omitempty"`
	TranscriptRaw                string `json:"transcript_raw"`
	Format                       string `json:"format"`
	UserNotesMD                  string `json:"user_notes_md,omitempty"`
	TemplateKey                  string `json:"template_key,omitempty"`
	ProjectID                    string `json:"project_id,omitempty"`
	ConsentMode                  string `json:"consent_mode"`
	ConsentAck                   bool   `json:"consent_ack"`
	RetentionPolicy              string `json:"retention_policy"`
	DurationSec                  int    `json:"duration_sec,omitempty"`
	EnableCrossMeetingVoiceprint bool   `json:"enable_cross_meeting_voiceprint"` // Always serialized as false (PIPL redline).
}

type meetingsTranscriptJSON struct {
	Title      string                      `json:"title"`
	DurationMS int64                       `json:"duration_ms"`
	Segments   []meetingsTranscriptSegJSON `json:"segments"`
}

type meetingsTranscriptSegJSON struct {
	StartMS     int64  `json:"start_ms"`
	EndMS       int64  `json:"end_ms"`
	SpeakerName string `json:"speaker_name"`
	Text        string `json:"text"`
}

// NewMeetingsSink constructs a MeetingsSink targeting the given FDBase API base URL.
func NewMeetingsSink(cfg MeetingsSinkConfig) (*MeetingsSink, error) {
	base, host, err := normalizeAPIBaseURL(cfg.APIBaseURL)
	if err != nil {
		return nil, fmt.Errorf("meetings sink api_base_url: %w", err)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		internals := append([]string{host}, cfg.AllowInternalHosts...)
		hc = security.NewSafeHTTPClient(nil, internals)
	}
	return &MeetingsSink{
		apiBase:    base,
		httpClient: hc,
	}, nil
}

// ValidateMeetingsIngest enforces all 3 FDBase Meetings Center hard validations before any network call:
//  1. source MUST be "tencent_meeting", "im_import", or "upload" (defaults to "tencent_meeting" for
//     non-file Tencent Meeting channels and "upload" for file_import).
//  2. consent_ack MUST be true, consent_mode MUST be valid (and never "none" for audio capture),
//     and retention_policy MUST be one of keep | burn_24h | burn_7d.
//  3. enable_cross_meeting_voiceprint is hard-locked to false (PIPL redline).
func ValidateMeetingsIngest(payload *normalizer.CanonicalMeetingPayload, opts MeetingsIngestOptions) (string, error) {
	if payload == nil {
		return "", errors.New("meeting payload is required")
	}

	source := strings.TrimSpace(opts.Source)
	if source == "" {
		if payload.SourceChannel == normalizer.ChannelFileImport {
			source = MeetingSourceUpload
		} else {
			source = MeetingSourceTencentMeeting
		}
	}
	switch source {
	case MeetingSourceTencentMeeting, MeetingSourceIMImport, MeetingSourceUpload:
	default:
		return "", fmt.Errorf("invalid meetings source %q: must be %q, %q, or %q", source, MeetingSourceTencentMeeting, MeetingSourceIMImport, MeetingSourceUpload)
	}

	isAudio := opts.IsAudioCapture || payload.SourceChannel == normalizer.ChannelDesktopDualTrack || opts.Audio != nil
	if !payload.ConsentMeta.ConsentAck {
		return "", errors.New("consent_ack must be true before ingesting into Meetings Center")
	}
	switch payload.ConsentMeta.ConsentMode {
	case normalizer.ConsentModeExplicitBanner, normalizer.ConsentModeAnnouncedNotice, normalizer.ConsentModeLocalPrivate:
	case normalizer.ConsentModeNone:
		if isAudio {
			return "", errors.New("consent_mode \"none\" is forbidden for audio capture")
		}
	default:
		return "", fmt.Errorf("invalid consent_mode %q: must be explicit_banner, announced_notice, local_private, or none", payload.ConsentMeta.ConsentMode)
	}

	switch payload.ConsentMeta.RetentionPolicy {
	case normalizer.RetentionKeep, normalizer.RetentionBurn24h, normalizer.RetentionBurn7d:
	default:
		return "", fmt.Errorf("invalid retention_policy %q: must be keep, burn_24h, or burn_7d", payload.ConsentMeta.RetentionPolicy)
	}

	for i, att := range opts.Attachments {
		if len(att.Data) == 0 {
			return "", fmt.Errorf("attachment[%d] %q is empty", i, att.Filename)
		}
		if int64(len(att.Data)) > MaxMeetingAttachmentBytes {
			return "", fmt.Errorf("attachment[%d] %q exceeds 32 MiB limit (%d bytes)", i, att.Filename, len(att.Data))
		}
	}
	if opts.Audio != nil {
		if len(opts.Audio.Data) == 0 {
			return "", errors.New("audio upload is empty")
		}
		if int64(len(opts.Audio.Data)) > MaxMeetingAudioBytes {
			return "", fmt.Errorf("audio upload %q exceeds 64 MiB limit (%d bytes)", opts.Audio.Filename, len(opts.Audio.Data))
		}
	}

	return source, nil
}

// Ingest writes a CanonicalMeetingPayload to FDBase Meetings Center via
// POST {apiBase}/api/v1/spaces/{slug}/meetings (format="json"), plus optional follow-up
// audio, attachment, and enhancement calls.
func (s *MeetingsSink) Ingest(ctx context.Context, payload *normalizer.CanonicalMeetingPayload, opts MeetingsIngestOptions) (*MeetingsIngestResult, error) {
	if !opts.Enabled {
		return &MeetingsIngestResult{Skipped: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, errors.New("meetings sink is nil")
	}

	source, err := ValidateMeetingsIngest(payload, opts)
	if err != nil {
		return nil, err
	}

	space := strings.TrimSpace(opts.SpaceSlug)
	if space == "" {
		space = strings.TrimSpace(payload.SpaceSlug)
	}
	if space == "" {
		return nil, errors.New("space_slug is required for Meetings Center sink")
	}
	pat := strings.TrimSpace(opts.FDBasePAT)
	if pat == "" {
		return nil, errors.New("fdbase_pat is required for Meetings Center sink")
	}

	title := strings.TrimSpace(normalizer.SanitizeUntrustedText(payload.Title))
	if title == "" {
		title = "Untitled Tencent Meeting"
	}

	transcriptRaw, err := encodeTranscriptJSON(title, payload)
	if err != nil {
		return nil, fmt.Errorf("encode transcript_raw json: %w", err)
	}

	templateKey := strings.TrimSpace(opts.TemplateKey)
	if templateKey == "" {
		templateKey = "general"
	}

	reqPayload := createMeetingRequest{
		Title:                        title,
		Source:                       source,
		TranscriptMDPath:             sanitizeRelPath(opts.TranscriptMDPath),
		TranscriptRaw:                transcriptRaw,
		Format:                       "json",
		UserNotesMD:                  buildUserNotesMD(payload),
		TemplateKey:                  templateKey,
		ProjectID:                    strings.TrimSpace(opts.ProjectID),
		ConsentMode:                  payload.ConsentMeta.ConsentMode,
		ConsentAck:                   true,
		RetentionPolicy:              payload.ConsentMeta.RetentionPolicy,
		DurationSec:                  int(payload.DurationMS / 1000),
		EnableCrossMeetingVoiceprint: false, // Hard-locked PIPL redline.
	}

	body, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, fmt.Errorf("marshal create meeting request: %w", err)
	}

	endpoint := fmt.Sprintf("%s/api/v1/spaces/%s/meetings", s.apiBase, url.PathEscape(space))
	var created MeetingResponse
	if err := s.doJSON(ctx, http.MethodPost, endpoint, pat, body, &created); err != nil {
		if source == MeetingSourceTencentMeeting && isUnsupportedTencentMeetingSourceErr(err) {
			reqPayload.Source = MeetingSourceIMImport
			fallbackBody, mErr := json.Marshal(reqPayload)
			if mErr != nil {
				return nil, fmt.Errorf("marshal fallback create meeting request: %w", mErr)
			}
			if fbErr := s.doJSON(ctx, http.MethodPost, endpoint, pat, fallbackBody, &created); fbErr != nil {
				return nil, fbErr
			}
		} else {
			return nil, err
		}
	}

	res := &MeetingsIngestResult{
		Skipped: false,
		Meeting: &created,
	}

	// Optional follow-up: upload slimmed audio (<= 64 MiB).
	if opts.Audio != nil && strings.TrimSpace(created.ID) != "" {
		if _, err := s.UploadAudio(ctx, created.ID, pat, *opts.Audio); err != nil {
			return res, err
		}
		res.AudioSynced = true
	}

	// Optional follow-up: upload attachments (<= 32 MiB each).
	if len(opts.Attachments) > 0 && strings.TrimSpace(created.ID) != "" {
		res.Attachments = make([]MeetingAttachmentResponse, 0, len(opts.Attachments))
		for _, att := range opts.Attachments {
			uploaded, err := s.UploadAttachment(ctx, created.ID, pat, att)
			if err != nil {
				return res, err
			}
			if uploaded != nil {
				res.Attachments = append(res.Attachments, *uploaded)
			}
		}
	}

	// Optional follow-up: run structured template enhancement.
	if opts.AutoEnhance && strings.TrimSpace(created.ID) != "" {
		includeAtt := len(res.Attachments) > 0
		if _, err := s.EnhanceMeeting(ctx, created.ID, pat, EnhanceMeetingRequest{
			TemplateKey:        templateKey,
			IncludeAttachments: &includeAtt,
		}); err != nil {
			return res, err
		}
		res.Enhanced = true
	}

	return res, nil
}

// EnhanceMeeting invokes POST {apiBase}/api/v1/meetings/{id}/enhance.
func (s *MeetingsSink) EnhanceMeeting(ctx context.Context, meetingID, fdbasePAT string, req EnhanceMeetingRequest) (*MeetingResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(meetingID)
	if id == "" {
		return nil, errors.New("meeting_id is required")
	}
	pat := strings.TrimSpace(fdbasePAT)
	if pat == "" {
		return nil, errors.New("fdbase_pat is required")
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal enhance request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/api/v1/meetings/%s/enhance", s.apiBase, url.PathEscape(id))
	var out MeetingResponse
	if err := s.doJSON(ctx, http.MethodPost, endpoint, pat, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UploadAttachment uploads an attachment (<= 32 MiB) via multipart/form-data to
// POST {apiBase}/api/v1/meetings/{id}/attachments.
func (s *MeetingsSink) UploadAttachment(ctx context.Context, meetingID, fdbasePAT string, att MeetingAttachmentUpload) (*MeetingAttachmentResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(meetingID)
	if id == "" {
		return nil, errors.New("meeting_id is required")
	}
	pat := strings.TrimSpace(fdbasePAT)
	if pat == "" {
		return nil, errors.New("fdbase_pat is required")
	}
	if len(att.Data) == 0 {
		return nil, errors.New("attachment data is empty")
	}
	if int64(len(att.Data)) > MaxMeetingAttachmentBytes {
		return nil, fmt.Errorf("attachment %q exceeds 32 MiB limit (%d bytes)", att.Filename, len(att.Data))
	}

	filename := sanitizeAttachmentFilename(att.Filename, "attachment", 0)
	mimeType := strings.TrimSpace(att.MIMEType)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	fields := map[string]string{
		"filename":  filename,
		"mime_type": mimeType,
	}
	if kind := strings.TrimSpace(att.Kind); kind != "" {
		fields["kind"] = kind
	}

	endpoint := fmt.Sprintf("%s/api/v1/meetings/%s/attachments", s.apiBase, url.PathEscape(id))
	var out MeetingAttachmentResponse
	if err := s.doMultipart(ctx, endpoint, pat, filename, mimeType, att.Data, fields, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UploadAudio uploads slimmed audio (<= 64 MiB) via multipart/form-data to
// POST {apiBase}/api/v1/meetings/{id}/audio.
func (s *MeetingsSink) UploadAudio(ctx context.Context, meetingID, fdbasePAT string, audio MeetingAudioUpload) (*MeetingResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(meetingID)
	if id == "" {
		return nil, errors.New("meeting_id is required")
	}
	pat := strings.TrimSpace(fdbasePAT)
	if pat == "" {
		return nil, errors.New("fdbase_pat is required")
	}
	if len(audio.Data) == 0 {
		return nil, errors.New("audio data is empty")
	}
	if int64(len(audio.Data)) > MaxMeetingAudioBytes {
		return nil, fmt.Errorf("audio %q exceeds 64 MiB limit (%d bytes)", audio.Filename, len(audio.Data))
	}

	filename := sanitizeAttachmentFilename(audio.Filename, "recording", 0)
	mimeType := strings.TrimSpace(audio.MIMEType)
	if mimeType == "" {
		mimeType = "audio/ogg"
	}

	fields := map[string]string{
		"filename":  filename,
		"mime_type": mimeType,
	}
	endpoint := fmt.Sprintf("%s/api/v1/meetings/%s/audio", s.apiBase, url.PathEscape(id))
	var out MeetingResponse
	if err := s.doMultipart(ctx, endpoint, pat, filename, mimeType, audio.Data, fields, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

type meetingsAPIError struct {
	StatusCode int
	Body       string
}

func (e *meetingsAPIError) Error() string {
	return fmt.Sprintf("meetings api HTTP %d: %s", e.StatusCode, e.Body)
}

func isUnsupportedTencentMeetingSourceErr(err error) bool {
	var apiErr *meetingsAPIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		return false
	}
	lower := strings.ToLower(apiErr.Body)
	return strings.Contains(lower, "source") || strings.Contains(lower, MeetingSourceTencentMeeting)
}

func (s *MeetingsSink) doJSON(ctx context.Context, method, endpoint, pat string, body []byte, dst any) error {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New(security.ScrubSecrets(err.Error(), pat))
	}
	req.Header.Set("Authorization", "Bearer "+pat)
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("meetings api request failed: %s", security.ScrubSecrets(err.Error(), pat))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, maxMeetingsErrorBytes))
		return &meetingsAPIError{
			StatusCode: resp.StatusCode,
			Body:       security.ScrubSecrets(strings.TrimSpace(string(rawErr)), pat),
		}
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMeetingsRespBytes))
	if err != nil {
		return fmt.Errorf("read meetings api response: %s", security.ScrubSecrets(err.Error(), pat))
	}
	if dst != nil && len(bytes.TrimSpace(raw)) > 0 {
		if decErr := json.Unmarshal(raw, dst); decErr != nil {
			return fmt.Errorf("decode meetings api response: %s", security.ScrubSecrets(decErr.Error(), pat))
		}
	}
	return nil
}

func (s *MeetingsSink) doMultipart(ctx context.Context, endpoint, pat, filename, mimeType string, data []byte, fields map[string]string, dst any) error {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, escapeQuotes(filename)))
	h.Set("Content-Type", mimeType)
	part, err := mw.CreatePart(h)
	if err != nil {
		return fmt.Errorf("create multipart file part: %w", err)
	}
	if _, err := part.Write(data); err != nil {
		return fmt.Errorf("write multipart file bytes: %w", err)
	}
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			return fmt.Errorf("write multipart field %q: %w", k, err)
		}
	}
	if err := mw.Close(); err != nil {
		return fmt.Errorf("close multipart writer: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
	if err != nil {
		return errors.New(security.ScrubSecrets(err.Error(), pat))
	}
	req.Header.Set("Authorization", "Bearer "+pat)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("meetings multipart request failed: %s", security.ScrubSecrets(err.Error(), pat))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, maxMeetingsErrorBytes))
		return fmt.Errorf("meetings multipart HTTP %d: %s", resp.StatusCode, security.ScrubSecrets(strings.TrimSpace(string(rawErr)), pat))
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMeetingsRespBytes))
	if err != nil {
		return fmt.Errorf("read meetings multipart response: %s", security.ScrubSecrets(err.Error(), pat))
	}
	if dst != nil && len(bytes.TrimSpace(raw)) > 0 {
		if decErr := json.Unmarshal(raw, dst); decErr != nil {
			return fmt.Errorf("decode meetings multipart response: %s", security.ScrubSecrets(decErr.Error(), pat))
		}
	}
	return nil
}

func encodeTranscriptJSON(title string, p *normalizer.CanonicalMeetingPayload) (string, error) {
	segs := make([]meetingsTranscriptSegJSON, 0, len(p.Segments))
	var maxEnd int64
	for _, seg := range p.Segments {
		txt := strings.TrimSpace(normalizer.SanitizeUntrustedText(seg.Text))
		if txt == "" {
			continue
		}
		speaker := strings.TrimSpace(normalizer.SanitizeUntrustedText(seg.SpeakerName))
		if speaker == "" {
			speaker = "Speaker"
		}
		startMS := seg.StartMS
		if startMS < 0 {
			startMS = 0
		}
		endMS := seg.EndMS
		if endMS < startMS {
			endMS = startMS
		}
		if endMS > maxEnd {
			maxEnd = endMS
		}
		segs = append(segs, meetingsTranscriptSegJSON{
			StartMS:     startMS,
			EndMS:       endMS,
			SpeakerName: speaker,
			Text:        txt,
		})
	}
	durMS := p.DurationMS
	if durMS <= 0 {
		durMS = maxEnd
	}
	raw, err := json.Marshal(meetingsTranscriptJSON{
		Title:      title,
		DurationMS: durMS,
		Segments:   segs,
	})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func buildUserNotesMD(p *normalizer.CanonicalMeetingPayload) string {
	var metaParts []string
	metaParts = append(metaParts, "source: tencent_meeting")
	if ch := strings.TrimSpace(normalizer.SanitizeUntrustedText(p.SourceChannel)); ch != "" {
		metaParts = append(metaParts, "channel: "+sanitizeCommentValue(ch))
	}
	metaParts = append(metaParts, fmt.Sprintf("quality: %s(%d)", p.QualityRank.String(), p.QualityRank))
	if dk := strings.TrimSpace(normalizer.SanitizeUntrustedText(p.DedupeKey)); dk != "" {
		metaParts = append(metaParts, "dedupe_key: "+sanitizeCommentValue(dk))
	}
	if rf := strings.TrimSpace(normalizer.SanitizeUntrustedText(p.ExternalIDs.RecordFileID)); rf != "" {
		metaParts = append(metaParts, "record_file_id: "+sanitizeCommentValue(rf))
	}
	if sh := strings.TrimSpace(normalizer.SanitizeUntrustedText(p.ExternalIDs.SharingID)); sh != "" {
		metaParts = append(metaParts, "sharing_id: "+sanitizeCommentValue(sh))
	}
	if mc := strings.TrimSpace(normalizer.SanitizeUntrustedText(p.ExternalIDs.MeetingCode)); mc != "" {
		metaParts = append(metaParts, "meeting_code: "+sanitizeCommentValue(mc))
	}

	var b strings.Builder
	b.WriteString("<!-- " + strings.Join(metaParts, " | ") + " -->\n")

	if p.AISummary != nil {
		hasContent := strings.TrimSpace(p.AISummary.Overview) != "" ||
			len(p.AISummary.Keywords) > 0 ||
			len(p.AISummary.SpeakerSummaries) > 0 ||
			len(p.AISummary.ActionItems) > 0
		if hasContent {
			b.WriteString("\n## AI 智能纪要\n\n")
			if ov := strings.TrimSpace(normalizer.SanitizeUntrustedText(p.AISummary.Overview)); ov != "" {
				b.WriteString(ov + "\n\n")
			}
			if len(p.AISummary.Keywords) > 0 {
				kws := make([]string, 0, len(p.AISummary.Keywords))
				for _, kw := range p.AISummary.Keywords {
					if k := strings.TrimSpace(normalizer.SanitizeUntrustedText(kw)); k != "" {
						kws = append(kws, "`"+strings.ReplaceAll(k, "`", "'")+"`")
					}
				}
				if len(kws) > 0 {
					b.WriteString("**关键词**: " + strings.Join(kws, ", ") + "\n\n")
				}
			}
			if len(p.AISummary.SpeakerSummaries) > 0 {
				b.WriteString("### 发言人要点\n\n")
				for _, ss := range p.AISummary.SpeakerSummaries {
					sp := strings.TrimSpace(normalizer.SanitizeUntrustedText(ss.SpeakerName))
					sm := strings.TrimSpace(normalizer.SanitizeUntrustedText(ss.Summary))
					if sm != "" {
						b.WriteString(fmt.Sprintf("- **%s**: %s\n", sp, sm))
					}
				}
				b.WriteString("\n")
			}
			if len(p.AISummary.ActionItems) > 0 {
				b.WriteString("### 待办事项\n\n")
				for _, item := range p.AISummary.ActionItems {
					t := strings.TrimSpace(normalizer.SanitizeUntrustedText(item.Title))
					if t == "" {
						continue
					}
					line := "- [ ] " + t
					if a := strings.TrimSpace(normalizer.SanitizeUntrustedText(item.Assignee)); a != "" {
						line += " (@" + a + ")"
					}
					if d := strings.TrimSpace(normalizer.SanitizeUntrustedText(item.DueDate)); d != "" {
						line += " — " + d
					}
					b.WriteString(line + "\n")
				}
				b.WriteString("\n")
			}
		}
	}

	if notes := strings.TrimSpace(normalizer.SanitizeUntrustedText(p.UserNotes)); notes != "" {
		b.WriteString("\n## 用户笔记\n\n")
		b.WriteString(notes + "\n")
	}

	return strings.TrimRight(b.String(), "\n") + "\n"
}

func sanitizeCommentValue(s string) string {
	s = strings.ReplaceAll(s, "-->", "")
	s = strings.ReplaceAll(s, "<!--", "")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func escapeQuotes(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
}
