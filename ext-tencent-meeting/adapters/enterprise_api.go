package adapters

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
	"github.com/fdbase/plugins/ext-tencent-meeting/security"
)

const (
	// DefaultEnterpriseBaseURL is the official Tencent Meeting OpenAPI base URL.
	DefaultEnterpriseBaseURL = "https://api.meeting.qq.com"

	// MaxRecordQueryWindow enforces <= 30-day window slicing (below the 31-day hard API cap).
	MaxRecordQueryWindow = 30 * 24 * time.Hour

	// DefaultCorpMeetingsQPM guards /v1/corp/meetings (~10 QPM upstream limit).
	DefaultCorpMeetingsQPM = 10

	// EnterpriseAddressTTL is the 6-hour lifetime of signed download/audio URLs.
	EnterpriseAddressTTL = 6 * time.Hour

	maxEnterpriseResponseBytes = 16 << 20 // 16 MiB
)

var (
	// ErrEnterpriseRateLimited is returned when /v1/corp/meetings rate limit is exceeded
	// and non-blocking mode or context cancellation prevents waiting.
	ErrEnterpriseRateLimited = errors.New("enterprise api /v1/corp/meetings rate limit exceeded")

	// ErrEnterpriseAPIStatus represents a non-2xx API response with scrubbed details.
	ErrEnterpriseAPIStatus = errors.New("enterprise api returned error status")
)

// EnterpriseConfig configures the Mode 1 Tencent Meeting Enterprise OpenAPI client.
type EnterpriseConfig struct {
	BaseURL              string
	AppID                string
	SdkID                string
	SecretID             string
	SecretKey            string
	STSToken             string
	AllowedDomains       []string
	AllowInternalHosts   []string
	HTTPClient           *http.Client
	CorpMeetingsQPM      int
	CorpRateWindow       time.Duration // defaults to 1 minute
	NonBlockingRateLimit bool
	NowFunc              func() time.Time
	NonceFunc            func() string
}

// OperatorOptions identifies the acting operator for enterprise OpenAPI calls.
type OperatorOptions struct {
	OperatorID     string
	OperatorIDType int // 1=userid, 2=openid, 4=ms_open_id
	Consent        normalizer.ConsentMeta
}

// ListRecordsOptions controls /v1/records compensation queries.
type ListRecordsOptions struct {
	OperatorID     string
	OperatorIDType int
	MeetingCode    string
	PageSize       int // default 20, max 20 per Tencent Meeting API
}

// TimeWindow represents a sliced time range for /v1/records compensation sync.
type TimeWindow struct {
	Start time.Time
	End   time.Time
}

// EnterpriseRecordSummary represents a cloud recording file returned by /v1/records.
type EnterpriseRecordSummary struct {
	MeetingID       string    `json:"meeting_id"`
	MeetingCode     string    `json:"meeting_code"`
	MeetingRecordID string    `json:"meeting_record_id"`
	RecordFileID    string    `json:"record_file_id"`
	Subject         string    `json:"subject"`
	StartTime       time.Time `json:"start_time"`
	EndTime         time.Time `json:"end_time"`
	DurationMS      int64     `json:"duration_ms"`
	ViewAddress     string    `json:"view_address,omitempty"`
	SharingID       string    `json:"sharing_id,omitempty"`
	FileSize        int64     `json:"file_size,omitempty"`
	State           int       `json:"state,omitempty"`
}

// EnterpriseRecordAddresses holds ephemeral signed URLs returned by /v1/addresses/{record_file_id}.
// Signed DownloadAddress and AudioAddress MUST NEVER be persisted to storage.
type EnterpriseRecordAddresses struct {
	RecordFileID    string    `json:"record_file_id"`
	MeetingID       string    `json:"meeting_id,omitempty"`
	ViewAddress     string    `json:"view_address,omitempty"`
	DownloadAddress string    `json:"download_address,omitempty"`
	AudioAddress    string    `json:"audio_address,omitempty"`
	FetchedAt       time.Time `json:"fetched_at"`
	ExpiresAt       time.Time `json:"expires_at"`
}

// EnterpriseSmartMinutes holds normalized AI summary and chapters from smart minutes APIs.
type EnterpriseSmartMinutes struct {
	RecordFileID string               `json:"record_file_id"`
	AISummary    normalizer.AISummary `json:"ai_summary"`
	Chapters     []normalizer.Chapter `json:"chapters,omitempty"`
	SourceAPI    string               `json:"source_api"` // smart_minutes | legacy_fullsummary
}

// EnterpriseCorpMeeting represents a meeting entry returned by /v1/corp/meetings.
type EnterpriseCorpMeeting struct {
	MeetingID   string    `json:"meeting_id"`
	MeetingCode string    `json:"meeting_code"`
	Subject     string    `json:"subject"`
	StartTime   time.Time `json:"start_time"`
	EndTime     time.Time `json:"end_time"`
	HostUserID  string    `json:"host_user_id,omitempty"`
}

// EnterpriseClient is the Mode 1 Tencent Meeting OpenAPI REST client.
type EnterpriseClient struct {
	cfg        EnterpriseConfig
	httpClient *http.Client
	nowFn      func() time.Time
	nonceFn    func() string
	corpLimit  *slidingRateLimiter
}

// NewEnterpriseClient constructs a hardened Mode 1 OpenAPI client backed by security.NewSafeHTTPClient.
func NewEnterpriseClient(cfg EnterpriseConfig) (*EnterpriseClient, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		cfg.BaseURL = DefaultEnterpriseBaseURL
	}
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")

	domains := cfg.AllowedDomains
	if len(domains) == 0 {
		domains = security.DefaultEgressDomains
	}
	if _, err := security.ValidateOutboundURL(cfg.BaseURL, domains, cfg.AllowInternalHosts); err != nil {
		return nil, fmt.Errorf("invalid enterprise base_url: %w", err)
	}

	client := cfg.HTTPClient
	if client == nil {
		client = security.NewSafeHTTPClient(domains, cfg.AllowInternalHosts)
	}
	nowFn := cfg.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}
	nonceFn := cfg.NonceFunc
	if nonceFn == nil {
		nonceFn = generateEnterpriseNonce
	}
	qpm := cfg.CorpMeetingsQPM
	if qpm <= 0 {
		qpm = DefaultCorpMeetingsQPM
	}
	win := cfg.CorpRateWindow
	if win <= 0 {
		win = time.Minute
	}

	return &EnterpriseClient{
		cfg:        cfg,
		httpClient: client,
		nowFn:      nowFn,
		nonceFn:    nonceFn,
		corpLimit:  newSlidingRateLimiter(qpm, win, nowFn),
	}, nil
}

// SignEnterpriseRequest computes the exact Tencent Meeting AK/SK X-TC-Signature matching
// TencentCloud/wemeet-openapi-sdk-go/wemeet_openapi/core/authenticator.go:
//
//	stringToSign = "<METHOD>\nX-TC-Key=<secretID>&X-TC-Nonce=<nonce>&X-TC-Timestamp=<ts>\n<uri>\n<reqBody>"
//	hexSign      = hex.EncodeToString(HMAC-SHA256(secretKey, stringToSign)) // 64 lowercase hex chars
//	signature    = base64.StdEncoding.EncodeToString([]byte(hexSign))       // 88 chars
//
// For GET requests (and multipart/form-data via SignEnterpriseRequestWithContentType), reqBody is forced to "".
func SignEnterpriseRequest(method, uri, reqBody, secretID, secretKey, nonce, timestamp string) string {
	return SignEnterpriseRequestWithContentType(method, uri, reqBody, "", secretID, secretKey, nonce, timestamp)
}

// SignEnterpriseRequestWithContentType computes X-TC-Signature while also enforcing empty
// request body for GET and multipart/form-data requests.
func SignEnterpriseRequestWithContentType(method, uri, reqBody, contentType, secretID, secretKey, nonce, timestamp string) string {
	upperMethod := strings.ToUpper(strings.TrimSpace(method))
	if upperMethod == http.MethodGet || strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "multipart/form-data") {
		reqBody = ""
	}
	stringToSign := fmt.Sprintf("%s\nX-TC-Key=%s&X-TC-Nonce=%s&X-TC-Timestamp=%s\n%s\n%s",
		upperMethod, secretID, nonce, timestamp, uri, reqBody)
	mac := hmac.New(sha256.New, []byte(secretKey))
	_, _ = mac.Write([]byte(stringToSign))
	hexSign := hex.EncodeToString(mac.Sum(nil))
	return base64.StdEncoding.EncodeToString([]byte(hexSign))
}

func generateEnterpriseNonce() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano()%1_000_000_000, 10)
	}
	v := binary.BigEndian.Uint32(b[:])
	if v == 0 {
		v = 1
	}
	return strconv.FormatUint(uint64(v), 10)
}

// SliceRecordQueryWindows splits [start, end] into consecutive windows strictly <= 30 days
// to satisfy the Tencent Meeting /v1/records 31-day hard query window limit.
func SliceRecordQueryWindows(start, end time.Time, maxWindow time.Duration) []TimeWindow {
	if end.Before(start) {
		return nil
	}
	if maxWindow <= 0 || maxWindow > MaxRecordQueryWindow {
		maxWindow = MaxRecordQueryWindow
	}
	if start.Equal(end) {
		return []TimeWindow{{Start: start.UTC(), End: end.UTC()}}
	}

	var windows []TimeWindow
	cur := start.UTC()
	endUTC := end.UTC()
	for cur.Before(endUTC) {
		next := cur.Add(maxWindow)
		if next.After(endUTC) {
			next = endUTC
		}
		windows = append(windows, TimeWindow{Start: cur, End: next})
		cur = next
	}
	return windows
}

// DecodeTencentBase64Text safely decodes Base64 UTF-8 strings returned by legacy
// /v1/smart/fullsummary, /v1/smart/chapters, and /v1/smart/topics endpoints.
// If the input is already plaintext or not valid UTF-8 Base64, it returns sanitized original text.
func DecodeTencentBase64Text(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if decoded, ok := tryDecodeBase64UTF8(trimmed); ok {
		return strings.TrimSpace(normalizer.SanitizeUntrustedText(decoded))
	}
	return strings.TrimSpace(normalizer.SanitizeUntrustedText(trimmed))
}

func tryDecodeBase64UTF8(s string) (string, bool) {
	if len(s) < 4 {
		return "", false
	}
	// Reject strings with whitespace inside that cannot be single-token base64
	if strings.ContainsAny(s, " \t\r\n") {
		return "", false
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		b, err := enc.DecodeString(s)
		if err != nil || len(b) == 0 {
			continue
		}
		// Canonical round-trip check prevents accidental decoding of plain words with non-canonical padding bits.
		if enc.EncodeToString(b) != s {
			continue
		}
		if !utf8.Valid(b) {
			continue
		}
		if !isReadableText(string(b)) {
			continue
		}
		return string(b), true
	}
	return "", false
}

func isReadableText(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r == utf8.RuneError {
			return false
		}
		if r == '\n' || r == '\r' || r == '\t' {
			continue
		}
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func (c *EnterpriseClient) scrub(msg string) string {
	return security.ScrubSecrets(msg, c.cfg.SecretID, c.cfg.SecretKey, c.cfg.STSToken)
}

// HealthCheck verifies required credentials are configured.
func (c *EnterpriseClient) HealthCheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(c.cfg.AppID) == "" || strings.TrimSpace(c.cfg.SecretID) == "" || strings.TrimSpace(c.cfg.SecretKey) == "" {
		return errors.New("enterprise credentials incomplete: app_id, secret_id, and secret_key are required")
	}
	return nil
}

// doSignedRequest signs and executes an HTTP request against the Tencent Meeting OpenAPI.
func (c *EnterpriseClient) doSignedRequest(ctx context.Context, method, uriPath string, query url.Values, bodyBytes []byte, contentType string) ([]byte, int, error) {
	if err := c.HealthCheck(ctx); err != nil {
		return nil, 0, err
	}
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	uri := uriPath
	if len(query) > 0 {
		uri = uriPath + "?" + query.Encode()
	}
	fullURL := c.cfg.BaseURL + uri

	var bodyReader io.Reader
	bodyStr := ""
	if len(bodyBytes) > 0 && !strings.EqualFold(method, http.MethodGet) {
		bodyReader = bytes.NewReader(bodyBytes)
		bodyStr = string(bodyBytes)
		if contentType == "" {
			contentType = "application/json"
		}
	}

	req, err := http.NewRequestWithContext(ctx, strings.ToUpper(method), fullURL, bodyReader)
	if err != nil {
		return nil, 0, fmt.Errorf("create enterprise request: %s", c.scrub(err.Error()))
	}

	ts := strconv.FormatInt(c.nowFn().UTC().Unix(), 10)
	nonce := c.nonceFn()
	sig := SignEnterpriseRequestWithContentType(method, uri, bodyStr, contentType, c.cfg.SecretID, c.cfg.SecretKey, nonce, ts)

	req.Header.Set("X-TC-Registered", "1")
	req.Header.Set("AppId", c.cfg.AppID)
	req.Header.Set("SdkId", c.cfg.SdkID)
	req.Header.Set("X-TC-Key", c.cfg.SecretID)
	req.Header.Set("X-TC-Timestamp", ts)
	req.Header.Set("X-TC-Nonce", nonce)
	req.Header.Set("X-TC-Signature", sig)
	req.Header.Set("X-TC-Version", "1.0")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if strings.TrimSpace(c.cfg.STSToken) != "" {
		req.Header.Set("STS-Token", strings.TrimSpace(c.cfg.STSToken))
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("enterprise request %s %s failed: %s", method, uriPath, c.scrub(err.Error()))
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxEnterpriseResponseBytes))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read enterprise response: %s", c.scrub(err.Error()))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := string(respBody)
		if len(snippet) > 512 {
			snippet = snippet[:512]
		}
		return respBody, resp.StatusCode, fmt.Errorf("%w (%d) on %s %s: %s",
			ErrEnterpriseAPIStatus, resp.StatusCode, method, uriPath, c.scrub(snippet))
	}
	return respBody, resp.StatusCode, nil
}

// ListRecords queries /v1/records across [start, end] by strictly slicing into <= 30-day windows.
func (c *EnterpriseClient) ListRecords(ctx context.Context, start, end time.Time, opts ListRecordsOptions) ([]EnterpriseRecordSummary, error) {
	windows := SliceRecordQueryWindows(start, end, MaxRecordQueryWindow)
	if len(windows) == 0 {
		return nil, nil
	}
	pageSize := opts.PageSize
	if pageSize <= 0 || pageSize > 20 {
		pageSize = 20
	}

	seen := make(map[string]struct{})
	var out []EnterpriseRecordSummary

	for _, w := range windows {
		page := 1
		for {
			q := url.Values{}
			q.Set("start_time", strconv.FormatInt(w.Start.UTC().Unix(), 10))
			q.Set("end_time", strconv.FormatInt(w.End.UTC().Unix(), 10))
			q.Set("page", strconv.Itoa(page))
			q.Set("page_size", strconv.Itoa(pageSize))
			if strings.TrimSpace(opts.OperatorID) != "" {
				q.Set("operator_id", strings.TrimSpace(opts.OperatorID))
			}
			if opts.OperatorIDType > 0 {
				q.Set("operator_id_type", strconv.Itoa(opts.OperatorIDType))
			}
			if strings.TrimSpace(opts.MeetingCode) != "" {
				q.Set("meeting_code", normalizer.NormalizeMeetingCode(opts.MeetingCode))
			}

			raw, _, err := c.doSignedRequest(ctx, http.MethodGet, "/v1/records", q, nil, "")
			if err != nil {
				return nil, err
			}

			var resp struct {
				TotalCount     int `json:"total_count"`
				CurrentSize    int `json:"current_size"`
				CurrentPage    int `json:"current_page"`
				TotalPage      int `json:"total_page"`
				RecordMeetings []struct {
					MeetingID       string `json:"meeting_id"`
					MeetingCode     string `json:"meeting_code"`
					MeetingRecordID string `json:"meeting_record_id"`
					Subject         string `json:"subject"`
					MediaStartTime  int64  `json:"media_start_time"`
					RecordFiles     []struct {
						RecordFileID string `json:"record_file_id"`
						RecordStart  int64  `json:"record_start_time"`
						RecordEnd    int64  `json:"record_end_time"`
						RecordSize   int64  `json:"record_size"`
						ViewAddress  string `json:"view_address"`
						SharingID    string `json:"sharing_id"`
						State        int    `json:"state"`
					} `json:"record_files"`
				} `json:"record_meetings"`
			}
			if err := json.Unmarshal(raw, &resp); err != nil {
				return nil, fmt.Errorf("decode /v1/records response: %s", c.scrub(err.Error()))
			}

			for _, rm := range resp.RecordMeetings {
				for _, rf := range rm.RecordFiles {
					if rf.RecordFileID == "" {
						continue
					}
					if _, dup := seen[rf.RecordFileID]; dup {
						continue
					}
					seen[rf.RecordFileID] = struct{}{}

					st := parseEpochFlexible(rf.RecordStart)
					if st.IsZero() {
						st = parseEpochFlexible(rm.MediaStartTime)
					}
					et := parseEpochFlexible(rf.RecordEnd)
					var durMS int64
					if !st.IsZero() && !et.IsZero() && et.After(st) {
						durMS = et.Sub(st).Milliseconds()
					}
					out = append(out, EnterpriseRecordSummary{
						MeetingID:       rm.MeetingID,
						MeetingCode:     rm.MeetingCode,
						MeetingRecordID: rm.MeetingRecordID,
						RecordFileID:    rf.RecordFileID,
						Subject:         normalizer.SanitizeUntrustedText(rm.Subject),
						StartTime:       st,
						EndTime:         et,
						DurationMS:      durMS,
						ViewAddress:     rf.ViewAddress,
						SharingID:       rf.SharingID,
						FileSize:        rf.RecordSize,
						State:           rf.State,
					})
				}
			}

			if resp.TotalPage <= page || len(resp.RecordMeetings) == 0 {
				break
			}
			page++
		}
	}
	return out, nil
}

// RefreshRecordAddresses fetches fresh ephemeral signed download/audio URLs on demand
// via /v1/addresses/{record_file_id}. Callers MUST NOT persist DownloadAddress or AudioAddress.
func (c *EnterpriseClient) RefreshRecordAddresses(ctx context.Context, recordFileID string, opts OperatorOptions) (*EnterpriseRecordAddresses, error) {
	id := strings.TrimSpace(recordFileID)
	if id == "" {
		return nil, errors.New("record_file_id is required")
	}
	q := url.Values{}
	if strings.TrimSpace(opts.OperatorID) != "" {
		q.Set("operator_id", strings.TrimSpace(opts.OperatorID))
	}
	if opts.OperatorIDType > 0 {
		q.Set("operator_id_type", strconv.Itoa(opts.OperatorIDType))
	}
	uriPath := "/v1/addresses/" + url.PathEscape(id)
	raw, _, err := c.doSignedRequest(ctx, http.MethodGet, uriPath, q, nil, "")
	if err != nil {
		return nil, err
	}

	var resp struct {
		RecordFileID    string `json:"record_file_id"`
		MeetingID       string `json:"meeting_id"`
		ViewAddress     string `json:"view_address"`
		DownloadAddress string `json:"download_address"`
		AudioAddress    string `json:"audio_address"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode /v1/addresses response: %s", c.scrub(err.Error()))
	}
	now := c.nowFn().UTC()
	if resp.RecordFileID == "" {
		resp.RecordFileID = id
	}
	return &EnterpriseRecordAddresses{
		RecordFileID:    resp.RecordFileID,
		MeetingID:       resp.MeetingID,
		ViewAddress:     resp.ViewAddress,
		DownloadAddress: resp.DownloadAddress,
		AudioAddress:    resp.AudioAddress,
		FetchedAt:       now,
		ExpiresAt:       now.Add(EnterpriseAddressTTL),
	}, nil
}

// FetchSmartMinutes retrieves AI summary, action items, and chapters for a recording.
// It prefers /v1/smart/minutes/{record_file_id} and falls back to legacy
// /v1/smart/fullsummary, /v1/smart/chapters, and /v1/smart/topics with safe Base64 decoding.
func (c *EnterpriseClient) FetchSmartMinutes(ctx context.Context, recordFileID string, opts OperatorOptions) (*EnterpriseSmartMinutes, error) {
	id := strings.TrimSpace(recordFileID)
	if id == "" {
		return nil, errors.New("record_file_id is required")
	}
	q := operatorQuery(opts)

	// Primary: /v1/smart/minutes/{record_file_id}
	primaryPath := "/v1/smart/minutes/" + url.PathEscape(id)
	raw, status, err := c.doSignedRequest(ctx, http.MethodGet, primaryPath, q, nil, "")
	if err == nil {
		var resp struct {
			Summary     string   `json:"summary"`
			Overview    string   `json:"overview"`
			Keywords    []string `json:"keywords"`
			ActionItems []struct {
				Title    string `json:"title"`
				Content  string `json:"content"`
				Assignee string `json:"assignee"`
				DueDate  string `json:"due_date"`
				Status   string `json:"status"`
			} `json:"action_items"`
			Todos []struct {
				Title    string `json:"title"`
				Content  string `json:"content"`
				Assignee string `json:"assignee"`
				DueDate  string `json:"due_date"`
			} `json:"todos"`
			SpeakerSummaries []struct {
				SpeakerName string `json:"speaker_name"`
				Summary     string `json:"summary"`
			} `json:"speaker_summaries"`
			Chapters []struct {
				Title     string `json:"title"`
				StartTime int64  `json:"start_time"`
				EndTime   int64  `json:"end_time"`
				StartMS   int64  `json:"start_ms"`
				EndMS     int64  `json:"end_ms"`
				Summary   string `json:"summary"`
			} `json:"chapters"`
		}
		if jsonErr := json.Unmarshal(raw, &resp); jsonErr == nil {
			overview := strings.TrimSpace(resp.Overview)
			if overview == "" {
				overview = strings.TrimSpace(resp.Summary)
			}
			var items []normalizer.ActionItem
			for _, it := range resp.ActionItems {
				t := strings.TrimSpace(it.Title)
				if t == "" {
					t = strings.TrimSpace(it.Content)
				}
				if t != "" {
					items = append(items, normalizer.ActionItem{
						Title:    normalizer.SanitizeUntrustedText(t),
						Assignee: normalizer.SanitizeUntrustedText(it.Assignee),
						DueDate:  normalizer.SanitizeUntrustedText(it.DueDate),
						Status:   normalizer.SanitizeUntrustedText(it.Status),
					})
				}
			}
			for _, td := range resp.Todos {
				t := strings.TrimSpace(td.Title)
				if t == "" {
					t = strings.TrimSpace(td.Content)
				}
				if t != "" {
					items = append(items, normalizer.ActionItem{
						Title:    normalizer.SanitizeUntrustedText(t),
						Assignee: normalizer.SanitizeUntrustedText(td.Assignee),
						DueDate:  normalizer.SanitizeUntrustedText(td.DueDate),
					})
				}
			}
			var speakers []normalizer.SpeakerSummary
			for _, sp := range resp.SpeakerSummaries {
				speakers = append(speakers, normalizer.SpeakerSummary{
					SpeakerName: normalizer.SanitizeUntrustedText(sp.SpeakerName),
					Summary:     normalizer.SanitizeUntrustedText(sp.Summary),
				})
			}
			var chapters []normalizer.Chapter
			for _, ch := range resp.Chapters {
				startMS := ch.StartMS
				if startMS == 0 {
					startMS = ch.StartTime
				}
				endMS := ch.EndMS
				if endMS == 0 {
					endMS = ch.EndTime
				}
				chapters = append(chapters, normalizer.Chapter{
					Title:   normalizer.SanitizeUntrustedText(ch.Title),
					StartMS: startMS,
					EndMS:   endMS,
					Summary: normalizer.SanitizeUntrustedText(ch.Summary),
				})
			}
			if overview != "" || len(items) > 0 || len(chapters) > 0 || len(resp.Keywords) > 0 {
				return &EnterpriseSmartMinutes{
					RecordFileID: id,
					AISummary: normalizer.AISummary{
						Overview:         normalizer.SanitizeUntrustedText(overview),
						Keywords:         resp.Keywords,
						SpeakerSummaries: speakers,
						ActionItems:      items,
					},
					Chapters:  chapters,
					SourceAPI: "smart_minutes",
				}, nil
			}
		}
	} else if status != http.StatusNotFound && status != http.StatusBadRequest && status != http.StatusNotImplemented && status != http.StatusForbidden {
		return nil, err
	}

	// Fallback: legacy /v1/smart/fullsummary + /v1/smart/chapters + /v1/smart/topics (Base64 encoded text fields)
	return c.fetchLegacySmartMinutes(ctx, id, opts)
}

func (c *EnterpriseClient) fetchLegacySmartMinutes(ctx context.Context, recordFileID string, opts OperatorOptions) (*EnterpriseSmartMinutes, error) {
	out := &EnterpriseSmartMinutes{
		RecordFileID: recordFileID,
		SourceAPI:    "legacy_fullsummary",
	}

	q := operatorQuery(opts)
	q.Set("record_file_id", recordFileID)

	var anySucceeded bool
	var lastErr error

	// 1. /v1/smart/fullsummary
	if raw, _, err := c.doSignedRequest(ctx, http.MethodGet, "/v1/smart/fullsummary", q, nil, ""); err == nil {
		anySucceeded = true
		var resp struct {
			AISummary string `json:"ai_summary"`
			Summary   string `json:"summary"`
			Overview  string `json:"overview"`
		}
		if json.Unmarshal(raw, &resp) == nil {
			val := resp.AISummary
			if val == "" {
				val = resp.Summary
			}
			if val == "" {
				val = resp.Overview
			}
			out.AISummary.Overview = DecodeTencentBase64Text(val)
		}
	} else {
		lastErr = err
	}

	// 2. /v1/smart/chapters
	if raw, _, err := c.doSignedRequest(ctx, http.MethodGet, "/v1/smart/chapters", q, nil, ""); err == nil {
		anySucceeded = true
		var resp struct {
			ChapterList []struct {
				Title     string `json:"title"`
				Summary   string `json:"summary"`
				StartTime int64  `json:"start_time"`
				EndTime   int64  `json:"end_time"`
			} `json:"chapter_list"`
		}
		if json.Unmarshal(raw, &resp) == nil {
			for _, ch := range resp.ChapterList {
				out.Chapters = append(out.Chapters, normalizer.Chapter{
					Title:   DecodeTencentBase64Text(ch.Title),
					StartMS: ch.StartTime,
					EndMS:   ch.EndTime,
					Summary: DecodeTencentBase64Text(ch.Summary),
				})
			}
		}
	} else if lastErr == nil {
		lastErr = err
	}

	// 3. /v1/smart/topics
	if raw, _, err := c.doSignedRequest(ctx, http.MethodGet, "/v1/smart/topics", q, nil, ""); err == nil {
		anySucceeded = true
		var resp struct {
			AISmartTopics []struct {
				TopicName string `json:"topic_name"`
				TopicID   string `json:"topic_id"`
			} `json:"ai_smart_topics"`
		}
		if json.Unmarshal(raw, &resp) == nil {
			for _, tp := range resp.AISmartTopics {
				kw := DecodeTencentBase64Text(tp.TopicName)
				if kw != "" {
					out.AISummary.Keywords = append(out.AISummary.Keywords, kw)
				}
			}
		}
	} else if lastErr == nil {
		lastErr = err
	}

	if !anySucceeded && lastErr != nil {
		return nil, lastErr
	}
	return out, nil
}

// FetchTranscript retrieves paginated word/sentence transcript details from /v1/records/transcripts/details.
func (c *EnterpriseClient) FetchTranscript(ctx context.Context, recordFileID string, opts OperatorOptions) ([]normalizer.TranscriptSeg, error) {
	id := strings.TrimSpace(recordFileID)
	if id == "" {
		return nil, errors.New("record_file_id is required")
	}

	var segments []normalizer.TranscriptSeg
	pid := ""
	for page := 0; page < 200; page++ {
		q := operatorQuery(opts)
		q.Set("record_file_id", id)
		if pid != "" {
			q.Set("pid", pid)
		}
		q.Set("limit", "100")

		raw, _, err := c.doSignedRequest(ctx, http.MethodGet, "/v1/records/transcripts/details", q, nil, "")
		if err != nil {
			return nil, err
		}

		var resp struct {
			Minutes struct {
				Paragraphs []struct {
					PID       string `json:"pid"`
					StartTime int64  `json:"start_time"`
					EndTime   int64  `json:"end_time"`
					Speaker   struct {
						UserID   string `json:"userid"`
						UserName string `json:"user_name"`
					} `json:"speaker"`
					Sentences []struct {
						StartTime int64  `json:"start_time"`
						EndTime   int64  `json:"end_time"`
						Text      string `json:"text"`
						Words     []struct {
							Text string `json:"text"`
						} `json:"words"`
					} `json:"sentences"`
				} `json:"paragraphs"`
			} `json:"minutes"`
			More bool `json:"more"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, fmt.Errorf("decode transcript details: %s", c.scrub(err.Error()))
		}
		if len(resp.Minutes.Paragraphs) == 0 {
			break
		}
		for _, p := range resp.Minutes.Paragraphs {
			var sb strings.Builder
			for _, s := range p.Sentences {
				if s.Text != "" {
					sb.WriteString(s.Text)
				} else {
					for _, w := range s.Words {
						sb.WriteString(w.Text)
					}
				}
			}
			text := strings.TrimSpace(normalizer.SanitizeUntrustedText(sb.String()))
			if text == "" {
				continue
			}
			segments = append(segments, normalizer.TranscriptSeg{
				PID:         p.PID,
				SpeakerID:   p.Speaker.UserID,
				SpeakerName: normalizer.SanitizeUntrustedText(p.Speaker.UserName),
				StartMS:     p.StartTime,
				EndMS:       p.EndTime,
				Text:        text,
			})
			pid = p.PID
		}
		if !resp.More {
			break
		}
	}
	return segments, nil
}

// ListCorpMeetings queries /v1/corp/meetings protected by the ~10 QPM rate-limit guard.
func (c *EnterpriseClient) ListCorpMeetings(ctx context.Context, start, end time.Time, opts OperatorOptions) ([]EnterpriseCorpMeeting, error) {
	if err := c.corpLimit.Acquire(ctx, c.cfg.NonBlockingRateLimit); err != nil {
		return nil, err
	}
	q := operatorQuery(opts)
	if !start.IsZero() {
		q.Set("start_time", strconv.FormatInt(start.UTC().Unix(), 10))
	}
	if !end.IsZero() {
		q.Set("end_time", strconv.FormatInt(end.UTC().Unix(), 10))
	}
	raw, _, err := c.doSignedRequest(ctx, http.MethodGet, "/v1/corp/meetings", q, nil, "")
	if err != nil {
		return nil, err
	}
	var resp struct {
		MeetingInfoList []struct {
			MeetingID   string `json:"meeting_id"`
			MeetingCode string `json:"meeting_code"`
			Subject     string `json:"subject"`
			StartTime   int64  `json:"start_time"`
			EndTime     int64  `json:"end_time"`
			HostUserID  string `json:"host_user_id"`
		} `json:"meeting_info_list"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode /v1/corp/meetings: %s", c.scrub(err.Error()))
	}
	out := make([]EnterpriseCorpMeeting, 0, len(resp.MeetingInfoList))
	for _, m := range resp.MeetingInfoList {
		out = append(out, EnterpriseCorpMeeting{
			MeetingID:   m.MeetingID,
			MeetingCode: m.MeetingCode,
			Subject:     normalizer.SanitizeUntrustedText(m.Subject),
			StartTime:   parseEpochFlexible(m.StartTime),
			EndTime:     parseEpochFlexible(m.EndTime),
			HostUserID:  m.HostUserID,
		})
	}
	return out, nil
}

// FetchMeetingCanonical fetches transcript + smart minutes for a recording and builds a
// normalized CanonicalMeetingPayload (QualityOfficialAPI=50). Ephemeral signed download/audio
// URLs are NEVER persisted in the returned payload.
func (c *EnterpriseClient) FetchMeetingCanonical(ctx context.Context, spaceSlug string, rec EnterpriseRecordSummary, opts OperatorOptions) (normalizer.CanonicalMeetingPayload, error) {
	segments, _ := c.FetchTranscript(ctx, rec.RecordFileID, opts)
	minutes, _ := c.FetchSmartMinutes(ctx, rec.RecordFileID, opts)

	consent := opts.Consent
	if consent.ConsentMode == "" {
		consent.ConsentMode = normalizer.ConsentModeAnnouncedNotice
	}
	if consent.RetentionPolicy == "" {
		consent.RetentionPolicy = normalizer.RetentionKeep
	}
	consent.ConsentAck = true

	var endedAt *time.Time
	if !rec.EndTime.IsZero() {
		t := rec.EndTime.UTC()
		endedAt = &t
	}

	var mediaRefs []normalizer.MediaRef
	if strings.TrimSpace(rec.ViewAddress) != "" {
		mediaRefs = append(mediaRefs, normalizer.MediaRef{
			Kind: "playback_url",
			Name: "Tencent Meeting Cloud Recording",
			URI:  strings.TrimSpace(rec.ViewAddress),
		})
	} else if rec.RecordFileID != "" {
		// Stable opaque reference only; signed download/audio URLs are refreshed on demand.
		mediaRefs = append(mediaRefs, normalizer.MediaRef{
			Kind: "playback_url",
			Name: "Tencent Meeting Cloud Recording",
			URI:  "wemeet://record/" + rec.RecordFileID,
		})
	}

	payload := normalizer.CanonicalMeetingPayload{
		SchemaVersion: normalizer.SchemaVersionV1,
		SpaceSlug:     spaceSlug,
		SourceChannel: normalizer.ChannelEnterpriseAPI,
		QualityRank:   normalizer.QualityOfficialAPI,
		ExternalIDs: normalizer.ExternalIDSet{
			MeetingID:    rec.MeetingID,
			MeetingCode:  rec.MeetingCode,
			RecordFileID: rec.RecordFileID,
			SharingID:    rec.SharingID,
		},
		Title:       rec.Subject,
		StartedAt:   rec.StartTime.UTC(),
		EndedAt:     endedAt,
		DurationMS:  rec.DurationMS,
		Segments:    segments,
		MediaRefs:   mediaRefs,
		ConsentMeta: consent,
		SourcePerms: normalizer.SourcePermissions{
			DownloadAllowed: true,
			AccessLevel:     "enterprise",
		},
	}
	if minutes != nil {
		s := minutes.AISummary
		payload.AISummary = &s
		payload.Chapters = minutes.Chapters
	}

	if err := normalizer.NormalizePayload(&payload, spaceSlug); err != nil {
		return normalizer.CanonicalMeetingPayload{}, err
	}
	return payload, nil
}

func operatorQuery(opts OperatorOptions) url.Values {
	q := url.Values{}
	if strings.TrimSpace(opts.OperatorID) != "" {
		q.Set("operator_id", strings.TrimSpace(opts.OperatorID))
	}
	if opts.OperatorIDType > 0 {
		q.Set("operator_id_type", strconv.Itoa(opts.OperatorIDType))
	}
	return q
}

// parseEpochFlexible converts either Unix seconds or Unix milliseconds into UTC time.
func parseEpochFlexible(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	if v > 1_000_000_000_000 { // milliseconds
		return time.UnixMilli(v).UTC()
	}
	return time.Unix(v, 0).UTC()
}

// slidingRateLimiter enforces at most maxCalls within window (e.g., 10 QPM for /v1/corp/meetings).
type slidingRateLimiter struct {
	mu       sync.Mutex
	maxCalls int
	window   time.Duration
	nowFn    func() time.Time
	stamps   []time.Time
}

func newSlidingRateLimiter(maxCalls int, window time.Duration, nowFn func() time.Time) *slidingRateLimiter {
	if maxCalls <= 0 {
		maxCalls = DefaultCorpMeetingsQPM
	}
	if window <= 0 {
		window = time.Minute
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &slidingRateLimiter{
		maxCalls: maxCalls,
		window:   window,
		nowFn:    nowFn,
	}
}

func (l *slidingRateLimiter) Acquire(ctx context.Context, nonBlocking bool) error {
	for {
		l.mu.Lock()
		now := l.nowFn()
		cutoff := now.Add(-l.window)
		kept := l.stamps[:0]
		for _, ts := range l.stamps {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		l.stamps = kept

		if len(l.stamps) < l.maxCalls {
			l.stamps = append(l.stamps, now)
			l.mu.Unlock()
			return nil
		}
		waitFor := l.stamps[0].Add(l.window).Sub(now)
		l.mu.Unlock()

		if nonBlocking {
			return ErrEnterpriseRateLimited
		}
		if waitFor <= 0 {
			waitFor = 10 * time.Millisecond
		}
		timer := time.NewTimer(waitFor)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w: %v", ErrEnterpriseRateLimited, ctx.Err())
		case <-timer.C:
		}
	}
}
