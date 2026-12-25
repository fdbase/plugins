package adapters

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
	"github.com/fdbase/plugins/ext-tencent-meeting/store"
)

type fakeTmeetRunner struct {
	mu           sync.Mutex
	runCalls     [][]string
	streamCalls  [][]string
	runHandler   func(ctx context.Context, name string, args ...string) (TmeetCommandResult, error)
	streamHandle func(ctx context.Context, name string, args ...string) (io.ReadCloser, func() error, error)
}

func (f *fakeTmeetRunner) Run(ctx context.Context, name string, args ...string) (TmeetCommandResult, error) {
	f.mu.Lock()
	call := append([]string{name}, args...)
	f.runCalls = append(f.runCalls, call)
	handler := f.runHandler
	f.mu.Unlock()
	if handler != nil {
		return handler(ctx, name, args...)
	}
	return TmeetCommandResult{}, nil
}

func (f *fakeTmeetRunner) StartStream(ctx context.Context, name string, args ...string) (io.ReadCloser, func() error, error) {
	f.mu.Lock()
	call := append([]string{name}, args...)
	f.streamCalls = append(f.streamCalls, call)
	handler := f.streamHandle
	f.mu.Unlock()
	if handler != nil {
		return handler(ctx, name, args...)
	}
	return io.NopCloser(strings.NewReader("")), func() error { return nil }, nil
}

func (f *fakeTmeetRunner) RunCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.runCalls)
}

func (f *fakeTmeetRunner) StreamCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.streamCalls)
}

func (f *fakeTmeetRunner) LastRunCall() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.runCalls) == 0 {
		return nil
	}
	return append([]string(nil), f.runCalls[len(f.runCalls)-1]...)
}

func TestTmeetQuota500246CircuitBreaker(t *testing.T) {
	t.Parallel()

	memStore, err := store.NewMemoryStore("")
	if err != nil {
		t.Fatalf("NewMemoryStore: %v", err)
	}
	defer memStore.Close()

	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	runner := &fakeTmeetRunner{
		runHandler: func(_ context.Context, _ string, _ ...string) (TmeetCommandResult, error) {
			return TmeetCommandResult{
				Stdout:   []byte(`{"code":500246,"message":"free tier api quota exhausted"}`),
				Stderr:   []byte("ERROR 500246 quota limit exceeded"),
				ExitCode: 1,
			}, errors.New("exit status 1")
		},
	}

	client := NewTmeetClient(TmeetConfig{
		BinaryPath:    "tmeet",
		SpaceSlug:     "personal-space",
		QuotaCooldown: 12 * time.Hour,
		Runner:        runner,
		NowFunc:       func() time.Time { return now },
	}, memStore)

	// 1. First call hits 500246 -> breaker trips immediately and persists quota_blocked_until.
	_, err = client.FetchRecordMinutes(context.Background(), "personal-space", "rec_free_01", normalizer.ConsentMeta{
		ConsentAck:  true,
		ConsentMode: normalizer.ConsentModeExplicitBanner,
	})
	if !errors.Is(err, ErrTmeetQuotaBlocked) {
		t.Fatalf("expected ErrTmeetQuotaBlocked on 500246, got %v", err)
	}
	var quotaErr *TmeetQuotaError
	if !errors.As(err, &quotaErr) || quotaErr.Code != TmeetQuotaErrorCode {
		t.Fatalf("expected structured *TmeetQuotaError with code 500246, got %v", err)
	}
	if runner.RunCount() != 1 {
		t.Fatalf("expected exactly 1 subprocess invocation before tripping, got %d", runner.RunCount())
	}

	// Verify persistence in store.
	binding, err := memStore.GetSyncBinding(context.Background(), "personal-space")
	if err != nil {
		t.Fatalf("expected persisted SyncBinding with quota_blocked_until: %v", err)
	}
	if binding.Status != "quota_blocked" || binding.QuotaBlockedUntil == nil {
		t.Fatalf("unexpected persisted binding state: %+v", binding)
	}
	wantUntil := now.Add(12 * time.Hour)
	if !binding.QuotaBlockedUntil.Equal(wantUntil) {
		t.Fatalf("expected quota_blocked_until=%v, got %v", wantUntil, binding.QuotaBlockedUntil)
	}

	// 2. Subsequent calls MUST short-circuit without spawning subprocesses.
	_, err = client.FetchRecordMinutes(context.Background(), "personal-space", "rec_free_02", normalizer.ConsentMeta{ConsentAck: true})
	if !errors.Is(err, ErrTmeetQuotaBlocked) {
		t.Fatalf("second FetchRecordMinutes must short-circuit with ErrTmeetQuotaBlocked, got %v", err)
	}
	_, err = client.ImportShareURL(context.Background(), "personal-space", "https://meeting.tencent.com/cw/abc123", "", normalizer.ConsentMeta{ConsentAck: true})
	if !errors.Is(err, ErrTmeetQuotaBlocked) {
		t.Fatalf("ImportShareURL must short-circuit with ErrTmeetQuotaBlocked, got %v", err)
	}
	err = client.WatchEvents(context.Background(), nil)
	if !errors.Is(err, ErrTmeetQuotaBlocked) {
		t.Fatalf("WatchEvents must short-circuit with ErrTmeetQuotaBlocked, got %v", err)
	}
	if runner.RunCount() != 1 || runner.StreamCount() != 0 {
		t.Fatalf("short-circuited calls must NOT spawn subprocesses: run=%d stream=%d", runner.RunCount(), runner.StreamCount())
	}

	// 3. Fresh TmeetClient instance backed by the same store honors persisted quota_blocked_until on cold restart.
	restartedRunner := &fakeTmeetRunner{}
	restartedClient := NewTmeetClient(TmeetConfig{
		BinaryPath: "tmeet",
		SpaceSlug:  "personal-space",
		Runner:     restartedRunner,
		NowFunc:    func() time.Time { return now.Add(1 * time.Hour) },
	}, memStore)
	_, err = restartedClient.FetchRecordMinutes(context.Background(), "personal-space", "rec_free_03", normalizer.ConsentMeta{ConsentAck: true})
	if !errors.Is(err, ErrTmeetQuotaBlocked) {
		t.Fatalf("restarted client must honor persisted quota_blocked_until, got %v", err)
	}
	if restartedRunner.RunCount() != 0 {
		t.Fatalf("restarted client must spawn 0 subprocesses while blocked, got %d", restartedRunner.RunCount())
	}
}

func TestTmeetRecordContentShareURLAndWatchEvents(t *testing.T) {
	t.Parallel()

	memStore, err := store.NewMemoryStore("")
	if err != nil {
		t.Fatalf("NewMemoryStore: %v", err)
	}
	defer memStore.Close()

	longOverview := strings.Repeat("这是完整纪要概览内容，严禁被截断在100字符以内。", 8) // > 160 runes

	runner := &fakeTmeetRunner{
		runHandler: func(_ context.Context, _ string, args ...string) (TmeetCommandResult, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "minutes get") {
				t.Fatalf("FORBIDDEN command used: %s (must use 'record content --action minutes')", joined)
			}
			return TmeetCommandResult{
				Stdout: []byte(`{
					"title": "客户方案对齐会",
					"meeting_id": "mtg_cli_1",
					"meeting_code": "987654321",
					"record_file_id": "rf_cli_1",
					"start_time": 1710000000,
					"end_time": 1710001800,
					"overview": "` + longOverview + `",
					"keywords": ["私有化部署", "SLA"],
					"action_items": [{"title": "输出报价单", "assignee": "李四", "due_date": "2026-05-10"}],
					"chapters": [{"title": "需求确认", "start_ms": 0, "end_ms": 900000, "summary": "对齐交付边界"}],
					"segments": [{"pid": "p1", "speaker_name": "李四", "start_ms": 500, "end_ms": 3500, "text": "欢迎参加今天的对齐会，订单编号500246已确认。"}]
				}`),
			}, nil
		},
	}

	client := NewTmeetClient(TmeetConfig{
		BinaryPath: "tmeet",
		SpaceSlug:  "sales",
		Runner:     runner,
	}, memStore)

	// 1. FetchRecordMinutes uses `tmeet record content --action minutes` and preserves full >100-char overview.
	payload, err := client.FetchRecordMinutes(context.Background(), "sales", "rf_cli_1", normalizer.ConsentMeta{
		ConsentAck:  true,
		ConsentMode: normalizer.ConsentModeExplicitBanner,
	})
	if err != nil {
		t.Fatalf("FetchRecordMinutes: %v", err)
	}
	lastCall := strings.Join(runner.LastRunCall(), " ")
	if !strings.Contains(lastCall, "record content --action minutes --record-id rf_cli_1") {
		t.Fatalf("unexpected CLI args: %s", lastCall)
	}
	if payload.SourceChannel != normalizer.ChannelTmeetCLI || payload.QualityRank != normalizer.QualityOfficialAPI {
		t.Fatalf("unexpected channel/rank: %s / %d", payload.SourceChannel, payload.QualityRank)
	}
	if payload.AISummary == nil || payload.AISummary.Overview != longOverview {
		t.Fatalf("overview should not be truncated; len=%d want=%d", len(payload.AISummary.Overview), len(longOverview))
	}

	// 2. ImportShareURL rejects SSRF / non-Tencent URLs before invoking runner.
	beforeCalls := runner.RunCount()
	if _, err := client.ImportShareURL(context.Background(), "sales", "http://169.254.169.254/latest/meta-data/", "", normalizer.ConsentMeta{ConsentAck: true}); err == nil {
		t.Fatal("expected SSRF share_url to be rejected")
	}
	if runner.RunCount() != beforeCalls {
		t.Fatal("rejected share_url must not spawn tmeet subprocess")
	}

	// Valid Tencent share URL extracts sharing_id and invokes `record content --action minutes --share-url ...`.
	sharePayload, err := client.ImportShareURL(context.Background(), "sales", "https://meeting.tencent.com/cw/shareXYZ789", "secret-pass", normalizer.ConsentMeta{ConsentAck: true})
	if err != nil {
		t.Fatalf("ImportShareURL: %v", err)
	}
	if sharePayload.ExternalIDs.SharingID != "shareXYZ789" {
		t.Fatalf("expected sharing_id=shareXYZ789, got %q", sharePayload.ExternalIDs.SharingID)
	}
	shareCall := strings.Join(runner.LastRunCall(), " ")
	if !strings.Contains(shareCall, "record content --action minutes --share-url https://meeting.tencent.com/cw/shareXYZ789") {
		t.Fatalf("unexpected share-url CLI args: %s", shareCall)
	}

	// 3. WatchEvents reconnects on transient EOF, deduplicates trace_id, and halts on 500246 without retrying.
	var streamAttempt atomic.Int32
	var receivedEvents []TmeetEvent
	var evMu sync.Mutex

	watchRunner := &fakeTmeetRunner{
		streamHandle: func(_ context.Context, _ string, args ...string) (io.ReadCloser, func() error, error) {
			if strings.Join(args, " ") != "event consume" {
				t.Fatalf("expected 'event consume', got %v", args)
			}
			n := streamAttempt.Add(1)
			switch n {
			case 1:
				// Emits 2 lines with duplicate trace_id then closes (transient EOF -> reconnect).
				data := strings.Join([]string{
					`{"event":"recording.completed","trace_id":"wss_tr_1","record_file_id":"rf_w1"}`,
					`{"event":"recording.completed","trace_id":"wss_tr_1","record_file_id":"rf_w1"}`,
				}, "\n") + "\n"
				return io.NopCloser(strings.NewReader(data)), func() error { return nil }, nil
			default:
				// Second connection hits 500246 -> must trip breaker and stop immediately without 3rd attempt.
				return io.NopCloser(strings.NewReader(`{"code":500246,"message":"quota limit"}` + "\n")), func() error { return nil }, nil
			}
		},
	}

	watchClient := NewTmeetClient(TmeetConfig{
		BinaryPath:     "tmeet",
		SpaceSlug:      "watch-space",
		InitialBackoff: time.Millisecond,
		MaxBackoff:     5 * time.Millisecond,
		Runner:         watchRunner,
		SleepFunc:      func(_ context.Context, _ time.Duration) error { return nil },
	}, memStore)

	watchErr := watchClient.WatchEvents(context.Background(), func(_ context.Context, ev TmeetEvent) error {
		evMu.Lock()
		receivedEvents = append(receivedEvents, ev)
		evMu.Unlock()
		return nil
	})
	if !errors.Is(watchErr, ErrTmeetQuotaBlocked) {
		t.Fatalf("expected WatchEvents to halt with ErrTmeetQuotaBlocked on 500246, got %v", watchErr)
	}
	if streamAttempt.Load() != 2 {
		t.Fatalf("expected exactly 2 stream attempts (1 reconnect + halt on 500246), got %d", streamAttempt.Load())
	}
	evMu.Lock()
	defer evMu.Unlock()
	if len(receivedEvents) != 1 || receivedEvents[0].RecordFileID != "rf_w1" {
		t.Fatalf("expected 1 deduplicated event for rf_w1, got %+v", receivedEvents)
	}
}
