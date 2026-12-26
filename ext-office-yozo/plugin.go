package main

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultYozoSlug         = "ext-office-yozo"
	toolYozoPreview         = "office.yozo_preview"
	toolYozoStatus          = "office.yozo_status"
	defaultConvertType      = "html_hd"
	defaultPreviewCacheTTL  = 30 * time.Minute
	maxPreviewCacheEntries  = 512
	maxYozoRespBytes        = 2 << 20
	headerFDBasePluginToken = "X-FDBase-Plugin-Token"
)

var yozoSupportedExtensions = map[string]struct{}{
	".docx": {},
	".doc":  {},
	".xlsx": {},
	".xls":  {},
	".pptx": {},
	".ppt":  {},
	".ofd":  {},
	".uof":  {},
	".pdf":  {},
}

// yozoConvertTypeCode maps high-level preview modes to Yozo DCS REST convertType codes.
var yozoConvertTypeCode = map[string]string{
	"html_hd":       "61", // High-definition HTML preview
	"pdf":           "20", // PDF preview
	"html_standard": "0",  // Standard HTML preview
}

// Config configures the Yozo DCS thin preview adapter sidecar.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	DCSEndpoint       string
	APIKey            string
	ConvertType       string
	WatermarkText     string
	WatermarkEnabled  bool
	CacheTTL          time.Duration
	HeartbeatInterval time.Duration
	HTTPClient        *http.Client
	AllowCustomBase   bool // test / enterprise LAN seam for private endpoints
	AllowPrivateVFS   bool // test / local FDBase sidecar VFS stream seam
	Now               func() time.Time
}

// YozoPreviewInput is the input schema for office.yozo_preview.
type YozoPreviewInput struct {
	FileID       string            `json:"file_id"`
	Filename     string            `json:"filename"`
	SHA256       string            `json:"sha256,omitempty"`
	VFSStreamURL string            `json:"vfs_stream_url"`
	PluginToken  string            `json:"plugin_token,omitempty"`
	UserName     string            `json:"user_name,omitempty"`
	ConvertType  string            `json:"convert_type,omitempty"`
	Config       map[string]any    `json:"config,omitempty"`
	Secrets      map[string]string `json:"secrets,omitempty"`
}

// YozoPreviewOutput is returned by office.yozo_preview for iframe rendering.
type YozoPreviewOutput struct {
	PreviewURL       string    `json:"preview_url"`
	ConvertType      string    `json:"convert_type"`
	DCSConvertCode   string    `json:"dcs_convert_code"`
	FileID           string    `json:"file_id"`
	SHA256           string    `json:"sha256"`
	CacheHit         bool      `json:"cache_hit"`
	WatermarkApplied bool      `json:"watermark_applied"`
	WatermarkText    string    `json:"watermark_text,omitempty"`
	ExpiresAt        time.Time `json:"expires_at"`
}

// YozoStatusInput is the input schema for office.yozo_status.
type YozoStatusInput struct {
	Config  map[string]any    `json:"config,omitempty"`
	Secrets map[string]string `json:"secrets,omitempty"`
}

// YozoStatusOutput is returned by office.yozo_status.
type YozoStatusOutput struct {
	OK                  bool      `json:"ok"`
	Status              string    `json:"status"`
	DCSEndpoint         string    `json:"dcs_endpoint,omitempty"`
	ConvertType         string    `json:"convert_type"`
	WatermarkEnabled    bool      `json:"watermark_enabled"`
	CacheEntries        int       `json:"cache_entries"`
	SupportedExtensions []string  `json:"supported_extensions"`
	Message             string    `json:"message"`
	CheckedAt           time.Time `json:"checked_at"`
}

type cachedPreviewEntry struct {
	previewURL string
	sha256Hex  string
	expiresAt  time.Time
}

type resolvedYozoRuntimeConfig struct {
	DCSEndpoint      string
	APIKey           string
	ConvertType      string
	WatermarkText    string
	WatermarkEnabled bool
}

// Adapter implements the Yozo DCS thin preview sidecar over ext/wire v2.
type Adapter struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client
	vfsClient  *http.Client

	mu      sync.RWMutex
	runtime resolvedYozoRuntimeConfig
	cache   map[string]cachedPreviewEntry
}

// NewAdapter builds a configured Yozo DCS preview adapter.
func NewAdapter(cfg Config) (*Adapter, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded yozo manifest: %w", err)
	}
	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = m.Slug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = m.Version
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = string(extsdk.TransportReverseWS)
	}
	if strings.TrimSpace(cfg.ConvertType) == "" {
		cfg.ConvertType = defaultConvertType
	}
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = defaultPreviewCacheTTL
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}

	mCopy := *m
	mCopy.Slug = cfg.Slug
	mCopy.Version = cfg.Version
	if cfg.Endpoint != "" {
		mCopy.Runtime.Endpoint = cfg.Endpoint
	}
	switch cfg.Transport {
	case string(extsdk.TransportUnixSocket):
		mCopy.Runtime.Transport = extsdk.TransportUnixSocket
	case string(extsdk.TransportStreamableHTTP):
		mCopy.Runtime.Transport = extsdk.TransportStreamableHTTP
	default:
		mCopy.Runtime.Transport = extsdk.TransportReverseWS
	}

	a := &Adapter{
		cfg:        cfg,
		manifest:   &mCopy,
		httpClient: newHardenedHTTPClient(cfg.AllowCustomBase, cfg.HTTPClient),
		vfsClient:  newHardenedHTTPClient(cfg.AllowCustomBase || cfg.AllowPrivateVFS, cfg.HTTPClient),
		runtime: resolvedYozoRuntimeConfig{
			DCSEndpoint:      strings.TrimRight(strings.TrimSpace(cfg.DCSEndpoint), "/"),
			APIKey:           strings.TrimSpace(cfg.APIKey),
			ConvertType:      strings.TrimSpace(cfg.ConvertType),
			WatermarkText:    strings.TrimSpace(cfg.WatermarkText),
			WatermarkEnabled: cfg.WatermarkEnabled,
		},
		cache: make(map[string]cachedPreviewEntry),
	}

	a.client = wireclient.New(wireclient.Config{
		Slug:              cfg.Slug,
		Version:           cfg.Version,
		Transport:         cfg.Transport,
		Endpoint:          cfg.Endpoint,
		SocketPath:        cfg.SocketPath,
		Token:             cfg.Token,
		HeartbeatInterval: cfg.HeartbeatInterval,
		Reconnect:         true,
		Manifest:          &mCopy,
		Capabilities: []string{
			"cap.office.preview/v1",
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodPluginHealth,
		},
	})

	a.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   "yozo dcs preview adapter ready",
			CheckedAt: a.cfg.Now(),
		}
	}).HandleTools(yozoToolSpecs(cfg.Slug), a.executeTool)

	return a, nil
}

func yozoToolSpecs(slug string) []extsdk.ToolSpec {
	return []extsdk.ToolSpec{
		{
			Name:           toolYozoPreview,
			Title:          "Generate Yozo DCS Document Preview",
			Description:    "Stream a VFS document to customer-hosted Yozo DCS for HTML/PDF preview with SHA-256 URL caching and optional watermark.",
			PluginSlug:     slug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"vfs:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"file_id", "filename", "vfs_stream_url"},
				"properties": map[string]any{
					"file_id":        map[string]any{"type": "string"},
					"filename":       map[string]any{"type": "string"},
					"sha256":         map[string]any{"type": "string"},
					"vfs_stream_url": map[string]any{"type": "string", "format": "uri"},
					"user_name":      map[string]any{"type": "string"},
					"convert_type":   map[string]any{"type": "string", "enum": []string{"html_hd", "pdf", "html_standard"}},
				},
			},
		},
		{
			Name:           toolYozoStatus,
			Title:          "Check Yozo DCS Status",
			Description:    "Check Yozo DCS endpoint reachability, configuration validity, and preview cache stats.",
			PluginSlug:     slug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"vfs:read"},
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}
}

// Run starts the ext/wire v2 sidecar session.
func (a *Adapter) Run(ctx context.Context) error {
	defer a.Close()
	err := a.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close releases idle outbound HTTP connections.
func (a *Adapter) Close() {
	if a.httpClient != nil {
		a.httpClient.CloseIdleConnections()
	}
	if a.vfsClient != nil {
		a.vfsClient.CloseIdleConnections()
	}
}

// ManifestV2 returns the validated ManifestV2 for this plugin.
func (a *Adapter) ManifestV2() *extsdk.ManifestV2 { return a.manifest }

// Dispatch exposes direct wire v2 RPC dispatch for deterministic unit tests.
func (a *Adapter) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return a.client.Dispatch(ctx, method, params)
}

func (a *Adapter) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case toolYozoPreview:
		var in YozoPreviewInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		out, err := a.generatePreview(ctx, in)
		if err != nil {
			secrets := collectSecretValues(in.Secrets, in.PluginToken, a.currentRuntimeConfig().APIKey)
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), secrets...), IsError: true}, nil
		}
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	case toolYozoStatus:
		var in YozoStatusInput
		if len(inv.Arguments) > 0 {
			if err := json.Unmarshal(inv.Arguments, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
			}
		}
		out := a.checkStatus(ctx, in)
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeMethodNotFound, Message: fmt.Sprintf("unknown tool %q", inv.ToolName)}
	}
}

func (a *Adapter) currentRuntimeConfig() resolvedYozoRuntimeConfig {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.runtime
}

func (a *Adapter) resolveRuntimeConfig(cfg map[string]any, secrets map[string]string, overrideConvertType string) (resolvedYozoRuntimeConfig, error) {
	base := a.currentRuntimeConfig()
	if v, ok := cfg["dcs_endpoint"].(string); ok && strings.TrimSpace(v) != "" {
		base.DCSEndpoint = strings.TrimSpace(v)
	}
	if v, ok := cfg["convert_type"].(string); ok && strings.TrimSpace(v) != "" {
		base.ConvertType = strings.TrimSpace(v)
	}
	if v, ok := cfg["watermark_text"].(string); ok {
		base.WatermarkText = strings.TrimSpace(v)
	}
	if v, ok := cfg["watermark_enabled"].(bool); ok {
		base.WatermarkEnabled = v
	}
	if v := strings.TrimSpace(secrets["api_key"]); v != "" {
		base.APIKey = v
	}
	if strings.TrimSpace(overrideConvertType) != "" {
		base.ConvertType = strings.TrimSpace(overrideConvertType)
	}
	if base.ConvertType == "" {
		base.ConvertType = defaultConvertType
	}
	if _, ok := yozoConvertTypeCode[base.ConvertType]; !ok {
		return base, fmt.Errorf("unsupported convert_type %q", base.ConvertType)
	}
	if base.DCSEndpoint == "" {
		return base, errors.New("dcs_endpoint is required")
	}
	cleanDCS, err := validateEndpointURL(base.DCSEndpoint, a.cfg.AllowCustomBase, "dcs_endpoint")
	if err != nil {
		return base, err
	}
	base.DCSEndpoint = cleanDCS
	if base.APIKey == "" {
		return base, errors.New("api_key is required")
	}

	a.mu.Lock()
	a.runtime = base
	a.mu.Unlock()
	return base, nil
}

func buildPreviewCacheKey(sha256Hex, dcsEndpoint, convertType string, wmEnabled bool, wmText string) string {
	return strings.ToLower(strings.TrimSpace(sha256Hex)) + "\x00" + dcsEndpoint + "\x00" + convertType + "\x00" + fmt.Sprintf("%t", wmEnabled) + "\x00" + wmText
}

func renderWatermarkText(templateText, userName string) string {
	wm := strings.TrimSpace(templateText)
	user := strings.TrimSpace(userName)
	if wm == "" {
		return user
	}
	if user != "" {
		wm = strings.ReplaceAll(wm, "{user}", user)
	}
	return strings.TrimSpace(wm)
}

func (a *Adapter) generatePreview(ctx context.Context, in YozoPreviewInput) (*YozoPreviewOutput, error) {
	rc, err := a.resolveRuntimeConfig(in.Config, in.Secrets, in.ConvertType)
	if err != nil {
		return nil, err
	}
	secretVals := collectSecretValues(in.Secrets, in.PluginToken, rc.APIKey)

	fileID := strings.TrimSpace(in.FileID)
	if fileID == "" {
		return nil, errors.New("file_id is required")
	}
	filename := sanitizeFilename(in.Filename)
	ext := strings.ToLower(filepath.Ext(filename))
	if _, ok := yozoSupportedExtensions[ext]; !ok {
		return nil, fmt.Errorf("unsupported file extension %q for Yozo DCS", ext)
	}

	dcsCode := yozoConvertTypeCode[rc.ConvertType]
	effectiveWM := ""
	if rc.WatermarkEnabled {
		effectiveWM = renderWatermarkText(rc.WatermarkText, in.UserName)
	}

	now := a.cfg.Now()
	shaHex := strings.ToLower(strings.TrimSpace(in.SHA256))
	if shaHex != "" {
		cacheKey := buildPreviewCacheKey(shaHex, rc.DCSEndpoint, rc.ConvertType, rc.WatermarkEnabled, effectiveWM)
		a.mu.RLock()
		cached, ok := a.cache[cacheKey]
		a.mu.RUnlock()
		if ok && now.Before(cached.expiresAt) {
			return &YozoPreviewOutput{
				PreviewURL:       cached.previewURL,
				ConvertType:      rc.ConvertType,
				DCSConvertCode:   dcsCode,
				FileID:           fileID,
				SHA256:           cached.sha256Hex,
				CacheHit:         true,
				WatermarkApplied: rc.WatermarkEnabled && effectiveWM != "",
				WatermarkText:    effectiveWM,
				ExpiresAt:        cached.expiresAt,
			}, nil
		}
	}

	vfsURL, err := validateStreamURL(in.VFSStreamURL, a.cfg.AllowCustomBase || a.cfg.AllowPrivateVFS, "vfs_stream_url")
	if err != nil {
		return nil, err
	}

	// Open source file stream from FDBase VFS.
	vfsReq, err := http.NewRequestWithContext(ctx, http.MethodGet, vfsURL, nil)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	if strings.TrimSpace(in.PluginToken) != "" {
		vfsReq.Header.Set(headerFDBasePluginToken, strings.TrimSpace(in.PluginToken))
	}
	vfsResp, err := a.vfsClient.Do(vfsReq)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	defer vfsResp.Body.Close()

	if vfsResp.StatusCode < 200 || vfsResp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(vfsResp.Body, 4096))
		return nil, fmt.Errorf("VFS source stream returned HTTP %d", vfsResp.StatusCode)
	}

	// Stream VFS bytes directly into multipart POST to Yozo DCS via io.Pipe while computing SHA-256.
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	hasher := sha256.New()
	pipeErrCh := make(chan error, 1)

	go func() {
		defer close(pipeErrCh)
		if wErr := mw.WriteField("convertType", dcsCode); wErr != nil {
			_ = pw.CloseWithError(wErr)
			pipeErrCh <- wErr
			return
		}
		if wErr := mw.WriteField("isAsync", "0"); wErr != nil {
			_ = pw.CloseWithError(wErr)
			pipeErrCh <- wErr
			return
		}
		if wErr := mw.WriteField("htmlTitle", filename); wErr != nil {
			_ = pw.CloseWithError(wErr)
			pipeErrCh <- wErr
			return
		}
		if rc.WatermarkEnabled && effectiveWM != "" {
			_ = mw.WriteField("wmContent", effectiveWM)
			_ = mw.WriteField("wmSize", "24")
			_ = mw.WriteField("wmColor", "#9CA3AF")
			_ = mw.WriteField("wmOpacity", "0.25")
		}
		part, pErr := mw.CreateFormFile("file", filename)
		if pErr != nil {
			_ = pw.CloseWithError(pErr)
			pipeErrCh <- pErr
			return
		}
		if _, cErr := io.Copy(part, io.TeeReader(vfsResp.Body, hasher)); cErr != nil {
			_ = pw.CloseWithError(cErr)
			pipeErrCh <- cErr
			return
		}
		if cErr := mw.Close(); cErr != nil {
			_ = pw.CloseWithError(cErr)
			pipeErrCh <- cErr
			return
		}
		_ = pw.Close()
	}()

	uploadURL := rc.DCSEndpoint + "/composite/upload"
	dcsReq, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, pr)
	if err != nil {
		_ = pr.Close()
		<-pipeErrCh
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	dcsReq.Header.Set("Content-Type", mw.FormDataContentType())
	dcsReq.Header.Set("Authorization", "Bearer "+rc.APIKey)
	dcsReq.Header.Set("X-DCS-API-Key", rc.APIKey)

	dcsResp, err := a.httpClient.Do(dcsReq)
	pipeErr := <-pipeErrCh
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	defer dcsResp.Body.Close()
	if pipeErr != nil {
		return nil, errors.New(scrubSecrets(pipeErr.Error(), secretVals...))
	}

	rawBody, err := readBoundedBody(dcsResp.Body, maxYozoRespBytes)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	if dcsResp.StatusCode < 200 || dcsResp.StatusCode >= 300 {
		return nil, fmt.Errorf("yozo dcs returned HTTP %d: %s", dcsResp.StatusCode, scrubSecrets(string(rawBody), secretVals...))
	}

	var parsed struct {
		Result  int      `json:"result"`
		Message string   `json:"message"`
		Data    []string `json:"data"`
		ViewURL string   `json:"viewUrl"`
	}
	if err := json.Unmarshal(rawBody, &parsed); err != nil {
		return nil, fmt.Errorf("decode yozo dcs response: %s", scrubSecrets(err.Error(), secretVals...))
	}
	if parsed.Result != 0 {
		return nil, fmt.Errorf("yozo dcs conversion failed (result=%d): %s", parsed.Result, scrubSecrets(parsed.Message, secretVals...))
	}

	rawPreviewURL := strings.TrimSpace(parsed.ViewURL)
	if rawPreviewURL == "" && len(parsed.Data) > 0 {
		rawPreviewURL = strings.TrimSpace(parsed.Data[0])
	}
	safePreviewURL, err := validatePreviewResultURL(rawPreviewURL, rc.DCSEndpoint, a.cfg.AllowCustomBase, a.manifest.Permissions.EgressDomains)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}

	computedSHA := hex.EncodeToString(hasher.Sum(nil))
	if shaHex == "" {
		shaHex = computedSHA
	}
	expiresAt := now.Add(a.cfg.CacheTTL)

	cacheKey := buildPreviewCacheKey(shaHex, rc.DCSEndpoint, rc.ConvertType, rc.WatermarkEnabled, effectiveWM)
	a.storeCache(cacheKey, cachedPreviewEntry{
		previewURL: safePreviewURL,
		sha256Hex:  shaHex,
		expiresAt:  expiresAt,
	}, now)

	return &YozoPreviewOutput{
		PreviewURL:       safePreviewURL,
		ConvertType:      rc.ConvertType,
		DCSConvertCode:   dcsCode,
		FileID:           fileID,
		SHA256:           shaHex,
		CacheHit:         false,
		WatermarkApplied: rc.WatermarkEnabled && effectiveWM != "",
		WatermarkText:    effectiveWM,
		ExpiresAt:        expiresAt,
	}, nil
}

func (a *Adapter) storeCache(key string, entry cachedPreviewEntry, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.cache) >= maxPreviewCacheEntries {
		for k, v := range a.cache {
			if !now.Before(v.expiresAt) {
				delete(a.cache, k)
			}
		}
		if len(a.cache) >= maxPreviewCacheEntries {
			clear(a.cache)
		}
	}
	a.cache[key] = entry
}

func (a *Adapter) checkStatus(ctx context.Context, in YozoStatusInput) YozoStatusOutput {
	now := a.cfg.Now()
	exts := supportedYozoExtensionsList()
	a.mu.RLock()
	cacheCount := len(a.cache)
	a.mu.RUnlock()

	rc, err := a.resolveRuntimeConfig(in.Config, in.Secrets, "")
	secretVals := collectSecretValues(in.Secrets, rc.APIKey)
	if err != nil {
		return YozoStatusOutput{
			OK:                  false,
			Status:              "misconfigured",
			DCSEndpoint:         rc.DCSEndpoint,
			ConvertType:         rc.ConvertType,
			WatermarkEnabled:    rc.WatermarkEnabled,
			CacheEntries:        cacheCount,
			SupportedExtensions: exts,
			Message:             scrubSecrets(err.Error(), secretVals...),
			CheckedAt:           now,
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rc.DCSEndpoint+"/health", nil)
	if err != nil {
		return YozoStatusOutput{
			OK:                  false,
			Status:              "error",
			DCSEndpoint:         rc.DCSEndpoint,
			ConvertType:         rc.ConvertType,
			WatermarkEnabled:    rc.WatermarkEnabled,
			CacheEntries:        cacheCount,
			SupportedExtensions: exts,
			Message:             scrubSecrets(err.Error(), secretVals...),
			CheckedAt:           now,
		}
	}
	req.Header.Set("Authorization", "Bearer "+rc.APIKey)
	req.Header.Set("X-DCS-API-Key", rc.APIKey)

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return YozoStatusOutput{
			OK:                  false,
			Status:              "unreachable",
			DCSEndpoint:         rc.DCSEndpoint,
			ConvertType:         rc.ConvertType,
			WatermarkEnabled:    rc.WatermarkEnabled,
			CacheEntries:        cacheCount,
			SupportedExtensions: exts,
			Message:             scrubSecrets(err.Error(), secretVals...),
			CheckedAt:           now,
		}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return YozoStatusOutput{
			OK:                  false,
			Status:              "reauth_required",
			DCSEndpoint:         rc.DCSEndpoint,
			ConvertType:         rc.ConvertType,
			WatermarkEnabled:    rc.WatermarkEnabled,
			CacheEntries:        cacheCount,
			SupportedExtensions: exts,
			Message:             fmt.Sprintf("yozo dcs rejected api_key (HTTP %d)", resp.StatusCode),
			CheckedAt:           now,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return YozoStatusOutput{
			OK:                  false,
			Status:              "unhealthy",
			DCSEndpoint:         rc.DCSEndpoint,
			ConvertType:         rc.ConvertType,
			WatermarkEnabled:    rc.WatermarkEnabled,
			CacheEntries:        cacheCount,
			SupportedExtensions: exts,
			Message:             fmt.Sprintf("yozo dcs health probe returned HTTP %d", resp.StatusCode),
			CheckedAt:           now,
		}
	}

	return YozoStatusOutput{
		OK:                  true,
		Status:              "ready",
		DCSEndpoint:         rc.DCSEndpoint,
		ConvertType:         rc.ConvertType,
		WatermarkEnabled:    rc.WatermarkEnabled,
		CacheEntries:        cacheCount,
		SupportedExtensions: exts,
		Message:             "Yozo DCS adapter and endpoint healthy",
		CheckedAt:           now,
	}
}

func supportedYozoExtensionsList() []string {
	out := make([]string, 0, len(yozoSupportedExtensions))
	for ext := range yozoSupportedExtensions {
		out = append(out, ext)
	}
	sort.Strings(out)
	return out
}
