package security

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func TestSecuritySSRFAndSecretScrubbing(t *testing.T) {
	// 1. Direct SSRF IP classification checks
	blockedIPs := []string{
		"127.0.0.1",
		"::1",
		"169.254.169.254",
		"10.0.0.1",
		"172.16.0.5",
		"192.168.1.10",
		"100.64.0.1",
		"fd00:ec2::254",
		"fe80::1",
		"0.0.0.0",
	}
	for _, ipStr := range blockedIPs {
		addr := netip.MustParseAddr(ipStr)
		if !IsBlockedIP(addr) {
			t.Fatalf("expected IP %s to be blocked", ipStr)
		}
	}
	if IsBlockedIP(netip.MustParseAddr("1.1.1.1")) {
		t.Fatalf("expected public IP 1.1.1.1 to be allowed")
	}

	// 2. SafeDialContext blocks 127.0.0.1, ::1, and 169.254.169.254 when not whitelisted
	dial := SafeDialContext(nil, nil)
	for _, target := range []string{"127.0.0.1:80", "[::1]:80", "169.254.169.254:80", "localhost:8080", "metadata.google.internal:80"} {
		if _, err := dial(context.Background(), "tcp", target); err == nil {
			t.Fatalf("expected SafeDialContext to block %s", target)
		}
	}

	// 3. NewSafeHTTPClient blocks direct requests to cloud metadata and loopback
	strictClient := NewSafeHTTPClient(DefaultEgressDomains, nil)
	for _, u := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"https://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:8080/api/v1/health",
		"https://evil.example.com/steal",
	} {
		resp, err := strictClient.Get(u)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("expected strictClient to reject %s", u)
		}
	}

	// 4. Cross-allowlist 302 redirect must be blocked!
	evilTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("should-never-reach"))
	}))
	defer evilTarget.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil-outside-allowlist.example/leak", http.StatusFound)
	}))
	defer redirector.Close()

	redirURL, _ := url.Parse(redirector.URL)
	// Allow only the redirector's loopback host as internal, NOT evil-outside-allowlist.example
	clientWithInternal := NewSafeHTTPClient(DefaultEgressDomains, []string{redirURL.Hostname()})
	resp, err := clientWithInternal.Get(redirector.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected cross-allowlist 302 redirect to be blocked")
	}
	if !strings.Contains(err.Error(), "refusing redirect") {
		t.Fatalf("expected redirect refusal error, got: %v", err)
	}

	// 5. Redirect to 169.254.169.254 must also be blocked
	metaRedirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer metaRedirector.Close()
	metaURL, _ := url.Parse(metaRedirector.URL)
	clientMeta := NewSafeHTTPClient(DefaultEgressDomains, []string{metaURL.Hostname()})
	resp, err = clientMeta.Get(metaRedirector.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected redirect to 169.254.169.254 to be blocked")
	}

	// 6. Secret scrubbing checks
	secretID := "AKID_SUPER_SECRET_12345"
	secretKey := "SK_TOP_SECRET_67890"
	pat := "fdb_pat_999888777"
	rawLog := "req failed: Authorization: Bearer " + pat +
		" Cookie: sid=xyz X-TC-Key=" + secretID +
		" url=https://user:pass@api.meeting.qq.com/v1/records?secret_key=" + secretKey +
		" body=" + secretKey
	scrubbed := ScrubSecrets(rawLog, secretID, secretKey, pat)
	for _, leaked := range []string{secretID, secretKey, pat, "sid=xyz", "user:pass"} {
		if strings.Contains(scrubbed, leaked) {
			t.Fatalf("secret %q leaked in scrubbed output: %s", leaked, scrubbed)
		}
	}
}
