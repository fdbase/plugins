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
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultPluginSlug        = "ext-office-preview"
	toolOfficePreviewStatus  = "office.preview_status"
	toolOfficeRenderPreview  = "office.render_preview"
	defaultMaxConcurrency    = 1
	defaultConvertTimeout    = 60 * time.Second
	defaultHeartbeatInterval = 15 * time.Second
)

// Config configures the ext-office-preview sidecar plugin.
type Config struct {
	Slug                   string
	Version                string
	Transport              string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint               string
	SocketPath             string
	Token                  string
	HeartbeatInterval      time.Duration
	Backend                string // "auto" | "gotenberg" | "local_soffice" | "unoserver"
	GotenbergURL           string
	GotenbergBasicUser     string
	GotenbergBasicPassword string
	GotenbergAPIToken      string
	SofficeBin             string
	UnoserverBin           string
	UnoserverInterface     string
	UnoserverPort          int
	CacheDir               string
	CacheMaxBytes          int64
	MaxConcurrency         int
	ConvertTimeout         time.Duration
	MaxSourceBytes         int64
	MaxPDFBytes            int64
	SpreadsheetSinglePage  *bool
	AllowedVFSBaseURL      string
	HTTPClient             *http.Client
	ConverterOverride      Converter // optional test seam
}

// RenderPreviewInput defines the tool invocation payload for office.render_preview.
type RenderPreviewInput struct {
	VFSStreamURL     string `json:"vfs_stream_url"`
	PreviewUploadURL string `json:"preview_upload_url"`
	Filename         string `json:"filename"`
	SHA256           string `json:"sha256,omitempty"`
	PluginToken      string `json:"plugin_token,omitempty"`
	SinglePage       *bool  `json:"single_page,omitempty"`
}

// RenderPreviewOutput defines the structured response for office.render_preview.
type RenderPreviewOutput struct {
	Status     string `json:"status"`
	CacheHit   bool   `json:"cache_hit"`
	Shared     bool   `json:"shared,omitempty"`
	Backend    string `json:"backend"`
	SHA256     string `json:"sha256"`
	Filename   string `json:"filename"`
	Ext        string `json:"ext"`
	SinglePage bool   `json:"single_page"`
	PDFBytes   int64  `json:"pdf_bytes"`
	DurationMS int64  `json:"duration_ms"`
}

// PreviewStatusOutput defines the structured response for office.preview_status.
type PreviewStatusOutput struct {
	Slug                  string        `json:"slug"`
	Version               string        `json:"version"`
	Healthy               bool          `json:"healthy"`
	Backend               BackendStatus `json:"backend"`
	SupportedExtensions   []string      `json:"supported_extensions"`
	MaxSourceBytes        int64         `json:"max_source_bytes"`
	MaxConcurrency        int           `json:"max_concurrency"`
	SpreadsheetSinglePage bool          `json:"spreadsheet_single_page"`
	Cache                 CacheStats    `json:"cache"`
	CheckedAt             time.Time     `json:"checked_at"`
}

// Plugin implements the FDBase ext-office-preview out-of-process sidecar over ext/wire v2.
type Plugin struct {
	cfg                   Config
	manifest              *extsdk.ManifestV2
	client                *wireclient.Client
	httpClient            *http.Client
	converter             Converter
	cache                 *PreviewCache
	sf                    singleflightGroup
	sem                   chan struct{}
	spreadsheetSinglePage bool
}

// NewPlugin validates the embedded manifest and initializes the preview sidecar.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded office-preview manifest: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("validate embedded office-preview manifest: %w", err)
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
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = defaultHeartbeatInterval
	}
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = defaultMaxConcurrency
	}
	if cfg.ConvertTimeout <= 0 {
		cfg.ConvertTimeout = defaultConvertTimeout
	}
	if cfg.MaxSourceBytes <= 0 {
		cfg.MaxSourceBytes = defaultMaxSourceBytes
	}
	if cfg.MaxPDFBytes <= 0 {
		cfg.MaxPDFBytes = defaultMaxPDFBytes
	}
	if strings.TrimSpace(cfg.CacheDir) == "" {
		cfg.CacheDir = filepath.Join(os.TempDir(), "fdbase-office-preview-cache")
	}
	if cfg.CacheMaxBytes <= 0 {
		cfg.CacheMaxBytes = defaultCacheMaxBytes
	}
	spreadsheetSinglePage := true
	if cfg.SpreadsheetSinglePage != nil {
		spreadsheetSinglePage = *cfg.SpreadsheetSinglePage
	}

	if strings.TrimSpace(cfg.AllowedVFSBaseURL) != "" {
		if _, err := validateHTTPServiceURL(cfg.AllowedVFSBaseURL, "allowed_vfs_base"); err != nil {
			return nil, err
		}
	}

	cache, err := NewPreviewCache(cfg.CacheDir, cfg.CacheMaxBytes)
	if err != nil {
		return nil, fmt.Errorf("init preview cache: %w", err)
	}

	httpClient := newHardenedHTTPClient(cfg.ConvertTimeout, cfg.HTTPClient)

	var conv Converter
	if cfg.ConverterOverride != nil {
		conv = cfg.ConverterOverride
	} else {
		conv, err = NewAdaptiveConverter(ConverterConfig{
			Backend:                cfg.Backend,
			GotenbergURL:           cfg.GotenbergURL,
			GotenbergBasicUser:     cfg.GotenbergBasicUser,
			GotenbergBasicPassword: cfg.GotenbergBasicPassword,
			GotenbergAPIToken:      cfg.GotenbergAPIToken,
			SofficeBin:             cfg.SofficeBin,
			UnoserverBin:           cfg.UnoserverBin,
			UnoserverInterface:     cfg.UnoserverInterface,
			UnoserverPort:          cfg.UnoserverPort,
			Timeout:                cfg.ConvertTimeout,
			MaxPDFBytes:            cfg.MaxPDFBytes,
			HTTPClient:             httpClient,
		})
		if err != nil {
			return nil, fmt.Errorf("init office converter: %w", err)
		}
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

	p := &Plugin{
		cfg:                   cfg,
		manifest:              &mCopy,
		httpClient:            httpClient,
		converter:             conv,
		cache:                 cache,
		sem:                   make(chan struct{}, cfg.MaxConcurrency),
		spreadsheetSinglePage: spreadsheetSinglePage,
	}

	p.client = wireclient.New(wireclient.Config{
		Slug:              cfg.Slug,
		Version:           cfg.Version,
		Transport:         cfg.Transport,
		Endpoint:          cfg.Endpoint,
		SocketPath:        cfg.SocketPath,
		Token:             cfg.Token,
		HeartbeatInterval: cfg.HeartbeatInterval,
		Manifest:          &mCopy,
		Capabilities: []string{
			"fdb.tool.provider",
			"cap.office.preview/v1",
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodPluginHealth,
		},
		Reconnect: true,
	})

	p.client.HandleHealth(p.handleHealth).
		HandleTools(p.ToolSpecs(), p.executeTool)

	return p, nil
}

// ToolSpecs returns the read-only tool specifications exposed by ext-office-preview.
func (p *Plugin) ToolSpecs() []extsdk.ToolSpec {
	return []extsdk.ToolSpec{
		{
			Name:           toolOfficePreviewStatus,
			Title:          "Office Preview Status",
			Description:    "Check Office preview backend health (Gotenberg v9 or local LibreOffice/unoserver), supported formats, concurrency limit, and SHA-256 disk cache statistics.",
			PluginSlug:     p.cfg.Slug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
		{
			Name:           toolOfficeRenderPreview,
			Title:          "Render Office Preview PDF",
			Description:    "Stream an Office document (<=50 MiB) from FDBase VFS, convert or serve from SHA-256 cache as a read-only PDF, and stream-PUT the result to preview_upload_url.",
			PluginSlug:     p.cfg.Slug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"required": []string{
					"vfs_stream_url",
					"preview_upload_url",
					"filename",
				},
				"properties": map[string]any{
					"vfs_stream_url": map[string]any{
						"type":        "string",
						"description": "Authorized FDBase VFS streaming download URL for the source Office document.",
					},
					"preview_upload_url": map[string]any{
						"type":        "string",
						"description": "Authorized FDBase preview upload URL accepting HTTP PUT of application/pdf.",
					},
					"filename": map[string]any{
						"type":        "string",
						"description": "Original filename including an allowed Office extension.",
					},
					"sha256": map[string]any{
						"type":        "string",
						"description": "Optional lowercase 64-char hex SHA-256 digest of the source file for cache lookup and integrity check.",
					},
					"plugin_token": map[string]any{
						"type":        "string",
						"description": "Optional per-request X-FDBase-Plugin-Token for VFS stream download and preview upload.",
					},
					"single_page": map[string]any{
						"type":        "boolean",
						"description": "Optional override controlling Gotenberg v9 singlePage=true for spreadsheets.",
					},
				},
			},
		},
	}
}

// Run starts the ext/wire v2 sidecar session and releases idle connections on exit.
func (p *Plugin) Run(ctx context.Context) error {
	defer p.Close()
	err := p.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close releases idle HTTP connections.
func (p *Plugin) Close() {
	if p.httpClient != nil {
		p.httpClient.CloseIdleConnections()
	}
}

// Ready returns a channel closed once plugin.register succeeds.
func (p *Plugin) Ready() <-chan struct{} { return p.client.Ready() }

// ManifestV2 returns the validated embedded ManifestV2.
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 { return p.manifest }

// Dispatch exposes direct wire v2 RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

// PreviewStatus computes the current preview sidecar status snapshot.
func (p *Plugin) PreviewStatus(ctx context.Context) PreviewStatusOutput {
	bst := p.converter.Status(ctx)
	exts := make([]string, len(AllowedOfficeExtensions))
	copy(exts, AllowedOfficeExtensions)
	return PreviewStatusOutput{
		Slug:                  p.cfg.Slug,
		Version:               p.cfg.Version,
		Healthy:               bst.Healthy,
		Backend:               bst,
		SupportedExtensions:   exts,
		MaxSourceBytes:        p.cfg.MaxSourceBytes,
		MaxConcurrency:        p.cfg.MaxConcurrency,
		SpreadsheetSinglePage: p.spreadsheetSinglePage,
		Cache:                 p.cache.Stats(),
		CheckedAt:             time.Now().UTC(),
	}
}

func (p *Plugin) handleHealth(ctx context.Context) extsdk.HealthStatus {
	st := p.PreviewStatus(ctx)
	state := "ready"
	if !st.Healthy {
		state = "degraded"
	}
	return extsdk.HealthStatus{
		Healthy:   st.Healthy,
		State:     state,
		Message:   fmt.Sprintf("backend=%s: %s", st.Backend.ActiveBackend, st.Backend.Detail),
		CheckedAt: st.CheckedAt,
	}
}

func (p *Plugin) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case toolOfficePreviewStatus:
		out := p.PreviewStatus(ctx)
		raw, err := json.Marshal(out)
		if err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: err.Error()}
		}
		return &extsdk.ToolResult{Data: raw}, nil

	case toolOfficeRenderPreview:
		var in RenderPreviewInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{
				Code:    wireclient.CodeInvalidParams,
				Message: scrubSecrets(fmt.Sprintf("invalid render_preview arguments: %v", err), p.secretValues()...),
			}
		}
		out, err := p.RenderPreview(ctx, in)
		if err != nil {
			secrets := append(p.secretValues(), in.PluginToken)
			return &extsdk.ToolResult{
				Content: scrubSecrets(err.Error(), secrets...),
				IsError: true,
			}, nil
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: err.Error()}
		}
		return &extsdk.ToolResult{Data: raw}, nil

	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown tool %q", inv.ToolName),
		}
	}
}

type convertFlightResult struct {
	backend  string
	sha256   string
	cacheKey string
	pdfBytes int64
	cached   bool
	// tempPDFPath is populated only when the rendered PDF exceeded cache capacity
	// and could not be stored in PreviewCache.
	tempPDFPath string
}

// RenderPreview executes the full streaming preview pipeline:
// validate input -> check SHA-256 disk cache -> singleflight + semaphore bounded convert -> stream PUT PDF.
func (p *Plugin) RenderPreview(ctx context.Context, in RenderPreviewInput) (RenderPreviewOutput, error) {
	started := time.Now()

	ext, err := validateAllowedExtension(in.Filename)
	if err != nil {
		return RenderPreviewOutput{}, err
	}
	expectedSHA, err := validateSHA256(in.SHA256)
	if err != nil {
		return RenderPreviewOutput{}, err
	}
	vfsURL, err := validateDataPlaneURL(in.VFSStreamURL, p.cfg.AllowedVFSBaseURL, "vfs_stream_url")
	if err != nil {
		return RenderPreviewOutput{}, err
	}
	uploadURL, err := validateDataPlaneURL(in.PreviewUploadURL, p.cfg.AllowedVFSBaseURL, "preview_upload_url")
	if err != nil {
		return RenderPreviewOutput{}, err
	}

	singlePage := p.spreadsheetSinglePage && isSpreadsheetExt(ext)
	if in.SinglePage != nil {
		singlePage = *in.SinglePage && isSpreadsheetExt(ext)
	}

	token := strings.TrimSpace(in.PluginToken)
	if token == "" {
		token = strings.TrimSpace(p.cfg.Token)
	}

	// Fast path: cache hit when caller supplies a valid source SHA-256.
	if expectedSHA != "" {
		cacheKey := makeCacheKey(expectedSHA, singlePage)
		if f, size, ok := p.cache.Open(cacheKey); ok {
			err := p.uploadPDFFile(ctx, uploadURL.String(), token, expectedSHA, true, f, size)
			_ = f.Close()
			if err != nil {
				return RenderPreviewOutput{}, err
			}
			return RenderPreviewOutput{
				Status:     "ok",
				CacheHit:   true,
				Backend:    "cache",
				SHA256:     expectedSHA,
				Filename:   sanitizeFilename(in.Filename, ext),
				Ext:        ext,
				SinglePage: singlePage,
				PDFBytes:   size,
				DurationMS: time.Since(started).Milliseconds(),
			}, nil
		}
	}

	// Deduplicate concurrent renders for the same content key via singleflight.
	flightKey := ""
	if expectedSHA != "" {
		flightKey = makeCacheKey(expectedSHA, singlePage)
	} else {
		sum := sha256.Sum256([]byte(vfsURL.String() + "\x00" + ext + fmt.Sprintf("\x00%v", singlePage)))
		flightKey = "url_" + hex.EncodeToString(sum[:16])
	}

	rawRes, err, shared := p.sf.Do(flightKey, func() (any, error) {
		return p.downloadAndConvert(ctx, vfsURL.String(), token, in.Filename, ext, expectedSHA, singlePage)
	})
	if err != nil {
		return RenderPreviewOutput{}, err
	}

	fr := rawRes.(convertFlightResult)
	if fr.tempPDFPath != "" {
		defer os.Remove(fr.tempPDFPath)
	}

	// Stream the PDF from cache (or temp file if larger than cache maxBytes) to preview_upload_url.
	var (
		pdfFile *os.File
		pdfSize int64
	)
	if fr.cached {
		var ok bool
		pdfFile, pdfSize, ok = p.cache.Open(fr.cacheKey)
		if !ok {
			return RenderPreviewOutput{}, errors.New("rendered PDF was evicted from cache before upload; please retry")
		}
	} else {
		f, err := os.Open(fr.tempPDFPath)
		if err != nil {
			return RenderPreviewOutput{}, fmt.Errorf("open rendered PDF: %w", err)
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return RenderPreviewOutput{}, fmt.Errorf("stat rendered PDF: %w", err)
		}
		pdfFile = f
		pdfSize = info.Size()
	}
	defer pdfFile.Close()

	if err := p.uploadPDFFile(ctx, uploadURL.String(), token, fr.sha256, shared && fr.cached, pdfFile, pdfSize); err != nil {
		return RenderPreviewOutput{}, err
	}

	return RenderPreviewOutput{
		Status:     "ok",
		CacheHit:   shared && fr.cached,
		Shared:     shared,
		Backend:    fr.backend,
		SHA256:     fr.sha256,
		Filename:   sanitizeFilename(in.Filename, ext),
		Ext:        ext,
		SinglePage: singlePage,
		PDFBytes:   pdfSize,
		DurationMS: time.Since(started).Milliseconds(),
	}, nil
}

func (p *Plugin) downloadAndConvert(
	ctx context.Context,
	vfsStreamURL string,
	token string,
	filename string,
	ext string,
	expectedSHA string,
	singlePage bool,
) (convertFlightResult, error) {
	// Acquire concurrency semaphore (default 1 for 2C4G hosts) respecting caller cancellation.
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return convertFlightResult{}, fmt.Errorf("waiting for conversion slot canceled: %w", ctx.Err())
	}

	// Re-check cache after acquiring semaphore in case another request just populated it.
	if expectedSHA != "" {
		cacheKey := makeCacheKey(expectedSHA, singlePage)
		if f, size, ok := p.cache.Open(cacheKey); ok {
			_ = f.Close()
			return convertFlightResult{
				backend:  "cache",
				sha256:   expectedSHA,
				cacheKey: cacheKey,
				pdfBytes: size,
				cached:   true,
			}, nil
		}
	}

	workDir, err := os.MkdirTemp("", "fdbase-office-job-*")
	if err != nil {
		return convertFlightResult{}, fmt.Errorf("create preview job dir: %w", err)
	}
	defer os.RemoveAll(workDir)

	srcPath := filepath.Join(workDir, sanitizeFilename(filename, ext))
	actualSHA, err := p.downloadSourceFile(ctx, vfsStreamURL, token, srcPath)
	if err != nil {
		return convertFlightResult{}, err
	}

	if expectedSHA != "" && actualSHA != expectedSHA {
		return convertFlightResult{}, fmt.Errorf("source file sha256 mismatch: expected %s, got %s", expectedSHA, actualSHA)
	}

	cacheKey := makeCacheKey(actualSHA, singlePage)
	// Secondary cache lookup for callers that omitted sha256.
	if expectedSHA == "" {
		if f, size, ok := p.cache.Open(cacheKey); ok {
			_ = f.Close()
			return convertFlightResult{
				backend:  "cache",
				sha256:   actualSHA,
				cacheKey: cacheKey,
				pdfBytes: size,
				cached:   true,
			}, nil
		}
	}

	pdfPath := filepath.Join(workDir, "preview.pdf")
	convRes, err := p.converter.ConvertToPDF(ctx, ConvertRequest{
		InputPath:  srcPath,
		Filename:   filename,
		Ext:        ext,
		SinglePage: singlePage,
	}, pdfPath)
	if err != nil {
		return convertFlightResult{}, err
	}

	stored, err := p.cache.PutFile(cacheKey, pdfPath)
	if err != nil {
		return convertFlightResult{}, fmt.Errorf("store pdf in cache: %w", err)
	}

	if stored {
		return convertFlightResult{
			backend:  convRes.Backend,
			sha256:   actualSHA,
			cacheKey: cacheKey,
			pdfBytes: convRes.PDFBytes,
			cached:   true,
		}, nil
	}

	// Fallback if PDF > cache_max_bytes: keep a dedicated temp file for the caller to upload & delete.
	spill, err := os.CreateTemp("", "fdbase-office-spill-*.pdf")
	if err != nil {
		return convertFlightResult{}, fmt.Errorf("create spill pdf: %w", err)
	}
	spillPath := spill.Name()
	_ = spill.Close()
	if err := copyFile(pdfPath, spillPath); err != nil {
		_ = os.Remove(spillPath)
		return convertFlightResult{}, fmt.Errorf("copy spill pdf: %w", err)
	}

	return convertFlightResult{
		backend:     convRes.Backend,
		sha256:      actualSHA,
		cacheKey:    cacheKey,
		pdfBytes:    convRes.PDFBytes,
		cached:      false,
		tempPDFPath: spillPath,
	}, nil
}

func (p *Plugin) downloadSourceFile(ctx context.Context, vfsStreamURL, token, dstPath string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, vfsStreamURL, nil)
	if err != nil {
		return "", fmt.Errorf("build vfs stream request: %w", err)
	}
	if token != "" {
		req.Header.Set("X-FDBase-Plugin-Token", token)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("download source document failed: %s", scrubSecrets(err.Error(), p.secretValuesWith(token)...))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return "", fmt.Errorf("vfs stream returned HTTP %d: %s", resp.StatusCode, scrubSecrets(string(snippet), p.secretValuesWith(token)...))
	}

	if resp.ContentLength > p.cfg.MaxSourceBytes {
		return "", fmt.Errorf("source document size %d bytes exceeds limit of %d bytes", resp.ContentLength, p.cfg.MaxSourceBytes)
	}

	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", fmt.Errorf("create temp source file: %w", err)
	}

	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, p.cfg.MaxSourceBytes+1)
	written, copyErr := io.Copy(io.MultiWriter(out, hasher), limited)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dstPath)
		return "", fmt.Errorf("stream source document: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(dstPath)
		return "", fmt.Errorf("close temp source file: %w", closeErr)
	}
	if written == 0 {
		_ = os.Remove(dstPath)
		return "", errors.New("source document stream is empty")
	}
	if written > p.cfg.MaxSourceBytes {
		_ = os.Remove(dstPath)
		return "", fmt.Errorf("source document exceeds maximum allowed size of %d bytes", p.cfg.MaxSourceBytes)
	}

	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func (p *Plugin) uploadPDFFile(ctx context.Context, uploadURL, token, sourceSHA string, cacheHit bool, pdfFile *os.File, size int64) error {
	if _, err := pdfFile.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind pdf file for upload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, pdfFile)
	if err != nil {
		return fmt.Errorf("build preview upload request: %w", err)
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/pdf")
	if token != "" {
		req.Header.Set("X-FDBase-Plugin-Token", token)
	}
	if sourceSHA != "" {
		req.Header.Set("X-Source-SHA256", sourceSHA)
	}
	if cacheHit {
		req.Header.Set("X-Preview-Cache", "hit")
	} else {
		req.Header.Set("X-Preview-Cache", "miss")
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("upload preview PDF failed: %s", scrubSecrets(err.Error(), p.secretValuesWith(token)...))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("preview upload returned HTTP %d: %s", resp.StatusCode, scrubSecrets(string(snippet), p.secretValuesWith(token)...))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (p *Plugin) secretValues() []string {
	return []string{
		p.cfg.Token,
		p.cfg.GotenbergBasicPassword,
		p.cfg.GotenbergAPIToken,
	}
}

func (p *Plugin) secretValuesWith(extra string) []string {
	vals := p.secretValues()
	if extra != "" {
		vals = append(vals, extra)
	}
	return vals
}
