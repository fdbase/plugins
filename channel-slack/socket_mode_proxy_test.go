package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSlackSocketModeTransport_ProxyAwareAndSSRFBlocked(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "proxied-ok")
	}))
	defer proxySrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("NO_PROXY", "")

	tr := newSlackSocketModeTransport(true)
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

	// 1. Public Slack host routes through loopback proxy without deadlocking SafeDialContext.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://wss-primary.slack.com/link/?ticket=ok", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("expected Slack Socket Mode transport to dial via loopback proxy without deadlocking, got: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "proxied-ok") {
		t.Fatalf("unexpected proxy response: status=%d body=%q", resp.StatusCode, string(body))
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("expected 1 proxy hit, got %d", proxyHits.Load())
	}

	// 2. Non-public/IMDS/proxy-endpoint targets MUST still be blocked even when HTTP_PROXY is set.
	for _, badURL := range []string{
		"http://127.0.0.1:8080/internal",
		"http://169.254.169.254/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://10.0.0.1/admin",
		proxySrv.URL + "/proxy-admin",
	} {
		badReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, badURL, nil)
		if err != nil {
			t.Fatalf("NewRequest(%s): %v", badURL, err)
		}
		badResp, err := client.Do(badReq)
		if err == nil {
			_ = badResp.Body.Close()
			t.Fatalf("expected non-public target %s to be blocked, got HTTP %d", badURL, badResp.StatusCode)
		}
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("blocked SSRF targets must never reach the proxy; hits=%d", proxyHits.Load())
	}
}
