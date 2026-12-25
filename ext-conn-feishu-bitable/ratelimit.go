package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	// Conservative application-level QPS limits beneath Feishu OpenAPI hard caps
	// (Feishu caps: 20 QPS for standard record read/write, 10 QPS for schema/meta APIs).
	defaultDataQPS  = 15.0
	defaultMetaQPS  = 8.0
	defaultMediaQPS = 8.0

	// Feishu Bitable API hard batch/page limits.
	maxBatchGetSize   = 100
	maxSearchPageSize = 500
	maxBatchWriteSize = 500

	// Feishu OpenAPI rate-limit error code.
	feishuCodeRateLimited = 99991400

	defaultMaxRateLimitRetries = 4
	defaultRetryBackoff        = 200 * time.Millisecond
	defaultMaxRetryAfterWait   = 10 * time.Second
)

type rateBucketKind int

const (
	bucketData rateBucketKind = iota
	bucketMeta
	bucketMedia
)

// tokenBucket is a concurrency-safe, zero-dependency continuous token bucket limiter.
type tokenBucket struct {
	mu         sync.Mutex
	rate       float64
	burst      float64
	tokens     float64
	lastRefill time.Time
	nowFn      func() time.Time
}

func newTokenBucket(rate float64, burst int, nowFn func() time.Time) *tokenBucket {
	if rate <= 0 {
		rate = defaultDataQPS
	}
	if burst <= 0 {
		burst = int(rate)
		if burst < 1 {
			burst = 1
		}
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &tokenBucket{
		rate:       rate,
		burst:      float64(burst),
		tokens:     float64(burst),
		lastRefill: nowFn(),
		nowFn:      nowFn,
	}
}

func (b *tokenBucket) Rate() float64  { return b.rate }
func (b *tokenBucket) Burst() float64 { return b.burst }

func (b *tokenBucket) reserveLocked(now time.Time) time.Duration {
	if now.After(b.lastRefill) {
		elapsed := now.Sub(b.lastRefill).Seconds()
		b.tokens += elapsed * b.rate
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
		b.lastRefill = now
	}
	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return 0
	}
	missing := 1.0 - b.tokens
	wait := time.Duration((missing / b.rate) * float64(time.Second))
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	b.tokens -= 1.0
	return wait
}

// Wait blocks until one token is available or ctx is canceled.
func (b *tokenBucket) Wait(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	wait := b.reserveLocked(b.nowFn())
	b.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// feishuEnvelopePrefix peeks only code/msg so rate-limit retries can detect code 99991400
// even when Feishu returns HTTP 200 or HTTP 429 with a JSON body.
type feishuEnvelopePrefix struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
}

// rateLimitPolicy encapsulates retry parameters and injectable sleep/clock hooks for tests.
type rateLimitPolicy struct {
	maxRetries    int
	baseBackoff   time.Duration
	maxWait       time.Duration
	nowFn         func() time.Time
	sleepFn       func(ctx context.Context, d time.Duration) error
	onRetryNotice func(attempt int, wait time.Duration, reason string)
}

func defaultRateLimitPolicy() rateLimitPolicy {
	return rateLimitPolicy{
		maxRetries:  defaultMaxRateLimitRetries,
		baseBackoff: defaultRetryBackoff,
		maxWait:     defaultMaxRetryAfterWait,
		nowFn:       func() time.Time { return time.Now().UTC() },
		sleepFn:     sleepWithContext,
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (p rateLimitPolicy) computeBackoff(h http.Header, attempt int) time.Duration {
	now := time.Now().UTC()
	if p.nowFn != nil {
		now = p.nowFn()
	}
	wait, ok := parseOgwResetWait(h, now)
	if !ok {
		base := p.baseBackoff
		if base <= 0 {
			base = defaultRetryBackoff
		}
		wait = base << attempt
	}
	maxW := p.maxWait
	if maxW <= 0 {
		maxW = defaultMaxRetryAfterWait
	}
	if wait > maxW {
		wait = maxW
	}
	return wait
}

func (c *Connector) limiterFor(kind rateBucketKind) *tokenBucket {
	switch kind {
	case bucketMeta:
		return c.metaLimiter
	case bucketMedia:
		return c.mediaLimiter
	default:
		return c.dataLimiter
	}
}

// doFeishuJSON executes a rate-limited Feishu OpenAPI JSON call and transparently retries
// HTTP 429 and Feishu error code 99991400 using x-ogw-ratelimit-reset or exponential backoff.
func (c *Connector) doFeishuJSON(
	ctx context.Context,
	bucket rateBucketKind,
	makeReq func() (*http.Request, error),
	dst any,
	secrets ...string,
) (http.Header, int, error) {
	limiter := c.limiterFor(bucket)
	pol := c.retryPolicy
	if pol.maxRetries < 0 {
		pol.maxRetries = 0
	}
	if pol.sleepFn == nil {
		pol.sleepFn = sleepWithContext
	}

	var lastHeader http.Header
	var lastStatus int

	for attempt := 0; attempt <= pol.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return lastHeader, lastStatus, err
		}
		if limiter != nil {
			if err := limiter.Wait(ctx); err != nil {
				return lastHeader, lastStatus, err
			}
		}
		req, err := makeReq()
		if err != nil {
			return nil, 0, errors.New(scrubSecrets(err.Error(), secrets...))
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, 0, errors.New(scrubSecrets(err.Error(), secrets...))
		}
		lastHeader = resp.Header.Clone()
		lastStatus = resp.StatusCode

		raw, readErr := readBoundedBody(resp.Body, maxFeishuRespBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			return lastHeader, lastStatus, errors.New(scrubSecrets(readErr.Error(), secrets...))
		}

		var prefix feishuEnvelopePrefix
		_ = json.Unmarshal(raw, &prefix)

		isRateLimited := resp.StatusCode == http.StatusTooManyRequests || prefix.Code == feishuCodeRateLimited
		if isRateLimited {
			if attempt == pol.maxRetries {
				return lastHeader, lastStatus, fmt.Errorf("feishu openapi rate limited (status=%d code=%d)", resp.StatusCode, prefix.Code)
			}
			wait := pol.computeBackoff(resp.Header, attempt)
			if pol.onRetryNotice != nil {
				reason := "http_429"
				if prefix.Code == feishuCodeRateLimited {
					reason = "feishu_99991400"
				}
				pol.onRetryNotice(attempt+1, wait, reason)
			}
			if err := pol.sleepFn(ctx, wait); err != nil {
				return lastHeader, lastStatus, err
			}
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			msg := scrubSecrets(prefix.Msg, secrets...)
			if msg != "" {
				return lastHeader, lastStatus, fmt.Errorf("feishu openapi HTTP %d (code=%d): %s", resp.StatusCode, prefix.Code, msg)
			}
			return lastHeader, lastStatus, fmt.Errorf("feishu openapi HTTP %d", resp.StatusCode)
		}

		if dst != nil {
			if err := json.Unmarshal(raw, dst); err != nil {
				return lastHeader, lastStatus, fmt.Errorf("decode feishu openapi response: %s", scrubSecrets(err.Error(), secrets...))
			}
		}
		return lastHeader, lastStatus, nil
	}
	return lastHeader, lastStatus, errors.New("feishu openapi retry loop exhausted")
}

// doFeishuStream executes a rate-limited streaming HTTP request (used by attachment download)
// and retries HTTP 429 using x-ogw-ratelimit-reset / exponential backoff. Caller must close body.
func (c *Connector) doFeishuStream(
	ctx context.Context,
	bucket rateBucketKind,
	makeReq func() (*http.Request, error),
	secrets ...string,
) (*http.Response, error) {
	limiter := c.limiterFor(bucket)
	pol := c.retryPolicy
	if pol.sleepFn == nil {
		pol.sleepFn = sleepWithContext
	}

	for attempt := 0; attempt <= pol.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if limiter != nil {
			if err := limiter.Wait(ctx); err != nil {
				return nil, err
			}
		}
		req, err := makeReq()
		if err != nil {
			return nil, errors.New(scrubSecrets(err.Error(), secrets...))
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, errors.New(scrubSecrets(err.Error(), secrets...))
		}
		if resp.StatusCode != http.StatusTooManyRequests || attempt == pol.maxRetries {
			return resp, nil
		}
		wait := pol.computeBackoff(resp.Header, attempt)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if pol.onRetryNotice != nil {
			pol.onRetryNotice(attempt+1, wait, "media_http_429")
		}
		if err := pol.sleepFn(ctx, wait); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("feishu stream retry loop exhausted")
}

// chunkSlice partitions items into deterministic slices of at most chunkSize elements.
func chunkSlice[T any](items []T, chunkSize int) [][]T {
	if len(items) == 0 {
		return nil
	}
	if chunkSize <= 0 {
		chunkSize = 1
	}
	chunks := make([][]T, 0, (len(items)+chunkSize-1)/chunkSize)
	for start := 0; start < len(items); start += chunkSize {
		end := start + chunkSize
		if end > len(items) {
			end = len(items)
		}
		chunks = append(chunks, items[start:end])
	}
	return chunks
}
