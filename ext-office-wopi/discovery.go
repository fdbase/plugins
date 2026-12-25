package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxDiscoveryXMLBytes = 2 << 20
	discoveryCacheTTL    = 10 * time.Minute
)

var (
	// SupportedOfficeExtensions lists the canonical file extensions advertised in fdbase-extension.json.
	SupportedOfficeExtensions = map[string]struct{}{
		"docx": {}, "doc": {}, "odt": {},
		"xlsx": {}, "xls": {}, "xlsm": {}, "ods": {},
		"pptx": {}, "ppt": {}, "odp": {},
	}

	reWOPIPlaceholder = regexp.MustCompile(`<[^>]*>`)
)

// DiscoveryXML models the standard MS-WOPI /hosting/discovery XML document.
type DiscoveryXML struct {
	XMLName xml.Name           `xml:"wopi-discovery"`
	NetZone []DiscoveryNetZone `xml:"net-zone"`
}

type DiscoveryNetZone struct {
	Name string         `xml:"name,attr"`
	Apps []DiscoveryApp `xml:"app"`
}

type DiscoveryApp struct {
	Name    string            `xml:"name,attr"`
	Actions []DiscoveryAction `xml:"action"`
}

type DiscoveryAction struct {
	Name    string `xml:"name,attr"`
	Ext     string `xml:"ext,attr"`
	Default bool   `xml:"default,attr"`
	URLSrc  string `xml:"urlsrc,attr"`
}

// DiscoveryIndex maps (ext, action) -> urlsrc.
type DiscoveryIndex struct {
	FetchedAt time.Time
	Actions   map[string]map[string]string // ext -> action -> urlsrc
}

// ParseDiscoveryXML parses standard WOPI discovery XML into a fast lookup index.
func ParseDiscoveryXML(data []byte, fetchedAt time.Time) (*DiscoveryIndex, error) {
	if len(data) == 0 {
		return nil, errors.New("empty wopi discovery xml")
	}
	var doc DiscoveryXML
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse wopi discovery xml: %w", err)
	}
	idx := &DiscoveryIndex{
		FetchedAt: fetchedAt,
		Actions:   make(map[string]map[string]string),
	}
	for _, nz := range doc.NetZone {
		for _, app := range nz.Apps {
			for _, act := range app.Actions {
				ext := normalizeExtension(act.Ext)
				name := strings.ToLower(strings.TrimSpace(act.Name))
				rawURL := strings.TrimSpace(act.URLSrc)
				if ext == "" || name == "" || rawURL == "" {
					continue
				}
				if idx.Actions[ext] == nil {
					idx.Actions[ext] = make(map[string]string)
				}
				// Prefer default action or first seen entry.
				if _, exists := idx.Actions[ext][name]; !exists || act.Default {
					idx.Actions[ext][name] = rawURL
				}
			}
		}
	}
	if len(idx.Actions) == 0 {
		return nil, errors.New("wopi discovery xml contained no usable <action> entries")
	}
	return idx, nil
}

// ResolveAction looks up the raw urlsrc for an extension and requested mode ("view" or "edit").
func (idx *DiscoveryIndex) ResolveAction(ext, mode string) (string, error) {
	if idx == nil {
		return "", errors.New("wopi discovery index is nil")
	}
	normExt := normalizeExtension(ext)
	if normExt == "" {
		return "", errors.New("file extension is required")
	}
	byAction := idx.Actions[normExt]
	if len(byAction) == 0 {
		return "", fmt.Errorf("unsupported wopi extension .%s", normExt)
	}
	normMode := strings.ToLower(strings.TrimSpace(mode))
	if normMode == "" {
		normMode = "view"
	}
	// Exact match first.
	if u, ok := byAction[normMode]; ok {
		return u, nil
	}
	// Collabora Online commonly advertises only action="edit" (read-only enforced via CheckFileInfo.UserCanWrite=false).
	if normMode == "view" {
		for _, fallback := range []string{"embedview", "edit", "view_comment"} {
			if u, ok := byAction[fallback]; ok {
				return u, nil
			}
		}
	}
	if normMode == "edit" {
		if u, ok := byAction["editnew"]; ok {
			return u, nil
		}
	}
	return "", fmt.Errorf("wopi engine has no %q action for extension .%s", normMode, normExt)
}

// SupportedExtensions returns sorted extensions present in both Discovery XML and SupportedOfficeExtensions.
func (idx *DiscoveryIndex) SupportedExtensions() []string {
	if idx == nil {
		return nil
	}
	var out []string
	for ext := range idx.Actions {
		if _, ok := SupportedOfficeExtensions[ext]; ok {
			out = append(out, "."+ext)
		}
	}
	sort.Strings(out)
	return out
}

// BuildPublicActionURL strips WOPI <placeholder=VALUE&> tokens, rewrites the internal
// engine URL origin to engine_public_url (preventing NAT hairpin), injects the internal
// WOPISrc callback URL, and guarantees access_token is NEVER in the query string.
func BuildPublicActionURL(rawURLSrc, engineInternalURL, enginePublicURL, wopiCallbackBaseURL, fileID string) (actionURL, wopiSrc, engineOrigin string, err error) {
	if strings.TrimSpace(rawURLSrc) == "" {
		return "", "", "", errors.New("empty urlsrc")
	}
	if strings.TrimSpace(fileID) == "" {
		return "", "", "", errors.New("file_id is required")
	}
	pubURL, err := parseStrictBaseURL(enginePublicURL, "engine_public_url")
	if err != nil {
		return "", "", "", err
	}
	intURL, err := parseStrictBaseURL(engineInternalURL, "engine_internal_url")
	if err != nil {
		return "", "", "", err
	}
	cbURL, err := parseStrictBaseURL(wopiCallbackBaseURL, "wopi_callback_base_url")
	if err != nil {
		return "", "", "", err
	}

	// 1. Clean <placeholder=VALUE&> segments from raw urlsrc before url.Parse.
	cleanedRaw := cleanWOPIPlaceholders(rawURLSrc)
	parsedSrc, err := url.Parse(cleanedRaw)
	if err != nil || parsedSrc.Scheme == "" || parsedSrc.Host == "" {
		return "", "", "", fmt.Errorf("invalid discovery urlsrc %q", rawURLSrc)
	}

	// 2. Rewrite origin from internal engine host (or whatever host Collabora/ONLYOFFICE advertised)
	// to the browser-facing engine_public_url to avoid NAT hairpinning.
	relPath := parsedSrc.Path
	intPrefix := strings.TrimRight(intURL.Path, "/")
	if intPrefix != "" && strings.HasPrefix(relPath, intPrefix+"/") {
		relPath = strings.TrimPrefix(relPath, intPrefix)
	}
	pubPrefix := strings.TrimRight(pubURL.Path, "/")
	if pubPrefix != "" && !strings.HasPrefix(relPath, pubPrefix+"/") && relPath != pubPrefix {
		relPath = pubPrefix + "/" + strings.TrimLeft(relPath, "/")
	}

	parsedSrc.Scheme = pubURL.Scheme
	parsedSrc.Host = pubURL.Host
	parsedSrc.User = nil
	parsedSrc.Path = relPath

	// 3. Build internal WOPISrc callback URL (Engine -> ext-office-wopi).
	wopiSrc = strings.TrimRight(cbURL.String(), "/") + "/wopi/files/" + url.PathEscape(fileID)

	// 4. Rebuild query parameters cleanly: strip any pre-existing WOPISrc or access_token.
	q := parsedSrc.Query()
	for k := range q {
		if strings.EqualFold(k, "WOPISrc") || strings.EqualFold(k, "access_token") || strings.EqualFold(k, "access_token_ttl") {
			q.Del(k)
		}
	}
	q.Set("WOPISrc", wopiSrc)
	parsedSrc.RawQuery = q.Encode()
	parsedSrc.Fragment = ""

	engineOrigin = pubURL.Scheme + "://" + pubURL.Host
	return parsedSrc.String(), wopiSrc, engineOrigin, nil
}

func cleanWOPIPlaceholders(rawURLSrc string) string {
	base, rawQuery, hasQuery := strings.Cut(strings.TrimSpace(rawURLSrc), "?")
	if !hasQuery {
		return base
	}
	cleaned := reWOPIPlaceholder.ReplaceAllString(rawQuery, "")
	parts := strings.Split(cleaned, "&")
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		kept = append(kept, p)
	}
	if len(kept) == 0 {
		return base
	}
	return base + "?" + strings.Join(kept, "&")
}

func parseStrictBaseURL(raw, fieldName string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%s is required", fieldName)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %w", fieldName, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%s must use http or https scheme", fieldName)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("%s must include a host", fieldName)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%s must not embed credentials", fieldName)
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u, nil
}

func normalizeExtension(extOrFilename string) string {
	s := strings.TrimSpace(extOrFilename)
	if s == "" {
		return ""
	}
	if strings.Contains(s, ".") {
		s = path.Ext(s)
	}
	s = strings.TrimPrefix(strings.ToLower(s), ".")
	return s
}

func isSupportedOfficeFilename(filename string) (string, bool) {
	ext := normalizeExtension(filename)
	if ext == "" {
		return "", false
	}
	_, ok := SupportedOfficeExtensions[ext]
	return ext, ok
}

// DiscoveryClient fetches and caches ${engine_internal_url}/hosting/discovery XML.
type DiscoveryClient struct {
	httpClient *http.Client
	ttl        time.Duration
	now        func() time.Time

	mu    sync.RWMutex
	cache map[string]*DiscoveryIndex
}

func NewDiscoveryClient(httpClient *http.Client, ttl time.Duration, now func() time.Time) *DiscoveryClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	if ttl <= 0 {
		ttl = discoveryCacheTTL
	}
	if now == nil {
		now = time.Now
	}
	return &DiscoveryClient{
		httpClient: httpClient,
		ttl:        ttl,
		now:        now,
		cache:      make(map[string]*DiscoveryIndex),
	}
}

// Get fetches or returns a cached DiscoveryIndex for engineInternalURL.
func (d *DiscoveryClient) Get(ctx context.Context, engineInternalURL string) (*DiscoveryIndex, error) {
	baseURL, err := parseStrictBaseURL(engineInternalURL, "engine_internal_url")
	if err != nil {
		return nil, err
	}
	key := strings.TrimRight(baseURL.String(), "/")

	d.mu.RLock()
	if cached, ok := d.cache[key]; ok && d.now().Sub(cached.FetchedAt) < d.ttl {
		d.mu.RUnlock()
		return cached, nil
	}
	d.mu.RUnlock()

	endpoint := key + "/hosting/discovery"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build discovery request: %w", err)
	}
	req.Header.Set("Accept", "application/xml, text/xml")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch wopi discovery from %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("wopi discovery %s returned HTTP %d", endpoint, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryXMLBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read wopi discovery body: %w", err)
	}
	if len(body) > maxDiscoveryXMLBytes {
		return nil, fmt.Errorf("wopi discovery xml exceeds %d bytes limit", maxDiscoveryXMLBytes)
	}

	idx, err := ParseDiscoveryXML(body, d.now())
	if err != nil {
		return nil, err
	}

	d.mu.Lock()
	d.cache[key] = idx
	d.mu.Unlock()
	return idx, nil
}

// Invalidate clears cached discovery XML for the given engine URL (or all if empty).
func (d *DiscoveryClient) Invalidate(engineInternalURL string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if strings.TrimSpace(engineInternalURL) == "" {
		clear(d.cache)
		return
	}
	delete(d.cache, strings.TrimRight(strings.TrimSpace(engineInternalURL), "/"))
}
