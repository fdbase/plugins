package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewSSRFSafeHTTPClient_TrustedControlPlaneBypassesProxyAndBlocksSSRF(t *testing.T) {
	const pluginTok = "webhook-ingest-master-plugin-token"

	var proxyHits atomic.Int32
	var tokenLeakedToProxy atomic.Bool
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if r.Header.Get("X-FDBase-Plugin-Token") != "" {
			tokenLeakedToProxy.Store(true)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "via-proxy")
	}))
	defer proxySrv.Close()

	var cpHits atomic.Int32
	cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-FDBase-Plugin-Token") != pluginTok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		cpHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "cp-ok")
	}))
	defer cpSrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("NO_PROXY", "")

	client := NewSSRFSafeHTTPClient(SSRFPolicy{
		TrustedControlPlane: cpSrv.URL,
		AllowTestLoopback:   false, // production mode!
	}, 5*time.Second)

	// 1. TrustedControlPlane request MUST bypass ambient HTTP_PROXY and never leak X-FDBase-Plugin-Token to proxy.
	cpReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, cpSrv.URL+"/api/v1/ingest", nil)
	if err != nil {
		t.Fatalf("NewRequest(cp): %v", err)
	}
	cpReq.Header.Set("X-FDBase-Plugin-Token", pluginTok)
	cpResp, err := client.Do(cpReq)
	if err != nil {
		t.Fatalf("expected TrustedControlPlane request to succeed directly, got: %v", err)
	}
	_, _ = io.ReadAll(cpResp.Body)
	_ = cpResp.Body.Close()
	if cpResp.StatusCode != http.StatusOK || cpHits.Load() != 1 {
		t.Fatalf("expected 1 direct CP hit with 200, got status=%d cpHits=%d", cpResp.StatusCode, cpHits.Load())
	}
	if proxyHits.Load() != 0 || tokenLeakedToProxy.Load() {
		t.Fatalf("TrustedControlPlane request MUST bypass ambient HTTP_PROXY (proxyHits=%d leaked=%v)", proxyHits.Load(), tokenLeakedToProxy.Load())
	}

	// 2. Metadata, private, loopback, and direct-proxy targets MUST be blocked even when TrustedControlPlane + HTTP_PROXY are both set!
	for _, badURL := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://10.0.0.5/internal",
		"http://127.0.0.1:9999/other-service",
		proxySrv.URL + "/proxy-admin",
	} {
		badReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, badURL, nil)
		if err != nil {
			t.Fatalf("NewRequest(%s): %v", badURL, err)
		}
		badResp, err := client.Do(badReq)
		if err == nil {
			_ = badResp.Body.Close()
			t.Fatalf("expected SSRF target %s to be blocked with TrustedControlPlane+HTTP_PROXY set, got HTTP %d", badURL, badResp.StatusCode)
		}
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("blocked SSRF targets must never reach proxy; proxyHits=%d", proxyHits.Load())
	}

	// 3. Normal public outbound target still routes cleanly through loopback HTTP_PROXY without deadlocking.
	pubReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://api.example.com/audio.wav", nil)
	if err != nil {
		t.Fatalf("NewRequest(pub): %v", err)
	}
	pubResp, err := client.Do(pubReq)
	if err != nil {
		t.Fatalf("expected public target via loopback proxy to succeed, got: %v", err)
	}
	_, _ = io.ReadAll(pubResp.Body)
	_ = pubResp.Body.Close()
	if pubResp.StatusCode != http.StatusOK || proxyHits.Load() != 1 {
		t.Fatalf("expected public target to go via proxy once, got status=%d proxyHits=%d", pubResp.StatusCode, proxyHits.Load())
	}
}
