package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxControlPlaneRespBytes = 4 << 20

// CreateCaptureSessionRequest matches ADR-0011 Step 2 POST /api/v1/meetings/capture-sessions.
type CreateCaptureSessionRequest struct {
	SpaceID       string         `json:"space_id,omitempty"`
	SpaceSlug     string         `json:"space_slug,omitempty"`
	DeviceID      string         `json:"device_id,omitempty"`
	SourceType    string         `json:"source_type"`
	ChannelLayout string         `json:"channel_layout,omitempty"`
	StartedAt     string         `json:"started_at,omitempty"`
	QualityScore  float64        `json:"quality_score,omitempty"`
	Title         string         `json:"title,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

// CaptureSessionResponse matches ADR-0011 Step 2 flat Huma JSON response.
type CaptureSessionResponse struct {
	ID               string         `json:"id"`
	OrgID            string         `json:"org_id,omitempty"`
	SpaceID          string         `json:"space_id,omitempty"`
	SpaceSlug        string         `json:"space_slug,omitempty"`
	UserID           string         `json:"user_id,omitempty"`
	DeviceID         string         `json:"device_id,omitempty"`
	SourceType       string         `json:"source_type,omitempty"`
	ChannelLayout    string         `json:"channel_layout,omitempty"`
	StartedAt        string         `json:"started_at,omitempty"`
	EndedAt          string         `json:"ended_at,omitempty"`
	Status           string         `json:"status,omitempty"`
	MeetingID        string         `json:"meeting_id,omitempty"`
	DedupGroupID     string         `json:"dedup_group_id,omitempty"`
	PrimarySessionID string         `json:"primary_session_id,omitempty"`
	IsPrimary        bool           `json:"is_primary,omitempty"`
	QualityScore     float64        `json:"quality_score,omitempty"`
	Metadata         map[string]any `json:"metadata,omitempty"`
	CreatedAt        string         `json:"created_at,omitempty"`
	UpdatedAt        string         `json:"updated_at,omitempty"`
}

// AppendSegmentRequest matches ADR-0011 Step 2 POST /api/v1/meetings/capture-sessions/{id}/segments.
type AppendSegmentRequest struct {
	SeqNo            int            `json:"seq_no"`
	StartMS          int64          `json:"start_ms"`
	EndMS            int64          `json:"end_ms"`
	SHA256           string         `json:"sha256"`
	AudioFingerprint string         `json:"audio_fingerprint,omitempty"`
	VFSFileID        string         `json:"vfs_file_id,omitempty"`
	DurationMS       int64          `json:"duration_ms,omitempty"`
	SizeBytes        int64          `json:"size_bytes,omitempty"`
	TranscriptText   string         `json:"transcript_text,omitempty"`
	Speaker          string         `json:"speaker,omitempty"`
	Metadata         map[string]any `json:"metadata,omitempty"`
}

// AudioSegmentResponse matches ADR-0011 Step 2 flat Huma JSON response.
type AudioSegmentResponse struct {
	ID                   string `json:"id"`
	SessionID            string `json:"session_id,omitempty"`
	OrgID                string `json:"org_id,omitempty"`
	SeqNo                int    `json:"seq_no"`
	StartMS              int64  `json:"start_ms"`
	EndMS                int64  `json:"end_ms"`
	SHA256               string `json:"sha256"`
	AudioFingerprint     string `json:"audio_fingerprint,omitempty"`
	VFSFileID            string `json:"vfs_file_id,omitempty"`
	DurationMS           int64  `json:"duration_ms,omitempty"`
	SizeBytes            int64  `json:"size_bytes,omitempty"`
	DedupStatus          string `json:"dedup_status,omitempty"`
	DuplicateOfSegmentID string `json:"duplicate_of_segment_id,omitempty"`
	IsDuplicate          bool   `json:"is_duplicate,omitempty"`
	CreatedAt            string `json:"created_at,omitempty"`
}

// FinalizeCaptureSessionRequest matches ADR-0011 Step 2 POST /api/v1/meetings/capture-sessions/{id}/finalize.
type FinalizeCaptureSessionRequest struct {
	EndedAt          string         `json:"ended_at,omitempty"`
	AudioFingerprint string         `json:"audio_fingerprint,omitempty"`
	QualityScore     float64        `json:"quality_score,omitempty"`
	TotalSegments    int            `json:"total_segments,omitempty"`
	TotalDurationMS  int64          `json:"total_duration_ms,omitempty"`
	Title            string         `json:"title,omitempty"`
	Summary          string         `json:"summary,omitempty"`
	TranscriptRaw    string         `json:"transcript_raw,omitempty"`
	AutoTranscribe   *bool          `json:"auto_transcribe,omitempty"`
	Metadata         map[string]any `json:"metadata,omitempty"`
}

// FinalizeCaptureSessionResponse matches ADR-0011 Step 2 flat Huma JSON response.
type FinalizeCaptureSessionResponse struct {
	CaptureSessionResponse
	TranscriptionEnqueued bool     `json:"transcription_enqueued,omitempty"`
	DedupDecision         string   `json:"dedup_decision,omitempty"`
	FingerprintSimilarity float64  `json:"fingerprint_similarity,omitempty"`
	MergedSessionIDs      []string `json:"merged_session_ids,omitempty"`
}

// ControlPlaneClient abstracts Step 2 FDBase capture-sessions API delivery.
type ControlPlaneClient interface {
	CreateCaptureSession(ctx context.Context, req CreateCaptureSessionRequest) (*CaptureSessionResponse, error)
	AppendSegment(ctx context.Context, sessionID string, req AppendSegmentRequest) (*AudioSegmentResponse, error)
	FinalizeCaptureSession(ctx context.Context, sessionID string, req FinalizeCaptureSessionRequest) (*FinalizeCaptureSessionResponse, error)
}

// HTTPControlPlaneClient delivers normalized sessions and segments to FDBase over an SSRF-hardened HTTP client.
type HTTPControlPlaneClient struct {
	baseURL string
	token   string
	policy  SSRFPolicy
	client  *http.Client
}

// NewHTTPControlPlaneClient builds an SSRF-hardened Step 2 control plane client.
func NewHTTPControlPlaneClient(baseURL, apiToken string, allowedDomains []string, allowTestLoopback bool, timeout time.Duration) (*HTTPControlPlaneClient, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return nil, fmt.Errorf("%w: control_plane_base_url is required", ErrSSRFBlocked)
	}
	policy := SSRFPolicy{
		AllowedDomains:      allowedDomains,
		TrustedControlPlane: trimmed,
		AllowTestLoopback:   allowTestLoopback,
	}
	if err := policy.ValidateOutboundURL(trimmed); err != nil {
		return nil, err
	}
	return &HTTPControlPlaneClient{
		baseURL: trimmed,
		token:   strings.TrimSpace(apiToken),
		policy:  policy,
		client:  NewSSRFSafeHTTPClient(policy, timeout),
	}, nil
}

// CreateCaptureSession calls POST /api/v1/meetings/capture-sessions.
func (c *HTTPControlPlaneClient) CreateCaptureSession(ctx context.Context, req CreateCaptureSessionRequest) (*CaptureSessionResponse, error) {
	var out CaptureSessionResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/meetings/capture-sessions", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AppendSegment calls POST /api/v1/meetings/capture-sessions/{id}/segments.
func (c *HTTPControlPlaneClient) AppendSegment(ctx context.Context, sessionID string, req AppendSegmentRequest) (*AudioSegmentResponse, error) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || strings.Contains(sid, "/") || strings.Contains(sid, "..") {
		return nil, fmt.Errorf("invalid capture session id %q", sessionID)
	}
	path := fmt.Sprintf("/api/v1/meetings/capture-sessions/%s/segments", url.PathEscape(sid))
	var out AudioSegmentResponse
	if err := c.doJSON(ctx, http.MethodPost, path, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// FinalizeCaptureSession calls POST /api/v1/meetings/capture-sessions/{id}/finalize.
func (c *HTTPControlPlaneClient) FinalizeCaptureSession(ctx context.Context, sessionID string, req FinalizeCaptureSessionRequest) (*FinalizeCaptureSessionResponse, error) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || strings.Contains(sid, "/") || strings.Contains(sid, "..") {
		return nil, fmt.Errorf("invalid capture session id %q", sessionID)
	}
	path := fmt.Sprintf("/api/v1/meetings/capture-sessions/%s/finalize", url.PathEscape(sid))
	var out FinalizeCaptureSessionResponse
	if err := c.doJSON(ctx, http.MethodPost, path, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *HTTPControlPlaneClient) doJSON(ctx context.Context, method, path string, body any, dst any) error {
	target := c.baseURL + path
	if err := c.policy.ValidateOutboundURL(target); err != nil {
		return err
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal control plane request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("build control plane request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("User-Agent", "fdbase-ext-webhook-ingest/"+Version)
	if c.token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.token)
		httpReq.Header.Set("X-FDBase-Plugin-Token", c.token)
	}

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("control plane %s %s failed: %s", method, path, ScrubSecrets(err.Error(), c.token))
	}
	defer resp.Body.Close()

	respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxControlPlaneRespBytes+1))
	if readErr != nil {
		return fmt.Errorf("read control plane response: %s", ScrubSecrets(readErr.Error(), c.token))
	}
	if len(respBytes) > maxControlPlaneRespBytes {
		return fmt.Errorf("control plane response exceeded %d bytes", maxControlPlaneRespBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(ScrubSecrets(string(respBytes), c.token))
		if len(msg) > 256 {
			msg = msg[:256]
		}
		return fmt.Errorf("control plane %s %s returned HTTP %d: %s", method, path, resp.StatusCode, msg)
	}
	if dst != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, dst); err != nil {
			return fmt.Errorf("decode control plane response: %w", err)
		}
	}
	return nil
}
