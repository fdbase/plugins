package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOAuth2TokenSource_PreservesRotatedRefreshTokenAndSingleflight(t *testing.T) {
	var calls atomic.Int32
	var seenRefresh []string
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		n := calls.Add(1)
		// Slight delay so concurrent goroutines hit singleflight simultaneously.
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		seenRefresh = append(seenRefresh, r.FormValue("refresh_token"))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-token-v1",
				"refresh_token": "refresh-token-rotated-v2",
				"expires_in":    120,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "access-token-v2",
			"refresh_token": "refresh-token-rotated-v3",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	ts, err := newOAuth2TokenSource(Config{
		OAuthEndpointURL:  srv.URL + "/token",
		OAuthClientID:     "client-1",
		OAuthClientSecret: "secret-1",
		OAuthRefreshToken: "refresh-token-initial-v1",
		AllowCustomBase:   true,
		Now: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		},
	}, nil, srv.Client())
	if err != nil {
		t.Fatalf("newOAuth2TokenSource: %v", err)
	}

	// 1. Concurrent Token() calls coalesce via singleflight into a SINGLE refresh HTTP request.
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	toks := make(chan string, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tok, tErr := ts.Token(context.Background())
			if tErr != nil {
				errs <- tErr
				return
			}
			toks <- tok
		}()
	}
	wg.Wait()
	close(errs)
	close(toks)
	for err := range errs {
		t.Fatalf("concurrent Token() error: %v", err)
	}
	for tok := range toks {
		if tok != "access-token-v1" {
			t.Fatalf("expected access-token-v1, got %q", tok)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce %d concurrent calls into 1 refresh, got %d", workers, calls.Load())
	}
	if got := ts.RefreshToken(); got != "refresh-token-rotated-v2" {
		t.Fatalf("expected rotated refresh_token to be preserved, got %q", got)
	}

	// 2. Advance clock past expiry and refresh again -> MUST send rotated refresh_token v2!
	nowMu.Lock()
	now = now.Add(5 * time.Minute)
	nowMu.Unlock()

	tok2, err := ts.Token(context.Background())
	if err != nil {
		t.Fatalf("second Token(): %v", err)
	}
	if tok2 != "access-token-v2" {
		t.Fatalf("expected access-token-v2, got %q", tok2)
	}
	if got := ts.RefreshToken(); got != "refresh-token-rotated-v3" {
		t.Fatalf("expected refresh-token-rotated-v3, got %q", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenRefresh) != 2 || seenRefresh[0] != "refresh-token-initial-v1" || seenRefresh[1] != "refresh-token-rotated-v2" {
		t.Fatalf("unexpected refresh token sequence: %v", seenRefresh)
	}
}
