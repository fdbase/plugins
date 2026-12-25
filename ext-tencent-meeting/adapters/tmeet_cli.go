package adapters

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
	"github.com/fdbase/plugins/ext-tencent-meeting/security"
	"github.com/fdbase/plugins/ext-tencent-meeting/store"
)

const (
	// DefaultTmeetBinary is the official @tencentcloud/tmeet CLI binary name.
	DefaultTmeetBinary = "tmeet"

	// TmeetQuotaErrorCode is the Tencent Meeting personal-tier quota exhaustion error code.
	// When encountered, retries MUST stop immediately and the circuit breaker MUST open.
	TmeetQuotaErrorCode = "500246"

	// DefaultTmeetQuotaCooldown is the default circuit-breaker cooldown duration on 500246.
	DefaultTmeetQuotaCooldown = 24 * time.Hour

	defaultTmeetInitialBackoff = 2 * time.Second
	defaultTmeetMaxBackoff     = 60 * time.Second
)

// ErrTmeetQuotaBlocked is the sentinel error wrapped by TmeetQuotaError when error 500246 trips the breaker.
var ErrTmeetQuotaBlocked = errors.New("tmeet quota limit 500246 reached; circuit breaker open")

// TmeetQuotaError is a structured actionable error returned when Tencent Meeting returns 500246
// or while the quota circuit breaker is active.
type TmeetQuotaError struct {
	Code         string
	SpaceSlug    string
	BlockedUntil time.Time
	Guidance     string
}

func (e *TmeetQuotaError) Error() string {
	return fmt.Sprintf("tmeet error %s: quota circuit breaker active for space %q until %s (%s)",
		e.Code, e.SpaceSlug, e.BlockedUntil.UTC().Format(time.RFC3339), e.Guidance)
}

func (e *TmeetQuotaError) Unwrap() error {
	return ErrTmeetQuotaBlocked
}

// TmeetCommandResult captures stdout/stderr/exit code from a CLI execution.
type TmeetCommandResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// TmeetCommandRunner abstracts subprocess execution so tmeet_cli.go is 100% unit-testable without spawning real processes.
type TmeetCommandRunner interface {
	Run(ctx context.Context, name string, args ...string) (TmeetCommandResult, error)
	StartStream(ctx context.Context, name string, args ...string) (io.ReadCloser, func() error, error)
}

// ExecTmeetRunner implements TmeetCommandRunner via os/exec.CommandContext.
type ExecTmeetRunner struct{}

// Run executes a command to completion using exec.CommandContext.
func (ExecTmeetRunner) Run(ctx context.Context, name string, args ...string) (TmeetCommandResult, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return TmeetCommandResult{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		ExitCode: exitCode,
	}, err
}

// StartStream launches a long-running streaming command (e.g., `tmeet event consume`) via exec.CommandContext.
func (ExecTmeetRunner) StartStream(ctx context.Context, name string, args ...string) (io.ReadCloser, func() error, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	waitFn := func() error {
		werr := cmd.Wait()
		if werr != nil && stderr.Len() > 0 {
			return fmt.Errorf("%w: %s", werr, strings.TrimSpace(stderr.String()))
		}
		return werr
	}
	return stdout, waitFn, nil
}

// TmeetConfig configures the Mode 2 official @tencentcloud/tmeet CLI adapter.
type TmeetConfig struct {
	BinaryPath     string
	SpaceSlug      string
	QuotaCooldown  time.Duration
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	Runner         TmeetCommandRunner
	NowFunc        func() time.Time
	SleepFunc      func(ctx context.Context, d time.Duration) error
}

// TmeetEvent represents an event emitted by `tmeet event consume` over WSS.
type TmeetEvent struct {
	Event        string          `json:"event"`
	TraceID      string          `json:"trace_id,omitempty"`
	MeetingID    string          `json:"meeting_id,omitempty"`
	MeetingCode  string          `json:"meeting_code,omitempty"`
	RecordFileID string          `json:"record_file_id,omitempty"`
	SharingID    string          `json:"sharing_id,omitempty"`
	ShareURL     string          `json:"share_url,omitempty"`
	ReceivedAt   time.Time       `json:"received_at"`
	Raw          json.RawMessage `json:"raw,omitempty"`
}

// TmeetEventHandler processes an incoming WSS event from `tmeet event consume`.
type TmeetEventHandler func(ctx context.Context, ev TmeetEvent) error

// TmeetClient wraps @tencentcloud/tmeet for Mode 2 event-driven and on-demand imports.
// Cron polling is strictly prohibited by design; use WatchEvents (WSS) or explicit imports.
type TmeetClient struct {
	cfg     TmeetConfig
	store   store.Store
	runner  TmeetCommandRunner
	nowFn   func() time.Time
	sleepFn func(ctx context.Context, d time.Duration) error

	mu                sync.RWMutex
	quotaBlockedUntil map[string]time.Time
}

// NewTmeetClient creates a Mode 2 TmeetClient.
func NewTmeetClient(cfg TmeetConfig, st store.Store) *TmeetClient {
	if strings.TrimSpace(cfg.BinaryPath) == "" {
		cfg.BinaryPath = DefaultTmeetBinary
	}
	if cfg.QuotaCooldown <= 0 {
		cfg.QuotaCooldown = DefaultTmeetQuotaCooldown
	}
	if cfg.InitialBackoff <= 0 {
		cfg.InitialBackoff = defaultTmeetInitialBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = defaultTmeetMaxBackoff
	}
	runner := cfg.Runner
	if runner == nil {
		runner = ExecTmeetRunner{}
	}
	nowFn := cfg.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := cfg.SleepFunc
	if sleepFn == nil {
		sleepFn = defaultSleepWithContext
	}
	return &TmeetClient{
		cfg:               cfg,
		store:             st,
		runner:            runner,
		nowFn:             nowFn,
		sleepFn:           sleepFn,
		quotaBlockedUntil: make(map[string]time.Time),
	}
}

func defaultSleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *TmeetClient) resolveSpace(spaceSlug string) string {
	s := strings.TrimSpace(spaceSlug)
	if s != "" {
		return s
	}
	if strings.TrimSpace(c.cfg.SpaceSlug) != "" {
		return strings.TrimSpace(c.cfg.SpaceSlug)
	}
	return "default"
}

// QuotaStatus reports whether the 500246 circuit breaker is currently open for spaceSlug.
func (c *TmeetClient) QuotaStatus(ctx context.Context, spaceSlug string) (bool, time.Time) {
	space := c.resolveSpace(spaceSlug)
	now := c.nowFn().UTC()

	c.mu.RLock()
	until := c.quotaBlockedUntil[space]
	c.mu.RUnlock()

	if now.Before(until) {
		return true, until
	}
	if c.store != nil {
		if binding, err := c.store.GetSyncBinding(ctx, space); err == nil && binding != nil && binding.QuotaBlockedUntil != nil {
			if now.Before(binding.QuotaBlockedUntil.UTC()) {
				c.mu.Lock()
				c.quotaBlockedUntil[space] = binding.QuotaBlockedUntil.UTC()
				c.mu.Unlock()
				return true, binding.QuotaBlockedUntil.UTC()
			}
		}
	}
	return false, time.Time{}
}

func (c *TmeetClient) checkQuotaBreaker(ctx context.Context, spaceSlug string) error {
	if blocked, until := c.QuotaStatus(ctx, spaceSlug); blocked {
		return &TmeetQuotaError{
			Code:         TmeetQuotaErrorCode,
			SpaceSlug:    c.resolveSpace(spaceSlug),
			BlockedUntil: until,
			Guidance:     "Personal free-tier tmeet quota exhausted; retries paused. Switch to Browser Companion or File Import, or upgrade to Tencent Meeting Pro.",
		}
	}
	return nil
}

func (c *TmeetClient) tripQuotaBreaker(ctx context.Context, spaceSlug string) error {
	space := c.resolveSpace(spaceSlug)
	until := c.nowFn().UTC().Add(c.cfg.QuotaCooldown)

	c.mu.Lock()
	c.quotaBlockedUntil[space] = until
	c.mu.Unlock()

	if c.store != nil {
		_ = c.store.SetQuotaBlockedUntil(ctx, space, until)
	}
	return &TmeetQuotaError{
		Code:         TmeetQuotaErrorCode,
		SpaceSlug:    space,
		BlockedUntil: until,
		Guidance:     "Personal free-tier tmeet quota exhausted (error 500246); circuit breaker tripped and persisted. Re-login will not reset quota; use Browser Companion or File Import.",
	}
}

// CheckAvailable checks whether the configured tmeet binary exists on PATH (or runner responds to --version).
func (c *TmeetClient) CheckAvailable(ctx context.Context) error {
	if _, ok := c.runner.(ExecTmeetRunner); ok {
		if _, err := exec.LookPath(c.cfg.BinaryPath); err != nil {
			return fmt.Errorf("tmeet CLI %q not found in PATH: %w", c.cfg.BinaryPath, err)
		}
		return nil
	}
	_, err := c.runner.Run(ctx, c.cfg.BinaryPath, "--version")
	return err
}

// WatchEvents runs `tmeet event consume` (WSS event bus) with graceful reconnect/backoff.
// It stops immediately without retrying if error 500246 trips the quota circuit breaker.
func (c *TmeetClient) WatchEvents(ctx context.Context, handler TmeetEventHandler) error {
	space := c.resolveSpace("")
	backoff := c.cfg.InitialBackoff

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.checkQuotaBreaker(ctx, space); err != nil {
			return err
		}

		stream, waitFn, err := c.runner.StartStream(ctx, c.cfg.BinaryPath, "event", "consume")
		if err != nil {
			if containsQuota500246(nil, nil, err) {
				return c.tripQuotaBreaker(ctx, space)
			}
			if sleepErr := c.sleepFn(ctx, backoff); sleepErr != nil {
				return sleepErr
			}
			backoff = nextBackoff(backoff, c.cfg.MaxBackoff)
			continue
		}

		quotaTripped := false
		scanner := bufio.NewScanner(stream)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			if containsQuota500246([]byte(line), nil, nil) {
				quotaTripped = true
				break
			}
			ev, ok := parseTmeetEventLine(line, c.nowFn().UTC())
			if !ok {
				continue
			}
			if c.store != nil && ev.TraceID != "" {
				inserted, dedupErr := c.store.RecordWebhookEvent(ctx, ev.TraceID, ev.Event)
				if dedupErr == nil && !inserted {
					continue
				}
			}
			if handler != nil {
				if hErr := handler(ctx, ev); hErr != nil {
					if c.store != nil && ev.TraceID != "" {
						_ = c.store.UpdateWebhookEventStatus(ctx, ev.TraceID, "failed", security.ScrubSecrets(hErr.Error()))
					}
				} else if c.store != nil && ev.TraceID != "" {
					_ = c.store.UpdateWebhookEventStatus(ctx, ev.TraceID, "processed", "")
				}
			}
			// Successful event resets backoff.
			backoff = c.cfg.InitialBackoff
		}
		_ = stream.Close()
		var waitErr error
		if waitFn != nil {
			waitErr = waitFn()
		}

		if quotaTripped || containsQuota500246(nil, nil, waitErr) {
			return c.tripQuotaBreaker(ctx, space)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if sleepErr := c.sleepFn(ctx, backoff); sleepErr != nil {
			return sleepErr
		}
		backoff = nextBackoff(backoff, c.cfg.MaxBackoff)
	}
}

func nextBackoff(cur, max time.Duration) time.Duration {
	next := cur * 2
	if next > max || next <= 0 {
		return max
	}
	return next
}

// FetchRecordMinutes retrieves full meeting minutes via `tmeet record content --action minutes`
// (NEVER `tmeet minutes get`, which truncates overview at 100 chars).
func (c *TmeetClient) FetchRecordMinutes(ctx context.Context, spaceSlug, recordID string, consent normalizer.ConsentMeta) (normalizer.CanonicalMeetingPayload, error) {
	id := strings.TrimSpace(recordID)
	if id == "" {
		return normalizer.CanonicalMeetingPayload{}, errors.New("record_id is required")
	}
	space := c.resolveSpace(spaceSlug)
	if err := c.checkQuotaBreaker(ctx, space); err != nil {
		return normalizer.CanonicalMeetingPayload{}, err
	}

	args := []string{"record", "content", "--action", "minutes", "--record-id", id}
	res, err := c.runner.Run(ctx, c.cfg.BinaryPath, args...)
	if containsQuota500246(res.Stdout, res.Stderr, err) {
		return normalizer.CanonicalMeetingPayload{}, c.tripQuotaBreaker(ctx, space)
	}
	if err != nil {
		return normalizer.CanonicalMeetingPayload{}, fmt.Errorf("tmeet record content failed: %s",
			security.ScrubSecrets(combineCommandError(res, err)))
	}

	return parseTmeetCanonicalPayload(res.Stdout, space, id, "", consent)
}

// ImportShareURL imports a Tencent Meeting share URL (`cw/*`, `crm/*`, `ct/*`) via
// `tmeet record content --action minutes --share-url <url>`.
func (c *TmeetClient) ImportShareURL(ctx context.Context, spaceSlug, shareURL, passcode string, consent normalizer.ConsentMeta) (normalizer.CanonicalMeetingPayload, error) {
	trimmedURL := strings.TrimSpace(shareURL)
	if trimmedURL == "" {
		return normalizer.CanonicalMeetingPayload{}, errors.New("share_url is required")
	}
	parsedURL, err := security.ValidateOutboundURL(trimmedURL, security.DefaultEgressDomains, nil)
	if err != nil {
		return normalizer.CanonicalMeetingPayload{}, fmt.Errorf("invalid share_url: %w", err)
	}
	space := c.resolveSpace(spaceSlug)
	if err := c.checkQuotaBreaker(ctx, space); err != nil {
		return normalizer.CanonicalMeetingPayload{}, err
	}

	args := []string{"record", "content", "--action", "minutes", "--share-url", parsedURL.String()}
	if strings.TrimSpace(passcode) != "" {
		args = append(args, "--passcode", strings.TrimSpace(passcode))
	}

	res, err := c.runner.Run(ctx, c.cfg.BinaryPath, args...)
	if containsQuota500246(res.Stdout, res.Stderr, err) {
		return normalizer.CanonicalMeetingPayload{}, c.tripQuotaBreaker(ctx, space)
	}
	if err != nil {
		return normalizer.CanonicalMeetingPayload{}, fmt.Errorf("tmeet share-url import failed: %s",
			security.ScrubSecrets(combineCommandError(res, err), passcode))
	}

	sharingID := ExtractSharingID(parsedURL)
	return parseTmeetCanonicalPayload(res.Stdout, space, "", sharingID, consent)
}

var reSharePathID = regexp.MustCompile(`/(?:cw|crm|ct)/([A-Za-z0-9_-]+)`)

// ExtractSharingID parses sharing_id from a Tencent Meeting share URL (e.g. /cw/<id>, /crm/<id>, /ct/<id>).
func ExtractSharingID(u *url.URL) string {
	if u == nil {
		return ""
	}
	if m := reSharePathID.FindStringSubmatch(u.Path); len(m) == 2 {
		return m[1]
	}
	if id := strings.TrimSpace(u.Query().Get("id")); id != "" {
		return id
	}
	return ""
}

func containsQuota500246(stdout, stderr []byte, err error) bool {
	if bytes.Contains(stderr, []byte(TmeetQuotaErrorCode)) {
		return true
	}
	if err != nil {
		if strings.Contains(err.Error(), TmeetQuotaErrorCode) || bytes.Contains(stdout, []byte(TmeetQuotaErrorCode)) {
			return true
		}
	}
	return jsonHasQuota500246(stdout)
}

func jsonHasQuota500246(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !bytes.Contains(trimmed, []byte(TmeetQuotaErrorCode)) {
		return false
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		// Non-JSON line (e.g., plain CLI error text on stdout) mentioning 500246.
		return true
	}
	for _, key := range []string{"code", "error_code", "errcode", "err_code"} {
		if matchesQuotaCode(obj[key]) {
			return true
		}
	}
	if nested, ok := obj["error"].(map[string]any); ok {
		for _, key := range []string{"code", "error_code", "errcode"} {
			if matchesQuotaCode(nested[key]) {
				return true
			}
		}
	}
	if nested, ok := obj["error_info"].(map[string]any); ok {
		for _, key := range []string{"error_code", "code"} {
			if matchesQuotaCode(nested[key]) {
				return true
			}
		}
	}
	return false
}

func matchesQuotaCode(v any) bool {
	switch x := v.(type) {
	case float64:
		return int64(x) == 500246
	case int:
		return x == 500246
	case int64:
		return x == 500246
	case string:
		return strings.TrimSpace(x) == TmeetQuotaErrorCode
	default:
		return false
	}
}

func combineCommandError(res TmeetCommandResult, err error) string {
	parts := []string{}
	if err != nil {
		parts = append(parts, err.Error())
	}
	if s := strings.TrimSpace(string(res.Stderr)); s != "" {
		parts = append(parts, s)
	} else if s := strings.TrimSpace(string(res.Stdout)); s != "" {
		if len(s) > 256 {
			s = s[:256]
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ": ")
}

func parseTmeetEventLine(line string, now time.Time) (TmeetEvent, bool) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return TmeetEvent{}, false
	}
	ev := TmeetEvent{
		Event:        firstString(raw, "event", "event_type", "type"),
		TraceID:      firstString(raw, "trace_id", "id", "event_id"),
		MeetingID:    firstString(raw, "meeting_id"),
		MeetingCode:  firstString(raw, "meeting_code"),
		RecordFileID: firstString(raw, "record_file_id", "record_id"),
		SharingID:    firstString(raw, "sharing_id"),
		ShareURL:     firstString(raw, "share_url"),
		ReceivedAt:   now,
		Raw:          json.RawMessage(line),
	}
	if ev.Event == "" {
		return TmeetEvent{}, false
	}
	return ev, true
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func parseTmeetCanonicalPayload(rawJSON []byte, spaceSlug, fallbackRecordID, fallbackSharingID string, consent normalizer.ConsentMeta) (normalizer.CanonicalMeetingPayload, error) {
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) == 0 {
		return normalizer.CanonicalMeetingPayload{}, errors.New("tmeet returned empty output")
	}

	var doc struct {
		Code         int      `json:"code"`
		ErrorCode    int      `json:"error_code"`
		Message      string   `json:"message"`
		Title        string   `json:"title"`
		Subject      string   `json:"subject"`
		MeetingID    string   `json:"meeting_id"`
		MeetingCode  string   `json:"meeting_code"`
		RecordFileID string   `json:"record_file_id"`
		RecordID     string   `json:"record_id"`
		SharingID    string   `json:"sharing_id"`
		ViewAddress  string   `json:"view_address"`
		StartTime    int64    `json:"start_time"`
		EndTime      int64    `json:"end_time"`
		DurationMS   int64    `json:"duration_ms"`
		Overview     string   `json:"overview"`
		Summary      string   `json:"summary"`
		Keywords     []string `json:"keywords"`
		AISummary    *struct {
			Overview         string                      `json:"overview"`
			Summary          string                      `json:"summary"`
			Keywords         []string                    `json:"keywords"`
			SpeakerSummaries []normalizer.SpeakerSummary `json:"speaker_summaries"`
			ActionItems      []normalizer.ActionItem     `json:"action_items"`
		} `json:"ai_summary"`
		ActionItems []normalizer.ActionItem `json:"action_items"`
		Todos       []struct {
			Title    string `json:"title"`
			Content  string `json:"content"`
			Assignee string `json:"assignee"`
			DueDate  string `json:"due_date"`
		} `json:"todos"`
		Chapters []struct {
			Title     string `json:"title"`
			StartMS   int64  `json:"start_ms"`
			EndMS     int64  `json:"end_ms"`
			StartTime int64  `json:"start_time"`
			EndTime   int64  `json:"end_time"`
			Summary   string `json:"summary"`
		} `json:"chapters"`
		Segments []struct {
			PID         string `json:"pid"`
			SpeakerID   string `json:"speaker_id"`
			SpeakerName string `json:"speaker_name"`
			Speaker     string `json:"speaker"`
			StartMS     int64  `json:"start_ms"`
			EndMS       int64  `json:"end_ms"`
			StartTime   int64  `json:"start_time"`
			EndTime     int64  `json:"end_time"`
			Text        string `json:"text"`
		} `json:"segments"`
		Paragraphs []struct {
			PID         string `json:"pid"`
			SpeakerID   string `json:"speaker_id"`
			SpeakerName string `json:"speaker_name"`
			StartTime   int64  `json:"start_time"`
			EndTime     int64  `json:"end_time"`
			Text        string `json:"text"`
		} `json:"paragraphs"`
	}
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return normalizer.CanonicalMeetingPayload{}, fmt.Errorf("parse tmeet json output: %w", err)
	}

	title := strings.TrimSpace(doc.Title)
	if title == "" {
		title = strings.TrimSpace(doc.Subject)
	}
	recordID := strings.TrimSpace(doc.RecordFileID)
	if recordID == "" {
		recordID = strings.TrimSpace(doc.RecordID)
	}
	if recordID == "" {
		recordID = fallbackRecordID
	}
	sharingID := strings.TrimSpace(doc.SharingID)
	if sharingID == "" {
		sharingID = fallbackSharingID
	}

	summary := &normalizer.AISummary{}
	if doc.AISummary != nil {
		summary.Overview = doc.AISummary.Overview
		if summary.Overview == "" {
			summary.Overview = doc.AISummary.Summary
		}
		summary.Keywords = append(summary.Keywords, doc.AISummary.Keywords...)
		summary.SpeakerSummaries = append(summary.SpeakerSummaries, doc.AISummary.SpeakerSummaries...)
		summary.ActionItems = append(summary.ActionItems, doc.AISummary.ActionItems...)
	}
	if summary.Overview == "" {
		summary.Overview = doc.Overview
	}
	if summary.Overview == "" {
		summary.Overview = doc.Summary
	}
	if len(summary.Keywords) == 0 && len(doc.Keywords) > 0 {
		summary.Keywords = append(summary.Keywords, doc.Keywords...)
	}
	if len(doc.ActionItems) > 0 {
		summary.ActionItems = append(summary.ActionItems, doc.ActionItems...)
	}
	for _, td := range doc.Todos {
		t := strings.TrimSpace(td.Title)
		if t == "" {
			t = strings.TrimSpace(td.Content)
		}
		if t != "" {
			summary.ActionItems = append(summary.ActionItems, normalizer.ActionItem{
				Title:    t,
				Assignee: td.Assignee,
				DueDate:  td.DueDate,
			})
		}
	}
	if summary.Overview == "" && len(summary.Keywords) == 0 && len(summary.ActionItems) == 0 && len(summary.SpeakerSummaries) == 0 {
		summary = nil
	}

	var chapters []normalizer.Chapter
	for _, ch := range doc.Chapters {
		st := ch.StartMS
		if st == 0 {
			st = ch.StartTime
		}
		et := ch.EndMS
		if et == 0 {
			et = ch.EndTime
		}
		chapters = append(chapters, normalizer.Chapter{
			Title:   ch.Title,
			StartMS: st,
			EndMS:   et,
			Summary: ch.Summary,
		})
	}

	var segments []normalizer.TranscriptSeg
	for _, s := range doc.Segments {
		sp := s.SpeakerName
		if sp == "" {
			sp = s.Speaker
		}
		st := s.StartMS
		if st == 0 {
			st = s.StartTime
		}
		et := s.EndMS
		if et == 0 {
			et = s.EndTime
		}
		segments = append(segments, normalizer.TranscriptSeg{
			PID:         s.PID,
			SpeakerID:   s.SpeakerID,
			SpeakerName: sp,
			StartMS:     st,
			EndMS:       et,
			Text:        s.Text,
		})
	}
	if len(segments) == 0 {
		for _, p := range doc.Paragraphs {
			segments = append(segments, normalizer.TranscriptSeg{
				PID:         p.PID,
				SpeakerID:   p.SpeakerID,
				SpeakerName: p.SpeakerName,
				StartMS:     p.StartTime,
				EndMS:       p.EndTime,
				Text:        p.Text,
			})
		}
	}

	if consent.ConsentMode == "" {
		consent.ConsentMode = normalizer.ConsentModeExplicitBanner
	}
	if consent.RetentionPolicy == "" {
		consent.RetentionPolicy = normalizer.RetentionKeep
	}
	if !consent.ConsentAck {
		consent.ConsentAck = true
	}

	startedAt := parseEpochFlexible(doc.StartTime)
	var endedAt *time.Time
	if t := parseEpochFlexible(doc.EndTime); !t.IsZero() {
		endedAt = &t
	}

	var mediaRefs []normalizer.MediaRef
	if strings.TrimSpace(doc.ViewAddress) != "" {
		mediaRefs = append(mediaRefs, normalizer.MediaRef{
			Kind: "playback_url",
			Name: "Tencent Meeting Recording",
			URI:  strings.TrimSpace(doc.ViewAddress),
		})
	}

	payload := normalizer.CanonicalMeetingPayload{
		SchemaVersion: normalizer.SchemaVersionV1,
		SpaceSlug:     spaceSlug,
		SourceChannel: normalizer.ChannelTmeetCLI,
		QualityRank:   normalizer.QualityOfficialAPI,
		ExternalIDs: normalizer.ExternalIDSet{
			MeetingID:    doc.MeetingID,
			MeetingCode:  doc.MeetingCode,
			RecordFileID: recordID,
			SharingID:    sharingID,
		},
		Title:       title,
		StartedAt:   startedAt,
		EndedAt:     endedAt,
		DurationMS:  doc.DurationMS,
		AISummary:   summary,
		Chapters:    chapters,
		Segments:    segments,
		MediaRefs:   mediaRefs,
		ConsentMeta: consent,
		SourcePerms: normalizer.SourcePermissions{
			DownloadAllowed: true,
			AccessLevel:     "tmeet_oauth",
		},
	}
	if err := normalizer.NormalizePayload(&payload, spaceSlug); err != nil {
		return normalizer.CanonicalMeetingPayload{}, err
	}
	return payload, nil
}
