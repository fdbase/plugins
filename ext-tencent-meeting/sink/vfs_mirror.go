package sink

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
	"github.com/fdbase/plugins/ext-tencent-meeting/security"
)

const (
	maxVFSResponseBytes = 2 << 20
	maxVFSErrorBytes    = 8 << 10
	maxSlugRunes        = 64
)

// ErrVFSConflict is returned when PUT /api/v1/spaces/{slug}/file rejects a stale expected_sha256 (HTTP 409).
var ErrVFSConflict = errors.New("vfs optimistic concurrency conflict (HTTP 409)")

// VFSMirrorConfig configures Sink A2 (Space VFS Markdown mirror).
type VFSMirrorConfig struct {
	APIBaseURL         string
	HTTPClient         *http.Client
	AllowInternalHosts []string
}

// VFSMirror writes normalized meeting Markdown into a FDBase Space VFS via
// PUT {apiBase}/api/v1/spaces/{slug}/file to trigger Living KB P1 Gardener + RAG indexing.
type VFSMirror struct {
	apiBase    string
	httpClient *http.Client
}

// VFSMirrorOptions controls a single VFS Markdown mirror write.
type VFSMirrorOptions struct {
	Enabled         bool
	SpaceSlug       string
	FDBasePAT       string
	RelPath         string // Optional override to preserve existing path on upgrades.
	ExpectedSHA256  string // Optimistic concurrency token from previous mirror write.
	RetryOnConflict bool   // On HTTP 409, fetch latest SHA256 once and retry monotonic upgrade write.
}

// VFSMirrorResult captures the outcome of a VFS Markdown mirror operation.
type VFSMirrorResult struct {
	Skipped   bool      `json:"skipped"`
	RelPath   string    `json:"rel_path"`
	SHA256    string    `json:"sha256"`
	SizeBytes int64     `json:"size_bytes"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

type vfsWriteFileRequest struct {
	Path           string `json:"path"`
	Content        string `json:"content"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
}

type vfsFileEntryResponse struct {
	Name      string    `json:"name"`
	RelPath   string    `json:"rel_path"`
	IsDir     bool      `json:"is_dir"`
	SizeBytes int64     `json:"size_bytes"`
	MimeType  string    `json:"mime_type"`
	SHA256    string    `json:"sha256"`
	UpdatedAt time.Time `json:"updated_at"`
}

// NewVFSMirror constructs a VFSMirror targeting the given FDBase API base URL.
func NewVFSMirror(cfg VFSMirrorConfig) (*VFSMirror, error) {
	base, host, err := normalizeAPIBaseURL(cfg.APIBaseURL)
	if err != nil {
		return nil, fmt.Errorf("vfs mirror api_base_url: %w", err)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		internals := append([]string{host}, cfg.AllowInternalHosts...)
		hc = security.NewSafeHTTPClient(nil, internals)
	}
	return &VFSMirror{
		apiBase:    base,
		httpClient: hc,
	}, nil
}

// BuildVFSPath computes the deterministic Space VFS path:
// meetings/tencent/YYYY-MM/<YYYYMMDD>-<slug>.md
func BuildVFSPath(p *normalizer.CanonicalMeetingPayload) string {
	ts := time.Now().UTC()
	title := ""
	fallbackID := ""
	if p != nil {
		if !p.StartedAt.IsZero() {
			ts = p.StartedAt.UTC()
		}
		title = p.Title
		switch {
		case strings.TrimSpace(p.ExternalIDs.RecordFileID) != "":
			fallbackID = p.ExternalIDs.RecordFileID
		case strings.TrimSpace(p.ExternalIDs.SharingID) != "":
			fallbackID = p.ExternalIDs.SharingID
		case strings.TrimSpace(p.ExternalIDs.MeetingCode) != "":
			fallbackID = p.ExternalIDs.MeetingCode
		case strings.TrimSpace(p.DedupeKey) != "":
			fallbackID = p.DedupeKey
		}
	}

	slug := slugifyVFSFilename(title)
	if slug == "" {
		slug = slugifyVFSFilename(fallbackID)
	}
	if slug == "" {
		slug = "meeting"
	}

	yearMonth := ts.Format("2006-01")
	dayStamp := ts.Format("20060102")
	return fmt.Sprintf("meetings/tencent/%s/%s-%s.md", yearMonth, dayStamp, slug)
}

// Mirror writes normalized Markdown (YAML frontmatter + untrusted transcript fence) via
// PUT {apiBase}/api/v1/spaces/{slug}/file when opts.Enabled is true.
func (m *VFSMirror) Mirror(ctx context.Context, payload *normalizer.CanonicalMeetingPayload, opts VFSMirrorOptions) (*VFSMirrorResult, error) {
	if !opts.Enabled {
		return &VFSMirrorResult{Skipped: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("vfs mirror is nil")
	}
	if payload == nil {
		return nil, errors.New("meeting payload is required")
	}
	space := strings.TrimSpace(opts.SpaceSlug)
	if space == "" {
		space = strings.TrimSpace(payload.SpaceSlug)
	}
	if space == "" {
		return nil, errors.New("space_slug is required for VFS mirror")
	}
	pat := strings.TrimSpace(opts.FDBasePAT)
	if pat == "" {
		return nil, errors.New("fdbase_pat is required for VFS mirror")
	}

	relPath := sanitizeRelPath(opts.RelPath)
	if relPath == "" {
		relPath = BuildVFSPath(payload)
	}
	content := normalizer.RenderMarkdown(payload)
	expectedSHA := strings.TrimSpace(opts.ExpectedSHA256)

	res, err := m.putFile(ctx, space, pat, relPath, content, expectedSHA)
	if err != nil && errors.Is(err, ErrVFSConflict) && opts.RetryOnConflict {
		latestSHA, fetchErr := m.fetchCurrentSHA256(ctx, space, pat, relPath)
		if fetchErr != nil {
			return nil, fmt.Errorf("vfs conflict recovery failed: %s", security.ScrubSecrets(fetchErr.Error(), pat))
		}
		res, err = m.putFile(ctx, space, pat, relPath, content, latestSHA)
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (m *VFSMirror) putFile(ctx context.Context, spaceSlug, pat, relPath, content, expectedSHA string) (*VFSMirrorResult, error) {
	reqBody, err := json.Marshal(vfsWriteFileRequest{
		Path:           relPath,
		Content:        content,
		ExpectedSHA256: expectedSHA,
	})
	if err != nil {
		return nil, fmt.Errorf("encode vfs write request: %w", err)
	}

	endpoint := fmt.Sprintf("%s/api/v1/spaces/%s/file", m.apiBase, url.PathEscape(spaceSlug))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil, errors.New(security.ScrubSecrets(err.Error(), pat))
	}
	req.Header.Set("Authorization", "Bearer "+pat)
	req.Header.Set("Content-Type", "application/json")
	if expectedSHA != "" {
		req.Header.Set("If-Match", expectedSHA)
	}

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vfs put file failed: %s", security.ScrubSecrets(err.Error(), pat))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, maxVFSErrorBytes))
		return nil, fmt.Errorf("%w: %s", ErrVFSConflict, security.ScrubSecrets(strings.TrimSpace(string(rawErr)), pat))
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, maxVFSErrorBytes))
		return nil, fmt.Errorf("vfs put file HTTP %d: %s", resp.StatusCode, security.ScrubSecrets(strings.TrimSpace(string(rawErr)), pat))
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxVFSResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read vfs response: %s", security.ScrubSecrets(err.Error(), pat))
	}

	var entry vfsFileEntryResponse
	if len(bytes.TrimSpace(raw)) > 0 {
		if decErr := json.Unmarshal(raw, &entry); decErr != nil {
			return nil, fmt.Errorf("decode vfs response: %s", security.ScrubSecrets(decErr.Error(), pat))
		}
	}

	outPath := strings.TrimSpace(entry.RelPath)
	if outPath == "" {
		outPath = relPath
	}
	outSHA := strings.TrimSpace(entry.SHA256)
	if outSHA == "" {
		sum := sha256.Sum256([]byte(content))
		outSHA = hex.EncodeToString(sum[:])
	}
	sizeBytes := entry.SizeBytes
	if sizeBytes == 0 {
		sizeBytes = int64(len(content))
	}

	return &VFSMirrorResult{
		Skipped:   false,
		RelPath:   outPath,
		SHA256:    outSHA,
		SizeBytes: sizeBytes,
		UpdatedAt: entry.UpdatedAt,
	}, nil
}

func (m *VFSMirror) fetchCurrentSHA256(ctx context.Context, spaceSlug, pat, relPath string) (string, error) {
	endpoint := fmt.Sprintf("%s/api/v1/spaces/%s/file?path=%s", m.apiBase, url.PathEscape(spaceSlug), url.QueryEscape(relPath))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", errors.New(security.ScrubSecrets(err.Error(), pat))
	}
	req.Header.Set("Authorization", "Bearer "+pat)

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return "", errors.New(security.ScrubSecrets(err.Error(), pat))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, maxVFSErrorBytes))
		return "", fmt.Errorf("vfs get file HTTP %d: %s", resp.StatusCode, security.ScrubSecrets(strings.TrimSpace(string(rawErr)), pat))
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxVFSResponseBytes))
	if err != nil {
		return "", errors.New(security.ScrubSecrets(err.Error(), pat))
	}

	var fileResp struct {
		SHA256  string `json:"sha256"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &fileResp); err != nil {
		return "", errors.New(security.ScrubSecrets(err.Error(), pat))
	}
	if sha := strings.TrimSpace(fileResp.SHA256); sha != "" {
		return sha, nil
	}
	sum := sha256.Sum256([]byte(fileResp.Content))
	return hex.EncodeToString(sum[:]), nil
}

func slugifyVFSFilename(raw string) string {
	cleaned := strings.TrimSpace(normalizer.SanitizeUntrustedText(raw))
	if cleaned == "" {
		return ""
	}
	var b strings.Builder
	prevDash := false
	runeCount := 0
	for _, r := range cleaned {
		if runeCount >= maxSlugRunes {
			break
		}
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
			prevDash = false
			runeCount++
		case r == '-' || r == '_' || unicode.IsSpace(r):
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
				runeCount++
			}
		default:
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
				runeCount++
			}
		}
	}
	out := strings.Trim(b.String(), "-_.")
	out = strings.ReplaceAll(out, "..", "-")
	return out
}

// normalizeAPIBaseURL validates and normalizes FDBase internal/public API base URLs,
// while explicitly blocking cloud metadata endpoints (169.254.0.0/16, metadata.google.internal, etc.).
func normalizeAPIBaseURL(raw string) (string, string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", "", errors.New("api_base_url is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Hostname()) == "" {
		return "", "", fmt.Errorf("invalid api_base_url %q", raw)
	}
	if u.User != nil {
		return "", "", errors.New("api_base_url must not embed credentials")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "metadata.google.internal" || host == "metadata.goog" || host == "instance-data" {
		return "", "", fmt.Errorf("forbidden metadata host %q", host)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		unmapped := ip.Unmap()
		if unmapped.IsLinkLocalUnicast() || unmapped.IsLinkLocalMulticast() || unmapped.IsUnspecified() {
			return "", "", fmt.Errorf("forbidden link-local/metadata IP %q", host)
		}
		if unmapped == netip.MustParseAddr("fd00:ec2::254") {
			return "", "", fmt.Errorf("forbidden cloud metadata IP %q", host)
		}
	}
	return trimmed, host, nil
}
