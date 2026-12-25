package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	EngineKindCollabora  = "collabora"
	EngineKindOnlyOffice = "onlyoffice"

	// HardOnlyOfficeMinVersion is the immutable security floor preventing deployment
	// of ONLYOFFICE 9.4.x builds affected by the Rapid7 privilege-escalation chain.
	HardOnlyOfficeMinVersion = "10.0.0"

	maxVersionProbeBytes = 256 << 10
	versionCacheTTL      = 5 * time.Minute
)

var (
	ErrOnlyOfficeVersionBlocked = errors.New("onlyoffice version violates >= 10.0.0 security redline")
	reSemVerExtract             = regexp.MustCompile(`\bv?(\d+)\.(\d+)(?:\.(\d+))?`)
)

// SemVer represents a major.minor.patch version tuple.
type SemVer struct {
	Major int
	Minor int
	Patch int
}

func (v SemVer) String() string {
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
}

// Compare returns -1 if v < other, 0 if v == other, +1 if v > other.
func (v SemVer) Compare(other SemVer) int {
	if v.Major != other.Major {
		if v.Major < other.Major {
			return -1
		}
		return 1
	}
	if v.Minor != other.Minor {
		if v.Minor < other.Minor {
			return -1
		}
		return 1
	}
	if v.Patch != other.Patch {
		if v.Patch < other.Patch {
			return -1
		}
		return 1
	}
	return 0
}

// ParseSemVer parses strings like "10.0.0", "v10.0.1.42", "9.4.2-hotfix", or "ONLYOFFICE/10.0.0".
func ParseSemVer(raw string) (SemVer, error) {
	m := reSemVerExtract.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) < 3 {
		return SemVer{}, fmt.Errorf("unparseable version string %q", raw)
	}
	major, err := strconv.Atoi(m[1])
	if err != nil {
		return SemVer{}, fmt.Errorf("invalid major version in %q", raw)
	}
	minor, err := strconv.Atoi(m[2])
	if err != nil {
		return SemVer{}, fmt.Errorf("invalid minor version in %q", raw)
	}
	patch := 0
	if len(m) >= 4 && m[3] != "" {
		patch, err = strconv.Atoi(m[3])
		if err != nil {
			return SemVer{}, fmt.Errorf("invalid patch version in %q", raw)
		}
	}
	return SemVer{Major: major, Minor: minor, Patch: patch}, nil
}

// EffectiveOnlyOfficeMinVersion computes the active minimum ONLYOFFICE version,
// strictly clamping any lower configuration value up to HardOnlyOfficeMinVersion (10.0.0).
func EffectiveOnlyOfficeMinVersion(configured string) SemVer {
	floor, _ := ParseSemVer(HardOnlyOfficeMinVersion)
	if strings.TrimSpace(configured) == "" {
		return floor
	}
	parsed, err := ParseSemVer(configured)
	if err != nil || parsed.Compare(floor) < 0 {
		return floor
	}
	return parsed
}

// ValidateOnlyOfficeVersion enforces the >= 10.0.0 security floor (and any stricter
// configured minimum) to block vulnerable ONLYOFFICE 9.4.x deployments.
func ValidateOnlyOfficeVersion(detectedRaw, configuredMin string) (SemVer, error) {
	minVer := EffectiveOnlyOfficeMinVersion(configuredMin)
	if strings.TrimSpace(detectedRaw) == "" {
		return SemVer{}, fmt.Errorf("%w: could not determine ONLYOFFICE server version (required >= %s)", ErrOnlyOfficeVersionBlocked, minVer)
	}
	detected, err := ParseSemVer(detectedRaw)
	if err != nil {
		return SemVer{}, fmt.Errorf("%w: invalid ONLYOFFICE version %q (required >= %s)", ErrOnlyOfficeVersionBlocked, detectedRaw, minVer)
	}
	if detected.Compare(minVer) < 0 {
		return detected, fmt.Errorf(
			"%w: ONLYOFFICE %s is below minimum required %s (9.4.x and <10.0.0 builds are blocked due to privilege-escalation vulnerabilities; upgrade to onlyoffice/documentserver >= 10.0.0 or use Collabora Online)",
			ErrOnlyOfficeVersionBlocked, detected, minVer,
		)
	}
	return detected, nil
}

// VersionCheckResult summarizes an engine version guard check.
type VersionCheckResult struct {
	EngineKind string `json:"engine_kind"`
	Detected   string `json:"detected_version,omitempty"`
	Minimum    string `json:"minimum_version,omitempty"`
	Allowed    bool   `json:"allowed"`
	Message    string `json:"message,omitempty"`
}

// VersionGuard probes and caches ONLYOFFICE version verification.
type VersionGuard struct {
	httpClient *http.Client
	now        func() time.Time

	mu        sync.RWMutex
	cachedKey string
	cachedRes VersionCheckResult
	cachedAt  time.Time
}

func NewVersionGuard(httpClient *http.Client, now func() time.Time) *VersionGuard {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	if now == nil {
		now = time.Now
	}
	return &VersionGuard{
		httpClient: httpClient,
		now:        now,
	}
}

// Verify checks engine security version compliance.
// For Collabora Online it passes immediately; for ONLYOFFICE it probes the internal
// engine URL and refuses any build < 10.0.0 (or configured minimum if higher).
func (g *VersionGuard) Verify(ctx context.Context, engineKind, internalURL, configuredMin string) (VersionCheckResult, error) {
	kind := strings.ToLower(strings.TrimSpace(engineKind))
	if kind == "" {
		kind = EngineKindCollabora
	}
	if kind != EngineKindOnlyOffice {
		return VersionCheckResult{
			EngineKind: kind,
			Allowed:    true,
			Message:    "collabora engine active",
		}, nil
	}

	minVer := EffectiveOnlyOfficeMinVersion(configuredMin)
	cacheKey := strings.TrimRight(strings.TrimSpace(internalURL), "/") + "|" + minVer.String()

	g.mu.RLock()
	if g.cachedKey == cacheKey && g.cachedRes.Allowed && g.now().Sub(g.cachedAt) < versionCacheTTL {
		res := g.cachedRes
		g.mu.RUnlock()
		return res, nil
	}
	g.mu.RUnlock()

	detectedRaw, probeErr := g.probeOnlyOfficeVersion(ctx, internalURL)
	if probeErr != nil {
		res := VersionCheckResult{
			EngineKind: EngineKindOnlyOffice,
			Minimum:    minVer.String(),
			Allowed:    false,
			Message:    probeErr.Error(),
		}
		return res, fmt.Errorf("%w: %v", ErrOnlyOfficeVersionBlocked, probeErr)
	}

	parsed, err := ValidateOnlyOfficeVersion(detectedRaw, minVer.String())
	if err != nil {
		res := VersionCheckResult{
			EngineKind: EngineKindOnlyOffice,
			Detected:   parsed.String(),
			Minimum:    minVer.String(),
			Allowed:    false,
			Message:    err.Error(),
		}
		return res, err
	}

	res := VersionCheckResult{
		EngineKind: EngineKindOnlyOffice,
		Detected:   parsed.String(),
		Minimum:    minVer.String(),
		Allowed:    true,
		Message:    fmt.Sprintf("ONLYOFFICE %s satisfies >= %s security baseline", parsed, minVer),
	}
	g.mu.Lock()
	g.cachedKey = cacheKey
	g.cachedRes = res
	g.cachedAt = g.now()
	g.mu.Unlock()
	return res, nil
}

func (g *VersionGuard) probeOnlyOfficeVersion(ctx context.Context, internalURL string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(internalURL), "/")
	if base == "" {
		return "", errors.New("engine_internal_url is required to probe ONLYOFFICE version")
	}

	// Probe endpoints in order: /info/info.json -> /healthcheck -> /hosting/discovery.
	endpoints := []string{
		base + "/info/info.json",
		base + "/healthcheck",
		base + "/hosting/discovery",
	}

	var lastErr error
	for _, ep := range endpoints {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep, nil)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := g.httpClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxVersionProbeBytes))
		_ = resp.Body.Close()

		// 1. Check standard ONLYOFFICE response headers first.
		for _, hdr := range []string{"X-DocumentServer-Version", "X-OnlyOffice-Version", "X-WOPI-ServerVersion"} {
			if v := strings.TrimSpace(resp.Header.Get(hdr)); v != "" {
				if _, err := ParseSemVer(v); err == nil {
					return v, nil
				}
			}
		}

		if readErr != nil || resp.StatusCode >= 400 {
			lastErr = fmt.Errorf("probe %s returned status %d", ep, resp.StatusCode)
			continue
		}

		// 2. Parse JSON info payload (e.g. /info/info.json -> {"version":"10.0.0"} or {"serverInfo":{"version":...}}).
		trimmed := strings.TrimSpace(string(body))
		if strings.HasPrefix(trimmed, "{") {
			if ver := extractVersionFromJSON(body); ver != "" {
				return ver, nil
			}
		}
	}

	if lastErr != nil {
		return "", fmt.Errorf("unable to verify ONLYOFFICE version from %s: %w", base, lastErr)
	}
	return "", fmt.Errorf("ONLYOFFICE server at %s did not report a recognizable version header or /info/info.json payload", base)
}

func extractVersionFromJSON(data []byte) string {
	var top map[string]any
	if err := json.Unmarshal(data, &top); err != nil {
		return ""
	}
	for _, key := range []string{"version", "buildVersion", "serverVersion"} {
		if raw, ok := top[key].(string); ok && strings.TrimSpace(raw) != "" {
			if _, err := ParseSemVer(raw); err == nil {
				return strings.TrimSpace(raw)
			}
		}
	}
	if info, ok := top["serverInfo"].(map[string]any); ok {
		for _, key := range []string{"version", "buildVersion"} {
			if raw, ok := info[key].(string); ok && strings.TrimSpace(raw) != "" {
				if _, err := ParseSemVer(raw); err == nil {
					return strings.TrimSpace(raw)
				}
			}
		}
	}
	return ""
}
